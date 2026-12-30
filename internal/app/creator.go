package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

const (
	pitchesPerWeek = 10
	requestLife    = 7 * 24 * time.Hour
)

func (a *App) startPage(w http.ResponseWriter, r *http.Request, u *User) error {
	if u.Role != "" {
		return redirect(w, r, "/")
	}
	return a.render(w, r, u, "start", nil)
}

func (a *App) startSave(w http.ResponseWriter, r *http.Request, u *User) error {
	if u.Role != "" {
		return redirect(w, r, "/")
	}
	role, err := oneOf(r.FormValue("role"), "an account type", "creator", "brand")
	if err != nil {
		return err
	}
	// The role is chosen once. Admin is only ever set from ADMIN_EMAILS.
	if _, err := a.db.ExecContext(r.Context(), `update app.users set role = $2 where id = $1 and (role is null or role = 'admin')`, u.ID, role); err != nil {
		return err
	}
	return redirect(w, r, "/"+role+"/profile")
}

func (a *App) deleteAccount(w http.ResponseWriter, r *http.Request, u *User) error {
	if r.FormValue("confirm") != "DELETE" {
		return bad("Type DELETE in capital letters to delete your account.")
	}
	ctx := r.Context()
	err := inTx(ctx, a.db, func(tx *sql.Tx) error {
		if err := lockScores(ctx, tx); err != nil {
			return err
		}
		var owes, finished bool
		err := tx.QueryRowContext(ctx, `select coalesce(bool_or(d.status in ('live', 'paid')), false), coalesce(bool_or(d.status = 'complete'), false)
			from app.deals d join app.requests q on q.id = d.request_id join app.briefs b on b.id = q.brief_id where b.brand_id = $1`, u.ID).Scan(&owes, &finished)
		if err != nil {
			return err
		}
		if owes {
			return bad("Finish your live deals first: a creator still has to be paid or confirm the money. If something is wrong, report a problem on that deal.")
		}
		if finished {
			return forgetBrand(ctx, tx, u.ID)
		}
		_, err = tx.ExecContext(ctx, `delete from app.users where id = $1`, u.ID)
		return err
	})
	if err != nil {
		return err
	}
	a.setCookie(w, sessionCookie, "", -1)
	return redirect(w, r, "/")
}

