package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "curio.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func pick(day string, rank int, key string) Pick {
	return Pick{Day: day, Rank: rank, Tag: "FUN", Title: "T " + key, Source: "S", URL: "https://" + key, Key: key, Domain: key, Why: "because"}
}

func TestOnlyOneRunAtATime(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	now := time.Date(2026, 12, 3, 6, 30, 0, 0, time.UTC)

	if _, err := s.StartRun(ctx, "2026-12-03", "opus", now, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRun(ctx, "2026-12-03", "opus", now.Add(time.Minute), time.Hour); !errors.Is(err, ErrBusy) {
		t.Fatalf("second run: got %v, want ErrBusy", err)
	}
	// A run that has been "running" longer than staleAfter no longer blocks.
	if _, err := s.StartRun(ctx, "2026-12-03", "opus", now.Add(2*time.Hour), time.Hour); err != nil {
		t.Fatalf("after the stale window: %v", err)
	}
}

func TestFinishingADayReplacesItsPicks(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	now := time.Date(2026, 12, 3, 6, 30, 0, 0, time.UTC)

	id, _ := s.StartRun(ctx, "2026-12-02", "opus", now.Add(-24*time.Hour), time.Hour)
	if err := s.FinishRun(ctx, id, "2026-12-02", []Pick{pick("2026-12-02", 1, "old")}, Outcome{}, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	id, _ = s.StartRun(ctx, "2026-12-03", "opus", now, time.Hour)
	if err := s.FinishRun(ctx, id, "2026-12-03", []Pick{pick("2026-12-03", 1, "a"), pick("2026-12-03", 2, "b")}, Outcome{Model: "claude-opus-5-5", Dropped: 1}, now); err != nil {
		t.Fatal(err)
	}
	// A second run for the same day replaces the first one's picks.
	id, _ = s.StartRun(ctx, "2026-12-03", "opus", now.Add(time.Hour), time.Hour)
	if err := s.FinishRun(ctx, id, "2026-12-03", []Pick{pick("2026-12-03", 1, "a"), pick("2026-12-03", 2, "c")}, Outcome{}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	today, err := s.DayPicks(ctx, "2026-12-03")
	if err != nil {
		t.Fatal(err)
	}
	if len(today) != 2 || today[0].Key != "a" || today[1].Key != "c" {
		t.Fatalf("today's picks = %+v", today)
	}
	known, _ := s.KnownKeys(ctx, "2026-12-03")
	if !known["old"] || known["a"] {
		t.Fatalf("known keys except today = %v", known)
	}
	days, _ := s.Days(ctx, 10)
	if len(days) != 2 || days[0] != "2026-12-03" {
		t.Fatalf("days = %v", days)
	}
	between, _ := s.PicksBetween(ctx, "2026-12-01", "2026-12-04")
	if len(between) != 3 || between[0].Day != "2026-12-03" || between[2].Day != "2026-12-02" {
		t.Fatalf("picks between = %+v", between)
	}
	ok, _ := s.Succeeded(ctx, "2026-12-03")
	if !ok {
		t.Fatal("2026-12-03 should have succeeded")
	}
}

func TestRunHistory(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	now := time.Date(2026, 12, 3, 6, 30, 0, 0, time.UTC)
	expires := now.Add(300 * 24 * time.Hour)

	id, _ := s.StartRun(ctx, "2026-12-03", "opus", now, time.Hour)
	s.FinishRun(ctx, id, "2026-12-03", []Pick{pick("2026-12-03", 1, "a")}, Outcome{CostUSD: 1.25, Turns: 40, CredentialExpiresAt: expires}, now)
	id, _ = s.StartRun(ctx, "2026-12-04", "opus", now.Add(24*time.Hour), time.Hour)
	s.FailRun(ctx, id, "usage limit reached", now.Add(24*time.Hour))
	s.StartRun(ctx, "2026-12-04", "opus", now.Add(25*time.Hour), time.Hour)
	if err := s.FailRunning(ctx, "interrupted", now.Add(26*time.Hour)); err != nil {
		t.Fatal(err)
	}

	last, ok, _ := s.LastRun(ctx)
	if !ok || last.Status != StatusFailed || last.Error != "interrupted" {
		t.Fatalf("last run = %+v", last)
	}
	good, ok, _ := s.LastSuccess(ctx)
	if !ok || good.Day != "2026-12-03" || good.CostUSD != 1.25 || !good.CredentialExpiresAt.Equal(expires) {
		t.Fatalf("last success = %+v", good)
	}
	counts, _ := s.RunCounts(ctx)
	if counts[StatusOK] != 1 || counts[StatusFailed] != 2 {
		t.Fatalf("counts = %v", counts)
	}
}
