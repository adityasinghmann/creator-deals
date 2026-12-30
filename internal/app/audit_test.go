package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adityasinghmann/creator-deals/internal/match"
	"github.com/adityasinghmann/creator-deals/internal/social"
)

func (s *site) id(q string, args ...any) (id int64) { s.t.Helper(); s.scan(&id, q, args...); return }

// Every private page, opened by everyone who should not see it.
func TestNobodySeesOtherPeoplesPages(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	rival := s.creator("Kabir", numbers("2", 41000, 60), "Food")
	brand, other := s.brand("a@chai.in", admin), s.brand("b@chai.in", admin)
	brand.mustPost("/brand/briefs", briefForm())
	c.mustPost("/briefs/1/request", pitchForm)
	brand.mustPost("/requests/1/answer", url.Values{"answer": {"accept"}})
	c.mustPost("/creator/call", url.Values{"platform": {"youtube"}, "handle": {"meher"}, "availability": {"After six"}})
	guest := s.visitor("guest")

	for _, path := range []string{"/creator", "/brand", "/admin", "/admin/calls/1", "/requests/1", "/requests/1/messages", "/brand/briefs/1", "/briefs/1", "/creators"} {
		if _, body := guest.get(path); !strings.Contains(body, "Log in or join") {
			t.Errorf("guest opened %s", path)
		}
	}
	for _, x := range []struct {
		who  *person
		path string
		want int
	}{
		{rival, "/requests/1", 404}, {other, "/requests/1", 404}, {admin, "/requests/1", 404},
		{rival, "/requests/1/messages", 404}, {other, "/brand/briefs/1", 404},
		{c, "/brand/briefs/1", 403}, {c, "/creators", 403}, {brand, "/briefs", 403}, {brand, "/admin", 403}, {c, "/admin/calls/1", 403},
	} {
		if code, _ := x.who.get(x.path); code != x.want {
			t.Errorf("GET %s by %s = %d, want %d", x.path, x.who.email, code, x.want)
		}
	}
	for _, x := range []struct {
		who  *person
		path string
		form url.Values
	}{
		{rival, "/requests/1/messages", url.Values{"body": {"hi"}}}, {other, "/requests/1/deal", url.Values{"step": {"cancel"}}},
		{rival, "/requests/1/review", url.Values{"rating": {"1"}}}, {other, "/brand/briefs/1/status", url.Values{"status": {"closed"}}},
		{c, "/admin/brands/1", url.Values{"status": {"verified"}}}, {brand, "/admin/calls/1/record", callForm()},
	} {
		if code, _ := x.who.post(x.path, x.form); code != 403 && code != 404 {
			t.Errorf("POST %s by %s = %d", x.path, x.who.email, code)
		}
	}
	// Cancelling somebody else's call must do nothing.
	rival.post("/creator/call/1/cancel", nil)
	if n := s.id(`select count(*) from app.calls where status = 'requested'`); n != 1 {
		t.Error("a rival cancelled the call")
	}
	// Private details must not reach the other side or the public.
	var slug string
	s.scan(&slug, `select slug from app.creators where display_name = 'Meher'`)
	for who, body := range map[string]string{"brand on request": brand.mustGet("/requests/1"), "public kit": guest.mustGet("/c/" + slug), "brand search": brand.mustGet("/creators")} {
		if strings.Contains(body, "meher@test.in") {
			t.Errorf("%s shows the creator's email", who)
		}
	}
	if strings.Contains(c.mustGet("/requests/1"), "27AAPFU0939F1ZV") {
		t.Error("creator can see the brand's GSTIN")
	}
}