// forgetBrand removes everything about a business but keeps the bare record of
// finished deals, because creators' ratings are built on them.
func forgetBrand(ctx context.Context, tx *sql.Tx, id int64) error {
	for _, q := range []string{
		`update app.users set email = 'deleted-' || id || '@deleted.invalid', role = null where id = $1`,
		`update app.brands set company = 'Deleted business', city = '', website = '', about = '', reg_number = '', proof_note = '', status = 'frozen', status_note = '' where user_id = $1`,
		`update app.briefs set status = 'closed', details = '' where brand_id = $1`,
		`delete from app.messages where sender_id = $1`,
		`delete from app.requests q using app.briefs b where b.id = q.brief_id and b.brand_id = $1
			and not exists (select 1 from app.deals d where d.request_id = q.id and d.status = 'complete')`,
		`delete from app.matches m using app.briefs b where b.id = m.brief_id and b.brand_id = $1`,
		`delete from app.sessions where user_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

type accountRow struct {
	Platform  string
	Handle    string
	SyncedAt  sql.NullTime
	Problem   string
	Available bool // login is configured on this server
	Connected bool
	Snap      *Snapshot
}

type briefMatch struct {
	Brief
	Result    *match.Result
	RequestID sql.NullInt64
	Saved     bool
}

func (m briefMatch) CanSend() bool { return m.Result != nil && m.Result.Access == match.Open }

const matchColumns = briefColumns + `, m.detail, q.id, exists (select 1 from app.saved_briefs v where v.brief_id = b.id and v.creator_id = $1)`
const matchTables = briefTables + `
	left join app.matches m on m.brief_id = b.id and m.creator_id = $1
	left join app.requests q on q.brief_id = b.id and q.creator_id = $1 `

func scanMatch(r scanner) (briefMatch, error) {
	var m briefMatch
	var detail []byte
	if err := r.Scan(append(m.Brief.fields(), &detail, &m.RequestID, &m.Saved)...); err != nil {
		return m, err
	}
	if detail != nil {
		m.Result = &match.Result{}
		return m, jsonInto{m.Result}.Scan(detail)
	}
	return m, nil
}

type requestRow struct {
	ID        int64
	BriefID   int64
	Title     string
	Company   string
	CreatorID int64
	Creator   string
	Slug      string
	Kind      string
	Message   string
	PriceINR  int
	Status    string
	Result    match.Result
	Snap      Snapshot
	CreatedAt time.Time
	ExpiresAt time.Time
	Deal      sql.NullString
	IsNew     bool

	BrandStatus string
	Listed      bool // the creator's media kit is public
}

// State folds expiry into the stored status.
func (q requestRow) State() string {
	if (q.Status == "pending" || q.Status == "saved") && time.Now().After(q.ExpiresAt) {
		return "expired"
	}
	return q.Status
}

// Waiting is true while someone still has to answer.
func (q requestRow) Waiting() bool { s := q.State(); return s == "pending" || s == "saved" }

const requestColumns = `q.id, q.brief_id, b.title, br.company, q.creator_id, c.display_name, c.slug, q.kind, q.message, q.price_inr, q.status,
	q.detail, q.stats, q.created_at, q.expires_at, d.status,
	not exists (select 1 from app.deals d2 join app.requests q2 on q2.id = d2.request_id where q2.creator_id = q.creator_id and d2.status in ('complete', 'cancelled')), br.status, c.listed`
const requestTables = ` app.requests q join app.briefs b on b.id = q.brief_id join app.brands br on br.user_id = b.brand_id
	join app.creators c on c.user_id = q.creator_id left join app.deals d on d.request_id = q.id `

func scanRequest(r scanner) (requestRow, error) {
	var q requestRow
	err := r.Scan(&q.ID, &q.BriefID, &q.Title, &q.Company, &q.CreatorID, &q.Creator, &q.Slug, &q.Kind, &q.Message, &q.PriceINR, &q.Status,
		jsonInto{&q.Result}, jsonInto{&q.Snap}, &q.CreatedAt, &q.ExpiresAt, &q.Deal, &q.IsNew, &q.BrandStatus, &q.Listed)
	return q, err
}

// myCreator sends people without a profile to fill one in.
func (a *App) myCreator(w http.ResponseWriter, r *http.Request, u *User) (Creator, bool, error) {
	c, err := getCreator(r.Context(), a.db, "c.user_id = $1", u.ID)
	if errors.Is(err, errNotFound) {
		return c, false, redirect(w, r, "/creator/profile")
	}
	return c, err == nil, err
}

func (a *App) creatorHome(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	c, ok, err := a.myCreator(w, r, u)
	if !ok {
		return err
	}
	accounts, snaps, err := a.accountRows(ctx, u.ID)
	if err != nil {
		return err
	}
	calls, err := a.openCalls(ctx, u.ID)
	if err != nil {
		return err
	}
	feed, err := collect(ctx, a.db, scanMatch, `select `+matchColumns+` from`+matchTables+`
		where`+liveBrief+`and m.access in ('open', 'near') and q.id is null order by m.score desc, b.created_at desc limit 20`, u.ID)
	if err != nil {
		return err
	}
	requests, err := collect(ctx, a.db, scanRequest, `select `+requestColumns+` from`+requestTables+`
		where q.creator_id = $1 order by q.created_at desc limit 50`, u.ID)
	if err != nil {
		return err
	}
	return a.render(w, r, u, "creator_home", map[string]any{
		"Creator": c, "Accounts": accounts, "Calls": calls, "Feed": feed, "Requests": requests, "HasNumbers": len(snaps) > 0, "Base": a.cfg.BaseURL})
}

func (a *App) accountRows(ctx context.Context, creatorID int64) ([]accountRow, map[string]Snapshot, error) {
	snaps, err := snapshotsOf(ctx, a.db, creatorID)
	if err != nil {
		return nil, nil, err
	}
	connected, err := collectMap(ctx, a.db, func(r scanner) (string, accountRow, error) {
		v := accountRow{Connected: true}
		err := r.Scan(&v.Platform, &v.Handle, &v.SyncedAt, &v.Problem)
		return v.Platform, v, err
	}, `select platform, handle, last_synced_at, problem from app.accounts where creator_id = $1`, creatorID)
	if err != nil {
		return nil, nil, err
	}
	var out []accountRow
	for _, p := range Platforms {
		row := connected[p]
		row.Platform, row.Available = p, a.platforms[p].Configured()
		if s, ok := snaps[p]; ok {
			row.Snap = &s
		}
		out = append(out, row)
	}
	return out, snaps, nil
}

func (a *App) creatorProfile(w http.ResponseWriter, r *http.Request, u *User) error {
	c, err := getCreator(r.Context(), a.db, "c.user_id = $1", u.ID)
	isNew := errors.Is(err, errNotFound)
	if err != nil && !isNew {
		return err
	}
	if isNew {
		c.Listed = true
	}
	return a.render(w, r, u, "creator_profile", map[string]any{"Creator": c, "New": isNew})
}

func (a *App) creatorProfileSave(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	name, err := formText(r, "name", "Name", 2, 60)
	if err != nil {
		return err
	}
	bio, err := formText(r, "bio", "About you", 0, 400)
	if err != nil {
		return err
	}
	city, err := formText(r, "city", "Home city", 1, 60)
	if err != nil {
		return err
	}
	price, err := formInt(r, "price", "Usual price", 0, 100_000_000)
	if err != nil {
		return err
	}
	niches, languages := formPicks(r, "niche", Niches), formPicks(r, "language", Languages)
	if len(niches) == 0 || len(niches) > 4 {
		return bad("Pick between 1 and 4 topics.")
	}
	if len(languages) == 0 {
		return bad("Pick at least one language.")
	}
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			insert into app.creators (user_id, slug, display_name, bio, home_city, niches, languages, price_inr, listed)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			on conflict (user_id) do update set display_name = excluded.display_name, bio = excluded.bio, home_city = excluded.home_city,
				niches = excluded.niches, languages = excluded.languages, price_inr = excluded.price_inr, listed = excluded.listed`,
			u.ID, makeSlug(name, u.ID), name, bio, city, pq.Array(niches), pq.Array(languages), price, r.FormValue("listed") == "on")
		if err != nil {
			return err
		}
		return rescoreCreator(ctx, tx, u.ID)
	})
	if err != nil {
		return err
	}
	return redirect(w, r, "/creator?ok=saved")
}

