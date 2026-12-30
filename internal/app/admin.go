package app

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

func (a *App) adminHome(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	brands, err := collect(ctx, a.db, scanBrand, `select `+brandColumns+` from app.brands br join app.users u on u.id = br.user_id
		order by br.status = 'pending' desc, br.user_id desc limit 200`)
	if err != nil {
		return err
	}
	calls, err := collect(ctx, a.db, scanCall, `select `+callColumns+` from app.calls k join app.creators c on c.user_id = k.creator_id
		where k.status in ('requested', 'scheduled') order by k.scheduled_at nulls first, k.id`)
	if err != nil {
		return err
	}
	reports, err := collect(ctx, a.db, scanReport, `select `+reportColumns+` from`+reportTables+`where p.closed_at is null order by p.id`)
	if err != nil {
		return err
	}
	var n struct{ Creators, Checked, Deals, Complete int }
	err = a.db.QueryRowContext(ctx, `select (select count(*) from app.creators), (select count(distinct creator_id) from app.current_snapshots),
		(select count(*) from app.deals), (select count(*) from app.deals where status = 'complete' and updated_at > now() - interval '30 days')`).
		Scan(&n.Creators, &n.Checked, &n.Deals, &n.Complete)
	if err != nil {
		return err
	}
	return a.render(w, r, u, "admin", map[string]any{"Brands": brands, "Calls": calls, "Reports": reports, "N": n})
}

func (a *App) adminBrand(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		return err
	}
	status, err := oneOf(r.FormValue("status"), "a decision", "verified", "rejected", "frozen")
	if err != nil {
		return err
	}
	note, err := formText(r, "note", "Note", 0, 300)
	if err != nil {
		return err
	}
	if status != "verified" && note == "" {
		return bad("Write a short note so the brand knows why.")
	}
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `update app.brands set status = $2, status_note = $3, reviewed_by = $4, reviewed_at = now() where user_id = $1`, id, status, note, u.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNotFound
		}
		if status != "verified" {
			return nil
		}
		open, err := collect(ctx, tx, func(s scanner) (int64, error) { var id int64; return id, s.Scan(&id) },
			`select id from app.briefs where brand_id = $1 and status = 'open'`, id)
		if err != nil {
			return err
		}
		for _, b := range open {
			if err := rescoreBrief(ctx, tx, b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return redirect(w, r, "/admin?ok=saved")
}

func (a *App) adminCall(w http.ResponseWriter, r *http.Request, u *User) error {
	k, err := a.getCall(r)
	if err != nil {
		return err
	}
	return a.render(w, r, u, "admin_call", map[string]any{"K": k})
}

func (a *App) getCall(r *http.Request) (call, error) {
	id, err := pathID(r)
	if err != nil {
		return call{}, err
	}
	k, err := scanCall(a.db.QueryRowContext(r.Context(), `select `+callColumns+` from app.calls k join app.creators c on c.user_id = k.creator_id where k.id = $1`, id))
	return k, notFound(err)
}

func (a *App) adminCallSchedule(w http.ResponseWriter, r *http.Request, _ *User) error {
	k, err := a.getCall(r)
	if err != nil {
		return err
	}
	at, err := time.ParseInLocation("2006-01-02T15:04", r.FormValue("at"), ist)
	if err != nil {
		return bad("Pick a date and time.")
	}
	link, err := formLink(r, "link", "Meeting link", true)
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(r.Context(), `update app.calls set status = 'scheduled', scheduled_at = $2, meeting_url = $3
		where id = $1 and status in ('requested', 'scheduled')`, k.ID, at, link)
	if err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/admin/calls/%d?ok=saved", k.ID))
}

// adminCallRecord turns what was seen on the call into a checked reading.
func (a *App) adminCallRecord(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	k, err := a.getCall(r)
	if err != nil {
		return err
	}
	s, err := readCallForm(r)
	if err != nil {
		return err
	}
	s.Platform, s.Source, s.Handle = k.Platform, "call", k.Handle
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `update app.calls set status = 'done', note = $2 where id = $1 and status in ('requested', 'scheduled')`, k.ID, strings.TrimSpace(r.FormValue("note")))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return bad("This call is already closed.")
		}
		if err := addSnapshot(ctx, tx, k.CreatorID, s, u.ID); err != nil {
			return err
		}
		return rescoreCreator(ctx, tx, k.CreatorID)
	})
	if err != nil {
		return err
	}
	return redirect(w, r, "/admin?ok=recorded")
}

