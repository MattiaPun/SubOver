package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/MattiaPun/SubOver/internal/server"
	"github.com/MattiaPun/SubOver/internal/session"
)

var (
	version = "dev"
	commit  = "none"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}

	return fallback
}

func main() {
	showVersion := flag.Bool("v", false, "Print version and exit")
	flag.Parse()

	// Check for version
	if *showVersion {
		fmt.Printf("Version: %s | Commit: %s\n", version, commit)
		os.Exit(0)
	}

	if err := run(); err != nil {
		slog.Error("subover stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	var level slog.Level
	if err := level.UnmarshalText([]byte(env("SUBOVER_LOG_LEVEL", "info"))); err != nil {
		return fmt.Errorf("SUBOVER_LOG_LEVEL: %w", err)
	}

	slog.SetLogLoggerLevel(level)

	base, err := url.Parse(os.Getenv("SUBOVER_UPSTREAM"))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return errors.New("SUBOVER_UPSTREAM must be an http or https URL")
	}

	timeout, err := time.ParseDuration(env("SUBOVER_OWNER_TIMEOUT", "30s"))
	if err != nil || timeout <= 0 {
		return errors.New("SUBOVER_OWNER_TIMEOUT must be a positive duration such as 30s")
	}

	sessions := session.NewManager(timeout, time.Now)
	stateFile := os.Getenv("SUBOVER_STATE_FILE")
	if stateFile != "" {
		if err := sessions.Load(stateFile); err != nil {
			return fmt.Errorf("load state: %w", err)
		}

		// Find an unwritable path now, not at the first change.
		if err := sessions.SaveFile(stateFile, true); err != nil {
			return fmt.Errorf("write state: %w", err)
		}
	}

	handler := server.New(base, sessions, version)
	// No write timeout: it would cut audio streams.
	srv := &http.Server{
		Addr: env("SUBOVER_LISTEN", ":4534"), Handler: handler,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	}

	srv.RegisterOnShutdown(handler.Close)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("subover listening", "address", srv.Addr, "upstream", base.Redacted(), "stateFile", stateFile)

	save := func() {
		if stateFile == "" {
			return
		}

		if err := sessions.SaveFile(stateFile, false); err != nil {
			slog.Error("could not write state file", "error", err)
		}
	}

	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			save()
		case err := <-failed:
			return err
		case <-ctx.Done():
			stop()
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if srv.Shutdown(shutdown) != nil {
				_ = srv.Close() // audio streams can outlast the grace period
			}

			save()
			return nil
		}
	}
}
