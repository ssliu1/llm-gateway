package config_test

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/seed"
	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func eventually(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Two "instances" share MySQL and Redis. A change plus Bump reaches both quickly through pub/sub
// (the poll interval is an hour, so polling cannot be what made it work).
func TestHotReloadViaPubSub(t *testing.T) {
	d := testutil.NewMySQL(t)
	addr := testutil.RedisAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := seed.Run(ctx, d, seed.Options{APIKey: "sk-gw-reload", MockBaseURL: "http://mock"}); err != nil {
		t.Fatal(err)
	}

	var holders []*config.Holder
	for i := 0; i < 2; i++ {
		snap, err := config.Load(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		h := config.NewHolder(snap)
		rdb := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { rdb.Close() })
		go (&config.Reloader{DB: d, Holder: h, RDB: rdb, PollEvery: time.Hour}).Run(ctx)
		holders = append(holders, h)
	}
	time.Sleep(300 * time.Millisecond) // let both subscribe

	if _, ok := holders[0].Load().Routes["new-alias"]; ok {
		t.Fatal("alias must not exist yet")
	}
	d.Exec("INSERT INTO models (alias) VALUES ('new-alias')")
	d.Exec("INSERT INTO model_routes (model_id, provider_id, upstream_model) SELECT m.id, p.id, 'x' FROM models m, providers p WHERE m.alias='new-alias' LIMIT 1")

	pub := redis.NewClient(&redis.Options{Addr: addr})
	defer pub.Close()
	v, err := config.Bump(ctx, d, pub)
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range holders {
		h := h
		eventually(t, "instance to see the new route", 2*time.Second, func() bool {
			s := h.Load()
			return s.Version == v && len(s.Routes["new-alias"]) == 1
		})
		_ = i
	}
}

// Lost notification: the version is changed directly in MySQL without any publish, the poll catches it.
func TestHotReloadPollingFallback(t *testing.T) {
	d := testutil.NewMySQL(t)
	rdb := testutil.NewRedis(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	snap, _ := config.Load(ctx, d)
	h := config.NewHolder(snap)
	go (&config.Reloader{DB: d, Holder: h, RDB: rdb, PollEvery: 100 * time.Millisecond}).Run(ctx)

	d.Exec("INSERT INTO models (alias) VALUES ('polled')")
	d.Exec("UPDATE config_version SET version = version + 1 WHERE id = 1")
	eventually(t, "polling to pick up the change", 2*time.Second, func() bool {
		_, ok := h.Load().Routes["polled"]
		return h.Load().Version == snap.Version+1 && !ok // version moved; alias has no route so it is not in Routes
	})
}

// A snapshot is immutable: a reader that grabbed it before the swap keeps seeing the old, consistent data.
func TestOldSnapshotUnchangedAfterSwap(t *testing.T) {
	old := &config.Snapshot{Version: 1}
	h := config.NewHolder(old)
	h.Store(&config.Snapshot{Version: 2})
	if old.Version != 1 || h.Load().Version != 2 {
		t.Fatal("swap must replace the pointer without mutating the old snapshot")
	}
}