// Two clicks, or two phones, at the same moment.
func TestRaces(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	brand := s.brand("a@chai.in", admin)
	for range 14 {
		brand.mustPost("/brand/briefs", briefForm())
	}
	together := func(n int, f func(i int) int) map[int]int {
		var wg sync.WaitGroup
		var mu sync.Mutex
		got := map[int]int{}
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				code := f(i)
				mu.Lock()
				got[code]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		return got
	}
	got := together(14, func(i int) int { code, _ := c.post(fmt.Sprintf("/briefs/%d/request", i+1), pitchForm); return code })
	if n := s.id(`select count(*) from app.requests`); n != 10 || got[500] > 0 {
		t.Errorf("weekly limit under load: %d requests, replies %v", n, got)
	}
	req := s.id(`select min(id) from app.requests`)
	got = together(8, func(int) int {
		code, _ := brand.post(fmt.Sprintf("/requests/%d/answer", req), url.Values{"answer": {"accept"}})
		return code
	})
	if n := s.id(`select count(*) from app.deals`); n != 1 || got[500] > 0 {
		t.Errorf("double accept: %d deals, replies %v", n, got)
	}

	// Creators save profiles while brands post briefs: both rewrite scores.
	people := []*person{c}
	for i := range 5 {
		people = append(people, s.creator(fmt.Sprintf("Extra%d", i), numbers(fmt.Sprint(100+i), 30000, 55), "Food"))
	}
	got = together(48, func(i int) int {
		if i%2 == 0 {
			code, _ := brand.post("/brand/briefs", briefForm())
			return code
		}
		p := people[i%len(people)]
		code, _ := p.post("/creator/profile", url.Values{"name": {"Same"}, "city": {"Delhi"}, "price": {"7000"}, "niche": {"Food"}, "language": {"Hindi"}, "listed": {"on"}})
		return code
	})
	if got[200] != 48 {
		t.Errorf("saving while posting: replies %v", got)
	}
	// Nobody may be missing a score afterwards.
	if n := s.id(`select count(*) from app.briefs b cross join app.creators c where b.status = 'open' and not exists (select 1 from app.matches m where m.brief_id = b.id and m.creator_id = c.user_id)`); n != 0 {
		t.Errorf("%d creator and brief pairs lost their score", n)
	}
}

// Odd input must give a clear message, never a crash.
func TestOddInput(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	brand := s.brand("a@chai.in", admin)
	brand.mustPost("/brand/briefs", briefForm())
	c.mustPost("/briefs/1/request", pitchForm)
	brand.mustPost("/requests/1/answer", url.Values{"answer": {"accept"}})

	nasty := []string{"\x00", "\xff\xfe", "'; drop table app.users; --", `<img src=x onerror=alert(1)>`, "{{.User}}", "%", "\\", "नमस्ते 🙏", strings.Repeat("a", 5000), "-1", "1e9", "99999999999999999999", "NaN"}
	for _, v := range nasty {
		for _, f := range []string{"q", "region", "niche", "platform", "budget", "ok"} {
			if code, body := c.get("/briefs?" + url.Values{f: {v}}.Encode()); code >= 500 || strings.Contains(body, "<img src=x") {
				t.Errorf("/briefs %s=%.12q gave %d", f, v, code)
			}
		}
		for _, f := range []string{"q", "region", "local", "views", "price", "niche", "language", "checked", "brief"} {
			if code, body := brand.get("/creators?" + url.Values{f: {v}}.Encode()); code >= 500 || strings.Contains(body, "<img src=x") {
				t.Errorf("/creators %s=%.12q gave %d", f, v, code)
			}
		}
		for path, form := range map[string]url.Values{
			"/requests/1/messages": {"body": {v}}, "/login": {"email": {v + "@x.in"}}, "/requests/1/deal": {"step": {"draft"}, "link": {"https://x.in/" + v}},
			"/creator/profile": {"name": {"M" + v}, "city": {v}, "bio": {v}, "price": {v}, "niche": {v}, "language": {v}},
			"/creator/call":    {"platform": {"youtube"}, "handle": {v}, "availability": {"any " + v}},
		} {
			if code, body := c.post(path, form); code >= 500 || strings.Contains(body, "<img src=x") {
				t.Errorf("POST %s with %.12q gave %d", path, v, code)
			}
		}
		if code, _ := c.get("/c/" + url.PathEscape(v)); code != 404 && code != 400 {
			t.Errorf("/c/%.12q gave %d", v, code)
		}
	}
	for _, path := range []string{"/requests/abc", "/requests/-5", "/requests/99999999999999999999", "/briefs/0", "/connect/tiktok", "/requests/1/messages?after=x"} {
		if code, _ := c.get(path); code >= 500 {
			t.Errorf("%s gave %d", path, code)
		}
	}
	if code, _ := c.post("/requests/1/messages", url.Values{"body": {strings.Repeat("x", 300<<10)}}); code >= 500 || code == 200 {
		t.Errorf("a 300 KB message gave %d", code)
	}
}

