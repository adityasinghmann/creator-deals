package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/lib/pq"
)

type Deal struct {
	ID          int64
	Status      string
	PriceINR    int
	DraftURL    string
	Feedback    string
	LiveURL     string
	ResultViews int
	CancelledBy string
}

// Steps is the path every deal follows, for the progress strip.
var dealSteps = []struct{ Key, Name string }{
	{"agreed", "Agreed"}, {"in_review", "Draft sent"}, {"approved", "Approved"}, {"live", "Live"}, {"paid", "Paid"}, {"complete", "Complete"},
}

type step struct {
	Name          string
	Done, Current bool
}

func (d Deal) Steps() []step {
	out, reached := []step{}, true
	for _, s := range dealSteps {
		now := s.Key == d.Status
		out = append(out, step{s.Name, reached && !now, now})
		if now {
			reached = false
		}
	}
	return out
}

type Review struct {
	Author  string
	Rating  int
	Comment string
}

// myRequest loads a request for one of its two sides and says which side.
func (a *App) myRequest(ctx context.Context, q querier, r *http.Request, u *User) (requestRow, string, error) {
	id, err := pathID(r)
	if err != nil {
		return requestRow{}, "", err
	}
	var brandID int64
	if err := q.QueryRowContext(ctx, `select b.brand_id from app.requests q join app.briefs b on b.id = q.brief_id where q.id = $1`, id).Scan(&brandID); err != nil {
		return requestRow{}, "", notFound(err)
	}
	row, err := scanRequest(q.QueryRowContext(ctx, `select `+requestColumns+` from`+requestTables+`where q.id = $1`, id))
	if err != nil {
		return row, "", notFound(err)
	}
	switch u.ID {
	case brandID:
		return row, "brand", nil
	case row.CreatorID:
		return row, "creator", nil
	}
	return requestRow{}, "", errNotFound
}

type Message struct {
	ID   int64  `json:"id"`
	Mine bool   `json:"mine"`
	Body string `json:"body"`
	At   string `json:"at"`
}

func (a *App) messagesAfter(ctx context.Context, requestID, me, after int64) ([]Message, error) {
	return collect(ctx, a.db, func(r scanner) (Message, error) {
		var m Message
		var sender int64
		var at time.Time
		err := r.Scan(&m.ID, &sender, &m.Body, &at)
		m.Mine, m.At = sender == me, at.In(ist).Format("2 Jan, 3:04 pm")
		return m, err
	}, `select id, sender_id, body, created_at from (
			select * from app.messages where request_id = $1 and id > $2 order by id desc limit 200) t order by id`, requestID, after)
}

func (a *App) requestView(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	q, side, err := a.myRequest(ctx, a.db, r, u)
	if err != nil {
		return err
	}
	b, err := getBrief(ctx, a.db, q.BriefID)
	if err != nil {
		return err
	}
	data := map[string]any{"Q": q, "B": b, "Side": side, "Answers": (q.Kind == "pitch") == (side == "brand")}
	if q.Status == "accepted" {
		messages, err := a.messagesAfter(ctx, q.ID, u.ID, 0)
		if err != nil {
			return err
		}
		var d Deal
		err = a.db.QueryRowContext(ctx, `select id, status, price_inr, draft_url, feedback, live_url, result_views, cancelled_by from app.deals where request_id = $1`, q.ID).
			Scan(&d.ID, &d.Status, &d.PriceINR, &d.DraftURL, &d.Feedback, &d.LiveURL, &d.ResultViews, &d.CancelledBy)
		if err != nil {
			return err
		}
		reviews, err := collectMap(ctx, a.db, func(s scanner) (string, Review, error) {
			var v Review
			err := s.Scan(&v.Author, &v.Rating, &v.Comment)
			return v.Author, v, err
		}, `select author, rating, comment from app.reviews where deal_id = $1`, d.ID)
		if err != nil {
			return err
		}
		_, reviewed := reviews[side]
		reports, err := collect(ctx, a.db, scanReport, `select `+reportColumns+` from`+reportTables+`where p.request_id = $1 and p.side = $2 order by p.id`, q.ID, side)
		if err != nil {
			return err
		}
		data["Reports"], data["CanReport"] = reports, len(reports) == 0 || reports[len(reports)-1].Closed
		data["Messages"], data["Deal"], data["Reviews"], data["Reviewed"] = messages, d, reviews, reviewed
	}
	return a.render(w, r, u, "request", data)
}

func (a *App) requestAnswer(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	answer, err := oneOf(r.FormValue("answer"), "an answer", "accept", "decline", "save")
	if err != nil {
		return err
	}
	var id int64
	notice := map[string]string{"accept": "accepted", "decline": "declined", "save": "kept"}[answer]
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		q, side, err := a.myRequest(ctx, tx, r, u)
		if err != nil {
			return err
		}
		id = q.ID
		if (q.Kind == "pitch") != (side == "brand") || answer == "save" && side != "brand" {
			return bad("The other side has to answer this one.")
		}
		if answer == "accept" && q.BrandStatus != "verified" {
			if side == "brand" {
				return Brand{Status: q.BrandStatus}.mustBeVerified()
			}
			return bad("This business is not active right now, so you cannot start a deal with it.")
		}
		set := map[string]string{
			"accept":  `status = 'accepted'`,
			"decline": `status = 'declined'`,
			"save":    `status = 'saved', expires_at = greatest(expires_at, now() + interval '14 days')`,
		}[answer]
		// The conditions make two quick clicks, or a late one, harmless.
		res, err := tx.ExecContext(ctx, `update app.requests set `+set+` where id = $1 and status in ('pending', 'saved') and expires_at > now()`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return bad("This request was already answered or has expired.")
		}
		if answer == "accept" {
			_, err = tx.ExecContext(ctx, `insert into app.deals (request_id, price_inr) values ($1, $2)`, id, q.PriceINR)
		}
		return err
	})
	if err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/requests/%d?ok=%s", id, notice))
}

