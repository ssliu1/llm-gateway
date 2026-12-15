package config_test

import (
	"context"
	"strings"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/crypto"
	"github.com/ssliu1/llm-gateway/internal/seed"
	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestLoadSnapshotAndAuth(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	opt := seed.Options{APIKey: "sk-gw-testkey0001", MockBaseURL: "http://mock:9000", RPM: 60}
	if err := seed.Run(ctx, d, opt); err != nil {
		t.Fatal(err)
	}
	if err := seed.Run(ctx, d, opt); err != nil { // idempotent
		t.Fatal(err)
	}
	// add a disabled key and a key with an allowlist
	d.Exec(`INSERT INTO api_keys (project_id, key_hash, prefix, disabled) SELECT id, ?, 'sk-dis', 1 FROM projects LIMIT 1`, auth.Hash("sk-disabled"))
	d.Exec(`INSERT INTO api_keys (project_id, key_hash, prefix, model_allowlist) SELECT id, ?, 'sk-allow', '["other"]' FROM projects LIMIT 1`, auth.Hash("sk-allow"))

	snap, err := config.Load(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Routes["chat-default"]) != 1 || len(snap.Providers) != 2 {
		t.Fatalf("routes/providers loaded wrongly: %+v %+v", snap.Routes, snap.Providers)
	}

	k, err := auth.Authenticate(snap, "Bearer sk-gw-testkey0001")
	if err != nil || k.RPM != 60 || k.OrgID == 0 {
		t.Fatalf("k=%+v err=%v", k, err)
	}
	if _, err := auth.Authenticate(snap, "Bearer nope"); err != auth.ErrInvalidKey {
		t.Fatalf("expected invalid: %v", err)
	}
	if _, err := auth.Authenticate(snap, ""); err != auth.ErrMissingKey {
		t.Fatalf("expected missing: %v", err)
	}
	if _, err := auth.Authenticate(snap, "Bearer sk-disabled"); err != auth.ErrDisabled {
		t.Fatalf("expected disabled: %v", err)
	}
	ka, _ := auth.Authenticate(snap, "Bearer sk-allow")
	if ka.ModelAllowed("chat-default") || !ka.ModelAllowed("other") {
		t.Fatal("allowlist check is wrong")
	}
	if !k.ModelAllowed("anything") {
		t.Fatal("a key without an allowlist should allow every model")
	}
}

func TestGenerate(t *testing.T) {
	plain, hash, prefix, err := auth.Generate()
	if err != nil || auth.Hash(plain) != hash || len(prefix) != 10 {
		t.Fatalf("%q %q %q %v", plain, hash, prefix, err)
	}
}

// Credentials are stored encrypted, the snapshot holds the plaintext, and legacy plaintext rows are converted.
func TestEncryptedCredentials(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	key, _ := crypto.GenerateKey()
	c, _ := crypto.New(key)

	enc, _ := c.Encrypt("sk-upstream-real")
	d.Exec("INSERT INTO providers (name, kind, base_url, secret_enc) VALUES ('enc', 'openai_compat', 'http://x', ?)", enc)
	d.Exec("INSERT INTO providers (name, kind, base_url, secret_enc) VALUES ('legacy', 'openai_compat', 'http://y', 'sk-legacy-plain')")

	n, err := config.EncryptLegacySecrets(ctx, d, c)
	if err != nil || n != 1 {
		t.Fatalf("converted=%d err=%v", n, err)
	}
	if n, _ := config.EncryptLegacySecrets(ctx, d, c); n != 0 {
		t.Fatalf("second run must be a no-op, converted=%d", n)
	}
	var stored string
	d.QueryRow("SELECT secret_enc FROM providers WHERE name='legacy'").Scan(&stored)
	if !crypto.IsEncrypted(stored) || strings.Contains(stored, "sk-legacy-plain") {
		t.Fatalf("legacy credential must be encrypted in the database: %s", stored)
	}
	snap, err := config.LoadWith(ctx, d, c.Decrypt)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range snap.Providers {
		got[p.Name] = p.Secret
	}
	if got["enc"] != "sk-upstream-real" || got["legacy"] != "sk-legacy-plain" {
		t.Fatalf("snapshot must hold plaintext: %v", got)
	}
	// a wrong master key must fail loudly instead of sending garbage upstream
	other, _ := crypto.GenerateKey()
	oc, _ := crypto.New(other)
	if _, err := config.LoadWith(ctx, d, oc.Decrypt); err == nil {
		t.Fatal("loading with the wrong master key must fail")
	}
}