// The score people see and the rule must agree: 59.6 shows as 60.
func TestShownScoreMatchesTheRule(t *testing.T) {
	c := match.Creator{Niches: []string{"Food"}, Languages: []string{"Hindi"}, MedianViews: 10000}
	for pct := 0.0; pct <= 50; pct += 0.1 {
		c.Audience.Cities = map[string]float64{"delhi": pct}
		r := match.Score(c, match.Brief{Region: "delhi-ncr", MinLocalPct: 50, MinViews: 20000, Niches: []string{"Food"}, Languages: []string{"Hindi"}})
		if (r.Rounded() >= 60) != (r.Access == match.Open) {
			t.Fatalf("shows %d but access is %s (%.2f)", r.Rounded(), r.Access, r.Score)
		}
	}
}

func TestFrozenBrandCannotGainDeals(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	brand := s.brand("a@chai.in", admin)
	brand.mustPost("/brand/briefs", briefForm())
	var slug string
	s.scan(&slug, `select slug from app.creators`)
	brand.mustPost("/brand/briefs/1/invite", url.Values{"creator": {slug}, "message": {"Please visit us"}, "price": {"8000"}})
	admin.mustPost(fmt.Sprintf("/admin/brands/%d", s.id(`select user_id from app.brands`)), url.Values{"status": {"frozen"}, "note": {"Fraud"}})
	c.refused("/requests/1/answer", url.Values{"answer": {"accept"}})
	if n := s.id(`select count(*) from app.deals`); n != 0 {
		t.Error("a creator could accept an invite from a frozen brand")
	}
}

func TestLinksThatPagesShowDoOpen(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	brand := s.brand("a@chai.in", admin)
	brand.mustPost("/brand/briefs", briefForm())
	c.mustPost("/briefs/1/request", pitchForm)
	c.mustPost("/creator/profile", url.Values{"name": {"Meher"}, "city": {"Delhi"}, "price": {"7000"}, "niche": {"Food"}, "language": {"Hindi"}}) // now unlisted
	page := brand.mustGet("/requests/1")
	for _, part := range strings.Split(page, `href="`)[1:] {
		link := part[:strings.Index(part, `"`)]
		if !strings.HasPrefix(link, "/") || strings.HasPrefix(link, "/static") {
			continue
		}
		if code, _ := brand.get(link); code != 200 {
			t.Errorf("the request page links to %s, which gives %d", link, code)
		}
	}
}

func TestConnectedCreatorWithoutCitiesCanBookACall(t *testing.T) {
	s := newSite(t)
	n := numbers("1", 30000, 0)
	n.Audience.Cities = nil
	s.creator("Meher", n, "Food").mustGet("/creator", "/creator/call?platform=instagram")
}

func TestPastDeadline(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	brand := s.brand("a@chai.in", admin)
	brand.mustPost("/brand/briefs", briefForm())
	s.app.db.Exec(`update app.briefs set deadline = current_date - 2`)
	brand.mustGet("/brand", "Deadline passed")
	brand.mustPost("/brand/briefs/1/status", url.Values{"status": {"closed"}})
	brand.refused("/brand/briefs/1/status", url.Values{"status": {"open"}}, "deadline")
}