// makeSlug ends with the user's ID, so two people with one name never clash.
func makeSlug(name string, id int64) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(fmt.Sprintf("%s-%d", strings.Trim(b.String(), "-"), id), "-")
}

func (a *App) mediaKit(w http.ResponseWriter, r *http.Request, u *User) error {
	c, err := getCreator(r.Context(), a.db, "c.slug = $1", r.PathValue("slug"))
	if err != nil {
		return err
	}
	if !c.Listed && (u == nil || u.ID != c.ID) {
		return errNotFound
	}
	snaps, err := snapshotsOf(r.Context(), a.db, c.ID)
	if err != nil {
		return err
	}
	return a.render(w, r, u, "kit", map[string]any{"Creator": c, "Snaps": snaps, "Mine": u != nil && u.ID == c.ID})
}

type call struct {
	ID           int64
	CreatorID    int64
	Creator      string
	Platform     string
	Handle       string
	Availability string
	Status       string
	At           sql.NullTime
	MeetingURL   string
	Note         string
}

const callColumns = `k.id, k.creator_id, c.display_name, k.platform, k.handle, k.availability, k.status, k.scheduled_at, k.meeting_url, k.note`

func scanCall(r scanner) (call, error) {
	var k call
	return k, r.Scan(&k.ID, &k.CreatorID, &k.Creator, &k.Platform, &k.Handle, &k.Availability, &k.Status, &k.At, &k.MeetingURL, &k.Note)
}

func (a *App) openCalls(ctx context.Context, creatorID int64) ([]call, error) {
	return collect(ctx, a.db, scanCall, `select `+callColumns+` from app.calls k join app.creators c on c.user_id = k.creator_id
		where k.creator_id = $1 and k.status in ('requested', 'scheduled') order by k.id`, creatorID)
}

// Route 2: a call where the creator opens their Insights on screen.

