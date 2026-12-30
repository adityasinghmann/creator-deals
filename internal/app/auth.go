package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "session"
	sessionLife   = 30 * 24 * time.Hour
)

type User struct {
	ID    int64
	Email string
	Role  string
}

// codeSender emails a login code and checks it. There are no passwords.
type codeSender interface {
	Send(ctx context.Context, email string) error
	Check(ctx context.Context, email, code string) (bool, error)
}

// supabaseCodes uses Supabase Auth, which sends the email and stores the code.
type supabaseCodes struct{ url, key string }

func (s *supabaseCodes) post(ctx context.Context, path string, in, out any) (int, error) {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+"/auth/v1"+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("apikey", s.key)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusOK && out != nil {
		return resp.StatusCode, json.Unmarshal(reply, out)
	}
	return resp.StatusCode, nil
}

func (s *supabaseCodes) Send(ctx context.Context, email string) error {
	status, err := s.post(ctx, "/otp", map[string]any{"email": email, "create_user": true}, nil)
	if err != nil {
		return err
	}
	if status == http.StatusTooManyRequests {
		return bad("A code was sent a moment ago. Wait a minute, then try again.")
	}
	if status != http.StatusOK {
		return fmt.Errorf("supabase answered %d when sending a code", status)
	}
	return nil
}

func (s *supabaseCodes) Check(ctx context.Context, email, code string) (bool, error) {
	var r struct {
		User struct {
			Email string `json:"email"`
		} `json:"user"`
	}
	status, err := s.post(ctx, "/verify", map[string]string{"type": "email", "email": email, "token": code}, &r)
	if err != nil {
		return false, err
	}
	if status >= 500 || status == http.StatusUnauthorized {
		return false, fmt.Errorf("supabase answered %d when checking a code", status)
	}
	return status == http.StatusOK && strings.EqualFold(r.User.Email, email), nil
}

// terminalCodes is for local development.
type terminalCodes struct {
	mu    sync.Mutex
	codes map[string]string
}

func newTerminalCodes() *terminalCodes { return &terminalCodes{codes: map[string]string{}} }

func (t *terminalCodes) Send(_ context.Context, email string) error {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return err
	}
	code := fmt.Sprintf("%06d", n)
	t.mu.Lock()
	t.codes[email] = code
	t.mu.Unlock()
	slog.Info("login code", "email", email, "code", code)
	return nil
}

func (t *terminalCodes) Check(_ context.Context, email, code string) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	want, ok := t.codes[email]
	if !ok || subtle.ConstantTimeCompare([]byte(want), []byte(code)) != 1 {
		return false, nil
	}
	delete(t.codes, email)
	return true, nil
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request, u *User) error {
	if u != nil {
		return redirect(w, r, "/")
	}
	return a.render(w, r, u, "login", nil)
}

func (a *App) loginSend(w http.ResponseWriter, r *http.Request, _ *User) error {
	email, err := formEmail(r)
	if err != nil {
		return err
	}
	if !a.limits.allow("send:"+email, 5, 15*time.Minute) || !a.limits.allow("send-ip:"+a.clientIP(r), 30, 15*time.Minute) {
		return bad("Too many codes requested. Try again in 15 minutes.")
	}
	if err := a.otp.Send(r.Context(), email); err != nil {
		return err
	}
	return a.render(w, r, nil, "login_code", map[string]any{"Email": email, "Dev": a.cfg.DevLogin})
}

func (a *App) loginCheck(w http.ResponseWriter, r *http.Request, _ *User) error {
	email, err := formEmail(r)
	if err != nil {
		return err
	}
	if !a.limits.allow("check:"+email, 8, 15*time.Minute) || !a.limits.allow("check-ip:"+a.clientIP(r), 60, 15*time.Minute) {
		return bad("Too many wrong codes. Try again in 15 minutes.")
	}
	ok, err := a.otp.Check(r.Context(), email, strings.ReplaceAll(strings.TrimSpace(r.FormValue("code")), " ", ""))
	if err != nil {
		return err
	}
	if !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return a.render(w, r, nil, "login_code", map[string]any{"Email": email, "Dev": a.cfg.DevLogin,
			"Error": "That code is wrong or has expired. Check the newest email, or ask for another code."})
	}

	var id int64
	err = a.db.QueryRowContext(r.Context(), `
		insert into app.users (email) values ($1)
		on conflict (email) do update set email = excluded.email returning id`, email).Scan(&id)
	if err != nil {
		return err
	}
	if slices.Contains(a.cfg.AdminEmails, email) {
		if _, err := a.db.ExecContext(r.Context(), `update app.users set role = 'admin' where id = $1`, id); err != nil {
			return err
		}
	}
	if err := a.startSession(w, r, id); err != nil {
		return err
	}
	return redirect(w, r, "/")
}

func (a *App) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	token := randomText()
	hash := sha256.Sum256([]byte(token))
	_, err := a.db.ExecContext(r.Context(),
		`insert into app.sessions (token_hash, user_id, expires_at) values ($1, $2, $3)`,
		hash[:], userID, time.Now().Add(sessionLife))
	if err != nil {
		return err
	}
	a.setCookie(w, sessionCookie, token, sessionLife)
	return nil
}

func (a *App) logout(w http.ResponseWriter, r *http.Request, _ *User) error {
	if c, err := r.Cookie(sessionCookie); err == nil {
		hash := sha256.Sum256([]byte(c.Value))
		if _, err := a.db.ExecContext(r.Context(), `delete from app.sessions where token_hash = $1`, hash[:]); err != nil {
			return err
		}
	}
	a.setCookie(w, sessionCookie, "", -1)
	return redirect(w, r, "/")
}

// currentUser returns nil when nobody is logged in.
func (a *App) currentUser(r *http.Request) (*User, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, nil
	}
	hash := sha256.Sum256([]byte(c.Value))
	var u User
	err = a.db.QueryRowContext(r.Context(), `
		select u.id, u.email, coalesce(u.role, '') from app.sessions s join app.users u on u.id = s.user_id
		where s.token_hash = $1 and s.expires_at > now()`, hash[:]).Scan(&u.ID, &u.Email, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Removing an address from ADMIN_EMAILS takes admin access away at once.
	if u.Role == "admin" && !slices.Contains(a.cfg.AdminEmails, u.Email) {
		u.Role = ""
	}
	return &u, nil
}

func (a *App) setCookie(w http.ResponseWriter, name, value string, life time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(life / time.Second),
		HttpOnly: true, Secure: a.cfg.Secure(), SameSite: http.SameSiteLaxMode,
	})
}

func randomText() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func formEmail(r *http.Request) (string, error) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 {
		return "", bad("Enter a full email address, like name@example.com.")
	}
	return email, nil
}

func (a *App) clientIP(r *http.Request) string {
	if a.cfg.TrustProxy {
		// The last entry is the one our own proxy added.
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiter counts attempts in memory. With several servers, move it to Postgres.
type limiter struct {
	mu   sync.Mutex
	seen map[string]*attempts
}

type attempts struct {
	n     int
	until time.Time
}

func newLimiter() *limiter { return &limiter{seen: map[string]*attempts{}} }

func (l *limiter) allow(key string, most int, window time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.seen) > 10_000 {
		for k, v := range l.seen {
			if now.After(v.until) {
				delete(l.seen, k)
			}
		}
	}
	e := l.seen[key]
	if e == nil || now.After(e.until) {
		e = &attempts{until: now.Add(window)}
		l.seen[key] = e
	}
	e.n++
	return e.n <= most
}
