// Package crypto encrypts provider credentials before they are stored in MySQL.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// prefix marks a value as encrypted with this scheme. Values without it are treated as legacy plaintext
// (v0.1-v0.3 stored credentials unencrypted), so existing databases keep working and are re-encrypted on the next write.
const prefix = "enc:v1:"

// Cipher encrypts and decrypts strings with AES-256-GCM.
//
// GCM is an authenticated mode: besides hiding the content it detects tampering, so a modified or truncated
// ciphertext fails to decrypt instead of yielding garbage. A fresh random 12-byte nonce is generated for every
// encryption and stored in front of the ciphertext; reusing a nonce with the same key would break GCM's security.
type Cipher struct {
	aead cipher.AEAD
}

// New creates a Cipher from a base64-encoded 32-byte master key (the MASTER_KEY environment variable).
func New(masterKeyB64 string) (*Cipher, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(masterKeyB64))
	if err != nil {
		return nil, fmt.Errorf("master key is not valid base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("master key must decode to 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create GCM: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// GenerateKey returns a new random master key in the format New expects.
func GenerateKey() (string, error) {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return "", fmt.Errorf("generate key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(k), nil
}

// Encrypt returns "enc:v1:" + base64(nonce || ciphertext). An empty string stays empty (no credential).
func (c *Cipher) Encrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plain), nil) // Seal appends to nonce, giving nonce || ciphertext
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt reverses Encrypt. A value without the prefix is returned as is (legacy plaintext).
func (c *Cipher) Decrypt(stored string) (string, error) {
	rest, ok := strings.CutPrefix(stored, prefix)
	if !ok {
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(rest)
	if err != nil {
		return "", fmt.Errorf("stored credential is not valid base64: %w", err)
	}
	ns := c.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("stored credential is too short")
	}
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt credential (wrong master key or corrupted data): %w", err)
	}
	return string(plain), nil
}

// IsEncrypted reports whether a stored value is in the encrypted format.
func IsEncrypted(stored string) bool { return strings.HasPrefix(stored, prefix) }
