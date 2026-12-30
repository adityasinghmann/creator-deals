package app

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/adityasinghmann/creator-deals/internal/match"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static
var staticFiles embed.FS

var (
	Niches    = []string{"Food", "Fashion", "Beauty", "Fitness", "Travel", "Tech", "Finance", "Education", "Parenting", "Comedy", "Gaming", "Lifestyle"}
	Languages = []string{"Hindi", "English", "Bengali", "Bhojpuri", "Gujarati", "Kannada", "Malayalam", "Marathi", "Odia", "Punjabi", "Tamil", "Telugu", "Urdu"}
	Ages      = []string{"13-17", "18-24", "25-34", "35-44", "45-54", "55-64", "65+"}
	Platforms = []string{"instagram", "youtube"}
)

var ist = time.FixedZone("IST", 5*3600+1800)

// Messages shown after an action. Only these can appear, so a crafted link
// cannot put words on the page.
var notices = map[string]string{
	"saved":        "Changes saved.",
	"connected":    "Account connected. Your verified numbers are below.",
	"disconnected": "Account disconnected. Its login and numbers are deleted.",
	"synced":       "Numbers updated.",
	"call":         "Call requested. We will send a time and a link here.",
	"called":       "Call cancelled.",
	"sent":         "Request sent. The brand has 7 days to answer.",
	"invited":      "Invite sent.",
	"accepted":     "Accepted. You can chat below.",
	"declined":     "Declined.",
	"kept":         "Saved for later.",
	"published":    "Brief published. Matching creators can see it now.",
	"closed":       "Brief closed.",
	"reopened":     "Brief open again.",
	"updated":      "Deal updated.",
	"reviewed":     "Review saved.",
	"reported":     "Report sent. An admin will look at it and answer here.",
	"recorded":     "Numbers recorded and creator marked as checked.",
}

type handler func(http.ResponseWriter, *http.Request, *User) error

// userError is a problem the person can fix. Its text is shown to them.
type userError struct {
	status int
	msg    string
}

func (e userError) Error() string { return e.msg }

func bad(format string, args ...any) error {
	return userError{http.StatusUnprocessableEntity, fmt.Sprintf(format, args...)}
}

var (
	errNotFound  = userError{http.StatusNotFound, "This page does not exist, or you do not have access to it."}
	errForbidden = userError{http.StatusForbidden, "Your account type cannot do this."}
)

// Handler wires up every page.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	// role "" is public, "any" is any logged-in person.
	on := func(pattern, role string, h handler) { mux.Handle(pattern, a.wrap(role, h)) }

	on("GET /{$}", "", a.home)
	on("GET /login", "", a.loginPage)
	on("POST /login", "", a.loginSend)
	on("POST /login/code", "", a.loginCheck)
	on("POST /logout", "", a.logout)
	on("GET /privacy", "", a.static("privacy"))
	on("GET /c/{slug}", "", a.mediaKit)
	on("GET /start", "any", a.startPage)
	on("POST /start", "any", a.startSave)
	on("POST /account/delete", "any", a.deleteAccount)

	on("GET /creator", "creator", a.creatorHome)
	on("GET /creator/profile", "creator", a.creatorProfile)
	on("POST /creator/profile", "creator", a.creatorProfileSave)
	on("GET /connect/{platform}", "creator", a.connect)
	on("GET /connect/{platform}/done", "creator", a.connectDone)
	on("POST /connect/{platform}/sync", "creator", a.syncNow)
	on("POST /connect/{platform}/remove", "creator", a.disconnect)
	on("GET /creator/call", "creator", a.callPage)
	on("POST /creator/call", "creator", a.callRequest)
	on("POST /creator/call/{id}/cancel", "creator", a.callCancel)
	on("GET /briefs", "creator", a.briefSearch)
	on("GET /briefs/{id}", "creator", a.briefView)
	on("POST /briefs/{id}/save", "creator", a.briefSave)
	on("POST /briefs/{id}/request", "creator", a.pitch)

	on("GET /brand", "brand", a.brandHome)
	on("GET /brand/profile", "brand", a.brandProfile)
	on("POST /brand/profile", "brand", a.brandProfileSave)
	on("GET /brand/briefs/new", "brand", a.briefForm)
	on("POST /brand/briefs", "brand", a.briefCreate)
	on("GET /brand/briefs/{id}", "brand", a.briefManage)
	on("POST /brand/briefs/{id}/status", "brand", a.briefStatus)
	on("GET /creators", "brand", a.creatorSearch)
	on("POST /brand/briefs/{id}/invite", "brand", a.invite)

	on("GET /requests/{id}", "any", a.requestView)
	on("POST /requests/{id}/answer", "any", a.requestAnswer)
	on("GET /requests/{id}/messages", "any", a.messagesJSON)
	on("POST /requests/{id}/messages", "any", a.messageSend)
	on("POST /requests/{id}/deal", "any", a.dealStep)
	on("POST /requests/{id}/review", "any", a.reviewSave)
	on("POST /requests/{id}/report", "any", a.reportSave)

	on("GET /admin", "admin", a.adminHome)
	on("POST /admin/brands/{id}", "admin", a.adminBrand)
	on("POST /admin/reports/{id}", "admin", a.adminReport)
	on("GET /admin/calls/{id}", "admin", a.adminCall)
	on("POST /admin/calls/{id}/schedule", "admin", a.adminCallSchedule)
	on("POST /admin/calls/{id}/record", "admin", a.adminCallRecord)

	mux.HandleFunc("POST /meta/deauthorize", a.metaDeauthorize)
	mux.HandleFunc("POST /meta/delete", a.metaDelete)
	on("GET /meta/deleted/{code}", "", a.metaDeleted)

	static, _ := fs.Sub(staticFiles, "static")
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		files.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	on("/", "", func(http.ResponseWriter, *http.Request, *User) error { return errNotFound })

	// Rejects form posts that come from another website.
	return securityHeaders(http.NewCrossOriginProtection().Handler(mux))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; font-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
		next.ServeHTTP(w, r)
	})
}

