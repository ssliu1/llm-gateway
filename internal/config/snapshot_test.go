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
	if err := seed.Run(ctx, d, opt); err != nil { // 幂等
		t.Fatal(err)
	}
	// 再加一个被禁用的 key 和一个有白名单的 key
	d.Exec(`INSERT INTO api_keys (project_id, key_hash, prefix, disabled) SELECT id, ?, 'sk-dis', 1 FROM projects LIMIT 1`, auth.Hash("sk-disabled"))
	d.Exec(`INSERT INTO api_keys (project_id, key_hash, prefix, model_allowlist) SELECT id, ?, 'sk-allow', '["other"]' FROM projects LIMIT 1`, auth.Hash("sk-allow"))

	snap, err := config.Load(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Routes["chat-default"]) != 1 || len(snap.Providers) != 1 {
		t.Fatalf("路由/供应商加载不对: %+v %+v", snap.Routes, snap.Providers)
	}

	k, err := auth.Authenticate(snap, "Bearer sk-gw-testkey0001")
	if err != nil || k.RPM != 60 || k.OrgID == 0 {
		t.Fatalf("k=%+v err=%v", k, err)
	}
	if _, err := auth.Authenticate(snap, "Bearer nope"); err != auth.ErrInvalidKey {
		t.Fatalf("应 invalid: %v", err)
	}
	if _, err := auth.Authenticate(snap, ""); err != auth.ErrMissingKey {
		t.Fatalf("应 missing: %v", err)
	}
	if _, err := auth.Authenticate(snap, "Bearer sk-disabled"); err != auth.ErrDisabled {
		t.Fatalf("应 disabled: %v", err)
	}
	ka, _ := auth.Authenticate(snap, "Bearer sk-allow")
	if ka.ModelAllowed("chat-default") || !ka.ModelAllowed("other") {
		t.Fatal("白名单判断错误")
	}
	if !k.ModelAllowed("anything") {
		t.Fatal("无白名单应放行所有")
	}
}

func TestGenerate(t *testing.T) {
	plain, hash, prefix, err := auth.Generate()
	if err != nil || auth.Hash(plain) != hash || len(prefix) != 10 {
		t.Fatalf("%q %q %q %v", plain, hash, prefix, err)
	}
}
