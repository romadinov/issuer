// Package server wires issuer's three front doors (web UI, REST API, MCP)
// to the store, plus the OAuth endpoints MCP clients sign in through.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/ideahelix/issuer/cli"
	"github.com/ideahelix/issuer/internal/auth"
	"github.com/ideahelix/issuer/internal/store"
)

type Config struct {
	BaseURL        string // public URL, no trailing slash
	AllowedDomains []string
	AdminEmails    []string
	Secure         bool
}

type Server struct {
	cfg   Config
	st    *store.Store
	codec *auth.SessionCodec
	oidc  SignIn
}

// SignIn is the browser sign-in: Auth0 in production, a fixed user in local
// development.
type SignIn interface {
	Login(http.ResponseWriter, *http.Request)
	Callback(http.ResponseWriter, *http.Request)
	Logout(http.ResponseWriter, *http.Request)
}

func New(cfg Config, st *store.Store, codec *auth.SessionCodec, oidc SignIn) *Server {
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &Server{cfg: cfg, st: st, codec: codec, oidc: oidc}
}

func (s *Server) isAdmin(email string) bool {
	for _, a := range s.cfg.AdminEmails {
		if strings.EqualFold(strings.TrimSpace(a), email) {
			return true
		}
	}
	return false
}

// OnSignIn records the user at every browser sign-in.
func (s *Server) OnSignIn(ctx context.Context, email, name string) error {
	return s.st.TouchUser(ctx, email, name, s.isAdmin(email))
}

// defaultCLIURL is the server URL baked into cli/issuer; the published copy
// gets this server's BASE_URL instead.
const defaultCLIURL = "https://issuer.mb.mesangebleue.io"

func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RealIP, middleware.Recoverer, securityHeaders)
	r.Use(middleware.Timeout(60 * time.Second))

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	r.Get("/static/*", staticHandler())
	// The CLI and its installer are public: they hold no data or secrets, and
	// `curl … | sh` must work before the user has signed in.
	r.Get("/install.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Write([]byte(strings.ReplaceAll(cli.Installer, "__BASE_URL__", s.cfg.BaseURL)))
	})
	r.Get("/cli/issuer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="issuer"`)
		w.Write(bytes.ReplaceAll(cli.Script, []byte(defaultCLIURL), []byte(s.cfg.BaseURL)))
	})

	r.Get("/skill/SKILL.md", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Write(bytes.ReplaceAll(cli.Skill, []byte(defaultCLIURL), []byte(s.cfg.BaseURL)))
	})

	// Browser sign-in (Auth0).
	r.Get("/login", s.oidc.Login)
	r.Get("/callback", s.oidc.Callback)
	r.Post("/logout", s.oidc.Logout)

	// OAuth 2.1 for MCP clients (Claude Code).
	s.oauthRoutes(r)

	// MCP: bearer tokens only (OAuth access tokens or personal tokens).
	r.Handle("/mcp", s.requireBearer(s.mcpHandler()))

	// REST API: bearer token, or browser session + CSRF header.
	r.Route("/api/v1", s.apiRoutes)

	// Web UI.
	r.Group(func(r chi.Router) {
		r.Use(s.requireSession)
		s.uiRoutes(r)
	})
	return r
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: data:; style-src 'self'; script-src 'self'; form-action 'self' http://localhost:* http://127.0.0.1:* https:; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// requireSession: browser pages. No session → /login.
func (s *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, ok := auth.SessionFromRequest(w, r, s.codec, s.cfg.Secure)
		if !ok || !auth.EmailAllowed(sess.Email, s.cfg.AllowedDomains) {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/login?returnTo="+urlQueryEscape(r.URL.RequestURI()), http.StatusFound)
				return
			}
			http.Error(w, "sign in required", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.FormValue("csrf") != sess.CSRF {
			http.Error(w, "form expired; go back and reload the page", http.StatusForbidden)
			return
		}
		p := auth.Principal{Email: sess.Email, Name: sess.Name, Kind: "human", Scope: "read write",
			Admin: s.userAdmin(r.Context(), sess.Email), CSRF: sess.CSRF}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

func (s *Server) userAdmin(ctx context.Context, email string) bool {
	if s.isAdmin(email) {
		return true
	}
	u, err := s.st.GetUser(ctx, email)
	return err == nil && u.IsAdmin
}

// principalFromBearer resolves an OAuth access token or a personal token.
func (s *Server) principalFromBearer(r *http.Request) (auth.Principal, bool) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return auth.Principal{}, false
	}
	secret := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	if !strings.HasPrefix(secret, store.PrefixAccess) && !strings.HasPrefix(secret, store.PrefixPAT) {
		return auth.Principal{}, false
	}
	t, err := s.st.LookupToken(r.Context(), secret)
	if err != nil || t.Kind == "refresh" || !auth.EmailAllowed(t.UserEmail, s.cfg.AllowedDomains) {
		return auth.Principal{}, false
	}
	p := auth.Principal{Email: t.UserEmail, Scope: t.Scope, Admin: s.userAdmin(r.Context(), t.UserEmail)}
	if t.Kind == "access" {
		p.Kind, p.Client = "agent", t.ClientName
	} else {
		p.Kind, p.Client = "api", t.Name
	}
	return p, true
}

// requireBearer: MCP. A missing or bad token gets 401 with the
// resource-metadata pointer that starts the client's OAuth flow.
func (s *Server) requireBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.principalFromBearer(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.cfg.BaseURL+
				`/.well-known/oauth-protected-resource/mcp", scope="read write"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token",
				"error_description": "sign in: claude mcp add --transport http issuer " + s.cfg.BaseURL + "/mcp"})
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		slog.Warn("write json", "err", err)
	}
}

func urlQueryEscape(s string) string { return url.QueryEscape(s) }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// actor is the store's view of the caller.
func actor(p auth.Principal) store.Actor {
	return store.Actor{Email: p.Email, Kind: p.Kind, Client: p.Client}
}
