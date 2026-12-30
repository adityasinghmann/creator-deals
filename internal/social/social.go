// Package social reads a creator's own statistics after they log in with
// Instagram or YouTube. It asks for read-only access and nothing else.
package social

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

// Token is what a platform returns after login or refresh.
type Token struct {
	Access    string
	Refresh   string
	ExpiresAt time.Time
}

// Stats is one reading of a creator's account.
type Stats struct {
	ExternalID    string // the account's public ID
	AppScopedID   string // the ID Meta sends in deletion requests
	Handle        string
	Followers     int
	MedianViews   int
	EngagementPct float64
	Audience      match.Audience
	Notes         []string // what the platform did not return, in plain words
}

// Platform is implemented by Instagram and YouTube.
type Platform interface {
	Configured() bool
	AuthURL(redirect, state string) string
	Exchange(ctx context.Context, code, redirect string) (Token, error)
	// Refresh returns the same token when it does not need renewing yet.
	Refresh(ctx context.Context, t Token) (Token, error)
	Fetch(ctx context.Context, t Token) (Stats, error)
}

// ErrLoginExpired means the creator has to connect the account again.
var ErrLoginExpired = errors.New("login expired")

var client = &http.Client{Timeout: 20 * time.Second}

func getJSON(ctx context.Context, rawURL string, q url.Values, bearer string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL+"?"+q.Encode(), nil)
	if err != nil {
		return errors.New("bad request address")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return do(req, out)
}

func postForm(ctx context.Context, rawURL string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(q.Encode()))
	if err != nil {
		return errors.New("bad request address")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return do(req, out)
}

func do(req *http.Request, out any) error {
	where := req.URL.Host + req.URL.Path
	resp, err := client.Do(req)
	if err != nil {
		// url.Error prints the full address, which can hold a token.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s: %w", where, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("%s: reading the reply failed", where)
	}
	if resp.StatusCode != http.StatusOK {
		return apiError(where, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s: reply was not the expected JSON", where)
	}
	return nil
}

func apiError(where string, status int, body []byte) error {
	var e struct {
		Error        json.RawMessage `json:"error"`
		ErrorMessage string          `json:"error_message"`
	}
	json.Unmarshal(body, &e)
	var detail struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	}
	json.Unmarshal(e.Error, &detail)
	msg := detail.Message
	if msg == "" {
		msg = e.ErrorMessage
	}
	if msg == "" {
		json.Unmarshal(e.Error, &msg) // Google token errors: {"error":"invalid_grant"}
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	err := fmt.Errorf("%s answered %d: %s", where, status, msg)
	// Meta uses code 190 for a dead token, Google uses 401 or invalid_grant.
	if status == http.StatusUnauthorized || detail.Code == 190 || msg == "invalid_grant" {
		return fmt.Errorf("%w: %v", ErrLoginExpired, err)
	}
	return err
}

// percent turns counts into shares of total.
func percent(counts map[string]float64, total float64) map[string]float64 {
	out := map[string]float64{}
	if total <= 0 {
		return out
	}
	for k, v := range counts {
		out[k] = float64(int(v/total*1000+0.5)) / 10
	}
	return out
}

func sum(m map[string]float64) (s float64) {
	for _, v := range m {
		s += v
	}
	return s
}
