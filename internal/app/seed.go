package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lib/pq"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

// Seed adds made-up accounts so the pages have something to show. It only runs
// with DEV_LOGIN, which in turn only works on localhost.
func (a *App) Seed(ctx context.Context) error {
	if !a.cfg.DevLogin {
		return errors.New("seed only runs with DEV_LOGIN=true")
	}
	user := func(email, role string) (id int64, err error) {
		err = a.db.QueryRowContext(ctx, `insert into app.users (email, role) values ($1, $2)
			on conflict (email) do update set role = excluded.role returning id`, email, role).Scan(&id)
		return id, err
	}
	brand, err := user("brand@demo.test", "brand")
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(ctx, `insert into app.brands (user_id, company, city, website, about, reg_type, reg_number, proof_note, status)
		values ($1, 'Demo Chai Corner', 'New Delhi', 'https://demo.test', 'A made-up café for testing.', 'fssai', 'DEMO00000000', 'Demo account', 'verified')
		on conflict (user_id) do nothing`, brand)
	if err != nil {
		return err
	}
	var briefs int
	if err := a.db.QueryRowContext(ctx, `select count(*) from app.briefs where brand_id = $1`, brand).Scan(&briefs); err != nil {
		return err
	}

	people := []struct {
		name, city, bio  string
		niches, langs    []string
		price, followers int
		views            int
		engagement       float64
		source           string
		cities           map[string]float64
		female           float64
	}{
		{"Demo Meher Eats", "Gurugram", "Street food and small cafés.", []string{"Food"}, []string{"Hindi", "English"}, 7000, 21000, 15000, 2.8, "login",
			map[string]float64{"delhi": 25, "gurugram": 10, "noida": 5, "mumbai": 9, "jaipur": 4}, 58},
		{"Demo Kabir Cooks", "Noida", "Quick home recipes.", []string{"Food", "Lifestyle"}, []string{"Hindi"}, 8000, 64000, 41000, 4.6, "login",
			map[string]float64{"delhi": 38, "noida": 14, "ghaziabad": 8, "lucknow": 5}, 49},
		{"Demo Riya Walks", "Mumbai", "City walks and weekend trips.", []string{"Travel", "Food"}, []string{"English"}, 12000, 130000, 96000, 3.1, "login",
			map[string]float64{"mumbai": 34, "thane": 8, "pune": 11, "delhi": 6}, 61},
		{"Demo Arjun Lifts", "Delhi", "Strength training for beginners.", []string{"Fitness"}, []string{"Hindi"}, 5000, 18000, 11000, 5.2, "call",
			map[string]float64{"delhi": 44, "faridabad": 9, "chandigarh": 6}, 22},
		{"Demo Tara Tech", "Bengaluru", "Phone reviews without the hype.", []string{"Tech"}, []string{"English", "Kannada"}, 20000, 88000, 52000, 2.1, "call",
			map[string]float64{"bengaluru": 31, "hyderabad": 12, "chennai": 9}, 24},
	}
	for i, p := range people {
		id, err := user(fmt.Sprintf("creator%d@demo.test", i+1), "creator")
		if err != nil {
			return err
		}
		res, err := a.db.ExecContext(ctx, `insert into app.creators (user_id, slug, display_name, bio, home_city, niches, languages, price_inr)
			values ($1, $2, $3, $4, $5, $6, $7, $8) on conflict (user_id) do nothing`,
			id, makeSlug(p.name, id), p.name, p.bio, p.city, pq.Array(p.niches), pq.Array(p.langs), p.price)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		snap := Snapshot{Platform: "instagram", Source: p.source, Handle: makeSlug(p.name, 0), Followers: p.followers, MedianViews: p.views, EngagementPct: p.engagement,
			Audience: match.Audience{Cities: p.cities, Countries: map[string]float64{"IN": 91}, Genders: map[string]float64{"female": p.female, "male": 100 - p.female},
				Ages: map[string]float64{"13-17": 4, "18-24": 41, "25-34": 38, "35-44": 11, "45-54": 6}}}
		if err := addSnapshot(ctx, a.db, id, snap, nil); err != nil {
			return err
		}
	}
	if briefs == 0 {
		_, err = a.addBrief(ctx, Brief{BrandID: brand, Title: "Show our winter chai menu to people nearby",
			Details:      "We are a small café in Lajpat Nagar with a new winter menu. Visit, try three drinks and show people why they should drop in after work.",
			Deliverables: "1 reel and 2 stories", Platform: "instagram", BudgetINR: 8000, Region: "delhi-ncr", MinLocalPct: 50, MinViews: 20000,
			Niches: []string{"Food"}, Languages: []string{"Hindi"}, Must: []string{"audience"}})
		if err != nil {
			return err
		}
	}
	slog.Info("demo accounts ready", "brand", "brand@demo.test", "creators", "creator1@demo.test to creator5@demo.test")
	return nil
}
