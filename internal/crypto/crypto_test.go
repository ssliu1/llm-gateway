package crypto

import (
	"strings"
	"testing"
)

func newCipher(t *testing.T) *Cipher {
	t.Helper()
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(k)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRoundTripAndRandomNonce(t *testing.T) {
	c := newCipher(t)
	a, _ := c.Encrypt("sk-secret-value")
	b, _ := c.Encrypt("sk-secret-value")
	if a == b {
		t.Fatal("the same plaintext must encrypt differently each time (random nonce)")
	}
	if strings.Contains(a, "sk-secret") || !IsEncrypted(a) {
		t.Fatalf("ciphertext leaks or lacks the prefix: %s", a)
	}
	got, err := c.Decrypt(a)
	if err != nil || got != "sk-secret-value" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestEmptyAndLegacyPlaintext(t *testing.T) {
	c := newCipher(t)
	if e, _ := c.Encrypt(""); e != "" {
		t.Fatal("empty stays empty")
	}
	if got, err := c.Decrypt("plain-legacy"); err != nil || got != "plain-legacy" {
		t.Fatalf("legacy plaintext must pass through: %q %v", got, err)
	}
	if got, _ := c.Decrypt(""); got != "" {
		t.Fatal("empty decrypts to empty")
	}
}

func TestTamperingAndWrongKeyAreDetected(t *testing.T) {
	c := newCipher(t)
	enc, _ := c.Encrypt("secret")
	// flip a character in the middle of the base64 payload
	i := len(enc) - 6
	flipped := enc[:i] + map[bool]string{true: "A", false: "B"}[enc[i] != 'A'] + enc[i+1:]
	if _, err := c.Decrypt(flipped); err == nil {
		t.Fatal("tampered ciphertext must fail authentication")
	}
	other := newCipher(t)
	if _, err := other.Decrypt(enc); err == nil {
		t.Fatal("a different master key must not decrypt")
	}
	if _, err := c.Decrypt("enc:v1:AAAA"); err == nil {
		t.Fatal("too short payload must fail")
	}
}

func TestBadMasterKey(t *testing.T) {
	for _, k := range []string{"", "not base64!!", "c2hvcnQ="} { // empty, invalid, 5 bytes
		if _, err := New(k); err == nil {
			t.Errorf("key %q must be rejected", k)
		}
	}
}
