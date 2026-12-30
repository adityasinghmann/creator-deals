package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

// querier is a database or a transaction.
type querier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// scanner is one row, from QueryRow or from Rows.
type scanner interface{ Scan(...any) error }

type Creator struct {
	ID        int64
	Slug      string
	Name      string
	Bio       string
	HomeCity  string
	Niches    []string
	Languages []string
	PriceINR  int
	Listed    bool

	DealsDone, DealsDropped int
	AvgRating               float64
}

const creatorColumns = `c.user_id, c.slug, c.display_name, c.bio, c.home_city, c.niches, c.languages, c.price_inr, c.listed,
	(select count(*) from app.deals d join app.requests q on q.id = d.request_id where q.creator_id = c.user_id and d.status = 'complete'),
	(select count(*) from app.deals d join app.requests q on q.id = d.request_id where q.creator_id = c.user_id and d.cancelled_by = 'creator'),
	(select coalesce(avg(v.rating), 0) from app.reviews v join app.deals d on d.id = v.deal_id join app.requests q on q.id = d.request_id
	   where q.creator_id = c.user_id and v.author = 'brand')`

func (c *Creator) fields() []any {
	return []any{&c.ID, &c.Slug, &c.Name, &c.Bio, &c.HomeCity, pq.Array(&c.Niches), pq.Array(&c.Languages), &c.PriceINR, &c.Listed,
		&c.DealsDone, &c.DealsDropped, &c.AvgRating}
}

func (c Creator) IsNew() bool { return c.DealsDone+c.DealsDropped == 0 }

func getCreator(ctx context.Context, q querier, where string, arg any) (Creator, error) {
	var c Creator
	err := q.QueryRowContext(ctx, `select `+creatorColumns+` from app.creators c where `+where, arg).Scan(c.fields()...)
	return c, notFound(err)
}

// Snapshot is one reading of a creator's numbers.
type Snapshot struct {
	Platform      string         `json:"platform"`
	Source        string         `json:"source"`
	Handle        string         `json:"handle"`
	Followers     int            `json:"followers"`
	MedianViews   int            `json:"median_views"`
	EngagementPct float64        `json:"engagement_pct"`
	Audience      match.Audience `json:"audience"`
	Notes         []string       `json:"notes"`
	CapturedAt    time.Time      `json:"captured_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
}

const snapshotColumns = `s.platform, s.source, s.handle, s.followers, s.median_views, s.engagement_pct, s.audience, s.notes, s.captured_at, s.expires_at`

type jsonInto struct{ to any }

func (j jsonInto) Scan(v any) error {
	b, ok := v.([]byte)
	if !ok {
		return fmt.Errorf("expected json, got %T", v)
	}
	return json.Unmarshal(b, j.to)
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs are passed in
	}
	return string(b)
}

func (s *Snapshot) fields() []any {
	return []any{&s.Platform, &s.Source, &s.Handle, &s.Followers, &s.MedianViews, &s.EngagementPct,
		jsonInto{&s.Audience}, pq.Array(&s.Notes), &s.CapturedAt, &s.ExpiresAt}
}

// Badge says how the numbers were checked.
func (s Snapshot) Badge() string {
	if s.Source == "login" {
		return "Verified by login"
	}
	return "Checked on a call"
}

type Share struct {
	Name string
	Pct  float64
}

func (s Share) Width() int { return int(s.Pct + 0.5) }

func (s Snapshot) TopCities() []Share {
	return top(s.Audience.Cities, 6, titleCase)
}

func (s Snapshot) AgeShares() []Share {
	var out []Share
	for _, a := range Ages {
		if p := s.Audience.Ages[a]; p > 0 {
			out = append(out, Share{a, p})
		}
	}
	return out
}

func (s Snapshot) GenderShares() []Share { return top(s.Audience.Genders, 3, titleCase) }

func top(m map[string]float64, n int, name func(string) string) []Share {
	out := make([]Share, 0, len(m))
	for k, v := range m {
		out = append(out, Share{name(k), v})
	}
	slices.SortFunc(out, func(a, b Share) int {
		if a.Pct != b.Pct {
			if a.Pct > b.Pct {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out[:min(n, len(out))]
}

func snapshotsOf(ctx context.Context, q querier, creatorID int64) (map[string]Snapshot, error) {
	return collectMap(ctx, q, func(r scanner) (string, Snapshot, error) {
		var s Snapshot
		err := r.Scan(s.fields()...)
		return s.Platform, s, err
	}, `select `+snapshotColumns+` from app.current_snapshots s where creator_id = $1`, creatorID)
}

const (
	loginDataLife = 14 * 24 * time.Hour // survives a few failed syncs
	callDataLife  = 60 * 24 * time.Hour // then the creator needs another call
)

func addSnapshot(ctx context.Context, q querier, creatorID int64, s Snapshot, checkedBy any) error {
	life := loginDataLife
	if s.Source == "call" {
		life = callDataLife
	}
	if s.Notes == nil {
		s.Notes = []string{}
	}
	_, err := q.ExecContext(ctx, `
		insert into app.snapshots (creator_id, platform, source, handle, followers, median_views, engagement_pct, audience, notes, expires_at, checked_by)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		creatorID, s.Platform, s.Source, s.Handle, s.Followers, s.MedianViews, s.EngagementPct, toJSON(s.Audience),
		pq.Array(s.Notes), time.Now().Add(life), checkedBy)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `delete from app.snapshots where creator_id = $1 and captured_at < now() - interval '180 days'`, creatorID)
	return err
}

