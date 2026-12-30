package app

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

type Brand struct {
	ID        int64
	Email     string
	Company   string
	City      string
	Website   string
	About     string
	RegType   string
	RegNumber string
	ProofNote string
	Status    string
	Note      string
}

const brandColumns = `br.user_id, u.email, br.company, br.city, br.website, br.about, br.reg_type, br.reg_number, br.proof_note, br.status, br.status_note`

func scanBrand(r scanner) (Brand, error) {
	var b Brand
	return b, r.Scan(&b.ID, &b.Email, &b.Company, &b.City, &b.Website, &b.About, &b.RegType, &b.RegNumber, &b.ProofNote, &b.Status, &b.Note)
}

func (b Brand) RegName() string {
	return map[string]string{"gstin": "GSTIN", "udyam": "Udyam", "fssai": "FSSAI licence", "shop": "Shop licence"}[b.RegType]
}

// EmailMatchesSite is true when the login email is on the company's own domain.
func (b Brand) EmailMatchesSite() bool {
	u, err := url.Parse(b.Website)
	_, domain, _ := strings.Cut(b.Email, "@")
	host := ""
	if err == nil {
		host = strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	}
	return domain != "" && host != "" && (host == domain || strings.HasSuffix(host, "."+domain))
}

var gstinShape = regexp.MustCompile(`^[0-9]{2}[A-Z]{5}[0-9]{4}[A-Z][1-9A-Z]Z[0-9A-Z]$`)

// validGSTIN checks the shape and the check digit. It catches typing mistakes;
// it does not prove the number is registered or belongs to this person.
func validGSTIN(s string) bool {
	if !gstinShape.MatchString(s) {
		return false
	}
	const digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := 0
	for i := range 14 {
		p := strings.IndexByte(digits, s[i]) * (1 + i%2)
		sum += p/36 + p%36
	}
	return s[14] == digits[(36-sum%36)%36]
}

func (a *App) getBrand(ctx context.Context, id int64) (Brand, error) {
	b, err := scanBrand(a.db.QueryRowContext(ctx, `select `+brandColumns+` from app.brands br join app.users u on u.id = br.user_id where br.user_id = $1`, id))
	return b, notFound(err)
}

func (a *App) myBrand(w http.ResponseWriter, r *http.Request, u *User) (Brand, bool, error) {
	b, err := a.getBrand(r.Context(), u.ID)
	if errors.Is(err, errNotFound) {
		return b, false, redirect(w, r, "/brand/profile")
	}
	return b, err == nil, err
}

func (b Brand) mustBeVerified() error {
	if b.Status != "verified" {
		return bad("Your business has to be verified first. You can browse creators while you wait.")
	}
	return nil
}

func (a *App) brandHome(w http.ResponseWriter, r *http.Request, u *User) error {
	b, ok, err := a.myBrand(w, r, u)
	if !ok {
		return err
	}
	type row struct {
		Brief
		Waiting, Open int
	}
	briefs, err := collect(r.Context(), a.db, func(s scanner) (row, error) {
		var v row
		return v, s.Scan(append(v.Brief.fields(), &v.Waiting, &v.Open)...)
	}, `select `+briefColumns+`,
		(select count(*) from app.requests q where q.brief_id = b.id and q.kind = 'pitch' and q.status in ('pending', 'saved') and q.expires_at > now()),
		(select count(*) from app.matches m where m.brief_id = b.id and m.access = 'open')
		from`+briefTables+`where b.brand_id = $1 order by b.status = 'open' desc, b.created_at desc`, u.ID)
	if err != nil {
		return err
	}
	deals, err := collect(r.Context(), a.db, scanRequest, `select `+requestColumns+` from`+requestTables+`
		where b.brand_id = $1 and q.status = 'accepted' order by d.updated_at desc limit 50`, u.ID)
	if err != nil {
		return err
	}
	return a.render(w, r, u, "brand_home", map[string]any{"Brand": b, "Briefs": briefs, "Deals": deals})
}

func (a *App) brandProfile(w http.ResponseWriter, r *http.Request, u *User) error {
	b, err := a.getBrand(r.Context(), u.ID)
	isNew := errors.Is(err, errNotFound)
	if err != nil && !isNew {
		return err
	}
	if isNew {
		b.RegType = "gstin"
	}
	return a.render(w, r, u, "brand_profile", map[string]any{"Brand": b, "New": isNew})
}

