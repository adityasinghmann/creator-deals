package social

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

// Instagram uses "Instagram API with Instagram Login". The creator needs a
// business or creator account; no Facebook Page is required.
type Instagram struct {
	AppID, AppSecret string
	Version          string // e.g. v25.0
	Timeframe        string // for audience data, e.g. this_month

	// Addresses are fields so tests can point them at a local server.
	AuthorizeURL, CodeURL, GraphURL string
}

func NewInstagram(id, secret, version, timeframe string) *Instagram {
	return &Instagram{
		AppID: id, AppSecret: secret, Version: version, Timeframe: timeframe,
		AuthorizeURL: "https://www.instagram.com/oauth/authorize",
		CodeURL:      "https://api.instagram.com/oauth/access_token",
		GraphURL:     "https://graph.instagram.com",
	}
}

func (ig *Instagram) Configured() bool { return ig.AppID != "" && ig.AppSecret != "" }

func (ig *Instagram) AuthURL(redirect, state string) string {
	return ig.AuthorizeURL + "?" + url.Values{
		"client_id":     {ig.AppID},
		"redirect_uri":  {redirect},
		"response_type": {"code"},
		"scope":         {"instagram_business_basic,instagram_business_manage_insights"},
		"state":         {state},
	}.Encode()
}

func (ig *Instagram) Exchange(ctx context.Context, code, redirect string) (Token, error) {
	code = strings.TrimSuffix(code, "#_") // Instagram appends this to the code
	type short struct {
		AccessToken string `json:"access_token"`
	}
	// The reply has been documented both flat and wrapped in "data".
	var r struct {
		short
		Data []short `json:"data"`
	}
	err := postForm(ctx, ig.CodeURL, url.Values{
		"client_id": {ig.AppID}, "client_secret": {ig.AppSecret},
		"grant_type": {"authorization_code"}, "redirect_uri": {redirect}, "code": {code},
	}, &r)
	if err != nil {
		return Token{}, err
	}
	access := r.AccessToken
	if access == "" && len(r.Data) > 0 {
		access = r.Data[0].AccessToken
	}
	if access == "" {
		return Token{}, errors.New("instagram returned no token")
	}
	// The first token lasts an hour. Swap it for one that lasts 60 days.
	return ig.longToken(ctx, "/access_token", url.Values{
		"grant_type": {"ig_exchange_token"}, "client_secret": {ig.AppSecret}, "access_token": {access},
	})
}

func (ig *Instagram) longToken(ctx context.Context, path string, q url.Values) (Token, error) {
	var r struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := getJSON(ctx, ig.GraphURL+path, q, "", &r); err != nil {
		return Token{}, err
	}
	if r.AccessToken == "" {
		return Token{}, errors.New("instagram returned no long-lived token")
	}
	return Token{Access: r.AccessToken, ExpiresAt: time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)}, nil
}

// Refresh renews the token once it is halfway through its 60 days. After it
// expires it cannot be renewed and the creator has to connect again.
func (ig *Instagram) Refresh(ctx context.Context, t Token) (Token, error) {
	left := time.Until(t.ExpiresAt)
	if left > 30*24*time.Hour {
		return t, nil
	}
	if left <= 0 {
		return t, ErrLoginExpired
	}
	return ig.longToken(ctx, "/refresh_access_token", url.Values{
		"grant_type": {"ig_refresh_token"}, "access_token": {t.Access},
	})
}

func (ig *Instagram) get(ctx context.Context, t Token, path string, q url.Values, out any) error {
	q.Set("access_token", t.Access)
	return getJSON(ctx, ig.GraphURL+"/"+ig.Version+path, q, "", out)
}

func (ig *Instagram) Fetch(ctx context.Context, t Token) (Stats, error) {
	var me struct {
		ID        string `json:"id"`
		UserID    string `json:"user_id"`
		Username  string `json:"username"`
		Followers int    `json:"followers_count"`
	}
	if err := ig.get(ctx, t, "/me", url.Values{"fields": {"id,user_id,username,followers_count"}}, &me); err != nil {
		return Stats{}, err
	}
	if me.UserID == "" {
		me.UserID = me.ID
	}
	if me.UserID == "" {
		return Stats{}, errors.New("instagram returned no account ID")
	}
	s := Stats{ExternalID: me.UserID, AppScopedID: me.ID, Handle: me.Username, Followers: me.Followers}
	if err := ig.posts(ctx, t, &s); err != nil {
		return Stats{}, err
	}
	if err := ig.audience(ctx, t, &s); err != nil {
		return Stats{}, err
	}
	return s, nil
}

const recentPosts = 12

