package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/adityasinghmann/creator-deals/internal/match"
	"github.com/adityasinghmann/creator-deals/internal/social"
)

// fakePlatform stands in for Instagram. Real replies are covered in package
// social; here only the flow around them matters.
type fakePlatform struct {
	stats social.Stats
	err   error
}

func (f *fakePlatform) Configured() bool               { return true }
func (f *fakePlatform) AuthURL(_, state string) string { return "https://login.test/?state=" + state }
func (f *fakePlatform) Exchange(context.Context, string, string) (social.Token, error) {
	return social.Token{Access: "plain-access-token", ExpiresAt: time.Now().Add(60 * 24 * time.Hour)}, nil
}
func (f *fakePlatform) Refresh(_ context.Context, t social.Token) (social.Token, error) {
	return t, nil
}
func (f *fakePlatform) Fetch(context.Context, social.Token) (social.Stats, error) {
	return f.stats, f.err
}

type site struct {
	t   *testing.T
	app *App
	url string
	ig  *fakePlatform
}

// newSite starts the app on its own empty database.
func newSite(t *testing.T) *site {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set TEST_DATABASE_URL to run this test")
	}
	admin, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("creator_deals_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("create database " + name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(base)
	u.Path = "/" + name
	a, err := New(context.Background(), Config{Port: "0", BaseURL: "http://localhost", DatabaseURL: u.String(), DevLogin: true,
		TokenKey: base64.StdEncoding.EncodeToString(make([]byte, 32)), AdminEmails: []string{"admin@test.in"},
		InstagramID: "id", InstagramSecret: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	ig := &fakePlatform{}
	a.platforms["instagram"] = ig
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(func() {
		srv.Close()
		a.Close()
		admin.Exec("drop database " + name + " with (force)")
		admin.Close()
	})
	return &site{t: t, app: a, url: srv.URL, ig: ig}
}

type person struct {
	*site
	email string
	http  *http.Client
}

func (s *site) visitor(email string) *person {
	jar, _ := cookiejar.New(nil)
	return &person{site: s, email: email, http: &http.Client{Jar: jar, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if r.URL.Host == "login.test" {
			return http.ErrUseLastResponse
		}
		return nil
	}}}
}

func (p *person) read(resp *http.Response, err error) (int, string) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (p *person) get(path string) (int, string) { return p.read(p.http.Get(p.url + path)) }

func (p *person) post(path string, form url.Values) (int, string) {
	return p.read(p.http.PostForm(p.url+path, form))
}

func (p *person) mustGet(path string, contains ...string) string {
	p.t.Helper()
	code, body := p.get(path)
	p.expect("GET "+path, code, body, 200, contains...)
	return body
}

func (p *person) mustPost(path string, form url.Values, contains ...string) string {
	p.t.Helper()
	code, body := p.post(path, form)
	p.expect("POST "+path, code, body, 200, contains...)
	return body
}

func (p *person) refused(path string, form url.Values, contains ...string) {
	p.t.Helper()
	code, body := p.post(path, form)
	p.expect("POST "+path, code, body, 422, contains...)
}

func (p *person) expect(what string, code int, body string, want int, contains ...string) {
	p.t.Helper()
	if code != want {
		p.t.Fatalf("%s by %s = %d, want %d\n%s", what, p.email, code, want, text(body))
	}
	for _, c := range contains {
		if !strings.Contains(body, c) {
			p.t.Fatalf("%s by %s has no %q\n%s", what, p.email, c, text(body))
		}
	}
}

var tags = regexp.MustCompile(`(?s)<[^>]*>|\s+`)

func text(body string) string { return tags.ReplaceAllString(body, " ") }

func (s *site) login(email, role string) *person {
	s.t.Helper()
	p := s.visitor(email)
	p.mustPost("/login", url.Values{"email": {email}}, "Enter your code")
	codes := s.app.otp.(*terminalCodes)
	codes.mu.Lock()
	code := codes.codes[email]
	codes.mu.Unlock()
	p.mustPost("/login/code", url.Values{"email": {email}, "code": {code}})
	if role != "" {
		p.mustPost("/start", url.Values{"role": {role}})
	}
	return p
}

func (s *site) creator(name string, stats social.Stats, niche string) *person {
	s.t.Helper()
	p := s.login(strings.ToLower(strings.ReplaceAll(name, " ", ""))+"@test.in", "creator")
	p.mustPost("/creator/profile", url.Values{"name": {name}, "city": {"Delhi"}, "price": {"7,000"}, "niche": {niche}, "language": {"Hindi"}, "listed": {"on"}})
	p.connect(stats)
	return p
}

func (p *person) connect(stats social.Stats) {
	p.t.Helper()
	p.ig.stats = stats
	resp, err := p.http.Get(p.url + "/connect/instagram")
	if err != nil {
		p.t.Fatal(err)
	}
	resp.Body.Close()
	to, _ := url.Parse(resp.Header.Get("Location"))
	p.mustGet("/connect/instagram/done?code=x&state="+to.Query().Get("state"), "Account connected", stats.Handle)
}

func numbers(id string, views int, delhi float64) social.Stats {
	return social.Stats{ExternalID: id, AppScopedID: "app-" + id, Handle: "ig" + id, Followers: 1000, MedianViews: views, EngagementPct: 2.8,
		Audience: match.Audience{Cities: map[string]float64{"delhi": delhi}, Countries: map[string]float64{"IN": 90}}}
}

func (s *site) brand(email string, admin *person) *person {
	s.t.Helper()
	b := s.login(email, "brand")
	b.mustPost("/brand/profile", url.Values{"company": {"Chai Corner"}, "city": {"Delhi"}, "reg_type": {"gstin"}, "reg_number": {"27AAPFU0939F1ZV"}, "proof_note": {"Call the shop"}}, "checking your business")
	b.refused("/brand/briefs", briefForm(), "verified first")
	var id int64
	s.scan(&id, `select id from app.users where email = $1`, email)
	admin.mustGet("/admin", "Chai Corner", "27AAPFU0939F1ZV")
	admin.mustPost(fmt.Sprintf("/admin/brands/%d", id), url.Values{"status": {"verified"}})
	return b
}

func (s *site) scan(into any, q string, args ...any) {
	s.t.Helper()
	if err := s.app.db.QueryRow(q, args...).Scan(into); err != nil {
		s.t.Fatal(err)
	}
}

func briefForm() url.Values {
	return url.Values{"title": {"Winter menu"}, "details": {"Show people our new winter chai menu."}, "deliverables": {"1 reel"}, "platform": {"instagram"},
		"budget": {"8,000"}, "region": {"delhi-ncr"}, "min_local_pct": {"50"}, "min_views": {"20000"}, "niche": {"Food"}, "language": {"Hindi"}, "must": {"audience"}}
}

var pitchForm = url.Values{"message": {"I will film three drinks at sunset."}, "price": {"7500"}}

func TestWholeJourney(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	good := s.creator("Meher", numbers("1", 15000, 40), "Food")
	better := s.creator("Kabir", numbers("2", 41000, 60), "Food")
	faraway := s.creator("Riya", numbers("3", 900000, 10), "Food")
	poor := s.creator("Tara", numbers("4", 100, 1), "Tech")

	// Tokens are not readable in the database.
	var sealed []byte
	s.scan(&sealed, `select access_token from app.accounts limit 1`)
	if strings.Contains(string(sealed), "plain-access-token") {
		t.Fatal("token stored as plain text")
	}

	brand := s.brand("owner@chai.in", admin)
	page := brand.mustPost("/brand/briefs", briefForm(), "Brief published", "Creators who fit", "Kabir", "Meher")
	if strings.Contains(page, "Riya") {
		t.Error("a creator who misses a must-have was suggested")
	}

	// Feed: open and near matches show, poor ones do not. Search shows all.
	good.mustGet("/creator", "Winter menu", ">79<")
	faraway.mustGet("/creator", "Almost there")
	if strings.Contains(poor.mustGet("/creator"), "Winter menu") {
		t.Error("a poor match is in the feed")
	}
	poor.mustGet("/briefs?q=winter", "Winter menu")
	if strings.Contains(faraway.mustGet("/briefs?qualify=on"), "Winter menu") {
		t.Error("the qualify filter let a blocked brief through")
	}
	good.mustGet("/briefs?q=100%25", "No live brief")

	// The server enforces the rules, whatever the page shows.
	faraway.refused("/briefs/1/request", pitchForm, "Yours is 10%")
	poor.refused("/briefs/1/request", pitchForm)
	good.mustPost("/briefs/1/request", pitchForm, "Request sent", "Waiting for an answer")
	good.refused("/briefs/1/request", pitchForm, "already a request")
	better.mustPost("/briefs/1/request", pitchForm)

	// Inbox: best match first, then by other orders.
	order := func(path string) bool {
		b := brand.mustGet(path)
		return strings.Index(b, "<b>Kabir</b>") < strings.Index(b, "<b>Meher</b>")
	}
	if !order("/brand/briefs/1") || !order("/brand/briefs/1?sort=newest") {
		t.Error("inbox is not in the right order")
	}

	// Nobody else can open the conversation, or answer their own pitch.
	if code, _ := faraway.get("/requests/1"); code != 404 {
		t.Errorf("outsider got %d", code)
	}
	if code, _ := faraway.get("/requests/1/messages"); code != 404 {
		t.Errorf("outsider read messages: %d", code)
	}
	good.refused("/requests/1/answer", url.Values{"answer": {"accept"}}, "other side")
	good.refused("/requests/1/messages", url.Values{"body": {"hi"}}, "Chat opens after")
	var second int64 // refused requests use up IDs, so look it up
	s.scan(&second, `select max(id) from app.requests`)
	brand.mustPost(fmt.Sprintf("/requests/%d/answer", second), url.Values{"answer": {"save"}}, "Saved for later")
	brand.mustPost(fmt.Sprintf("/requests/%d/answer", second), url.Values{"answer": {"decline"}}, "Declined")
	brand.mustPost("/requests/1/answer", url.Values{"answer": {"accept"}}, "You can chat below")
	brand.refused("/requests/1/answer", url.Values{"answer": {"decline"}}, "already answered")

	brand.mustPost("/requests/1/messages", url.Values{"body": {"<script>alert(1)</script> Hello"}}, "&lt;script&gt;")
	if _, body := good.get("/requests/1/messages?after=0"); !strings.Contains(body, `"mine":false`) || !strings.Contains(body, "Hello") {
		t.Errorf("chat: %s", body)
	}

	// The deal, step by step, each by the right side only.
	deal := func(p *person, form ...string) (int, string) {
		v := url.Values{}
		for i := 0; i < len(form); i += 2 {
			v.Set(form[i], form[i+1])
		}
		return p.post("/requests/1/deal", v)
	}
	steps := []struct {
		who  *person
		ok   bool
		form []string
	}{
		{brand, false, []string{"step", "approve"}},
		{good, false, []string{"step", "draft", "link", "javascript:alert(1)"}},
		{good, true, []string{"step", "draft", "link", "https://drive.test/1"}},
		{good, false, []string{"step", "approve"}},
		{brand, true, []string{"step", "changes", "feedback", "Show the menu board"}},
		{good, true, []string{"step", "draft", "link", "https://drive.test/2"}},
		{brand, true, []string{"step", "approve"}},
		{good, false, []string{"step", "live", "link", "https://insta.test/p/1"}}, // not labelled as an ad
		{good, true, []string{"step", "live", "link", "https://insta.test/p/1", "disclosed", "on"}},
		{brand, false, []string{"step", "cancel"}},
		{good, false, []string{"step", "confirmed"}},
		{brand, true, []string{"step", "paid"}},
		{good, true, []string{"step", "confirmed", "views", "16000"}},
	}
	for i, st := range steps {
		code, body := deal(st.who, st.form...)
		if (code == 200) != st.ok {
			t.Fatalf("step %d %v = %d\n%s", i, st.form, code, text(body))
		}
	}
	brand.mustPost("/requests/1/review", url.Values{"rating": {"5"}, "comment": {"On time"}}, "Review saved")
	brand.refused("/requests/1/review", url.Values{"rating": {"1"}}, "already reviewed")
	good.mustGet("/creator") // still loads

	// A finished, well-rated deal lifts the stored score from 78.75 to 83.75.
	var sc float64
	s.scan(&sc, `select m.score from app.matches m join app.creators c on c.user_id = m.creator_id where c.display_name = 'Meher'`)
	if sc != 83.75 {
		t.Errorf("score after the deal = %v", sc)
	}

	// Search.
	found := brand.mustGet("/creators?region=delhi-ncr&local=30&niche=Food&price=8000", "Kabir", "Meher", "2 creators")
	if strings.Contains(found, "Riya") || strings.Contains(found, "Tara") {
		t.Error("search filters do not filter")
	}
	brand.mustGet("/creators?brief=1", "best match first", "Riya")
	brand.mustPost("/brand/briefs/1/status", url.Values{"status": {"closed"}}, "Brief closed")
	poor.refused("/briefs/1/request", pitchForm, "closed")
}

func TestInviteAndLimits(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	brand, other := s.brand("a@chai.in", admin), s.brand("b@chai.in", admin)
	for range 13 {
		brand.mustPost("/brand/briefs", briefForm())
	}
	var slug string
	s.scan(&slug, `select slug from app.creators`)
	offer := url.Values{"creator": {slug}, "message": {"Please visit us"}, "price": {"8000"}}
	if code, _ := other.post("/brand/briefs/1/invite", offer); code != 404 {
		t.Errorf("invited to another brand's brief: %d", code)
	}
	if code, _ := other.get("/brand/briefs/1"); code != 404 {
		t.Errorf("read another brand's brief: %d", code)
	}
	brand.mustPost("/brand/briefs/1/invite", offer, "Invite sent")
	brand.refused("/requests/1/answer", url.Values{"answer": {"accept"}}, "other side")
	c.mustPost("/requests/1/answer", url.Values{"answer": {"accept"}})

	// Ten pitches in seven days, and invites do not count.
	for i := 2; i <= 11; i++ {
		c.mustPost(fmt.Sprintf("/briefs/%d/request", i), pitchForm)
	}
	c.refused("/briefs/12/request", pitchForm, "which is the limit")

	// An unanswered request can be sent again after it expires.
	s.app.db.Exec(`update app.requests set expires_at = now() - interval '1 hour', created_at = now() - interval '8 days' where brief_id = 2`)
	brand.refused("/requests/2/answer", url.Values{"answer": {"accept"}}, "expired")
	c.mustPost("/briefs/2/request", pitchForm)

	// A frozen brand loses its reach at once.
	var id int64
	s.scan(&id, `select id from app.users where email = 'a@chai.in'`)
	admin.refused(fmt.Sprintf("/admin/brands/%d", id), url.Values{"status": {"frozen"}}, "short note")
	admin.mustPost(fmt.Sprintf("/admin/brands/%d", id), url.Values{"status": {"frozen"}, "note": {"Did not pay"}})
	c.mustGet("/briefs", "No live brief")
	brand.refused("/brand/briefs", briefForm(), "verified first")
	brand.refused("/requests/3/answer", url.Values{"answer": {"accept"}}, "verified first")
	brand.refused("/brand/profile", url.Values{"company": {"New Name"}, "city": {"Delhi"}, "reg_type": {"shop"}, "reg_number": {"12345"}, "proof_note": {"Call us"}}, "frozen")
}

func callForm() url.Values {
	return url.Values{"saw_account": {"on"}, "saw_refresh": {"on"}, "saw_cities": {"on"}, "followers": {"18,000"},
		"views": {"15,000\n14K\n900k\n16000\n12000\n"}, "reached": {"20000"}, "interactions": {"600"},
		"cities": {"Delhi 42\nNew Delhi: 4.5%\nGurugram, Haryana 5"}, "india": {"92"}, "female": {"58"}, "male": {"42"}, "age_18-24": {"41"}}
}

func TestVerificationCall(t *testing.T) {
	s := newSite(t)
	admin := s.login("admin@test.in", "")
	c := s.login("meher@test.in", "creator")
	c.mustPost("/creator/profile", url.Values{"name": {"Meher"}, "city": {"Delhi"}, "price": {"7000"}, "niche": {"Food"}, "language": {"Hindi"}, "listed": {"on"}})
	brand := s.brand("owner@chai.in", admin)
	brand.mustPost("/brand/briefs", briefForm())
	c.refused("/briefs/1/request", pitchForm, "book a verification call")

	ask := url.Values{"platform": {"instagram"}, "handle": {"@meher.eats"}, "availability": {"After 6 pm"}}
	c.mustPost("/creator/call", ask, "Call requested")
	c.refused("/creator/call", ask, "already have an open")
	admin.mustPost("/admin/calls/1/schedule", url.Values{"at": {"2030-01-05T18:30"}, "link": {"https://meet.test/x"}}, "5 Jan, 6:30 pm")
	c.mustGet("/creator", "5 Jan, 6:30 pm", "https://meet.test/x")
	if code, _ := c.get("/admin/calls/1"); code != 403 {
		t.Errorf("creator opened an admin page: %d", code)
	}

	for field, value := range map[string]string{"saw_refresh": "", "views": "100\n200", "cities": "Delhi 80\nMumbai 40", "india": "140"} {
		f := callForm()
		f.Set(field, value)
		admin.refused("/admin/calls/1/record", f)
	}
	admin.mustPost("/admin/calls/1/record", callForm(), "Numbers recorded")
	c.mustGet("/creator", "Checked on a call", "15K", "Winter menu")
	c.mustPost("/briefs/1/request", pitchForm, "Request sent")

	// Login data replaces call data, but keeps its cities if it has none.
	n := numbers("1", 30000, 0)
	n.Audience.Cities = nil
	c.connect(n)
	c.mustGet("/creator", "Verified by login", "30K", "Delhi")

	// Disconnecting removes the login numbers and falls back to the call.
	c.mustPost("/connect/instagram/remove", nil, "Account disconnected", "Checked on a call")
}

func TestDataDeletion(t *testing.T) {
	s := newSite(t)
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	count := func(table string) (n int) { s.scan(&n, "select count(*) from app."+table); return }

	send := func(secret string) (int, string) {
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"algorithm":"HMAC-SHA256","user_id":"app-1"}`))
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(payload))
		return s.visitor("meta").post("/meta/delete", url.Values{"signed_request": {base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) + "." + payload}})
	}
	if code, _ := send("guess"); code != 400 || count("accounts") != 1 {
		t.Fatalf("forged deletion: %d", code)
	}
	code, body := send("secret")
	if code != 200 || count("accounts") != 0 || count("snapshots") != 0 {
		t.Fatalf("deletion: %d %s", code, body)
	}
	at := regexp.MustCompile(`/meta/deleted/\w+`).FindString(body)
	s.visitor("anyone").mustGet(at, "Your Instagram data is deleted")

	c.refused("/account/delete", url.Values{"confirm": {"delete"}})
	c.mustPost("/account/delete", url.Values{"confirm": {"DELETE"}}, "Log in")
	if count("users") != 0 || count("creators") != 0 || count("sessions") != 0 {
		t.Error("account data was left behind")
	}
}

func TestDoors(t *testing.T) {
	s := newSite(t)
	guest := s.visitor("guest")
	guest.mustGet("/", "matched on real audience numbers", ">79<")
	guest.mustGet("/creator", "Log in or join")
	guest.mustGet("/healthz", "ok")
	if code, _ := guest.get("/nothing-here"); code != 404 {
		t.Errorf("unknown page: %d", code)
	}

	// Another website cannot post a form on someone's behalf.
	c := s.creator("Meher", numbers("1", 41000, 60), "Food")
	req, _ := http.NewRequest("POST", s.url+"/connect/instagram/remove", nil)
	req.Header.Set("Origin", "https://evil.test")
	if code, _ := c.read(c.http.Do(req)); code != 403 {
		t.Errorf("cross-site post: %d", code)
	}
	// A login reply with the wrong state is refused.
	if code, _ := c.get("/connect/instagram/done?code=x&state=guess"); code != 422 {
		t.Errorf("wrong state: %d", code)
	}
	// One Instagram account cannot back two profiles.
	d := s.login("copy@test.in", "creator")
	d.mustPost("/creator/profile", url.Values{"name": {"Copy"}, "city": {"Delhi"}, "niche": {"Food"}, "language": {"Hindi"}})
	resp, err := d.http.Get(s.url + "/connect/instagram")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	to, _ := url.Parse(resp.Header.Get("Location"))
	if code, body := d.get("/connect/instagram/done?code=x&state=" + to.Query().Get("state")); code != 422 || !strings.Contains(body, "already connected") {
		t.Errorf("shared account: %d", code)
	}
	// A profile that is not listed is private.
	var slug string
	s.scan(&slug, `select slug from app.creators where display_name = 'Copy'`)
	if code, _ := guest.get("/c/" + slug); code != 404 {
		t.Errorf("hidden media kit: %d", code)
	}
	// Roles are fixed and codes cannot be guessed forever.
	c.mustPost("/start", url.Values{"role": {"brand"}})
	var role string
	s.scan(&role, `select role from app.users where email = 'meher@test.in'`)
	if role != "creator" {
		t.Error("role changed")
	}
	guest.mustPost("/login", url.Values{"email": {"meher@test.in"}})
	for range 7 { // logging in above was the first of 8 tries
		guest.refused("/login/code", url.Values{"email": {"meher@test.in"}, "code": {"000000x"}}, "wrong or has expired")
	}
	guest.refused("/login/code", url.Values{"email": {"meher@test.in"}, "code": {"000000"}}, "Too many wrong codes")
}

func TestDailySync(t *testing.T) {
	s := newSite(t)
	s.creator("Meher", numbers("1", 41000, 60), "Food")
	ctx, views := context.Background(), 0
	latest := func() int {
		s.scan(&views, `select median_views from app.current_snapshots`)
		return views
	}
	s.ig.stats = numbers("1", 50000, 60)
	s.app.syncDue(ctx, 5)
	if latest() != 41000 {
		t.Error("synced before a day had passed")
	}
	s.app.db.Exec(`update app.accounts set last_attempt_at = now() - interval '25 hours'`)
	s.app.syncDue(ctx, 5)
	if latest() != 50000 {
		t.Error("not synced after a day")
	}
	// A dead login is reported to the creator and the last numbers stay.
	s.ig.err = social.ErrLoginExpired
	s.app.db.Exec(`update app.accounts set last_attempt_at = now() - interval '25 hours'`)
	s.app.syncDue(ctx, 5)
	var problem string
	s.scan(&problem, `select problem from app.accounts`)
	if latest() != 50000 || !strings.Contains(problem, "Connect the account again") {
		t.Errorf("after a dead login: %d %q", views, problem)
	}
}

func TestSmallRules(t *testing.T) {
	for in, want := range map[string]bool{"27AAPFU0939F1ZV": true, "27AAPFU0939F1ZW": false, "27AAPFU0939F1Z": false, "": false} {
		if validGSTIN(in) != want {
			t.Errorf("validGSTIN(%q) = %v", in, !want)
		}
	}
	for in, want := range map[int]string{0: "₹0", 800: "₹800", 8000: "₹8,000", 125000: "₹1,25,000", 12345678: "₹1,23,45,678"} {
		if got := rupees(in); got != want {
			t.Errorf("rupees(%d) = %s", in, got)
		}
	}
	if got := makeSlug("Méher  Eats!", 7); got != "m-her-eats-7" {
		t.Errorf("slug %q", got)
	}
	if got := makeSlug("मेहर", 7); got != "7" {
		t.Errorf("slug %q", got)
	}
	for _, c := range []struct {
		site, email string
		want        bool
	}{{"https://www.chai.in", "me@chai.in", true}, {"https://chai.in", "me@gmail.com", false}, {"https://evilchai.in", "me@chai.in", false}, {"", "me@chai.in", false}} {
		if (Brand{Website: c.site, Email: c.email}).EmailMatchesSite() != c.want {
			t.Errorf("%v", c)
		}
	}
	ok := Config{BaseURL: "https://x.in", DatabaseURL: "x", SupabaseURL: "s", SupabaseKey: "k"}
	if ok.Check() != nil {
		t.Error("good config refused")
	}
	for name, c := range map[string]Config{
		"dev login in public": {BaseURL: "https://x.in", DatabaseURL: "x", DevLogin: true},
		"no https":            {BaseURL: "http://x.in", DatabaseURL: "x", SupabaseURL: "s", SupabaseKey: "k"},
		"no login method":     {BaseURL: "http://localhost:1", DatabaseURL: "x"},
	} {
		if c.Check() == nil {
			t.Errorf("%s was allowed", name)
		}
	}
}
