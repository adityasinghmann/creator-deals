package social

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

// YouTube reads channel statistics and YouTube Analytics reports.
type YouTube struct {
	ClientID, ClientSecret string

	AuthorizeURL, TokenURL, DataURL, AnalyticsURL string
}

func NewYouTube(id, secret string) *YouTube {
	return &YouTube{
		ClientID: id, ClientSecret: secret,
		AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:     "https://oauth2.googleapis.com/token",
		DataURL:      "https://www.googleapis.com/youtube/v3",
		AnalyticsURL: "https://youtubeanalytics.googleapis.com/v2/reports",
	}
}

func (yt *YouTube) Configured() bool { return yt.ClientID != "" && yt.ClientSecret != "" }

func (yt *YouTube) AuthURL(redirect, state string) string {
	return yt.AuthorizeURL + "?" + url.Values{
		"client_id": {yt.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"scope": {"https://www.googleapis.com/auth/youtube.readonly https://www.googleapis.com/auth/yt-analytics.readonly"},
		"state": {state},
		// Both are needed to get a refresh token for the daily update.
		"access_type": {"offline"}, "prompt": {"consent"},
	}.Encode()
}

func (yt *YouTube) token(ctx context.Context, q url.Values) (Token, error) {
	q.Set("client_id", yt.ClientID)
	q.Set("client_secret", yt.ClientSecret)
	var r struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := postForm(ctx, yt.TokenURL, q, &r); err != nil {
		return Token{}, err
	}
	if r.AccessToken == "" {
		return Token{}, errors.New("google returned no token")
	}
	return Token{Access: r.AccessToken, Refresh: r.RefreshToken,
		ExpiresAt: time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)}, nil
}

func (yt *YouTube) Exchange(ctx context.Context, code, redirect string) (Token, error) {
	return yt.token(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}})
}

func (yt *YouTube) Refresh(ctx context.Context, t Token) (Token, error) {
	if time.Until(t.ExpiresAt) > 5*time.Minute {
		return t, nil
	}
	if t.Refresh == "" {
		return t, ErrLoginExpired
	}
	fresh, err := yt.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}})
	if err == nil && fresh.Refresh == "" {
		fresh.Refresh = t.Refresh // Google only sends it the first time
	}
	return fresh, err
}

func (yt *YouTube) Fetch(ctx context.Context, t Token) (Stats, error) {
	var ch struct {
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				Title     string `json:"title"`
				CustomURL string `json:"customUrl"`
			} `json:"snippet"`
			Statistics struct {
				Subscribers string `json:"subscriberCount"`
			} `json:"statistics"`
			ContentDetails struct {
				Related struct {
					Uploads string `json:"uploads"`
				} `json:"relatedPlaylists"`
			} `json:"contentDetails"`
		} `json:"items"`
	}
	err := getJSON(ctx, yt.DataURL+"/channels", url.Values{"part": {"snippet,statistics,contentDetails"}, "mine": {"true"}}, t.Access, &ch)
	if err != nil {
		return Stats{}, err
	}
	if len(ch.Items) == 0 {
		return Stats{}, errors.New("this Google account has no YouTube channel")
	}
	c := ch.Items[0]
	s := Stats{ExternalID: c.ID, AppScopedID: c.ID, Handle: strings.TrimPrefix(c.Snippet.CustomURL, "@")}
	if s.Handle == "" {
		s.Handle = c.Snippet.Title
	}
	s.Followers, _ = strconv.Atoi(c.Statistics.Subscribers)
	if err := yt.videos(ctx, t, c.ContentDetails.Related.Uploads, &s); err != nil {
		return Stats{}, err
	}
	if err := yt.audience(ctx, t, &s); err != nil {
		return Stats{}, err
	}
	return s, nil
}