// Requirement: clients pick creators by the audience, not only its city.
func TestSearchByAudienceAgeAndGender(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	a, b := numbers("1", 30000, 50), numbers("2", 30000, 50)
	a.Audience.Genders, a.Audience.Ages = map[string]float64{"female": 70}, map[string]float64{"18-24": 60}
	b.Audience.Genders, b.Audience.Ages = map[string]float64{"female": 20}, map[string]float64{"18-24": 10}
	s.creator("Meher", a, "Food")
	s.creator("Kabir", b, "Food")
	brand := s.brand("a@chai.in", admin)
	for _, q := range []string{"gender=female&gender_pct=60", "age=18-24&age_pct=40"} {
		if body := brand.mustGet("/creators?"+q, "Meher"); strings.Contains(body, "Kabir") {
			t.Errorf("search %s did not filter", q)
		}
	}
}

// Requirement: creators can judge a client too, and say when one does not pay.
func TestCreatorsCanRateAndReportBrands(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	brand := s.brand("a@chai.in", admin)
	brand.mustPost("/brand/briefs", briefForm())
	brand.mustPost("/brand/briefs", briefForm())
	c.mustPost("/briefs/1/request", pitchForm)
	c.refused("/requests/1/report", url.Values{"text": {"They have not paid me."}})
	brand.mustPost("/requests/1/answer", url.Values{"answer": {"accept"}})
	s.app.db.Exec(`update app.deals set status = 'live'`)
	c.mustPost("/requests/1/report", url.Values{"text": {"They have not paid me for 2 weeks."}}, "Report sent")
	c.refused("/requests/1/report", url.Values{"text": {"They have not paid me for 2 weeks."}}, "already")
	admin.mustGet("/admin", "They have not paid me for 2 weeks.", "Chai Corner")
	if code, _ := c.post("/admin/reports/1", url.Values{"note": {"done"}}); code != 403 {
		t.Errorf("creator closed a report: %d", code)
	}
	// Nobody can vanish while money is owed.
	brand.refused("/account/delete", url.Values{"confirm": {"DELETE"}}, "Finish")
	s.app.db.Exec(`update app.deals set status = 'paid'`) // the brand says so, the creator has not confirmed
	brand.refused("/account/delete", url.Values{"confirm": {"DELETE"}}, "Finish")
	admin.mustPost("/admin/reports/1", url.Values{"note": {"Spoke to both. Paid today."}})
	c.mustGet("/requests/1", "Spoke to both. Paid today.")

	s.app.db.Exec(`update app.deals set status = 'complete'`)
	c.mustPost("/requests/1/review", url.Values{"rating": {"2"}, "comment": {"Paid late"}})
	c.mustGet("/briefs/2", "rated 2.0 of 5")

	// When the brand leaves, its details go and the creator keeps the credit.
	brand.mustPost("/account/delete", url.Values{"confirm": {"DELETE"}}, "Log in")
	if n := s.id(`select count(*) from app.brands where company = 'Chai Corner' or reg_number <> ''`) + s.id(`select count(*) from app.users where email = 'a@chai.in'`); n != 0 {
		t.Error("the brand's details were left behind")
	}
	if n := s.id(`select count(*) from app.deals where status = 'complete'`); n != 1 {
		t.Error("the creator lost a finished deal")
	}
	c.mustGet("/requests/1", "Deleted business")
}