// checkInput refuses text the database cannot store, once for every page.
func checkInput(r *http.Request) error {
	var tooBig *http.MaxBytesError
	if err := r.ParseForm(); errors.As(err, &tooBig) {
		return userError{http.StatusRequestEntityTooLarge, "That is too much text to send at once."}
	} else if err != nil {
		return userError{http.StatusBadRequest, "The form could not be read. Go back and try again."}
	}
	ok := func(s string) bool { return utf8.ValidString(s) && !strings.Contains(s, "\x00") }
	good := ok(r.URL.Path)
	for _, values := range r.Form {
		for _, v := range values {
			good = good && ok(v)
		}
	}
	if !good {
		return userError{http.StatusBadRequest, "The text has characters that cannot be read. Type it again instead of pasting."}
	}
	return nil
}

func (a *App) wrap(role string, h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, err := a.currentUser(r)
		if err == nil {
			err = checkInput(r)
		}
		if err == nil {
			switch {
			case role == "":
				err = h(w, r, u)
			case u == nil:
				err = redirect(w, r, "/login")
			case u.Role == "" && r.URL.Path != "/start" && r.URL.Path != "/account/delete":
				err = redirect(w, r, "/start")
			case role != "any" && u.Role != role:
				err = errForbidden
			default:
				err = h(w, r, u)
			}
		}
		if err != nil {
			a.showError(w, r, u, err)
		}
	})
}