func (a *App) callPage(w http.ResponseWriter, r *http.Request, u *User) error {
	if _, ok, err := a.myCreator(w, r, u); !ok {
		return err
	}
	return a.render(w, r, u, "call", map[string]any{"Platform": r.URL.Query().Get("platform")})
}

func (a *App) callRequest(w http.ResponseWriter, r *http.Request, u *User) error {
	if _, ok, err := a.myCreator(w, r, u); !ok {
		return err
	}
	platform, err := oneOf(r.FormValue("platform"), "a platform", Platforms...)
	if err != nil {
		return err
	}
	handle, err := formText(r, "handle", "Account name", 1, 60)
	if err != nil {
		return err
	}
	when, err := formText(r, "availability", "Times that suit you", 5, 300)
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(r.Context(), `insert into app.calls (creator_id, platform, handle, availability) values ($1, $2, $3, $4)`,
		u.ID, platform, strings.TrimPrefix(handle, "@"), when)
	if isDuplicate(err) {
		return bad("You already have an open %s call. Cancel it first if you want a new one.", platformName(platform))
	}
	if err != nil {
		return err
	}
	return redirect(w, r, "/creator?ok=call")
}

func (a *App) callCancel(w http.ResponseWriter, r *http.Request, u *User) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(r.Context(), `update app.calls set status = 'cancelled' where id = $1 and creator_id = $2 and status in ('requested', 'scheduled')`, id, u.ID)
	if err != nil {
		return err
	}
	return redirect(w, r, "/creator?ok=called")
}

func (a *App) briefSearch(w http.ResponseWriter, r *http.Request, u *User) error {
	if _, ok, err := a.myCreator(w, r, u); !ok {
		return err
	}
	q := r.URL.Query()
	budget, err := formInt(r, "budget", "Budget", 0, 100_000_000)
	if err != nil {
		return err
	}
	where, args := `where`+liveBrief, []any{u.ID}
	and := func(cond string, v any) {
		args = append(args, v)
		where += " and " + strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args)))
	}
	if t := strings.TrimSpace(q.Get("q")); t != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(t) + "%"
		and("(b.title ilike ? or b.details ilike ? or br.company ilike ?)", like)
	}
	if v := q.Get("region"); v != "" {
		and("b.region = ?", v)
	}
	if v := q.Get("platform"); v != "" {
		and("b.platform = ?", v)
	}
	if v := q.Get("niche"); v != "" {
		and("(? = any(b.niches) or b.niches = '{}')", v)
	}
	if budget > 0 {
		and("b.budget_inr >= ?", budget)
	}
	if q.Get("qualify") == "on" {
		and("m.access = ?", match.Open)
	}
	if q.Get("saved") == "on" {
		where += " and exists (select 1 from app.saved_briefs v where v.brief_id = b.id and v.creator_id = $1)"
	}
	list, err := collect(r.Context(), a.db, scanMatch, `select `+matchColumns+` from`+matchTables+where+`
		order by m.score desc nulls last, b.created_at desc limit 100`, args...)
	if err != nil {
		return err
	}
	return a.render(w, r, u, "briefs", map[string]any{"List": list, "Q": q})
}

// visibleBrief is live, or one the creator already has a request on.
func (a *App) visibleBrief(ctx context.Context, id, creatorID int64) (briefMatch, error) {
	list, err := collect(ctx, a.db, scanMatch, `select `+matchColumns+` from`+matchTables+`
		where b.id = $2 and ((`+liveBrief+`) or q.id is not null)`, creatorID, id)
	if err != nil {
		return briefMatch{}, err
	}
	if len(list) == 0 {
		return briefMatch{}, errNotFound
	}
	return list[0], nil
}

func (a *App) briefView(w http.ResponseWriter, r *http.Request, u *User) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	c, ok, err := a.myCreator(w, r, u)
	if !ok {
		return err
	}
	m, err := a.visibleBrief(r.Context(), id, u.ID)
	if err != nil {
		return err
	}
	snaps, err := snapshotsOf(r.Context(), a.db, u.ID)
	if err != nil {
		return err
	}
	m.Result = nil
	if s, ok := snaps[m.Platform]; ok {
		res := score(c, s, m.Brief)
		m.Result = &res
	}
	var used int
	if err := a.db.QueryRowContext(r.Context(), pitchCount, u.ID).Scan(&used); err != nil {
		return err
	}
	return a.render(w, r, u, "brief", map[string]any{"M": m, "Creator": c, "Left": max(0, pitchesPerWeek-used)})
}

