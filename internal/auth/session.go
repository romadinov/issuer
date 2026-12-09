// Package auth: sign-in with Auth0 (OIDC, same tenant and app as PMO) and
// sealed session cookies. Adapted from pmo/backend/internal/auth.
package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const sessionCookieName = "iss_session"

// sessionMaxAge is the absolute lifetime of a session cookie; active users
// get a rolling refresh (see refreshWindow).
const sessionMaxAge = 12 * time.Hour
const refreshWindow = 5 * time.Minute

type SessionValue struct {
	Email     string    `json:"email"`
	Name      string    `json:"name,omitempty"`
	Sub       string    `json:"sub,omitempty"`
	CSRF      string    `json:"csrf"`
	IssuedAt  time.Time `json:"iat"`
	ExpiresAt time.Time `json:"exp"`
}

// SessionCodec encrypts and decrypts session payloads with AES-GCM.
type SessionCodec struct {
	aead cipher.AEAD
}

// NewSessionCodec builds a codec from a base64-encoded 32-byte key.
func NewSessionCodec(base64Key string) (*SessionCodec, error) {
	if base64Key == "" {
		return nil, errors.New("SESSION_KEY is required (base64 32-byte)")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(base64Key))
	if err != nil {
		return nil, fmt.Errorf("SESSION_KEY not valid base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("SESSION_KEY must decode to 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &SessionCodec{aead: aead}, nil
}

// Seal encrypts any JSON value with a purpose string bound in as associated
// data, so a value sealed for one purpose never opens as another.
func (c *SessionCodec) Seal(purpose string, v any) (string, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := c.aead.Seal(nonce, nonce, body, []byte(purpose))
	return base64.RawURLEncoding.EncodeToString(ct), nil
}

func (c *SessionCodec) Open(purpose, s string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	ns := c.aead.NonceSize()
	if len(raw) < ns {
		return errors.New("ciphertext too short")
	}
	pt, err := c.aead.Open(nil, raw[:ns], raw[ns:], []byte(purpose))
	if err != nil {
		return err
	}
	return json.Unmarshal(pt, v)
}

func (c *SessionCodec) decodeSession(s string) (SessionValue, error) {
	var v SessionValue
	if err := c.Open("session", s, &v); err != nil {
		return v, err
	}
	if time.Now().After(v.ExpiresAt) {
		return v, errors.New("session expired")
	}
	return v, nil
}

func writeSession(w http.ResponseWriter, c *SessionCodec, v SessionValue, secure bool) error {
	val, err := c.Seal("session", v)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: val, Path: "/", HttpOnly: true, Secure: secure,
		SameSite: http.SameSiteLaxMode, MaxAge: int(sessionMaxAge.Seconds()),
	})
	return nil
}

func ClearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// Principal is who is calling, however they authenticated.
type Principal struct {
	Email  string
	Name   string
	Kind   string // human (browser) | agent (OAuth/MCP) | api (personal token)
	Client string // client name for agent/api
	Scope  string // "read" or "read write"
	Admin  bool
	CSRF   string // browser sessions only
}

func (p Principal) CanWrite() bool { return strings.Contains(" "+p.Scope+" ", " write ") }

type ctxKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// SessionFromRequest returns the browser session, refreshing the cookie when
// it is older than refreshWindow.
func SessionFromRequest(w http.ResponseWriter, r *http.Request, c *SessionCodec, secure bool) (SessionValue, bool) {
	ck, err := r.Cookie(sessionCookieName)
	if err != nil || ck.Value == "" {
		return SessionValue{}, false
	}
	sess, err := c.decodeSession(ck.Value)
	if err != nil {
		ClearCookie(w)
		return SessionValue{}, false
	}
	if time.Until(sess.ExpiresAt) < sessionMaxAge-refreshWindow {
		sess.ExpiresAt = time.Now().Add(sessionMaxAge)
		_ = writeSession(w, c, sess, secure)
	}
	return sess, true
}

// SafeReturnTo accepts only same-site paths ("/x", not "//host" or "/\host").
func SafeReturnTo(s string) string {
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, `/\`) {
		return "/"
	}
	return s
}
