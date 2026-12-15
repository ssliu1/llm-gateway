// Package admin implements the management API used by the web console.
// It runs in the gateway process but has its own routes (/admin/api/...) and its own authentication (admin JWT),
// completely separate from the API keys used by LLM clients.
package admin

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Claims are the fields stored in an admin token.
type Claims struct {
	AdminID int64  `json:"sub"`
	Name    string `json:"name"`
	Expires int64  `json:"exp"` // unix seconds
}

var (
	// ErrBadCredentials is returned for an unknown user or a wrong password; the two are indistinguishable on purpose.
	ErrBadCredentials = errors.New("invalid username or password")
	// ErrBadToken is returned for a malformed, tampered or expired admin token.
	ErrBadToken = errors.New("invalid or expired token")
)

var b64 = base64.RawURLEncoding

// signToken creates a compact JWT (HS256). Only the three parts of the standard format are used, so the token
// can be inspected with any JWT tool; no third-party JWT library is needed for this small, fixed use.
func signToken(secret []byte, c Claims) string {
	header := b64.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload, _ := json.Marshal(c)
	signing := header + "." + b64.EncodeToString(payload)
	return signing + "." + b64.EncodeToString(sign(secret, signing))
}

func sign(secret []byte, data string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// verifyToken checks the signature (in constant time) and the expiry. The algorithm is fixed to HS256 on our side;
// the "alg" field of the token is never trusted, which closes the classic "alg: none" attack.
func verifyToken(secret []byte, token string, now time.Time) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, ErrBadToken
	}
	got, err := b64.DecodeString(parts[2])
	if err != nil || !hmac.Equal(got, sign(secret, parts[0]+"."+parts[1])) {
		return Claims{}, ErrBadToken
	}
	raw, err := b64.DecodeString(parts[1])
	if err != nil {
		return Claims{}, ErrBadToken
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil || c.Expires <= now.Unix() {
		return Claims{}, ErrBadToken
	}
	return c, nil
}

// Login checks a username and password against the admins table and returns a signed token.
func Login(ctx context.Context, db *sql.DB, secret []byte, username, password string, ttl time.Duration) (string, Claims, error) {
	var id int64
	var hash string
	err := db.QueryRowContext(ctx, "SELECT id, password_hash FROM admins WHERE username = ?", username).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Compare against a dummy hash anyway so response time does not reveal whether the user exists.
		_ = bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte(password)) // result intentionally ignored
		return "", Claims{}, ErrBadCredentials
	}
	if err != nil {
		return "", Claims{}, fmt.Errorf("look up admin: %w", err)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return "", Claims{}, ErrBadCredentials
	}
	c := Claims{AdminID: id, Name: username, Expires: time.Now().Add(ttl).Unix()}
	return signToken(secret, c), c, nil
}

// dummyHash is a real bcrypt hash of a random value, used only to equalize timing for unknown users.
var dummyHash = func() string {
	h, _ := bcrypt.GenerateFromPassword([]byte("timing-equalizer"), bcrypt.DefaultCost)
	return string(h)
}()

// EnsureAdmin creates the admin user if the username does not exist yet (used to bootstrap the first admin from the environment).
// An existing user is left untouched so a restart never resets a changed password.
func EnsureAdmin(ctx context.Context, db *sql.DB, username, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash admin password: %w", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO admins (username, password_hash) VALUES (?, ?)", username, string(hash)); err != nil {
		return fmt.Errorf("create admin: %w", err)
	}
	return nil
}
