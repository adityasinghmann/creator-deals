package app

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/adityasinghmann/creator-deals/internal/social"
)

// Route 1: the creator connects Instagram or YouTube.

const stateCookie = "connect_state"

func (a *App) callbackURL(platform string) string {
	return a.cfg.BaseURL + "/connect/" + platform + "/done"
}

func (a *App) connect(w http.ResponseWriter, r *http.Request, _ *User) error {
	name, err := pathPlatform(r)
	if err != nil {
		return err
	}
	p := a.platforms[name]
	if !p.Configured() {
		return bad("Connecting %s is not switched on yet. Book a verification call instead.", platformName(name))
	}
	state := randomText()
	a.setCookie(w, stateCookie, name+":"+state, 10*time.Minute)
	return redirect(w, r, p.AuthURL(a.callbackURL(name), state))
}

func (a *App) connectDone(w http.ResponseWriter, r *http.Request, u *User) error {
	name, err := pathPlatform(r)
	if err != nil {
		return err
	}
	c, err := r.Cookie(stateCookie)
	a.setCookie(w, stateCookie, "", -1)
	q := r.URL.Query()
	// The state proves this reply belongs to a login this browser started.
	if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(name+":"+q.Get("state"))) != 1 {
		return bad("That login took too long or was started in another browser. Connect again.")
	}
	if q.Get("code") == "" {
		return bad("%s was not connected because access was not granted.", platformName(name))
	}

	ctx, cancel := context.WithTimeout(r.Context(), 75*time.Second)
	defer cancel()
	p := a.platforms[name]
	token, err := p.Exchange(ctx, q.Get("code"), a.callbackURL(name))
	if err != nil {
		slog.Error("connect failed", "platform", name, "error", err)
		return bad("%s did not complete the login. Connect again.", platformName(name))
	}
	stats, err := p.Fetch(ctx, token)
	if err != nil {
		slog.Error("first sync failed", "platform", name, "error", err)
		return bad("Connected, but %s did not share your numbers. Check that this is a business or creator account and that you allowed insights, then connect again.", platformName(name))
	}

	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		label := tokenLabel(u.ID, name)
		_, err := tx.ExecContext(ctx, `
			insert into app.accounts (creator_id, platform, external_id, app_scoped_id, handle, access_token, refresh_token, token_expires_at, last_synced_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, now())
			on conflict (creator_id, platform) do update set external_id = excluded.external_id, app_scoped_id = excluded.app_scoped_id,
				handle = excluded.handle, access_token = excluded.access_token, refresh_token = excluded.refresh_token,
				token_expires_at = excluded.token_expires_at, last_synced_at = now(), last_attempt_at = now(), problem = ''`,
			u.ID, name, stats.ExternalID, stats.AppScopedID, stats.Handle,
			a.box.Seal(token.Access, label), a.box.Seal(token.Refresh, label), token.ExpiresAt)
		if isDuplicate(err) {
			return bad("This %s account is already connected to another creator profile.", platformName(name))
		}
		if err != nil {
			return err
		}
		// Numbers from an account connected earlier must not linger.
		if _, err := tx.ExecContext(ctx, `delete from app.snapshots where creator_id = $1 and platform = $2 and source = 'login' and handle <> $3`,
			u.ID, name, stats.Handle); err != nil {
			return err
		}
		if err := addSnapshot(ctx, tx, u.ID, fromStats(name, stats), nil); err != nil {
			return err
		}
		return rescoreCreator(ctx, tx, u.ID)
	})
	if err != nil {
		return err
	}
	return redirect(w, r, "/creator?ok=connected")
}

func tokenLabel(creatorID int64, platform string) string {
	return fmt.Sprintf("%d/%s", creatorID, platform)
}

func fromStats(platform string, s social.Stats) Snapshot {
	return Snapshot{Platform: platform, Source: "login", Handle: s.Handle, Followers: s.Followers, MedianViews: s.MedianViews,
		EngagementPct: min(s.EngagementPct, 9999), Audience: s.Audience, Notes: s.Notes}
}

func (a *App) syncNow(w http.ResponseWriter, r *http.Request, u *User) error {
	name, err := pathPlatform(r)
	if err != nil {
		return err
	}
	if !a.limits.allow(fmt.Sprintf("sync:%d:%s", u.ID, name), 3, time.Hour) {
		return bad("You have updated 3 times this hour. Platforms refresh their own numbers about once a day.")
	}
	var id int64
	err = a.db.QueryRowContext(r.Context(), `select id from app.accounts where creator_id = $1 and platform = $2`, u.ID, name).Scan(&id)
	if err != nil {
		return notFound(err)
	}
	if err := a.syncAccount(r.Context(), id); err != nil {
		if errors.Is(err, social.ErrLoginExpired) {
			return bad("%s has ended the connection. Connect the account again.", platformName(name))
		}
		slog.Error("sync failed", "account", id, "error", err)
		return bad("%s did not answer. Your last numbers are still shown. Try again later.", platformName(name))
	}
	return redirect(w, r, "/creator?ok=synced")
}

// disconnect deletes the token and every number that came from it.
func (a *App) disconnect(w http.ResponseWriter, r *http.Request, u *User) error {
	name, err := pathPlatform(r)
	if err != nil {
		return err
	}
	if err := a.removeAccount(r.Context(), u.ID, name); err != nil {
		return err
	}
	return redirect(w, r, "/creator?ok=disconnected")
}

func (a *App) removeAccount(ctx context.Context, creatorID int64, platform string) error {
	return inTx(ctx, a.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `delete from app.accounts where creator_id = $1 and platform = $2`, creatorID, platform); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `delete from app.snapshots where creator_id = $1 and platform = $2 and source = 'login'`, creatorID, platform); err != nil {
			return err
		}
		return rescoreCreator(ctx, tx, creatorID)
	})
}