func (a *App) showError(w http.ResponseWriter, r *http.Request, u *User, err error) {
	ue := userError{http.StatusInternalServerError, "Something broke on our side and nothing was saved. Try again in a minute."}
	if !errors.As(err, &ue) {
		slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	back := "/"
	// Send people back to the form they came from, never to another site.
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host && ref.Path != "" {
		back = ref.RequestURI()
	}
	w.WriteHeader(ue.status)
	if err := a.render(w, r, u, "error", map[string]any{"Message": ue.msg, "Back": back}); err != nil {
		slog.Error("error page failed", "error", err)
	}
}

func (a *App) render(w http.ResponseWriter, r *http.Request, u *User, name string, data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	data["User"] = u
	data["Path"] = r.URL.Path
	data["Notice"] = notices[r.URL.Query().Get("ok")]
	data["Contact"] = a.cfg.Contact
	page, ok := a.pages[name]
	if !ok {
		return fmt.Errorf("no page called %s", name)
	}
	var buf bytes.Buffer // so a template error never sends half a page
	if err := page.ExecuteTemplate(&buf, "layout", data); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if u != nil {
		w.Header().Set("Cache-Control", "no-store")
	}
	_, err := buf.WriteTo(w)
	return err
}

func (a *App) static(name string) handler {
	return func(w http.ResponseWriter, r *http.Request, u *User) error { return a.render(w, r, u, name, nil) }
}

func (a *App) home(w http.ResponseWriter, r *http.Request, u *User) error {
	if u == nil {
		return a.render(w, r, u, "home", map[string]any{"Demo": demoResult()})
	}
	switch u.Role {
	case "":
		return redirect(w, r, "/start")
	case "admin":
		return redirect(w, r, "/admin")
	}
	return redirect(w, r, "/"+u.Role)
}

func demoResult() match.Result {
	return match.Score(
		match.Creator{Niches: []string{"Food"}, Languages: []string{"Hindi"}, MedianViews: 15000, EngagementPct: 2.8,
			Audience: match.Audience{Cities: map[string]float64{"delhi": 40}}},
		match.Brief{Region: "delhi-ncr", MinLocalPct: 50, MinViews: 20000, Niches: []string{"Food"}, Languages: []string{"Hindi"}})
}

func redirect(w http.ResponseWriter, r *http.Request, to string) error {
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

func parsePages() (map[string]*template.Template, error) {
	funcs := template.FuncMap{
		"short":    match.Short,
		"rupees":   rupees,
		"region":   match.RegionName,
		"title":    titleCase,
		"platform": platformName,
		"has":      func(list []string, v string) bool { return slices.Contains(list, v) },
		"join":     func(l []string) string { return strings.Join(l, ", ") },
		"day":      func(t time.Time) string { return t.In(ist).Format("2 Jan 2006") },
		"clock":    func(t time.Time) string { return t.In(ist).Format("2 Jan, 3:04 pm") },
		"pct":      func(f float64) string { return strings.TrimSuffix(strconv.FormatFloat(f, 'f', 1, 64), ".0") + "%" },
		"niches":   func() []string { return Niches },
		"langs":    func() []string { return Languages },
		"ages":     func() []string { return Ages },
		"regions":  func() []match.Region { return match.Regions },
		"round":    func(f float64) int { return int(f + 0.5) },
	}
	files, err := fs.Glob(templateFiles, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, f := range files {
		name := strings.TrimSuffix(path.Base(f), ".html")
		if name == "layout" || name == "parts" {
			continue
		}
		t, err := template.New(name).Funcs(funcs).ParseFS(templateFiles, "templates/layout.html", "templates/parts.html", f)
		if err != nil {
			return nil, err
		}
		pages[name] = t
	}
	return pages, nil
}

func platformName(p string) string {
	if p == "youtube" {
		return "YouTube"
	}
	return "Instagram"
}

// rupees groups digits the Indian way: 1,25,000.
func rupees(n int) string {
	s := strconv.Itoa(n)
	if len(s) > 3 {
		head, tail := s[:len(s)-3], s[len(s)-3:]
		for len(head) > 2 {
			tail = head[len(head)-2:] + "," + tail
			head = head[:len(head)-2]
		}
		s = head + "," + tail
	}
	return "₹" + s
}

func titleCase(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

// Form helpers. Each error names the field and says how to fix it.

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, errNotFound
	}
	return id, nil
}

func pathPlatform(r *http.Request) (string, error) {
	p := r.PathValue("platform")
	if !slices.Contains(Platforms, p) {
		return "", errNotFound
	}
	return p, nil
}

func formText(r *http.Request, field, label string, min, max int) (string, error) {
	v := strings.TrimSpace(strings.ReplaceAll(r.FormValue(field), "\r\n", "\n"))
	n := len([]rune(v))
	if n < min && min == 1 {
		return "", bad("%s is empty. Fill it in.", label)
	}
	if n < min {
		return "", bad("%s needs at least %d characters.", label, min)
	}
	if n > max {
		return "", bad("%s can be at most %d characters. Yours is %d.", label, max, n)
	}
	return v, nil
}

func formInt(r *http.Request, field, label string, min, max int) (int, error) {
	v := strings.NewReplacer(",", "", " ", "", "₹", "").Replace(r.FormValue(field))
	if v == "" {
		v = "0"
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, bad("%s must be a whole number.", label)
	}
	if n < min || n > max {
		return 0, bad("%s must be between %d and %d.", label, min, max)
	}
	return n, nil
}

// formPicks keeps only known options.
func formPicks(r *http.Request, field string, known []string) []string {
	r.ParseForm()
	out := []string{}
	for _, k := range known {
		if slices.Contains(r.Form[field], k) {
			out = append(out, k)
		}
	}
	return out
}

func formLink(r *http.Request, field, label string, required bool) (string, error) {
	v := strings.TrimSpace(r.FormValue(field))
	if v == "" && !required {
		return "", nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(v) > 500 {
		return "", bad("%s must be a full link that starts with https://", label)
	}
	return v, nil
}

func oneOf(v, label string, options ...string) (string, error) {
	if !slices.Contains(options, v) {
		return "", bad("Choose %s from the list.", label)
	}
	return v, nil
}