// Supabase login, against a server that answers like Supabase Auth.
func TestSupabaseLogin(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "key" {
			w.WriteHeader(401)
			return
		}
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		switch r.URL.Path {
		case "/auth/v1/otp":
			if len(sent) > 0 {
				w.WriteHeader(429)
				fmt.Fprint(w, `{"code":429,"error_code":"over_email_send_rate_limit"}`)
				return
			}
			sent = append(sent, in["email"].(string))
			fmt.Fprint(w, `{}`)
		case "/auth/v1/verify":
			if in["token"] != "123456" || in["type"] != "email" {
				w.WriteHeader(403)
				fmt.Fprint(w, `{"code":403,"error_code":"otp_expired","msg":"Token has expired or is invalid"}`)
				return
			}
			fmt.Fprintf(w, `{"access_token":"jwt","token_type":"bearer","user":{"id":"u","email":%q}}`, in["email"])
		}
	}))
	defer srv.Close()
	s := newSite(t)
	s.app.otp = &supabaseCodes{url: srv.URL, key: "key"}
	p := s.visitor("me@x.in")
	me := url.Values{"email": {"Me@X.in"}}
	p.mustPost("/login", me, "Enter your code")
	p.refused("/login", me, "Wait a minute")
	p.refused("/login/code", url.Values{"email": {"me@x.in"}, "code": {"999999"}}, "wrong or has expired")
	p.mustPost("/login/code", url.Values{"email": {"me@x.in"}, "code": {"123456"}}, "What brings you here?")
	s.app.otp = &supabaseCodes{url: srv.URL, key: "wrong"}
	if code, _ := s.visitor("x").post("/login", url.Values{"email": {"z@x.in"}}); code != 500 {
		t.Errorf("wrong Supabase key gave %d, want an error page", code)
	}
}

// Thousands of creators, on one small server.
func TestScale(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	brand := s.brand("a@chai.in", admin)
	const many = 5000
	for _, q := range []string{
		`insert into app.users (email, role) select 'bulk'||g||'@x.in', 'creator' from generate_series(1, $1) g`,
		`insert into app.creators (user_id, slug, display_name, niches, languages, price_inr) select id, 'bulk-'||id, 'Bulk '||id, '{Food}', '{Hindi}', 5000 from app.users where email like 'bulk%' and $1 > 0`,
		`insert into app.snapshots (creator_id, platform, source, handle, followers, median_views, engagement_pct, audience, expires_at)
			select user_id, 'instagram', 'login', slug, 1000, 20000 + user_id, 3, '{"cities":{"delhi":45,"mumbai":10},"countries":{"IN":90},"ages":{},"genders":{}}', now() + interval '9 days' from app.creators where slug like 'bulk%' and $1 > 0`,
	} {
		if _, err := s.app.db.Exec(q, many); err != nil {
			t.Fatal(err)
		}
	}
	for name, f := range map[string]func(){
		"post a brief":    func() { brand.mustPost("/brand/briefs", briefForm()) },
		"search creators": func() { brand.mustGet("/creators?region=delhi-ncr") },
		"creator home":    func() { c.mustGet("/creator") },
		"daily clean up":  func() { s.app.cleanUp(context.Background()) },
	} {
		start := time.Now()
		f()
		took := time.Since(start)
		t.Logf("%-17s %v", name, took.Round(time.Millisecond))
		if took > 3*time.Second {
			t.Errorf("%s takes %v with %d creators", name, took, many)
		}
	}
}

func TestSyncDoesNotReviveADisconnectedAccount(t *testing.T) {
	s := newSite(t)
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	slow := &slowPlatform{fakePlatform: s.ig, started: make(chan bool), goOn: make(chan bool)}
	s.app.platforms["instagram"] = slow
	done := make(chan error)
	go func() { done <- s.app.syncAccount(context.Background(), 1) }()
	<-slow.started
	c.mustPost("/connect/instagram/remove", nil)
	slow.goOn <- true
	<-done
	if n := s.id(`select count(*) from app.snapshots`); n != 0 {
		t.Error("numbers came back after disconnecting")
	}
}

type slowPlatform struct {
	*fakePlatform
	started, goOn chan bool
}

func (p *slowPlatform) Fetch(ctx context.Context, t social.Token) (social.Stats, error) {
	p.started <- true
	<-p.goOn
	return p.fakePlatform.Fetch(ctx, t)
}
