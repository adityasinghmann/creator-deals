// Package app is the website: pages, database access and the daily sync.
package app

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"slices"
	"time"

	_ "github.com/lib/pq"

	"github.com/adityasinghmann/creator-deals/internal/crypt"
	"github.com/adityasinghmann/creator-deals/internal/social"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type App struct {
	cfg       Config
	db        *sql.DB
	box       *crypt.Box
	otp       codeSender
	platforms map[string]social.Platform
	instagram *social.Instagram
	pages     map[string]*template.Template
	limits    *limiter
}

func New(ctx context.Context, cfg Config) (*App, error) {
	box, err := crypt.New(cfg.TokenKey)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		return nil, errors.New("DATABASE_URL could not be read")
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("database: %w", err)
	}
	pages, err := parsePages()
	if err != nil {
		db.Close()
		return nil, err
	}
	ig := social.NewInstagram(cfg.InstagramID, cfg.InstagramSecret, cfg.InstagramVersion, cfg.InstagramTime)
	a := &App{
		cfg: cfg, db: db, box: box, instagram: ig, pages: pages, limits: newLimiter(),
		platforms: map[string]social.Platform{
			"instagram": ig,
			"youtube":   social.NewYouTube(cfg.GoogleID, cfg.GoogleSecret),
		},
	}
	if cfg.DevLogin {
		a.otp = newTerminalCodes()
	} else {
		a.otp = &supabaseCodes{url: cfg.SupabaseURL, key: cfg.SupabaseKey}
	}
	return a, nil
}

func (a *App) Close() { a.db.Close() }

// migrate runs each SQL file once, in name order. The lock stops two copies of
// the app from migrating at the same time.
func migrate(ctx context.Context, db *sql.DB) error {
	files, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return err
	}
	slices.Sort(files)
	return inTx(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			select pg_advisory_xact_lock(7261001);
			create schema if not exists app;
			create table if not exists app.migrations (name text primary key, ran_at timestamptz not null default now())`)
		if err != nil {
			return err
		}
		for _, f := range files {
			var done bool
			if err := tx.QueryRowContext(ctx, `select exists (select 1 from app.migrations where name = $1)`, f).Scan(&done); err != nil {
				return err
			}
			if done {
				continue
			}
			body, err := migrationFiles.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(body)); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			if _, err := tx.ExecContext(ctx, `insert into app.migrations (name) values ($1)`, f); err != nil {
				return err
			}
			slog.Info("migrated", "file", f)
		}
		return nil
	})
}

func inTx(ctx context.Context, db *sql.DB, f func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}
