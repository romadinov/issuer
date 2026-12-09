package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type OIDCOptions struct {
	Domain         string // e.g. "dev-mk823vz2bea7czw2.us.auth0.com"
	ClientID       string
	ClientSecret   string
	BaseURL        string // https://issuer.mb.mesangebleue.io
	AllowedDomains []string
	Codec          *SessionCodec
	Secure         bool
	// Connection, when set (OIDC_CONNECTION, e.g. "google-oauth2"), skips
	// Auth0's chooser and goes straight to that identity provider.
	Connection string
	// OnSignIn records the user (and may refuse them).
	OnSignIn func(ctx context.Context, email, name string) error
}

// OIDCHandler serves GET /login, GET /callback and POST /logout.
type OIDCHandler struct {
	opts     OIDCOptions
	verifier *oidc.IDTokenVerifier
	oauth    *oauth2.Config
}

func NewOIDCHandler(ctx context.Context, opts OIDCOptions) (*OIDCHandler, error) {
	if opts.Domain == "" || opts.ClientID == "" || opts.ClientSecret == "" {
		return nil, errors.New("OIDC: AUTH0_DOMAIN, OIDC_CLIENT_ID and OIDC_CLIENT_SECRET are required")
	}
	provider, err := oidc.NewProvider(ctx, "https://"+opts.Domain+"/")
	if err != nil {
		return nil, fmt.Errorf("oidc discover: %w", err)
	}
	return &OIDCHandler{
		opts:     opts,
		verifier: provider.Verifier(&oidc.Config{ClientID: opts.ClientID}),
		oauth: &oauth2.Config{
			ClientID:     opts.ClientID,
			ClientSecret: opts.ClientSecret,
			RedirectURL:  strings.TrimRight(opts.BaseURL, "/") + "/callback",
			Endpoint:     provider.Endpoint(),
			Scopes:       []string{oidc.ScopeOpenID, "email", "profile"},
		},
	}, nil
}

type oidcState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	ReturnTo string `json:"r"`
}

func (h *OIDCHandler) Login(w http.ResponseWriter, r *http.Request) {
	st := oidcState{State: randomToken(16), Nonce: randomToken(16), ReturnTo: SafeReturnTo(r.URL.Query().Get("returnTo"))}
	val, err := h.opts.Codec.Seal("oidc", st)
	if err != nil {
		http.Error(w, "state failed", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "iss_oidc", Value: val, Path: "/", HttpOnly: true,
		Secure: h.opts.Secure, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	params := []oauth2.AuthCodeOption{oidc.Nonce(st.Nonce)}
	if h.opts.Connection != "" {
		params = append(params, oauth2.SetAuthURLParam("connection", h.opts.Connection))
	}
	http.Redirect(w, r, h.oauth.AuthCodeURL(st.State, params...), http.StatusFound)
}

func (h *OIDCHandler) Callback(w http.ResponseWriter, r *http.Request) {
	ck, err := r.Cookie("iss_oidc")
	if err != nil {
		http.Error(w, "missing sign-in state; start again at /login", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "iss_oidc", Value: "", Path: "/", MaxAge: -1})
	var st oidcState
	if err := h.opts.Codec.Open("oidc", ck.Value, &st); err != nil || r.URL.Query().Get("state") != st.State {
		http.Error(w, "sign-in state mismatch; start again at /login", http.StatusBadRequest)
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		http.Error(w, "sign-in failed: "+e+": "+r.URL.Query().Get("error_description"), http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	tok, err := h.oauth.Exchange(ctx, r.URL.Query().Get("code"))
	if err != nil {
		http.Error(w, "token exchange failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := h.verifier.Verify(ctx, raw)
	if err != nil {
		http.Error(w, "id_token verify failed", http.StatusUnauthorized)
		return
	}
	if idt.Nonce != st.Nonce {
		http.Error(w, "nonce mismatch", http.StatusBadRequest)
		return
	}
	var claims struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
		Name     string `json:"name"`
		Sub      string `json:"sub"`
	}
	if err := idt.Claims(&claims); err != nil {
		http.Error(w, "claims decode failed", http.StatusInternalServerError)
		return
	}
	claims.Email = strings.ToLower(strings.TrimSpace(claims.Email))
	if claims.Email == "" || !claims.Verified {
		http.Error(w, "a verified email is required", http.StatusForbidden)
		return
	}
	if !EmailAllowed(claims.Email, h.opts.AllowedDomains) {
		http.Error(w, "this tracker is for "+strings.Join(h.opts.AllowedDomains, ", ")+" accounts", http.StatusForbidden)
		return
	}
	if h.opts.OnSignIn != nil {
		if err := h.opts.OnSignIn(ctx, claims.Email, claims.Name); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
	}
	sess := SessionValue{Email: claims.Email, Name: claims.Name, Sub: claims.Sub, CSRF: randomToken(16),
		IssuedAt: time.Now(), ExpiresAt: time.Now().Add(sessionMaxAge)}
	if err := writeSession(w, h.opts.Codec, sess, h.opts.Secure); err != nil {
		http.Error(w, "session failed", http.StatusInternalServerError)
		return
	}
	slog.Info("login", "email", claims.Email)
	http.Redirect(w, r, SafeReturnTo(st.ReturnTo), http.StatusFound)
}

// Logout clears the session and signs out of Auth0 too.
func (h *OIDCHandler) Logout(w http.ResponseWriter, r *http.Request) {
	ClearCookie(w)
	u := url.URL{Scheme: "https", Host: h.opts.Domain, Path: "/v2/logout"}
	q := u.Query()
	q.Set("client_id", h.opts.ClientID)
	q.Set("returnTo", strings.TrimRight(h.opts.BaseURL, "/")+"/")
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func EmailAllowed(email string, domains []string) bool {
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return false
	}
	d := email[at+1:]
	for _, a := range domains {
		if strings.EqualFold(strings.TrimSpace(a), d) {
			return true
		}
	}
	return false
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
