package app

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Report is a call for help on a deal. Only its writer and admins see it.
type Report struct {
	ID         int64
	RequestID  int64
	Side       string
	Body       string
	Answer     string
	Closed     bool
	At         time.Time
	Company    string
	Creator    string
	PriceINR   int
	DealStatus string
}

const reportColumns = `p.id, p.request_id, p.side, p.body, p.answer, p.closed_at is not null, p.created_at, br.company, c.display_name, d.price_inr, d.status`
const reportTables = ` app.reports p join app.requests q on q.id = p.request_id join app.deals d on d.request_id = q.id
	join app.briefs b on b.id = q.brief_id join app.brands br on br.user_id = b.brand_id join app.creators c on c.user_id = q.creator_id `

func scanReport(r scanner) (Report, error) {
	var p Report
	return p, r.Scan(&p.ID, &p.RequestID, &p.Side, &p.Body, &p.Answer, &p.Closed, &p.At, &p.Company, &p.Creator, &p.PriceINR, &p.DealStatus)
}

func (a *App) reportSave(w http.ResponseWriter, r *http.Request, u *User) error {
	q, side, err := a.myRequest(r.Context(), a.db, r, u)
	if err != nil {
		return err
	}
	if q.Status != "accepted" {
		return bad("You can report a problem once there is a deal.")
	}
	text, err := formText(r, "text", "What went wrong", 10, 1000)
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(r.Context(), `insert into app.reports (request_id, side, body) values ($1, $2, $3)`, q.ID, side, text)
	if isDuplicate(err) {
		return bad("You already have an open report on this deal. An admin will answer it.")
	}
	if err != nil {
		return err
	}
	return redirect(w, r, fmt.Sprintf("/requests/%d?ok=reported", q.ID))
}

// adminReport answers a report. It can also end a deal that is stuck. That
// counts against nobody's reliability.
func (a *App) adminReport(w http.ResponseWriter, r *http.Request, _ *User) error {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		return err
	}
	note, err := formText(r, "note", "Answer", 5, 1000)
	if err != nil {
		return err
	}
	err = inTx(ctx, a.db, func(tx *sql.Tx) error {
		var requestID int64
		err := tx.QueryRowContext(ctx, `update app.reports set answer = $2, closed_at = now() where id = $1 and closed_at is null returning request_id`, id, note).Scan(&requestID)
		if errors.Is(err, sql.ErrNoRows) {
			return bad("This report is already closed.")
		}
		if err != nil || r.FormValue("end") != "on" {
			return err
		}
		_, err = tx.ExecContext(ctx, `update app.deals set status = 'cancelled', updated_at = now() where request_id = $1 and status <> 'complete'`, requestID)
		return err
	})
	if err != nil {
		return err
	}
	return redirect(w, r, "/admin?ok=saved")
}