// syncAccount fetches fresh numbers for one connected account.
func (a *App) syncAccount(ctx context.Context, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	var creatorID int64
	var platform string
	var access, refresh []byte
	var t social.Token
	err := a.db.QueryRowContext(ctx, `
		update app.accounts set last_attempt_at = now() where id = $1
		returning creator_id, platform, access_token, refresh_token, token_expires_at`, id).
		Scan(&creatorID, &platform, &access, &refresh, &t.ExpiresAt)
	if err != nil {
		return err
	}
	err = a.syncWith(ctx, id, creatorID, platform, access, refresh, t)
	if err != nil {
		problem := "Last update failed. We will try again tomorrow."
		if errors.Is(err, social.ErrLoginExpired) {
			problem = "The connection ended. Connect the account again."
		}
		// The request's own context may already be over.
		a.db.ExecContext(context.WithoutCancel(ctx), `update app.accounts set problem = $2 where id = $1`, id, problem)
	}
	return err
}

func (a *App) syncWith(ctx context.Context, id, creatorID int64, platform string, access, refresh []byte, t social.Token) (err error) {
	label := tokenLabel(creatorID, platform)
	if t.Access, err = a.box.Open(access, label); err != nil {
		return fmt.Errorf("token could not be read, was TOKEN_KEY changed? %w", social.ErrLoginExpired)
	}
	if t.Refresh, err = a.box.Open(refresh, label); err != nil {
		return err
	}
	p := a.platforms[platform]
	fresh, err := p.Refresh(ctx, t)
	if err != nil {
		return err
	}
	if fresh != t {
		_, err := a.db.ExecContext(ctx, `update app.accounts set access_token = $2, refresh_token = $3, token_expires_at = $4 where id = $1`,
			id, a.box.Seal(fresh.Access, label), a.box.Seal(fresh.Refresh, label), fresh.ExpiresAt)
		if err != nil {
			return err
		}
	}
	stats, err := p.Fetch(ctx, fresh)
	if err != nil {
		return err
	}
	return inTx(ctx, a.db, func(tx *sql.Tx) error {
		// If the creator disconnected while we were fetching, keep nothing.
		res, err := tx.ExecContext(ctx, `update app.accounts set last_synced_at = now(), problem = '', handle = $2 where id = $1`, id, stats.Handle)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if err := addSnapshot(ctx, tx, creatorID, fromStats(platform, stats), nil); err != nil {
			return err
		}
		return rescoreCreator(ctx, tx, creatorID)
	})
}

// SyncLoop updates each connected account about once a day, a few at a time.
func (a *App) SyncLoop(ctx context.Context) {
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	for {
		a.syncDue(ctx, 20)
		a.cleanUp(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *App) syncDue(ctx context.Context, most int) {
	for range most {
		var id int64
		// Claiming the row first lets several servers share the work.
		err := a.db.QueryRowContext(ctx, `
			update app.accounts set last_attempt_at = now() where id = (
				select id from app.accounts where last_attempt_at < now() - interval '24 hours'
				order by last_attempt_at limit 1 for update skip locked)
			returning id`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) || ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Error("sync queue", "error", err)
			return
		}
		if err := a.syncAccount(ctx, id); err != nil {
			slog.Warn("sync failed", "account", id, "error", err)
		}
	}
}

// cleanUp drops ended sessions and scores built on numbers that have expired.
func (a *App) cleanUp(ctx context.Context) {
	for _, q := range []string{
		`delete from app.sessions where expires_at < now()`,
		`delete from app.matches m using app.briefs b where b.id = m.brief_id and not exists (
			select 1 from app.current_snapshots s where s.creator_id = m.creator_id and s.platform = b.platform)`,
	} {
		if _, err := a.db.ExecContext(ctx, q); err != nil && ctx.Err() == nil {
			slog.Error("clean up", "error", err)
		}
	}
}

// Meta calls these two addresses when someone removes the app or asks for
// their data to be deleted. App Review checks that they work.

func (a *App) metaForget(r *http.Request) error {
	id, err := a.instagram.ParseSignedRequest(r.FormValue("signed_request"))
	if err != nil {
		return err
	}
	var creatorID int64
	err = a.db.QueryRowContext(r.Context(), `
		select creator_id from app.accounts where platform = 'instagram' and (app_scoped_id = $1 or external_id = $1)`, id).Scan(&creatorID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // already gone
	}
	if err != nil {
		return err
	}
	return a.removeAccount(r.Context(), creatorID, "instagram")
}

func (a *App) metaDeauthorize(w http.ResponseWriter, r *http.Request) {
	if err := a.metaForget(r); err != nil {
		slog.Warn("meta deauthorize", "error", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (a *App) metaDelete(w http.ResponseWriter, r *http.Request) {
	if err := a.metaForget(r); err != nil {
		slog.Warn("meta delete", "error", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	if _, err := a.db.ExecContext(r.Context(), `insert into app.deletions (code) values ($1)`, code); err != nil {
		slog.Error("meta delete", "error", err)
		http.Error(w, "try again", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, toJSON(map[string]string{"url": a.cfg.BaseURL + "/meta/deleted/" + code, "confirmation_code": code}))
}

func (a *App) metaDeleted(w http.ResponseWriter, r *http.Request, u *User) error {
	var at time.Time
	err := a.db.QueryRowContext(r.Context(), `select created_at from app.deletions where code = $1`, r.PathValue("code")).Scan(&at)
	if err != nil {
		return notFound(err)
	}
	return a.render(w, r, u, "deleted", map[string]any{"Code": r.PathValue("code"), "At": at})
}
