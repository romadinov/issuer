package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/ideahelix/issuer/internal/auth"
	"github.com/ideahelix/issuer/internal/store"
)

// issuer is its own OAuth 2.1 authorization server for MCP clients, per
// the MCP authorization spec: Protected Resource Metadata (RFC 9728), AS
// metadata (RFC 8414), PKCE S256, public clients registered by Client ID
// Metadata Document or Dynamic Client Registration (RFC 7591). The person
// signs in with the normal Auth0 web login and approves the client on a
// consent page; tokens are opaque, stored hashed and revocable.

const (
	accessTTL  = time.Hour
	refreshTTL = 30 * 24 * time.Hour
)

func (s *Server) oauthRoutes(r chi.Router) {
	prm := s.protectedResourceMetadata
	r.Get("/.well-known/oauth-protected-resource", prm)
	r.Get("/.well-known/oauth-protected-resource/mcp", prm)
	r.Get("/.well-known/oauth-authorization-server", s.asMetadata)
	r.Get("/.well-known/openid-configuration", s.asMetadata)
	r.Post("/oauth/register", s.register)
	r.Get("/oauth/authorize", s.authorize)
	r.Post("/oauth/authorize", s.authorizeDecision)
	r.Post("/oauth/token", s.token)
	r.Post("/oauth/revoke", s.revoke)
}

func publicCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
}

func (s *Server) protectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	publicCORS(w)
	writeJSON(w, 200, map[string]any{
		"resource":                 s.cfg.BaseURL + "/mcp",
		"authorization_servers":    []string{s.cfg.BaseURL},
		"scopes_supported":         []string{"read", "write"},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "issuer issue tracker",
	})
}

func (s *Server) asMetadata(w http.ResponseWriter, r *http.Request) {
	publicCORS(w)
	writeJSON(w, 200, map[string]any{
		"issuer":                                s.cfg.BaseURL,
		"authorization_endpoint":                s.cfg.BaseURL + "/oauth/authorize",
		"token_endpoint":                        s.cfg.BaseURL + "/oauth/token",
		"registration_endpoint":                 s.cfg.BaseURL + "/oauth/register",
		"revocation_endpoint":                   s.cfg.BaseURL + "/oauth/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"read", "write"},
		"client_id_metadata_document_supported": true,
	})
}

func oauthErr(w http.ResponseWriter, code int, kind, desc string) {
	writeJSON(w, code, map[string]string{"error": kind, "error_description": desc})
}

// validRedirect: https, or http on a loopback host (native apps, RFC 8252).
func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && isLoopback(u.Hostname())
}