type Brief struct {
	ID           int64
	BrandID      int64
	Company      string
	BrandStatus  string
	Title        string
	Details      string
	Deliverables string
	Platform     string
	BudgetINR    int
	Region       string
	MinLocalPct  int
	Gender       string
	MinGenderPct int
	Age          string
	MinAgePct    int
	MinViews     int
	Niches       []string
	Languages    []string
	Must         []string
	Deadline     sql.NullTime
	Status       string
	CreatedAt    time.Time
	BrandRating  float64 // average from creators, 0 when nobody has rated
}

// Past is true once the deadline day is over in India.
func (b Brief) Past() bool {
	return b.Deadline.Valid && b.Deadline.Time.Format(time.DateOnly) < time.Now().In(ist).Format(time.DateOnly)
}

const briefColumns = `b.id, b.brand_id, br.company, br.status, b.title, b.details, b.deliverables, b.platform, b.budget_inr, b.region,
	b.min_local_pct, b.gender, b.min_gender_pct, b.age, b.min_age_pct, b.min_views, b.niches, b.languages, b.must, b.deadline, b.status, b.created_at,
	(select coalesce(avg(v.rating), 0) from app.reviews v join app.deals d on d.id = v.deal_id join app.requests q on q.id = d.request_id
	   join app.briefs b2 on b2.id = q.brief_id where b2.brand_id = b.brand_id and v.author = 'creator')`

const briefTables = ` app.briefs b join app.brands br on br.user_id = b.brand_id `

// liveBrief is a brief creators can see and answer.
const liveBrief = ` b.status = 'open' and br.status = 'verified' and (b.deadline is null or b.deadline >= (now() at time zone 'Asia/Kolkata')::date) `

func (b *Brief) fields() []any {
	return []any{&b.ID, &b.BrandID, &b.Company, &b.BrandStatus, &b.Title, &b.Details, &b.Deliverables, &b.Platform, &b.BudgetINR, &b.Region,
		&b.MinLocalPct, &b.Gender, &b.MinGenderPct, &b.Age, &b.MinAgePct, &b.MinViews, pq.Array(&b.Niches), pq.Array(&b.Languages),
		pq.Array(&b.Must), &b.Deadline, &b.Status, &b.CreatedAt, &b.BrandRating}
}

func (b Brief) match() match.Brief {
	return match.Brief{Region: b.Region, MinLocalPct: float64(b.MinLocalPct), Gender: b.Gender, MinGenderPct: float64(b.MinGenderPct),
		Age: b.Age, MinAgePct: float64(b.MinAgePct), MinViews: b.MinViews, Niches: b.Niches, Languages: b.Languages,
		BudgetINR: b.BudgetINR, Must: b.Must}
}

