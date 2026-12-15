package config_test

import (
	"context"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/config"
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
