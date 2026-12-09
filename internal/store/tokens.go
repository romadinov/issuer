package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Token prefixes make leaked tokens recognisable (and greppable by scanners).
const (
	PrefixAccess  = "isa_"
	PrefixRefresh = "isr_"
	PrefixPAT     = "isp_"
)

func NewSecret(prefix string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func Hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

type Token struct {
	Hash       []byte     `json:"-"`
	ID         string     `json:"id"` // first 8 bytes of the hash, hex; safe to show
	Kind       string     `json:"kind"`
	UserEmail  string     `json:"user_email"`
	ClientID   string     `json:"client_id,omitempty"`
	ClientName string     `json:"client_name,omitempty"`
	Name       string     `json:"name,omitempty"`
	Scope      string     `json:"scope"`
	Family     *uuid.UUID `json:"-"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

const tokenCols = `token_hash, encode(substr(token_hash,1,8),'hex'), kind, user_email, client_id, client_name,
	name, scope, family, created_at, expires_at, last_used_at, revoked_at`

func scanToken(r pgx.Row) (Token, error) {
	var t Token
	err := r.Scan(&t.Hash, &t.ID, &t.Kind, &t.UserEmail, &t.ClientID, &t.ClientName, &t.Name, &t.Scope,
		&t.Family, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// IssueToken stores a new token and returns the secret (shown once, never stored).
func (s *Store) IssueToken(ctx context.Context, t Token, ttl time.Duration) (string, error) {
	prefix := map[string]string{"access": PrefixAccess, "refresh": PrefixRefresh, "pat": PrefixPAT}[t.Kind]
	secret := NewSecret(prefix)
	var exp *time.Time
	if ttl > 0 {
		e := time.Now().Add(ttl)
		exp = &e
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO tokens (token_hash, kind, user_email, client_id, client_name, name,
		scope, family, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		Hash(secret), t.Kind, t.UserEmail, t.ClientID, t.ClientName, t.Name, t.Scope, t.Family, exp)
	return secret, err
}

// LookupToken returns a live token (not revoked, not expired) and notes its use.
func (s *Store) LookupToken(ctx context.Context, secret string) (Token, error) {
	t, err := scanToken(s.DB.QueryRow(ctx, `UPDATE tokens SET last_used_at = now()
		WHERE token_hash = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())
		RETURNING `+tokenCols, Hash(secret)))
	return t, err
}

// UseRefreshToken consumes a refresh token (rotation). Presenting a token
// that was already used revokes its whole family: someone copied it.
func (s *Store) UseRefreshToken(ctx context.Context, secret string) (Token, error) {
	var t Token
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		t, err = scanToken(tx.QueryRow(ctx, `SELECT `+tokenCols+` FROM tokens
			WHERE token_hash=$1 AND kind='refresh' FOR UPDATE`, Hash(secret)))
		if err != nil {
			return err
		}
		if t.RevokedAt != nil {
			return ErrNotFound // family revoked below, outside the rolled-back tx
		}
		if t.ExpiresAt != nil && t.ExpiresAt.Before(time.Now()) {
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, `UPDATE tokens SET revoked_at=now(), last_used_at=now() WHERE token_hash=$1`, t.Hash)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		// The family revocation above must survive the "not found" answer.
		if t.Family != nil && t.RevokedAt != nil {
			_, _ = s.DB.Exec(ctx, `UPDATE tokens SET revoked_at=now() WHERE family=$1 AND revoked_at IS NULL`, *t.Family)
		}
	}
	return t, err
}

// ListUserTokens: personal tokens and connected MCP clients (one row per
// refresh family), for the "Access" page.
func (s *Store) ListUserTokens(ctx context.Context, email string) ([]Token, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+tokenCols+` FROM tokens
		WHERE user_email=$1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())
		  AND kind IN ('pat','refresh') ORDER BY created_at DESC`, email)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Token, error) { return scanToken(r) })
}

// RevokeToken revokes a token by its short ID; for a refresh token it also
// revokes the access tokens of the same family.
func (s *Store) RevokeToken(ctx context.Context, email, id string) error {
	tag, err := s.DB.Exec(ctx, `
		WITH t AS (SELECT token_hash, family FROM tokens
		           WHERE user_email=$1 AND encode(substr(token_hash,1,8),'hex')=$2)
		UPDATE tokens SET revoked_at=now()
		WHERE revoked_at IS NULL AND user_email=$1
		  AND (token_hash IN (SELECT token_hash FROM t)
		       OR family IN (SELECT family FROM t WHERE family IS NOT NULL))`, email, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- OAuth clients and codes ----

type Client struct {
	ClientID     string
	ClientName   string
	RedirectURIs []string
	Kind         string
}

func (s *Store) PutClient(ctx context.Context, c Client) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO oauth_clients (client_id, client_name, redirect_uris, kind)
		VALUES ($1,$2,$3,$4) ON CONFLICT (client_id) DO UPDATE
		SET client_name=EXCLUDED.client_name, redirect_uris=EXCLUDED.redirect_uris`,
		c.ClientID, c.ClientName, c.RedirectURIs, c.Kind)
	return err
}

func (s *Store) GetClient(ctx context.Context, id string) (Client, error) {
	var c Client
	err := s.DB.QueryRow(ctx, `SELECT client_id, client_name, redirect_uris, kind FROM oauth_clients
		WHERE client_id=$1`, id).Scan(&c.ClientID, &c.ClientName, &c.RedirectURIs, &c.Kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

type Code struct {
	ClientID    string
	UserEmail   string
	RedirectURI string
	Challenge   string
	Scope       string
}

func (s *Store) PutCode(ctx context.Context, c Code) (string, error) {
	secret := NewSecret("kmc_")
	_, err := s.DB.Exec(ctx, `INSERT INTO oauth_codes (code_hash, client_id, user_email, redirect_uri,
		challenge, scope, expires_at) VALUES ($1,$2,$3,$4,$5,$6, now() + interval '2 minutes')`,
		Hash(secret), c.ClientID, c.UserEmail, c.RedirectURI, c.Challenge, c.Scope)
	return secret, err
}

// TakeCode consumes a code once; a second use fails.
func (s *Store) TakeCode(ctx context.Context, secret string) (Code, error) {
	var c Code
	err := s.DB.QueryRow(ctx, `UPDATE oauth_codes SET used_at=now()
		WHERE code_hash=$1 AND used_at IS NULL AND expires_at > now()
		RETURNING client_id, user_email, redirect_uri, challenge, scope`, Hash(secret)).
		Scan(&c.ClientID, &c.UserEmail, &c.RedirectURI, &c.Challenge, &c.Scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// Cleanup removes expired codes and long-dead tokens.
func (s *Store) Cleanup(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM oauth_codes WHERE expires_at < now() - interval '1 day'`)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `DELETE FROM tokens WHERE (expires_at < now() - interval '7 days')
		OR (revoked_at < now() - interval '30 days')`)
	return err
}