func (ig *Instagram) posts(ctx context.Context, t Token, s *Stats) error {
	var media struct {
		Data []struct {
			ID        string `json:"id"`
			Timestamp string `json:"timestamp"`
		} `json:"data"`
	}
	if err := ig.get(ctx, t, "/"+s.ExternalID+"/media", url.Values{"fields": {"id,timestamp"}, "limit": {"30"}}, &media); err != nil {
		return err
	}
	var views []int
	var rates []float64
	for _, m := range media.Data {
		if len(views) == recentPosts {
			break
		}
		// Posts under two days old are still collecting views.
		if at, err := time.Parse("2006-01-02T15:04:05-0700", m.Timestamp); err == nil && time.Since(at) < 48*time.Hour {
			continue
		}
		var r struct {
			Data []struct {
				Name   string `json:"name"`
				Values []struct {
					Value float64 `json:"value"`
				} `json:"values"`
			} `json:"data"`
		}
		err := ig.get(ctx, t, "/"+m.ID+"/insights", url.Values{"metric": {"views,reach,total_interactions"}}, &r)
		if errors.Is(err, ErrLoginExpired) || ctx.Err() != nil {
			return err
		}
		if err != nil {
			continue // older or unusual posts have no insights
		}
		got := map[string]float64{}
		for _, d := range r.Data {
			if len(d.Values) > 0 {
				got[d.Name] = d.Values[0].Value
			}
		}
		views = append(views, int(got["views"]))
		if got["reach"] > 0 {
			rates = append(rates, 100*got["total_interactions"]/got["reach"])
		}
	}
	if len(views) == 0 {
		s.Notes = append(s.Notes, "Instagram returned no view counts for recent posts.")
	}
	s.MedianViews = match.Median(views)
	s.EngagementPct = medianFloat(rates)
	return nil
}

// audience prefers people who engaged recently over the follower list, which
// can be full of old or inactive accounts.
func (ig *Instagram) audience(ctx context.Context, t Token, s *Stats) error {
	for _, metric := range []string{"engaged_audience_demographics", "follower_demographics"} {
		a, found, err := ig.demographics(ctx, t, s.ExternalID, metric)
		if errors.Is(err, ErrLoginExpired) || ctx.Err() != nil {
			return err
		}
		if err != nil {
			s.Notes = append(s.Notes, "Instagram could not return "+strings.ReplaceAll(metric, "_", " ")+".")
			continue
		}
		if found {
			s.Audience = a
			if metric == "follower_demographics" {
				s.Notes = append(s.Notes, "Based on followers, because too few people engaged this period.")
			}
			return nil
		}
	}
	s.Notes = append(s.Notes, "Instagram needs at least 100 followers or 100 engagements to share audience data.")
	return nil
}

func (ig *Instagram) demographics(ctx context.Context, t Token, id, metric string) (match.Audience, bool, error) {
	raw := map[string]map[string]float64{}
	var total float64
	for _, by := range []string{"city", "country", "age", "gender"} {
		var r struct {
			Data []struct {
				TotalValue struct {
					Breakdowns []struct {
						DimensionKeys []string `json:"dimension_keys"`
						Results       []struct {
							DimensionValues []string `json:"dimension_values"`
							Value           float64  `json:"value"`
						} `json:"results"`
					} `json:"breakdowns"`
				} `json:"total_value"`
			} `json:"data"`
		}
		err := ig.get(ctx, t, "/"+id+"/insights", url.Values{
			"metric": {metric}, "period": {"lifetime"}, "timeframe": {ig.Timeframe},
			"metric_type": {"total_value"}, "breakdown": {by},
		}, &r)
		if err != nil {
			return match.Audience{}, false, err
		}
		counts := map[string]float64{}
		for _, d := range r.Data {
			for _, b := range d.TotalValue.Breakdowns {
				// The timeframe can come back as a second dimension.
				at := slices.Index(b.DimensionKeys, by)
				if at < 0 {
					continue
				}
				for _, res := range b.Results {
					if at < len(res.DimensionValues) {
						counts[igKey(by, res.DimensionValues[at])] += res.Value
					}
				}
			}
		}
		raw[by] = counts
		// Cities stop at the top 45, so their sum is not the whole audience.
		// The largest breakdown is the closest to it.
		total = max(total, sum(counts))
	}
	return match.Audience{
		Cities:    percent(raw["city"], total),
		Countries: percent(raw["country"], total),
		Ages:      percent(raw["age"], total),
		Genders:   percent(raw["gender"], total),
	}, total > 0, nil
}

func igKey(by, v string) string {
	switch {
	case by == "city":
		return match.CityKey(v)
	case by == "gender" && v == "F":
		return "female"
	case by == "gender" && v == "M":
		return "male"
	case by == "gender":
		return "unknown"
	}
	return v
}

// ParseSignedRequest checks and reads the body Meta sends when someone removes
// the app or asks for their data to be deleted. It returns their user ID.
func (ig *Instagram) ParseSignedRequest(signed string) (string, error) {
	sig, payload, ok := strings.Cut(signed, ".")
	if !ok || !ig.Configured() {
		return "", errors.New("malformed signed request")
	}
	got, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(sig, "="))
	if err != nil {
		return "", errors.New("malformed signature")
	}
	mac := hmac.New(sha256.New, []byte(ig.AppSecret))
	mac.Write([]byte(payload))
	if !hmac.Equal(got, mac.Sum(nil)) {
		return "", errors.New("signature does not match")
	}
	body, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil {
		return "", errors.New("malformed payload")
	}
	var data struct {
		UserID json.RawMessage `json:"user_id"` // seen as text and as a number
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return "", fmt.Errorf("malformed payload: %w", err)
	}
	id := strings.Trim(string(data.UserID), `"`)
	if id == "" || id == "null" {
		return "", errors.New("no user ID in the request")
	}
	return id, nil
}

func medianFloat(v []float64) float64 {
	scaled := make([]int, len(v))
	for i, x := range v {
		scaled[i] = int(x*100 + 0.5)
	}
	return float64(match.Median(scaled)) / 100
}
