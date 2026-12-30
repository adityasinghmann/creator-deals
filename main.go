// Creator Deals matches content creators with brands and tracks their deals.
//
//	creator-deals          run the website and the daily stats sync
//	creator-deals migrate  update the database and exit
//	creator-deals seed     add demo accounts (local development only)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/adityasinghmann/creator-deals/internal/app"
)

func main() {
	if err := run(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := app.LoadConfig()
	if err != nil {
		return err
	}
	a, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()

	switch cmd := append(os.Args[1:], "serve")[0]; cmd {
	case "migrate":
		slog.Info("database is up to date")
		return nil
	case "seed":
		return a.Seed(ctx)
	case "serve":
	default:
		return fmt.Errorf("unknown command %q: use serve, migrate or seed", cmd)
	}

	go a.SyncLoop(ctx)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second, // connecting an account fetches stats
		IdleTimeout:       2 * time.Minute,
	}
	go func() {
		<-ctx.Done()
		end, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		srv.Shutdown(end)
	}()
	slog.Info("running", "address", cfg.BaseURL)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
