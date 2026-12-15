package admin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

var secret = []byte("test-secret")

func TestTokenRoundTripAndExpiry(t *testing.T) {
	now := time.Now()
	tok := signToken(secret, Claims{AdminID: 7, Name: "bob", Expires: now.Add(time.Hour).Unix()})
	c, err := verifyToken(secret, tok, now)
	if err != nil || c.AdminID != 7 || c.Name != "bob" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := verifyToken(secret, tok, now.Add(2*time.Hour)); err == nil {
		t.Fatal("expired token must be rejected")
	}
}

func TestTokenTamperingRejected(t *testing.T) {
	now := time.Now()
	tok := signToken(secret, Claims{AdminID: 1, Name: "a", Expires: now.Add(time.Hour).Unix()})
	parts := strings.Split(tok, ".")
	forged := signToken(secret, Claims{AdminID: 999, Name: "root", Expires: now.Add(time.Hour).Unix()})
	fp := strings.Split(forged, ".")
	for name, bad := range map[string]string{
		"wrong secret":     signToken([]byte("other"), Claims{AdminID: 1, Expires: now.Add(time.Hour).Unix()}),
		"swapped payload":  parts[0] + "." + fp[1] + "." + parts[2],
		"alg none":         b64.EncodeToString([]byte(`{"alg":"none"}`)) + "." + parts[1] + ".",
		"garbage":          "abc",
		"missing sig part": parts[0] + "." + parts[1],
	} {
		if _, err := verifyToken(secret, bad, now); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestLogin(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	if err := EnsureAdmin(ctx, d, "root", "pw-1"); err != nil {
		t.Fatal(err)
	}
	EnsureAdmin(ctx, d, "root", "pw-2") // must not overwrite the existing password
	tok, c, err := Login(ctx, d, secret, "root", "pw-1", time.Hour)
	if err != nil || c.Name != "root" {
		t.Fatalf("login failed: %v", err)
	}
	if _, err := verifyToken(secret, tok, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Login(ctx, d, secret, "root", "pw-2", time.Hour); err != ErrBadCredentials {
		t.Fatalf("second EnsureAdmin must not change the password: %v", err)
	}
	if _, _, err := Login(ctx, d, secret, "nobody", "x", time.Hour); err != ErrBadCredentials {
		t.Fatalf("unknown user: %v", err)
	}
}