func (a *App) brandProfileSave(w http.ResponseWriter, r *http.Request, u *User) error {
	company, err := formText(r, "company", "Business name", 2, 100)
	if err != nil {
		return err
	}
	city, err := formText(r, "city", "City", 1, 60)
	if err != nil {
		return err
	}
	website, err := formLink(r, "website", "Website", false)
	if err != nil {
		return err
	}
	about, err := formText(r, "about", "About the business", 0, 600)
	if err != nil {
		return err
	}
	regType, err := oneOf(r.FormValue("reg_type"), "a registration type", "gstin", "udyam", "fssai", "shop")
	if err != nil {
		return err
	}
	number, err := formText(r, "reg_number", "Registration number", 4, 40)
	if err != nil {
		return err
	}
	number = strings.ToUpper(strings.ReplaceAll(number, " ", ""))
	if regType == "gstin" && !validGSTIN(number) {
		return bad("That GSTIN has a mistake in it. Check all 15 characters against your certificate.")
	}
	proof, err := formText(r, "proof_note", "How we can confirm it is you", 5, 300)
	if err != nil {
		return err
	}
	// Changing who the business is means checking it again. A frozen account
	// stays frozen.
	res, err := a.db.ExecContext(r.Context(), `
		insert into app.brands as b (user_id, company, city, website, about, reg_type, reg_number, proof_note)
		values ($1, $2, $3, $4, $5, $6, $7, $8)
		on conflict (user_id) do update set company = excluded.company, city = excluded.city, website = excluded.website, about = excluded.about,
			reg_type = excluded.reg_type, reg_number = excluded.reg_number, proof_note = excluded.proof_note,
			status = case when b.status = 'verified' and (b.company, b.website, b.reg_type, b.reg_number)
				is not distinct from (excluded.company, excluded.website, excluded.reg_type, excluded.reg_number)
				then 'verified' else 'pending' end
			where b.status <> 'frozen'`,
		u.ID, company, city, website, about, regType, number, proof)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return bad("This account is frozen, so its details cannot be changed.")
	}
	return redirect(w, r, "/brand?ok=saved")
}

func (a *App) briefForm(w http.ResponseWriter, r *http.Request, u *User) error {
	b, ok, err := a.myBrand(w, r, u)
	if !ok {
		return err
	}
	if err := b.mustBeVerified(); err != nil {
		return err
	}
	return a.render(w, r, u, "brief_form", map[string]any{"Today": time.Now().In(ist).Format(time.DateOnly)})
}

func readBrief(r *http.Request) (Brief, error) {
	var b Brief
	var err error
	text := func(into *string, field, label string, min, max int) {
		if err == nil {
			*into, err = formText(r, field, label, min, max)
		}
	}
	number := func(into *int, field, label string, max int) {
		if err == nil {
			*into, err = formInt(r, field, label, 0, max)
		}
	}
	text(&b.Title, "title", "Title", 5, 100)
	text(&b.Details, "details", "What the campaign is about", 20, 2000)
	text(&b.Deliverables, "deliverables", "What the creator makes", 3, 300)
	number(&b.BudgetINR, "budget", "Budget", 100_000_000)
	number(&b.MinViews, "min_views", "Typical views", 1_000_000_000)
	number(&b.MinLocalPct, "min_local_pct", "Audience in the area", 100)
	number(&b.MinGenderPct, "min_gender_pct", "Audience gender share", 100)
	number(&b.MinAgePct, "min_age_pct", "Audience age share", 100)
	if err != nil {
		return b, err
	}
	if b.Platform, err = oneOf(r.FormValue("platform"), "a platform", Platforms...); err != nil {
		return b, err
	}
	b.Region = r.FormValue("region")
	if _, ok := match.FindRegion(b.Region); !ok {
		return b, bad("Choose an area from the list.")
	}
	if b.Gender, err = oneOf(r.FormValue("gender"), "a gender", "", "female", "male"); err != nil {
		return b, err
	}
	if b.Age, err = oneOf(r.FormValue("age"), "an age group", append([]string{""}, Ages...)...); err != nil {
		return b, err
	}
	if b.Gender == "" {
		b.MinGenderPct = 0
	}
	if b.Age == "" {
		b.MinAgePct = 0
	}
	b.Niches, b.Languages = formPicks(r, "niche", Niches), formPicks(r, "language", Languages)
	b.Must = formPicks(r, "must", match.MustKeys)
	if d := r.FormValue("deadline"); d != "" {
		t, err := time.Parse(time.DateOnly, d)
		if err != nil || t.Before(time.Now().AddDate(0, 0, -1)) {
			return b, bad("The deadline must be today or later.")
		}
		b.Deadline = sql.NullTime{Time: t, Valid: true}
	}
	return b, nil
}

func (a *App) briefCreate(w http.ResponseWriter, r *http.Request, u *User) error {
	brand, ok, err := a.myBrand(w, r, u)
	if !ok {
		return err
	}
	if err := brand.mustBeVerified(); err != nil {
		return err
	}
	b, err := readBrief(r)
	if err != nil {
		return err
	}
	b.BrandID = u.ID
	id, err := a.addBrief(r.Context(), b)
	if err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/brand/briefs/%d?ok=published", id))
}

