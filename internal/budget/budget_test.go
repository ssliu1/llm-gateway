package budget

import (
	"context"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestDailyAndMonthlyBudget(t *testing.T) {
	s := New(testutil.NewRedis(t))
	ctx := context.Background()
	day1 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	if r, err := s.Exceeded(ctx, 1, 100, 250, day1); err != nil || r != "" {
		t.Fatalf("fresh key: %q %v", r, err)
	}
	s.Add(ctx, 1, 60, day1)
	if r, _ := s.Exceeded(ctx, 1, 100, 250, day1); r != "" {
		t.Fatalf("60 < 100 should be fine, got %q", r)
	}
	s.Add(ctx, 1, 60, day1)
	if r, _ := s.Exceeded(ctx, 1, 100, 250, day1); r != "daily" {
		t.Fatalf("120 >= 100 should hit daily, got %q", r)
	}
	// next day: the daily counter starts from zero, the monthly one keeps accumulating
	day2 := day1.Add(24 * time.Hour)
	if r, _ := s.Exceeded(ctx, 1, 100, 250, day2); r != "" {
		t.Fatalf("new day should reset daily budget, got %q", r)
	}
	s.Add(ctx, 1, 130, day2)
	if r, _ := s.Exceeded(ctx, 1, 1000, 250, day2); r != "monthly" {
		t.Fatalf("250 >= 250 should hit monthly, got %q", r)
	}
	// other keys and zero limits are unaffected
	if r, _ := s.Exceeded(ctx, 2, 100, 250, day1); r != "" {
		t.Fatalf("other key should be unaffected, got %q", r)
	}
	if r, _ := s.Exceeded(ctx, 1, 0, 0, day1); r != "" {
		t.Fatalf("limit 0 means unlimited, got %q", r)
	}
}
