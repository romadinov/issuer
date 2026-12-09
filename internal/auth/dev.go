package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DevHandler signs every browser in as one fixed user. It exists for local
// development and refuses to be built for anything but a loopback BASE_URL.
type DevHandler struct {
	email    string
	codec    *SessionCodec
	onSignIn func(ctx context.Context, email, name string) error
}

func NewDevHandler(baseURL, email string, codec *SessionCodec, onSignIn func(context.Context, string, string) error) (*DevHandler, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return nil, errors.New("DEV_LOGIN is only allowed when BASE_URL is http://localhost or http://127.0.0.1")
	}
	return &DevHandler{email: strings.ToLower(email), codec: codec, onSignIn: onSignIn}, nil
}

func (h *DevHandler) Login(w http.ResponseWriter, r *http.Request) {
	name := strings.SplitN(h.email, "@", 2)[0]
	if h.onSignIn != nil {
		if err := h.onSignIn(r.Context(), h.email, name); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
	}
	sess := SessionValue{Email: h.email, Name: name, Sub: "dev", CSRF: randomToken(16),
		IssuedAt: time.Now(), ExpiresAt: time.Now().Add(sessionMaxAge)}
	if err := writeSession(w, h.codec, sess, false); err != nil {
		http.Error(w, "session failed", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, SafeReturnTo(r.URL.Query().Get("returnTo")), http.StatusFound)
}

func (h *DevHandler) Callback(w http.ResponseWriter, r *http.Request) { h.Login(w, r) }

func (h *DevHandler) Logout(w http.ResponseWriter, r *http.Request) {
	ClearCookie(w)
	w.Write([]byte("Signed out. /login signs you in again."))
}
