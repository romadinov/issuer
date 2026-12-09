// issuer: an issue and backlog tracker for people and their Claude Codes.
// Web UI, REST API and MCP server in one Go service on MesangeBleue.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ideahelix/issuer/internal/auth"
	"github.com/ideahelix/issuer/internal/server"
	"github.com/ideahelix/issuer/internal/store"
)

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func list(k, def string) []string {
	var out []string
	for _, s := range strings.Split(env(k, def), ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	baseURL := strings.TrimRight(env("BASE_URL", "http://localhost:8080"), "/")
	dbURL := env("POSTGRES_URL", env("DATABASE_URL", ""))
	if dbURL == "" {
		return errors.New("POSTGRES_URL is required")
	}

	st, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	// Aurora on MB may be resuming from pause; retry for a while.
	for i := 0; ; i++ {
		if err = st.Migrate(ctx); err == nil {
			break
		}
		if i == 12 {
			return err
		}
		slog.Warn("migrate failed, retrying", "err", err)
		time.Sleep(5 * time.Second)
	}

	codec, err := auth.NewSessionCodec(os.Getenv("SESSION_KEY"))
	if err != nil {
		return err
	}
	secure := strings.HasPrefix(baseURL, "https://")
	domains := list("ALLOWED_DOMAINS", "ideahelix.com")

	cfg := server.Config{BaseURL: baseURL, AllowedDomains: domains, AdminEmails: list("ADMIN_EMAILS", ""), Secure: secure}
	var srv *server.Server
	onSignIn := func(ctx context.Context, email, name string) error { return srv.OnSignIn(ctx, email, name) }
	var signIn server.SignIn
	if dev := env("DEV_LOGIN", ""); dev != "" {
		// Local development only: sign everyone in as DEV_LOGIN, no Auth0.
		signIn, err = auth.NewDevHandler(baseURL, dev, codec, onSignIn)
	} else {
		signIn, err = auth.NewOIDCHandler(ctx, auth.OIDCOptions{
			Domain: os.Getenv("AUTH0_DOMAIN"), ClientID: os.Getenv("OIDC_CLIENT_ID"),
			ClientSecret: os.Getenv("OIDC_CLIENT_SECRET"), BaseURL: baseURL, AllowedDomains: domains,
			Codec: codec, Secure: secure, OnSignIn: onSignIn, Connection: os.Getenv("OIDC_CONNECTION"),
		})
	}
	if err != nil {
		return err
	}
	srv = server.New(cfg, st, codec, signIn)

	go func() { // housekeeping: expired tokens and codes
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			if err := st.Cleanup(ctx); err != nil {
				slog.Warn("cleanup", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	hs := &http.Server{Addr: ":" + env("PORT", "8080"), Handler: srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sh)
	}()
	slog.Info("issuer listening", "addr", hs.Addr, "base_url", baseURL)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
