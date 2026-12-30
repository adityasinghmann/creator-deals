package app

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

type Config struct {
	Port        string
	BaseURL     string
	DatabaseURL string
	TokenKey    string
	AdminEmails []string
	TrustProxy  bool
	Contact     string

	// DevLogin prints login codes to the terminal instead of emailing them.
	DevLogin    bool
	SupabaseURL string
	SupabaseKey string

	InstagramID, InstagramSecret    string
	InstagramVersion, InstagramTime string
	GoogleID, GoogleSecret          string
}

// LoadConfig reads the environment, then fills gaps from a .env file.
func LoadConfig() (Config, error) {
	loadDotEnv(".env")
	get := func(k, fallback string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		return fallback
	}
	c := Config{
		Port:             get("PORT", "8080"),
		DatabaseURL:      get("DATABASE_URL", ""),
		TokenKey:         get("TOKEN_KEY", ""),
		TrustProxy:       get("TRUST_PROXY", "") == "true",
		Contact:          get("CONTACT_EMAIL", ""),
		DevLogin:         get("DEV_LOGIN", "") == "true",
		SupabaseURL:      strings.TrimRight(get("SUPABASE_URL", ""), "/"),
		SupabaseKey:      get("SUPABASE_KEY", ""),
		InstagramID:      get("INSTAGRAM_APP_ID", ""),
		InstagramSecret:  get("INSTAGRAM_APP_SECRET", ""),
		InstagramVersion: get("INSTAGRAM_API_VERSION", "v25.0"),
		InstagramTime:    get("INSTAGRAM_TIMEFRAME", "this_month"),
		GoogleID:         get("GOOGLE_CLIENT_ID", ""),
		GoogleSecret:     get("GOOGLE_CLIENT_SECRET", ""),
	}
	c.BaseURL = strings.TrimRight(get("BASE_URL", "http://localhost:"+c.Port), "/")
	for _, e := range strings.Split(get("ADMIN_EMAILS", ""), ",") {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			c.AdminEmails = append(c.AdminEmails, e)
		}
	}
	return c, c.Check()
}

// Check stops the app from starting with an unsafe or incomplete setup.
func (c Config) Check() error {
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("BASE_URL %q is not a full address", c.BaseURL)
	}
	switch {
	case c.DatabaseURL == "":
		return errors.New("DATABASE_URL is missing: copy .env.example to .env and fill it in")
	case c.DevLogin && !c.Local():
		return errors.New("DEV_LOGIN only works on localhost: remove it and set SUPABASE_URL and SUPABASE_KEY")
	case !c.DevLogin && (c.SupabaseURL == "" || c.SupabaseKey == ""):
		return errors.New("login needs SUPABASE_URL and SUPABASE_KEY, or DEV_LOGIN=true on your own computer")
	case !c.Local() && u.Scheme != "https":
		return errors.New("BASE_URL must use https outside localhost")
	}
	return nil
}

func (c Config) Local() bool {
	u, _ := url.Parse(c.BaseURL)
	return u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
}

func (c Config) Secure() bool { return strings.HasPrefix(c.BaseURL, "https://") }

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		line := strings.TrimSpace(s.Text())
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
}