const pitchCount = `select count(*) from app.requests where creator_id = $1 and kind = 'pitch' and created_at > now() - interval '7 days'`

func (a *App) briefSave(w http.ResponseWriter, r *http.Request, u *User) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if _, ok, err := a.myCreator(w, r, u); !ok {
		return err
	}
	if _, err := a.visibleBrief(r.Context(), id, u.ID); err != nil {
		return err
	}
	q := `insert into app.saved_briefs (creator_id, brief_id) values ($1, $2) on conflict do nothing`
	if r.FormValue("remove") != "" {
		q = `delete from app.saved_briefs where creator_id = $1 and brief_id = $2`
	}
	if _, err := a.db.ExecContext(r.Context(), q, u.ID, id); err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/briefs/%d", id))
}

// pitch sends a creator's request. The rules are checked here again, on fresh
// numbers, no matter what the page showed.
func (a *App) pitch(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		return err
	}
	message, err := formText(r, "message", "Your idea", 20, 1000)
	if err != nil {
		return err
	}
	price, err := formInt(r, "price", "Price", 0, 100_000_000)
	if err != nil {
		return err
	}
	var requestID int64
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		// One at a time per creator, so the weekly limit cannot be raced.
		if _, err := tx.ExecContext(ctx, `select 1 from app.creators where user_id = $1 for update`, u.ID); err != nil {
			return err
		}
		c, err := getCreator(ctx, tx, "c.user_id = $1", u.ID)
		if err != nil {
			return err
		}
		b, err := getBrief(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := checkLive(ctx, tx, id); err != nil {
			return err
		}
		snaps, err := snapshotsOf(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		s, ok := snaps[b.Platform]
		if !ok {
			return bad("Connect %s or book a verification call first. Brands only get requests with checked numbers.", platformName(b.Platform))
		}
		c.PriceINR = price // the price asked for here is the one that counts
		res := score(c, s, b)
		if res.Access != match.Open {
			if len(res.Blocks) > 0 {
				return bad("%s", res.Blocks[0])
			}
			return bad("Your match is %d and this brief needs %d. Save it and come back when your numbers grow.", res.Rounded(), int(match.OpenScore))
		}
		var used int
		if err := tx.QueryRowContext(ctx, pitchCount, u.ID).Scan(&used); err != nil {
			return err
		}
		if used >= pitchesPerWeek {
			return bad("You have sent %d requests in 7 days, which is the limit. You can send more as older ones pass 7 days.", pitchesPerWeek)
		}
		requestID, err = insertRequest(ctx, tx, b.ID, u.ID, "pitch", message, price, res, s)
		return err
	})
	if err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/requests/%d?ok=sent", requestID))
}

func checkLive(ctx context.Context, q querier, briefID int64) error {
	var live bool
	err := q.QueryRowContext(ctx, `select exists (select 1 from`+briefTables+`where b.id = $1 and`+liveBrief+`)`, briefID).Scan(&live)
	if err == nil && !live {
		return bad("This brief is closed.")
	}
	return err
}

// insertRequest allows one conversation per brief and creator. Only a request
// that ran out unanswered can be replaced.
func insertRequest(ctx context.Context, q querier, briefID, creatorID int64, kind, message string, price int, res match.Result, s Snapshot) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, `
		insert into app.requests as q (brief_id, creator_id, kind, message, price_inr, score, detail, stats, expires_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		on conflict (brief_id, creator_id) do update set kind = excluded.kind, message = excluded.message, price_inr = excluded.price_inr,
			score = excluded.score, detail = excluded.detail, stats = excluded.stats, expires_at = excluded.expires_at,
			created_at = now(), status = 'pending'
			where q.status in ('pending', 'saved') and q.expires_at < now()
		returning id`,
		briefID, creatorID, kind, message, price, res.Score, toJSON(res), toJSON(s), time.Now().Add(requestLife)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, bad("There is already a request between this creator and this brief.")
	}
	return id, err
}
