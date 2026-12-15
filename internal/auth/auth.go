// Package auth generates, hashes and verifies API keys.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ssliu1/llm-gateway/internal/config"
)

var (
	// ErrMissingKey means the request had no Bearer token.
	ErrMissingKey = errors.New("missing Authorization: Bearer <key>")
	// ErrInvalidKey means no API key matches the token.
	ErrInvalidKey = errors.New("invalid API key")
	// ErrDisabled means the key exists but has been disabled.
	ErrDisabled = errors.New("API key is disabled")
)

// Hash returns the hex SHA-256 of a plaintext key. Only the hash is stored, so a leaked database
// does not expose usable keys. A slow hash such as bcrypt is unnecessary: the key is a 128-bit
// random value, not a weak user-chosen password, so dictionary attacks do not apply.
func Hash(plain string) string {
	h := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(h[:])
}

// Generate creates a new key and returns the plaintext (shown only once at creation), its hash, and a recognizable prefix.
func Generate() (plain, hash, prefix string, err error) {
	b := make([]byte, 16)
	if _, err = rand.Read(b); err != nil {
		return "", "", "", fmt.Errorf("generate random bytes: %w", err)
	}
	plain = "sk-gw-" + hex.EncodeToString(b)
	return plain, Hash(plain), plain[:10], nil
}

// Authenticate parses the key from the Authorization header and looks it up in the in-memory snapshot; no database access.
func Authenticate(snap *config.Snapshot, authHeader string) (*config.APIKey, error) {
	const p = "Bearer "
	if !strings.HasPrefix(authHeader, p) {
		return nil, ErrMissingKey
	}
	plain := strings.TrimSpace(authHeader[len(p):])
	if plain == "" {
		return nil, ErrMissingKey
	}
	k, ok := snap.Keys[Hash(plain)]
	if !ok {
		return nil, ErrInvalidKey
	}
	if k.Disabled {
		return nil, ErrDisabled
	}
	return k, nil
}