func (yt *YouTube) videos(ctx context.Context, t Token, playlist string, s *Stats) error {
	var list struct {
		Items []struct {
			ContentDetails struct {
				VideoID     string    `json:"videoId"`
				PublishedAt time.Time `json:"videoPublishedAt"`
			} `json:"contentDetails"`
		} `json:"items"`
	}
	err := getJSON(ctx, yt.DataURL+"/playlistItems", url.Values{"part": {"contentDetails"}, "playlistId": {playlist}, "maxResults": {"30"}}, t.Access, &list)
	if err != nil {
		if errors.Is(err, ErrLoginExpired) || ctx.Err() != nil {
			return err
		}
		s.Notes = append(s.Notes, "YouTube returned no uploads.") // a channel without videos answers 404
		return nil
	}
	var ids []string
	for _, i := range list.Items {
		if len(ids) < recentPosts && time.Since(i.ContentDetails.PublishedAt) >= 48*time.Hour {
			ids = append(ids, i.ContentDetails.VideoID)
		}
	}
	if len(ids) == 0 {
		s.Notes = append(s.Notes, "No videos older than two days to measure.")
		return nil
	}
	var vids struct {
		Items []struct {
			Statistics struct{ ViewCount, LikeCount, CommentCount string } `json:"statistics"`
		} `json:"items"`
	}
	if err := getJSON(ctx, yt.DataURL+"/videos", url.Values{"part": {"statistics"}, "id": {strings.Join(ids, ",")}}, t.Access, &vids); err != nil {
		return err
	}
	var views []int
	var rates []float64
	for _, v := range vids.Items {
		n, _ := strconv.Atoi(v.Statistics.ViewCount)
		likes, _ := strconv.Atoi(v.Statistics.LikeCount)
		comments, _ := strconv.Atoi(v.Statistics.CommentCount)
		views = append(views, n)
		if n > 0 {
			rates = append(rates, 100*float64(likes+comments)/float64(n))
		}
	}
	s.MedianViews = match.Median(views)
	s.EngagementPct = medianFloat(rates)
	return nil
}

func (yt *YouTube) report(ctx context.Context, t Token, q url.Values) ([][]any, error) {
	now := time.Now()
	q.Set("ids", "channel==MINE")
	q.Set("startDate", now.AddDate(0, 0, -90).Format(time.DateOnly))
	q.Set("endDate", now.Format(time.DateOnly))
	var r struct {
		Rows [][]any `json:"rows"`
	}
	err := getJSON(ctx, yt.AnalyticsURL, q, t.Access, &r)
	return r.Rows, err
}

func (yt *YouTube) audience(ctx context.Context, t Token, s *Stats) error {
	// skip keeps going after a missing report but stops on a dead login.
	skip := func(err error, what string) error {
		if errors.Is(err, ErrLoginExpired) || ctx.Err() != nil {
			return err
		}
		s.Notes = append(s.Notes, "YouTube did not return "+what+".")
		return nil
	}

	countries := map[string]float64{}
	rows, err := yt.report(ctx, t, url.Values{"metrics": {"views"}, "dimensions": {"country"}, "sort": {"-views"}})
	if err != nil {
		if err := skip(err, "viewer countries"); err != nil {
			return err
		}
	}
	addRows(countries, rows, func(k string) string { return k })
	total := sum(countries)
	s.Audience.Countries = percent(countries, total)

	cities := map[string]float64{}
	rows, err = yt.report(ctx, t, url.Values{"metrics": {"views"}, "dimensions": {"city"}, "sort": {"-views"}, "maxResults": {"250"}})
	if err != nil {
		if err := skip(err, "viewer cities"); err != nil {
			return err
		}
	}
	addRows(cities, rows, match.CityKey)
	// Google's docs do not say whether this report returns names or place IDs.
	// IDs cannot be matched to a region, so say so instead of guessing.
	if len(cities) > 0 && !lookLikeNames(cities) {
		cities = nil
		s.Notes = append(s.Notes, "YouTube returned city codes instead of names. Book a verification call to add cities.")
	}
	s.Audience.Cities = percent(cities, max(total, sum(cities)))

	// These two are already percentages.
	s.Audience.Ages, s.Audience.Genders = map[string]float64{}, map[string]float64{}
	rows, err = yt.report(ctx, t, url.Values{"metrics": {"viewerPercentage"}, "dimensions": {"ageGroup"}})
	if err != nil {
		if err := skip(err, "viewer ages"); err != nil {
			return err
		}
	}
	addRows(s.Audience.Ages, rows, func(k string) string {
		k = strings.TrimPrefix(k, "age")
		if k == "65-" {
			return "65+"
		}
		return k
	})
	rows, err = yt.report(ctx, t, url.Values{"metrics": {"viewerPercentage"}, "dimensions": {"gender"}})
	if err != nil {
		if err := skip(err, "viewer gender"); err != nil {
			return err
		}
	}
	addRows(s.Audience.Genders, rows, func(k string) string {
		if k == "user_specified" {
			return "unknown"
		}
		return k
	})
	return nil
}

func addRows(into map[string]float64, rows [][]any, key func(string) string) {
	for _, r := range rows {
		if len(r) < 2 {
			continue
		}
		k, ok1 := r[0].(string)
		v, ok2 := r[1].(float64)
		if ok1 && ok2 && k != "" {
			into[key(k)] += v
		}
	}
}

func lookLikeNames(m map[string]float64) bool {
	names := 0
	for k := range m {
		if !strings.ContainsFunc(k, unicode.IsDigit) && !strings.Contains(k, "_") {
			names++
		}
	}
	return names*2 > len(m)
}