func score(c Creator, s Snapshot, b Brief) match.Result {
	return match.Score(match.Creator{Niches: c.Niches, Languages: c.Languages, PriceINR: c.PriceINR, MedianViews: s.MedianViews,
		EngagementPct: s.EngagementPct, Audience: s.Audience, DealsDone: c.DealsDone, DealsDropped: c.DealsDropped, AvgRating: c.AvgRating}, b.match())
}

func getBrief(ctx context.Context, q querier, id int64) (Brief, error) {
	var b Brief
	err := q.QueryRowContext(ctx, `select `+briefColumns+` from`+briefTables+`where b.id = $1`, id).Scan(b.fields()...)
	return b, notFound(err)
}

// lockScores lets one transaction at a time rewrite scores. Without it, a brief
// posted at the same moment as a profile change can miss that creator, because
// neither transaction sees the other's work.
func lockScores(ctx context.Context, q querier) error {
	_, err := q.ExecContext(ctx, `select pg_advisory_xact_lock(7261002)`)
	return err
}

// scores collects results so they are written in one statement.
type scores struct {
	briefs, creators []int64
	points           []float64
	access, details  []string
}

func (s *scores) add(briefID, creatorID int64, r match.Result) {
	s.briefs, s.creators = append(s.briefs, briefID), append(s.creators, creatorID)
	s.points, s.access, s.details = append(s.points, r.Score), append(s.access, r.Access), append(s.details, toJSON(r))
}

func (s *scores) save(ctx context.Context, q querier) error {
	_, err := q.ExecContext(ctx, `
		insert into app.matches (brief_id, creator_id, score, access, detail)
		select * from unnest($1::bigint[], $2::bigint[], $3::numeric[], $4::text[], $5::jsonb[])`,
		pq.Array(s.briefs), pq.Array(s.creators), pq.Array(s.points), pq.Array(s.access), pq.Array(s.details))
	return err
}

type candidate struct {
	Creator
	Snap Snapshot
}

func candidates(ctx context.Context, q querier, platform string) ([]candidate, error) {
	return collect(ctx, q, func(r scanner) (candidate, error) {
		var c candidate
		err := r.Scan(append(c.Creator.fields(), c.Snap.fields()...)...)
		return c, err
	}, `select `+creatorColumns+`, `+snapshotColumns+` from app.creators c join app.current_snapshots s on s.creator_id = c.user_id
		where s.platform = $1`, platform)
}

// rescoreBrief matches one brief against every creator on its platform.
func rescoreBrief(ctx context.Context, q querier, id int64) error {
	if err := lockScores(ctx, q); err != nil {
		return err
	}
	b, err := getBrief(ctx, q, id)
	if err != nil {
		return err
	}
	list, err := candidates(ctx, q, b.Platform)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `delete from app.matches where brief_id = $1`, id); err != nil {
		return err
	}
	var out scores
	for _, c := range list {
		out.add(id, c.ID, score(c.Creator, c.Snap, b))
	}
	return out.save(ctx, q)
}

// rescoreCreator matches one creator against every live brief.
func rescoreCreator(ctx context.Context, q querier, id int64) error {
	if err := lockScores(ctx, q); err != nil {
		return err
	}
	c, err := getCreator(ctx, q, "c.user_id = $1", id)
	if err != nil {
		return err
	}
	snaps, err := snapshotsOf(ctx, q, id)
	if err != nil {
		return err
	}
	briefs, err := collect(ctx, q, func(r scanner) (Brief, error) {
		var b Brief
		return b, r.Scan(b.fields()...)
	}, `select `+briefColumns+` from`+briefTables+`where`+liveBrief)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `delete from app.matches where creator_id = $1`, id); err != nil {
		return err
	}
	var out scores
	for _, b := range briefs {
		if s, ok := snaps[b.Platform]; ok {
			out.add(b.ID, id, score(c, s, b))
		}
	}
	return out.save(ctx, q)
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound
	}
	return err
}

func isDuplicate(err error) bool {
	var pe *pq.Error
	return errors.As(err, &pe) && pe.Code == "23505"
}

func collect[T any](ctx context.Context, q querier, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func collectMap[T any](ctx context.Context, q querier, scan func(scanner) (string, T, error), query string, args ...any) (map[string]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]T{}
	for rows.Next() {
		k, v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}