func readCallForm(r *http.Request) (Snapshot, error) {
	var s Snapshot
	for _, c := range []string{"saw_account", "saw_refresh", "saw_cities"} {
		if r.FormValue(c) != "on" {
			return s, bad("Tick all three checks. If one failed, do not record these numbers.")
		}
	}
	var err error
	if s.Followers, err = formInt(r, "followers", "Followers", 0, 2_000_000_000); err != nil {
		return s, err
	}
	views, err := numberList(r.FormValue("views"))
	if err != nil {
		return s, err
	}
	if len(views) < 5 || len(views) > 30 {
		return s, bad("Enter views for 5 to 30 recent posts. You entered %d.", len(views))
	}
	s.MedianViews = match.Median(views)
	reached, err := formInt(r, "reached", "Accounts reached", 0, 2_000_000_000)
	if err != nil {
		return s, err
	}
	interactions, err := formInt(r, "interactions", "Interactions", 0, 2_000_000_000)
	if err != nil {
		return s, err
	}
	if interactions > 0 && reached == 0 {
		return s, bad("Enter accounts reached as well as interactions.")
	}
	if reached > 0 {
		s.EngagementPct = min(100*float64(interactions)/float64(reached), 9999)
	}
	if s.Audience.Cities, err = cityList(r.FormValue("cities")); err != nil {
		return s, err
	}
	shares := func(label string, fields map[string]string) (map[string]float64, error) {
		out, sum := map[string]float64{}, 0.0
		for field, key := range fields {
			v, err := percentOf(r.FormValue(field), label)
			if err != nil {
				return nil, err
			}
			if v > 0 {
				out[key] = v
				sum += v
			}
		}
		if sum > 101 { // platforms round, so 100 can show as 101
			return nil, bad("%s adds up to %.0f%%. It cannot be more than 100%%.", label, sum)
		}
		return out, nil
	}
	if s.Audience.Countries, err = shares("India share", map[string]string{"india": "IN"}); err != nil {
		return s, err
	}
	if s.Audience.Genders, err = shares("Gender", map[string]string{"female": "female", "male": "male"}); err != nil {
		return s, err
	}
	ages := map[string]string{}
	for _, a := range Ages {
		ages["age_"+a] = a
	}
	if s.Audience.Ages, err = shares("Age", ages); err != nil {
		return s, err
	}
	return s, nil
}

// numberList reads one number per line. It accepts 12,400 and 12.4K.
func numberList(text string) ([]int, error) {
	var out []int
	for _, line := range strings.Split(text, "\n") {
		line = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(line), ",", ""))
		if line == "" {
			continue
		}
		scale := 1.0
		for suffix, by := range map[string]float64{"k": 1e3, "m": 1e6, "l": 1e5} {
			if cut, ok := strings.CutSuffix(line, suffix); ok {
				line, scale = strings.TrimSpace(cut), by
				break
			}
		}
		n, err := strconv.ParseFloat(line, 64)
		if err != nil || n < 0 || n*scale > 2e9 {
			return nil, bad("%q is not a view count. Write one number per line, like 12400 or 12.4K.", line)
		}
		out = append(out, int(n*scale+0.5))
	}
	return out, nil
}

// cityList reads lines like "Delhi 42" or "New Delhi: 4.5%".
func cityList(text string) (map[string]float64, error) {
	out, sum := map[string]float64{}, 0.0
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		at := strings.LastIndexAny(line, " \t:")
		if at < 1 {
			return nil, bad("%q needs a city and a percentage, like Delhi 42.", line)
		}
		v, err := percentOf(line[at+1:], "City share")
		if err != nil {
			return nil, err
		}
		city := match.CityKey(strings.TrimRight(line[:at], " \t:-"))
		if city == "" {
			return nil, bad("%q needs a city name.", line)
		}
		out[city] += v
		sum += v
	}
	if len(out) == 0 {
		return nil, bad("Enter at least one city.")
	}
	if sum > 101 {
		return nil, bad("Cities add up to %.0f%%. They cannot be more than 100%%.", sum)
	}
	return out, nil
}

func percentOf(text, label string) (float64, error) {
	text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "%"))
	if text == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(text, 64)
	if err != nil || !(v >= 0 && v <= 100) {
		return 0, bad("%s must be between 0 and 100. You wrote %q.", label, text)
	}
	return v, nil
}