func (a *App) addBrief(ctx context.Context, b Brief) (id int64, err error) {
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			insert into app.briefs (brand_id, title, details, deliverables, platform, budget_inr, region, min_local_pct, gender, min_gender_pct,
				age, min_age_pct, min_views, niches, languages, must, deadline)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17) returning id`,
			b.BrandID, b.Title, b.Details, b.Deliverables, b.Platform, b.BudgetINR, b.Region, b.MinLocalPct, b.Gender, b.MinGenderPct,
			b.Age, b.MinAgePct, b.MinViews, pq.Array(b.Niches), pq.Array(b.Languages), pq.Array(b.Must), b.Deadline).Scan(&id)
		if err != nil {
			return err
		}
		return rescoreBrief(ctx, tx, id)
	})
	return id, err
}

func (a *App) myBrief(r *http.Request, u *User) (Brief, error) {
	id, err := pathID(r)
	if err != nil {
		return Brief{}, err
	}
	b, err := getBrief(r.Context(), a.db, id)
	if err == nil && b.BrandID != u.ID {
		return Brief{}, errNotFound
	}
	return b, err
}

type suggestion struct {
	candidate
	Result match.Result
}

func (a *App) briefManage(w http.ResponseWriter, r *http.Request, u *User) error {
	b, err := a.myBrief(r, u)
	if err != nil {
		return err
	}
	list, err := collect(r.Context(), a.db, scanRequest, `select `+requestColumns+` from`+requestTables+`
		where q.brief_id = $1 order by q.score desc, q.created_at`, b.ID)
	if err != nil {
		return err
	}
	order := r.URL.Query().Get("sort")
	sortRequests(list, order)
	var waiting, invites, closed []requestRow
	for _, q := range list {
		switch {
		case !q.Waiting():
			closed = append(closed, q)
		case q.Kind == "invite":
			invites = append(invites, q)
		default:
			waiting = append(waiting, q)
		}
	}
	suggested, err := collect(r.Context(), a.db, func(s scanner) (suggestion, error) {
		var v suggestion
		return v, s.Scan(append(append(v.Creator.fields(), v.Snap.fields()...), jsonInto{&v.Result})...)
	}, `select `+creatorColumns+`, `+snapshotColumns+`, m.detail from app.matches m join app.creators c on c.user_id = m.creator_id
		join app.current_snapshots s on s.creator_id = c.user_id and s.platform = $2
		where m.brief_id = $1 and m.access = 'open' and c.listed
		and not exists (select 1 from app.requests q where q.brief_id = m.brief_id and q.creator_id = m.creator_id)
		order by m.score desc limit 12`, b.ID, b.Platform)
	if err != nil {
		return err
	}
	return a.render(w, r, u, "brief_manage", map[string]any{
		"B": b, "Waiting": waiting, "Invites": invites, "Closed": closed, "Suggested": suggested, "Sort": order})
}

// sortRequests keeps the best match first unless the brand asks otherwise.
func sortRequests(list []requestRow, order string) {
	slices.SortStableFunc(list, func(x, y requestRow) int {
		switch order {
		case "price":
			return cmp.Compare(x.PriceINR, y.PriceINR)
		case "local":
			return cmp.Compare(y.Result.LocalViews, x.Result.LocalViews)
		case "newest":
			return y.CreatedAt.Compare(x.CreatedAt)
		}
		return cmp.Compare(y.Result.Score, x.Result.Score)
	})
}

func (a *App) briefStatus(w http.ResponseWriter, r *http.Request, u *User) error {
	b, err := a.myBrief(r, u)
	if err != nil {
		return err
	}
	status, err := oneOf(r.FormValue("status"), "a status", "open", "closed")
	if err != nil {
		return err
	}
	if status == "open" && b.Past() {
		return bad("This brief's deadline has passed, so creators would not see it. Post a new brief with a later deadline.")
	}
	err = inTx(r.Context(), a.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `update app.briefs set status = $2 where id = $1`, b.ID, status); err != nil {
			return err
		}
		if status == "open" {
			return rescoreBrief(r.Context(), tx, b.ID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	ok := "closed"
	if status == "open" {
		ok = "reopened"
	}
	return redirect(w, r, fmt.Sprintf("/brand/briefs/%d?ok=%s", b.ID, ok))
}

type found struct {
	candidate
	LocalPct   float64
	LocalViews int
	Result     *match.Result
}

// creatorSearch filters in Go because the area share is a sum over city names.
// Past a few thousand creators, store that share per region and filter in SQL.
func (a *App) creatorSearch(w http.ResponseWriter, r *http.Request, u *User) error {
	brand, ok, err := a.myBrand(w, r, u)
	if !ok {
		return err
	}
	ctx, q := r.Context(), r.URL.Query()
	var minLocal, minViews, maxPrice, minGender, minAge int
	for _, f := range []struct {
		into  *int
		field string
		label string
		max   int
	}{{&minLocal, "local", "Audience in the area", 100}, {&minViews, "views", "Typical views", 1e9}, {&maxPrice, "price", "Price", 1e8},
		{&minGender, "gender_pct", "Audience gender share", 100}, {&minAge, "age_pct", "Audience age share", 100}} {
		if *f.into, err = formInt(r, f.field, f.label, 0, f.max); err != nil {
			return err
		}
	}
	briefs, err := collect(ctx, a.db, func(s scanner) (Brief, error) {
		var b Brief
		return b, s.Scan(b.fields()...)
	}, `select `+briefColumns+` from`+briefTables+`where b.brand_id = $1 and b.status = 'open' order by b.created_at desc`, u.ID)
	if err != nil {
		return err
	}
	var brief *Brief
	for i := range briefs {
		if fmt.Sprint(briefs[i].ID) == q.Get("brief") {
			brief = &briefs[i]
		}
	}
	region := cmp.Or(q.Get("region"), match.AllIndia)
	if brief != nil && q.Get("region") == "" {
		region = brief.Region
	}
	var list []found
	for _, p := range Platforms {
		if v := q.Get("platform"); v != "" && v != p || brief != nil && brief.Platform != p {
			continue
		}
		all, err := candidates(ctx, a.db, p)
		if err != nil {
			return err
		}
		for _, c := range all {
			local := c.Snap.Audience.RegionPct(region)
			text := strings.ToLower(c.Name + " " + c.Snap.Handle + " " + c.Bio + " " + c.HomeCity)
			switch {
			case !c.Listed,
				local < float64(minLocal),
				c.Snap.MedianViews < minViews,
				q.Get("gender") != "" && c.Snap.Audience.Genders[q.Get("gender")] < float64(max(minGender, 1)),
				q.Get("age") != "" && c.Snap.Audience.Ages[q.Get("age")] < float64(max(minAge, 1)),
				maxPrice > 0 && c.PriceINR > maxPrice,
				q.Get("niche") != "" && !slices.Contains(c.Niches, q.Get("niche")),
				q.Get("language") != "" && !slices.Contains(c.Languages, q.Get("language")),
				q.Get("checked") != "" && c.Snap.Source != q.Get("checked"),
				!strings.Contains(text, strings.ToLower(strings.TrimSpace(q.Get("q")))):
				continue
			}
			f := found{candidate: c, LocalPct: local, LocalViews: int(float64(c.Snap.MedianViews) * local / 100)}
			if brief != nil {
				res := score(c.Creator, c.Snap, *brief)
				f.Result = &res
			}
			list = append(list, f)
		}
	}
	slices.SortStableFunc(list, func(x, y found) int {
		if brief != nil {
			return cmp.Compare(y.Result.Score, x.Result.Score)
		}
		return cmp.Compare(y.LocalViews, x.LocalViews)
	})
	total := len(list)
	return a.render(w, r, u, "creators", map[string]any{
		"List": list[:min(60, total)], "Total": total, "Q": q, "Region": region, "Briefs": briefs, "Brief": brief, "Brand": brand})
}

func (a *App) invite(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	brand, ok, err := a.myBrand(w, r, u)
	if !ok {
		return err
	}
	if err := brand.mustBeVerified(); err != nil {
		return err
	}
	b, err := a.myBrief(r, u)
	if err != nil {
		return err
	}
	if err := checkLive(ctx, a.db, b.ID); err != nil {
		return err
	}
	message, err := formText(r, "message", "Your message", 10, 1000)
	if err != nil {
		return err
	}
	price, err := formInt(r, "price", "Offer", 0, 100_000_000)
	if err != nil {
		return err
	}
	if !a.limits.allow(fmt.Sprintf("invite:%d", u.ID), 40, 24*time.Hour) {
		return bad("You can send 40 invites a day. Try again tomorrow.")
	}
	c, err := getCreator(ctx, a.db, "c.slug = $1", r.FormValue("creator"))
	if err != nil {
		return err
	}
	if !c.Listed {
		return errNotFound
	}
	snaps, err := snapshotsOf(ctx, a.db, c.ID)
	if err != nil {
		return err
	}
	s, ok := snaps[b.Platform]
	if !ok {
		return bad("This creator has no checked %s numbers.", platformName(b.Platform))
	}
	if _, err := insertRequest(ctx, a.db, b.ID, c.ID, "invite", message, price, score(c, s, b), s); err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/brand/briefs/%d?ok=invited", b.ID))
}
