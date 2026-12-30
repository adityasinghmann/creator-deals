package social

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func old() string { return time.Now().AddDate(0, 0, -5).Format("2006-01-02T15:04:05-0700") }

// fakeInstagram answers like graph.instagram.com. few makes the engaged
// audience empty, as happens on small accounts.
func fakeInstagram(t *testing.T, few bool) *Instagram {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /code", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "good" || r.FormValue("client_secret") != "secret" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error_type":"OAuthException","code":400,"error_message":"Invalid code"}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"access_token":"short","user_id":"9","permissions":"x"}]}`)
	})
	mux.HandleFunc("GET /access_token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("access_token") != "short" || r.FormValue("grant_type") != "ig_exchange_token" {
			t.Errorf("bad exchange: %v", r.Form)
		}
		fmt.Fprint(w, `{"access_token":"long","token_type":"bearer","expires_in":5184000}`)
	})
	mux.HandleFunc("GET /refresh_access_token", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"renewed","token_type":"bearer","expires_in":5184000}`)
	})
	mux.HandleFunc("GET /v1/me", func(w http.ResponseWriter, r *http.Request) {
		if tok := r.FormValue("access_token"); tok == "dead" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"Session expired","type":"OAuthException","code":190}}`)
			return
		}
		fmt.Fprint(w, `{"id":"9","user_id":"1784","username":"meher.eats","followers_count":21000}`)
	})
	mux.HandleFunc("GET /v1/1784/media", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"id":"new","timestamp":%q},{"id":"a","timestamp":%q},{"id":"b","timestamp":%q},{"id":"c","timestamp":%q},{"id":"broken","timestamp":%q}]}`,
			time.Now().Format("2006-01-02T15:04:05-0700"), old(), old(), old(), old())
	})
	mux.HandleFunc("GET /v1/{media}/insights", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("media")
		if id == "1784" {
			by, metric := r.FormValue("breakdown"), r.FormValue("metric")
			if few && metric == "engaged_audience_demographics" {
				fmt.Fprint(w, `{"data":[]}`)
				return
			}
			rows := map[string]string{
				"city":    `{"dimension_values":["THIS_MONTH","Delhi, Delhi"],"value":300},{"dimension_values":["THIS_MONTH","Gurugram, Haryana"],"value":100}`,
				"country": `{"dimension_values":["THIS_MONTH","IN"],"value":900},{"dimension_values":["THIS_MONTH","US"],"value":100}`,
				"age":     `{"dimension_values":["THIS_MONTH","18-24"],"value":600}`,
				"gender":  `{"dimension_values":["THIS_MONTH","F"],"value":550},{"dimension_values":["THIS_MONTH","M"],"value":400},{"dimension_values":["THIS_MONTH","U"],"value":50}`,
			}[by]
			fmt.Fprintf(w, `{"data":[{"name":%q,"period":"lifetime","total_value":{"breakdowns":[{"dimension_keys":["timeframe",%q],"results":[%s]}]}}]}`, metric, by, rows)
			return
		}
		views := map[string]int{"a": 15000, "b": 14000, "c": 900000, "new": 3}[id]
		if views == 0 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"No insights","code":100}}`)
			return
		}
		fmt.Fprintf(w, `{"data":[{"name":"views","values":[{"value":%d}]},{"name":"reach","values":[{"value":1000}]},{"name":"total_interactions","values":[{"value":28}]}]}`, views)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	ig := NewInstagram("app", "secret", "v1", "this_month")
	ig.CodeURL, ig.GraphURL = srv.URL+"/code", srv.URL
	return ig
}

func TestInstagram(t *testing.T) {
	ig, ctx := fakeInstagram(t, false), context.Background()
	tok, err := ig.Exchange(ctx, "good#_", "https://x/done")
	if err != nil || tok.Access != "long" || time.Until(tok.ExpiresAt) < 59*24*time.Hour {
		t.Fatalf("exchange: %+v %v", tok, err)
	}
	s, err := ig.Fetch(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	// The viral post does not move the middle, and the fresh post is ignored.
	if s.MedianViews != 15000 || s.EngagementPct != 2.8 || s.Handle != "meher.eats" || s.ExternalID != "1784" || s.AppScopedID != "9" {
		t.Errorf("stats: %+v", s)
	}
	// Shares use the whole audience (1000), not the 400 people in listed cities.
	if a := s.Audience; a.Cities["delhi"] != 30 || a.RegionPct("delhi-ncr") != 40 || a.Countries["IN"] != 90 || a.Genders["female"] != 55 || a.Ages["18-24"] != 60 {
		t.Errorf("audience: %+v", s.Audience)
	}
}

func TestInstagramFallsBackToFollowers(t *testing.T) {
	s, err := fakeInstagram(t, true).Fetch(context.Background(), Token{Access: "long"})
	if err != nil || s.Audience.Cities["delhi"] != 30 || len(s.Notes) != 1 || !strings.Contains(s.Notes[0], "followers") {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestInstagramRefreshAndExpiry(t *testing.T) {
	ig, ctx := fakeInstagram(t, false), context.Background()
	fresh := Token{Access: "long", ExpiresAt: time.Now().Add(50 * 24 * time.Hour)}
	if got, err := ig.Refresh(ctx, fresh); err != nil || got != fresh {
		t.Errorf("a fresh token should be left alone: %v %v", got, err)
	}
	if got, err := ig.Refresh(ctx, Token{Access: "long", ExpiresAt: time.Now().Add(10 * 24 * time.Hour)}); err != nil || got.Access != "renewed" {
		t.Errorf("refresh: %v %v", got, err)
	}
	if _, err := ig.Refresh(ctx, Token{Access: "long", ExpiresAt: time.Now().Add(-time.Hour)}); !errors.Is(err, ErrLoginExpired) {
		t.Errorf("expired: %v", err)
	}
	if _, err := ig.Fetch(ctx, Token{Access: "dead"}); !errors.Is(err, ErrLoginExpired) {
		t.Errorf("dead token: %v", err)
	}
	if _, err := ig.Exchange(ctx, "bad", "x"); err == nil || !strings.Contains(err.Error(), "Invalid code") {
		t.Errorf("bad code: %v", err)
	}
}

// Errors end up in logs, so they must never contain a token.
func TestErrorsHideTokens(t *testing.T) {
	ig := NewInstagram("app", "secret", "v1", "this_month")
	ig.GraphURL = "http://127.0.0.1:1"
	_, err := ig.Fetch(context.Background(), Token{Access: "very-private"})
	if err == nil || strings.Contains(err.Error(), "very-private") {
		t.Fatalf("error leaks the token or is missing: %v", err)
	}
}

func sign(secret, payload string) string {
	p := base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(p))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) + "." + p
}

func TestSignedRequest(t *testing.T) {
	ig := NewInstagram("app", "secret", "v1", "")
	for _, body := range []string{`{"user_id":"9"}`, `{"user_id":9}`} {
		if id, err := ig.ParseSignedRequest(sign("secret", body)); err != nil || id != "9" {
			t.Errorf("%s: %q %v", body, id, err)
		}
	}
	for name, s := range map[string]string{"wrong secret": sign("other", `{"user_id":"9"}`), "empty": "", "no user": sign("secret", `{}`)} {
		if _, err := ig.ParseSignedRequest(s); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := NewInstagram("", "", "", "").ParseSignedRequest(sign("", `{"user_id":"9"}`)); err == nil {
		t.Error("a request signed with an empty secret was accepted")
	}
}

func fakeYouTube(t *testing.T, cities string) *YouTube {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("grant_type") + r.FormValue("refresh_token") {
		case "authorization_code":
			fmt.Fprint(w, `{"access_token":"yt","refresh_token":"keep","expires_in":3600}`)
		case "refresh_tokenkeep":
			fmt.Fprint(w, `{"access_token":"yt2","expires_in":3600}`)
		default:
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
		}
	})
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer yt") {
				w.WriteHeader(401)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /data/channels", auth(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"UC1","snippet":{"title":"Meher","customUrl":"@meher"},"statistics":{"subscriberCount":"5000"},"contentDetails":{"relatedPlaylists":{"uploads":"UU1"}}}]}`)
	}))
	mux.HandleFunc("GET /data/playlistItems", auth(func(w http.ResponseWriter, r *http.Request) {
		at := time.Now().AddDate(0, 0, -9).UTC().Format(time.RFC3339)
		fmt.Fprintf(w, `{"items":[{"contentDetails":{"videoId":"v1","videoPublishedAt":%q}},{"contentDetails":{"videoId":"v2","videoPublishedAt":%q}}]}`, at, at)
	}))
	mux.HandleFunc("GET /data/videos", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("id") != "v1,v2" {
			t.Errorf("video ids %q", r.FormValue("id"))
		}
		fmt.Fprint(w, `{"items":[{"statistics":{"viewCount":"1000","likeCount":"30","commentCount":"10"}},{"statistics":{"viewCount":"3000","likeCount":"60","commentCount":"0"}}]}`)
	}))
	mux.HandleFunc("GET /reports", auth(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, map[string]string{
			"country":  `{"rows":[["IN",800],["US",200]]}`,
			"city":     cities,
			"ageGroup": `{"rows":[["age18-24",40.5],["age65-",1.5]]}`,
			"gender":   `{"rows":[["female",61],["male",38],["user_specified",1]]}`,
		}[r.FormValue("dimensions")])
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	yt := NewYouTube("id", "secret")
	yt.TokenURL, yt.DataURL, yt.AnalyticsURL = srv.URL+"/token", srv.URL+"/data", srv.URL+"/reports"
	return yt
}