func (a *App) messagesJSON(w http.ResponseWriter, r *http.Request, u *User) error {
	q, _, err := a.myRequest(r.Context(), a.db, r, u)
	if err != nil {
		return err
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	list, err := a.messagesAfter(r.Context(), q.ID, u.ID, after)
	if err != nil {
		return err
	}
	if list == nil {
		list = []Message{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprint(w, toJSON(list))
	return nil
}

func (a *App) messageSend(w http.ResponseWriter, r *http.Request, u *User) error {
	q, _, err := a.myRequest(r.Context(), a.db, r, u)
	if err != nil {
		return err
	}
	if q.Status != "accepted" {
		return bad("Chat opens after the request is accepted.")
	}
	body, err := formText(r, "body", "Message", 1, 2000)
	if err != nil {
		return err
	}
	if !a.limits.allow(fmt.Sprintf("message:%d", u.ID), 30, time.Minute) {
		return bad("You are sending messages very fast. Wait a minute.")
	}
	if _, err := a.db.ExecContext(r.Context(), `insert into app.messages (request_id, sender_id, body) values ($1, $2, $3)`, q.ID, u.ID, body); err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/requests/%d#chat", q.ID))
}

// dealMoves lists who may move a deal, and from where to where.
var dealMoves = map[string]struct {
	side string
	from []string
	to   string
}{
	"draft":     {"creator", []string{"agreed"}, "in_review"},
	"approve":   {"brand", []string{"in_review"}, "approved"},
	"changes":   {"brand", []string{"in_review"}, "agreed"},
	"live":      {"creator", []string{"approved"}, "live"},
	"paid":      {"brand", []string{"live"}, "paid"},
	"confirmed": {"creator", []string{"paid"}, "complete"},
	"cancel":    {"", []string{"agreed", "in_review", "approved"}, "cancelled"},
}

func (a *App) dealStep(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	q, side, err := a.myRequest(ctx, a.db, r, u)
	if err != nil {
		return err
	}
	name := r.FormValue("step")
	move, ok := dealMoves[name]
	if !ok || move.side != "" && move.side != side {
		return bad("The other side has to do this step.")
	}
	set, args := "", []any{q.ID, move.to, pq.Array(move.from)}
	also := func(column string, v any) {
		args = append(args, v)
		set += fmt.Sprintf(", %s = $%d", column, len(args))
	}
	switch name {
	case "draft":
		link, err := formLink(r, "link", "Draft link", true)
		if err != nil {
			return err
		}
		also("draft_url", link)
		also("feedback", "")
	case "changes":
		text, err := formText(r, "feedback", "What to change", 5, 1000)
		if err != nil {
			return err
		}
		also("feedback", text)
	case "live":
		link, err := formLink(r, "link", "Post link", true)
		if err != nil {
			return err
		}
		if r.FormValue("disclosed") != "on" {
			return bad("Label the post as an ad (for example #Ad or the paid partnership tag), then tick the box.")
		}
		also("live_url", link)
	case "confirmed":
		views, err := formInt(r, "views", "Views", 0, 2_000_000_000)
		if err != nil {
			return err
		}
		also("result_views", views)
	case "cancel":
		also("cancelled_by", side)
	}
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `update app.deals set status = $2, updated_at = now()`+set+` where request_id = $1 and status = any($3)`, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return bad("This deal has already moved on. Reload the page to see where it is.")
		}
		if move.to == "complete" || move.to == "cancelled" {
			return rescoreCreator(ctx, tx, q.CreatorID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/requests/%d?ok=updated", q.ID))
}

func (a *App) reviewSave(w http.ResponseWriter, r *http.Request, u *User) error {
	ctx := r.Context()
	q, side, err := a.myRequest(ctx, a.db, r, u)
	if err != nil {
		return err
	}
	rating, err := formInt(r, "rating", "Rating", 1, 5)
	if err != nil {
		return err
	}
	comment, err := formText(r, "comment", "Comment", 0, 500)
	if err != nil {
		return err
	}
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		var dealID int64
		err := tx.QueryRowContext(ctx, `select id from app.deals where request_id = $1 and status = 'complete'`, q.ID).Scan(&dealID)
		if errors.Is(err, sql.ErrNoRows) {
			return bad("You can review a deal once it is complete.")
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `insert into app.reviews (deal_id, author, rating, comment) values ($1, $2, $3, $4)`, dealID, side, rating, comment)
		if isDuplicate(err) {
			return bad("You have already reviewed this deal.")
		}
		if err != nil {
			return err
		}
		return rescoreCreator(ctx, tx, q.CreatorID)
	})
	if err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/requests/%d?ok=reviewed", q.ID))
}