func isLoopback(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// redirectMatches compares exactly, except that a loopback redirect may use
// any port (RFC 8252 §7.3): native clients pick a free port at run time.
func redirectMatches(registered []string, got string) bool {
	gu, err := url.Parse(got)
	if err != nil {
		return false
	}
	for _, r := range registered {
		if r == got {
			return true
		}
		ru, err := url.Parse(r)
		if err != nil {
			continue
		}
		if ru.Scheme == "http" && gu.Scheme == "http" && isLoopback(ru.Hostname()) &&
			ru.Hostname() == gu.Hostname() && ru.Path == gu.Path {
			return true
		}
	}
	return false
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	publicCORS(w)
	var req struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		oauthErr(w, 400, "invalid_client_metadata", "body must be JSON")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 10 {
		oauthErr(w, 400, "invalid_redirect_uri", "1 to 10 redirect_uris required")
		return
	}
	for _, u := range req.RedirectURIs {
		if !validRedirect(u) {
			oauthErr(w, 400, "invalid_redirect_uri", "redirect URIs must be https or http://localhost: "+u)
			return
		}
	}
	name := strings.TrimSpace(req.ClientName)
	if name == "" {
		name = "MCP client"
	}
	c := store.Client{ClientID: "iscl_" + uuid.NewString(), ClientName: truncate(name, 80),
		RedirectURIs: req.RedirectURIs, Kind: "dcr"}
	if err := s.st.PutClient(r.Context(), c); err != nil {
		oauthErr(w, 500, "server_error", "could not register")
		return
	}
	writeJSON(w, 201, map[string]any{
		"client_id": c.ClientID, "client_id_issued_at": time.Now().Unix(), "client_name": c.ClientName,
		"redirect_uris": c.RedirectURIs, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
}

// resolveClient finds a registered client, or fetches a Client ID Metadata
// Document when the client_id is an https URL.
func (s *Server) resolveClient(ctx context.Context, id string) (store.Client, error) {
	if !strings.HasPrefix(id, "https://") {
		return s.st.GetClient(ctx, id)
	}
	if c, err := s.st.GetClient(ctx, id); err == nil {
		// Re-fetch so changes to the document apply; fall back to the stored copy.
		if fresh, err := fetchCIMD(ctx, id); err == nil {
			_ = s.st.PutClient(ctx, fresh)
			return fresh, nil
		}
		return c, nil
	}
	c, err := fetchCIMD(ctx, id)
	if err != nil {
		return c, err
	}
	return c, s.st.PutClient(ctx, c)
}

// cimdClient refuses to connect to private addresses (no SSRF into the cluster).
var cimdClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, _ := net.SplitHostPort(address)
			ip := net.ParseIP(host)
			if ip == nil || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
				return fmt.Errorf("refusing to fetch client metadata from %s", host)
			}
			return nil
		}}).DialContext},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func fetchCIMD(ctx context.Context, id string) (store.Client, error) {
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.Path == "" || u.Path == "/" {
		return store.Client{}, errors.New("client_id URL must be https with a path")
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", id, nil)
	req.Header.Set("Accept", "application/json")
	resp, err := cimdClient.Do(req)
	if err != nil {
		return store.Client{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return store.Client{}, fmt.Errorf("client metadata: HTTP %d", resp.StatusCode)
	}
	var doc struct {
		ClientID     string   `json:"client_id"`
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&doc); err != nil {
		return store.Client{}, fmt.Errorf("client metadata: %w", err)
	}
	if doc.ClientID != id || len(doc.RedirectURIs) == 0 {
		return store.Client{}, errors.New("client metadata: client_id must equal the URL and redirect_uris are required")
	}
	for _, r := range doc.RedirectURIs {
		if !validRedirect(r) {
			return store.Client{}, errors.New("client metadata: bad redirect URI " + r)
		}
	}
	name := doc.ClientName
	if name == "" {
		name = u.Host
	}
	return store.Client{ClientID: id, ClientName: truncate(name, 80), RedirectURIs: doc.RedirectURIs, Kind: "cimd"}, nil
}

type authzRequest struct {
	ClientID    string `json:"c"`
	RedirectURI string `json:"r"`
	Challenge   string `json:"ch"`
	State       string `json:"s"`
	Scope       string `json:"sc"`
}

func normScope(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "read write"
	}
	var out []string
	for _, want := range []string{"read", "write"} {
		if strings.Contains(" "+s+" ", " "+want+" ") {
			out = append(out, want)
		}
	}
	if len(out) == 0 {
		return ""
	}
	if out[0] != "read" {
		out = append([]string{"read"}, out...)
	}
	return strings.Join(out, " ")
}

// validateAuthz checks an authorization request. Errors before the redirect
// URI is trusted are shown on a page; later ones go back to the client.
func (s *Server) validateAuthz(ctx context.Context, q url.Values) (authzRequest, store.Client, string, error) {
	ar := authzRequest{ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"),
		Challenge: q.Get("code_challenge"), State: q.Get("state"), Scope: normScope(q.Get("scope"))}
	c, err := s.resolveClient(ctx, ar.ClientID)
	if err != nil {
		return ar, c, "", fmt.Errorf("unknown client %q: %v", ar.ClientID, err)
	}
	if ar.RedirectURI == "" && len(c.RedirectURIs) == 1 {
		ar.RedirectURI = c.RedirectURIs[0]
	}
	if !redirectMatches(c.RedirectURIs, ar.RedirectURI) {
		return ar, c, "", fmt.Errorf("redirect_uri %q is not registered for this client", ar.RedirectURI)
	}
	switch {
	case q.Get("response_type") != "code":
		return ar, c, "unsupported_response_type", nil
	case q.Get("code_challenge_method") != "S256" || len(ar.Challenge) != 43:
		return ar, c, "invalid_request", nil // PKCE S256 is mandatory
	case ar.Scope == "":
		return ar, c, "invalid_scope", nil
	}
	return ar, c, "", nil
}

func redirectWith(w http.ResponseWriter, r *http.Request, redirect string, params map[string]string) {
	u, _ := url.Parse(redirect)
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	ar, c, oerr, err := s.validateAuthz(r.Context(), r.URL.Query())
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "This sign-in link is not valid", err.Error())
		return
	}
	if oerr != "" {
		redirectWith(w, r, ar.RedirectURI, map[string]string{"error": oerr, "state": ar.State})
		return
	}
	sess, ok := auth.SessionFromRequest(w, r, s.codec, s.cfg.Secure)
	if !ok || !auth.EmailAllowed(sess.Email, s.cfg.AllowedDomains) {
		http.Redirect(w, r, "/login?returnTo="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	sealed, err := s.codec.Seal("authz", ar)
	if err != nil {
		http.Error(w, "seal failed", 500)
		return
	}
	ru, _ := url.Parse(ar.RedirectURI)
	s.render(w, r, "consent.html", map[string]any{
		"Title": "Connect " + c.ClientName, "Client": c, "Email": sess.Email, "Scope": ar.Scope,
		"RedirectHost": ru.Host, "Request": sealed, "CSRF": sess.CSRF, "Bare": true,
	})
}

func (s *Server) authorizeDecision(w http.ResponseWriter, r *http.Request) {
	sess, ok := auth.SessionFromRequest(w, r, s.codec, s.cfg.Secure)
	if !ok || subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(sess.CSRF)) != 1 {
		s.renderError(w, r, http.StatusForbidden, "Session expired", "Start the connection again from Claude Code.")
		return
	}
	var ar authzRequest
	if err := s.codec.Open("authz", r.FormValue("request"), &ar); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "Bad request", "Start the connection again from Claude Code.")
		return
	}
	if r.FormValue("decision") != "allow" {
		redirectWith(w, r, ar.RedirectURI, map[string]string{"error": "access_denied", "state": ar.State})
		return
	}
	if r.FormValue("readonly") == "1" {
		ar.Scope = "read"
	}
	if err := s.st.TouchUser(r.Context(), sess.Email, sess.Name, s.isAdmin(sess.Email)); err != nil {
		slog.Warn("touch user", "err", err)
	}
	code, err := s.st.PutCode(r.Context(), store.Code{ClientID: ar.ClientID, UserEmail: sess.Email,
		RedirectURI: ar.RedirectURI, Challenge: ar.Challenge, Scope: ar.Scope})
	if err != nil {
		redirectWith(w, r, ar.RedirectURI, map[string]string{"error": "server_error", "state": ar.State})
		return
	}
	slog.Info("oauth consent", "email", sess.Email, "client", ar.ClientID, "scope", ar.Scope)
	redirectWith(w, r, ar.RedirectURI, map[string]string{"code": code, "state": ar.State,
		"iss": s.cfg.BaseURL})
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	publicCORS(w)
	if err := r.ParseForm(); err != nil {
		oauthErr(w, 400, "invalid_request", "form body expected")
		return
	}
	ctx := r.Context()
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		code, err := s.st.TakeCode(ctx, r.PostForm.Get("code"))
		if err != nil {
			oauthErr(w, 400, "invalid_grant", "code is invalid, expired or already used")
			return
		}
		if code.ClientID != r.PostForm.Get("client_id") || code.RedirectURI != r.PostForm.Get("redirect_uri") {
			oauthErr(w, 400, "invalid_grant", "client_id or redirect_uri does not match the authorization request")
			return
		}
		if subtle.ConstantTimeCompare([]byte(pkceS256(r.PostForm.Get("code_verifier"))), []byte(code.Challenge)) != 1 {
			oauthErr(w, 400, "invalid_grant", "PKCE verification failed")
			return
		}
		c, err := s.st.GetClient(ctx, code.ClientID)
		if err != nil {
			oauthErr(w, 400, "invalid_client", "client no longer registered")
			return
		}
		fam := uuid.New()
		s.issueTokens(w, r, store.Token{UserEmail: code.UserEmail, ClientID: c.ClientID, ClientName: c.ClientName,
			Scope: code.Scope, Family: &fam})
	case "refresh_token":
		old, err := s.st.UseRefreshToken(ctx, r.PostForm.Get("refresh_token"))
		if err != nil {
			oauthErr(w, 400, "invalid_grant", "refresh token is invalid, expired or revoked; sign in again")
			return
		}
		if cid := r.PostForm.Get("client_id"); cid != "" && cid != old.ClientID {
			oauthErr(w, 400, "invalid_grant", "refresh token was issued to another client")
			return
		}
		if !auth.EmailAllowed(old.UserEmail, s.cfg.AllowedDomains) {
			oauthErr(w, 400, "invalid_grant", "account no longer allowed")
			return
		}
		s.issueTokens(w, r, store.Token{UserEmail: old.UserEmail, ClientID: old.ClientID, ClientName: old.ClientName,
			Scope: old.Scope, Family: old.Family})
	default:
		oauthErr(w, 400, "unsupported_grant_type", "use authorization_code or refresh_token")
	}
}

func (s *Server) issueTokens(w http.ResponseWriter, r *http.Request, t store.Token) {
	t.Kind = "access"
	access, err := s.st.IssueToken(r.Context(), t, accessTTL)
	if err != nil {
		oauthErr(w, 500, "server_error", "could not issue token")
		return
	}
	t.Kind = "refresh"
	refresh, err := s.st.IssueToken(r.Context(), t, refreshTTL)
	if err != nil {
		oauthErr(w, 500, "server_error", "could not issue token")
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": access, "token_type": "Bearer",
		"expires_in": int(accessTTL.Seconds()), "refresh_token": refresh, "scope": t.Scope})
}

// revoke (RFC 7009): always 200; revokes the token's whole family.
func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	publicCORS(w)
	_ = r.ParseForm()
	tok := r.PostForm.Get("token")
	if t, err := s.st.LookupToken(r.Context(), tok); err == nil {
		_ = s.st.RevokeToken(r.Context(), t.UserEmail, t.ID)
	} else if t, err := s.st.UseRefreshToken(r.Context(), tok); err == nil {
		_ = s.st.RevokeToken(r.Context(), t.UserEmail, t.ID)
	}
	w.WriteHeader(200)
}