func TestYouTube(t *testing.T) {
	yt, ctx := fakeYouTube(t, `{"rows":[["New Delhi",250],["Noida",50]]}`), context.Background()
	tok, err := yt.Exchange(ctx, "good", "https://x/done")
	if err != nil || tok.Refresh != "keep" {
		t.Fatalf("%+v %v", tok, err)
	}
	s, err := yt.Fetch(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if s.MedianViews != 2000 || s.EngagementPct != 3 || s.Followers != 5000 || s.Handle != "meher" {
		t.Errorf("stats: %+v", s)
	}
	if a := s.Audience; a.RegionPct("delhi-ncr") != 30 || a.Countries["IN"] != 80 || a.Ages["18-24"] != 40.5 || a.Ages["65+"] != 1.5 || a.Genders["unknown"] != 1 {
		t.Errorf("audience: %+v", s.Audience)
	}
	tok.ExpiresAt = time.Now()
	if tok, err = yt.Refresh(ctx, tok); err != nil || tok.Access != "yt2" || tok.Refresh != "keep" {
		t.Errorf("refresh: %+v %v", tok, err)
	}
	if _, err := yt.Refresh(ctx, Token{Refresh: "revoked"}); !errors.Is(err, ErrLoginExpired) {
		t.Errorf("revoked: %v", err)
	}
}

func TestYouTubeCityCodesAreNotGuessed(t *testing.T) {
	s, err := fakeYouTube(t, `{"rows":[["0x390cfd5b347eb62d",250]]}`).Fetch(context.Background(), Token{Access: "yt"})
	if err != nil || len(s.Audience.Cities) != 0 || len(s.Notes) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestAuthURLsAskOnlyToRead(t *testing.T) {
	ig, _ := url.Parse(NewInstagram("app", "s", "v1", "").AuthURL("https://x/done", "st"))
	if got := ig.Query().Get("scope"); got != "instagram_business_basic,instagram_business_manage_insights" {
		t.Errorf("instagram scope %q", got)
	}
	yt, _ := url.Parse(NewYouTube("id", "s").AuthURL("https://x/done", "st"))
	for _, s := range strings.Fields(yt.Query().Get("scope")) {
		if !strings.HasSuffix(s, ".readonly") {
			t.Errorf("youtube scope %q can write", s)
		}
	}
}
