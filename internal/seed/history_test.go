package seed

import (
	"context"
	"math/rand"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestGenerateHistoryShape(t *testing.T) {
	now := time.Date(2026, 3, 11, 12, 30, 0, 0, time.UTC) // a Wednesday
	rows := GenerateHistory(now, rand.New(rand.NewSource(1)))

	perHour := map[int]int64{}
	var viaBHours = map[time.Time]bool{}
	errsAt := map[time.Time]int64{}
	reqsAt := map[time.Time]int64{}
	hours := map[time.Time]bool{}
	for _, r := range rows {
		if r.hour.Before(now.Add(-historyDays*24*time.Hour-time.Hour)) || r.hour.After(now) || r.hour.Minute() != 0 {
			t.Fatalf("row outside the window or not on the hour: %v", r.hour)
		}
		if r.requests <= 0 || r.errors > r.requests || r.cached > r.requests {
			t.Fatalf("inconsistent row: %+v", r)
		}
		if r.cached > 0 && (r.costMicros != 0 || r.provider != "") {
			t.Fatalf("cache hits are free and have no provider: %+v", r)
		}
		hours[r.hour] = true
		perHour[r.hour.Hour()] += r.requests
		reqsAt[r.hour] += r.requests
		errsAt[r.hour] += r.errors
		if r.provider == "mock-b" {
			viaBHours[r.hour] = true
		}
	}
	if len(hours) != historyDays*24 {
		t.Fatalf("every hour must have data: %d of %d", len(hours), historyDays*24)
	}
	if perHour[15] < 3*perHour[3] {
		t.Fatalf("afternoon should be much busier than night: 15h=%d 3h=%d", perHour[15], perHour[3])
	}
	if len(viaBHours) < 2 || len(viaBHours) > 4 {
		t.Fatalf("mock-b should serve only during the outage, got %d hours", len(viaBHours))
	}
	worst := 0.0
	for h, n := range reqsAt {
		if r := float64(errsAt[h]) / float64(n); r > worst {
			worst = r
		}
	}
	if worst < 0.1 {
		t.Fatalf("expected an error spike, the worst hour had %.3f", worst)
	}
}

func TestGenerateHistoryIsDeterministic(t *testing.T) {
	now := time.Now().UTC()
	a := GenerateHistory(now, rand.New(rand.NewSource(7)))
	b := GenerateHistory(now, rand.New(rand.NewSource(7)))
	if len(a) != len(b) || a[100] != b[100] {
		t.Fatal("the same seed must give the same history")
	}
}

func TestSeedHistoryWritesOnceAndStaysSeparate(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewMySQL(t)
	if err := Run(ctx, db, Options{APIKey: "sk-test-key-000", MockBaseURL: "http://a", MockBaseURLB: "http://b", RPM: 60, TPM: 1000}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := SeedHistory(ctx, db, now); err != nil {
		t.Fatal(err)
	}
	var n, other int
	db.QueryRow("SELECT COUNT(*) FROM usage_hourly").Scan(&n)
	db.QueryRow(`SELECT COUNT(*) FROM usage_hourly h JOIN api_keys k ON k.id = h.key_id JOIN projects p ON p.id = k.project_id
		JOIN orgs o ON o.id = p.org_id WHERE o.name <> ?`, HistoryOrg).Scan(&other)
	if n < 2000 || other != 0 {
		t.Fatalf("history must exist and belong to its own org: rows=%d other=%d", n, other)
	}
	var events int
	db.QueryRow("SELECT COUNT(*) FROM usage_events").Scan(&events)
	if events != 0 {
		t.Fatal("history must not create request details")
	}
	if err := SeedHistory(ctx, db, now); err != nil { // second call: no-op
		t.Fatal(err)
	}
	var again int
	db.QueryRow("SELECT COUNT(*) FROM usage_hourly").Scan(&again)
	if again != n {
		t.Fatalf("seeding twice must not add rows: %d then %d", n, again)
	}
}
