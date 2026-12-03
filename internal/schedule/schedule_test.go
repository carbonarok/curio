package schedule

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

var london, _ = time.LoadLocation("Europe/London")

type fake struct {
	done map[string]bool
	runs []time.Time
	fail bool
}

func newScheduler(f *fake) *Scheduler {
	return &Scheduler{
		At: Clock{6, 30}, Location: london, Attempts: 3, RetryAfter: 45 * time.Minute,
		Succeeded: func(_ context.Context, day string) (bool, error) { return f.done[day], nil },
		Run: func(_ context.Context, now time.Time) error {
			f.runs = append(f.runs, now)
			if f.fail {
				return errors.New("usage limit")
			}
			f.done[now.In(london).Format("2006-01-02")] = true
			return nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func at(day, hhmm string) time.Time {
	t, _ := time.ParseInLocation("2006-01-02 15:04", day+" "+hhmm, london)
	return t
}

func TestRunsOnceADayFromTheSlot(t *testing.T) {
	ctx := context.Background()
	f := &fake{done: map[string]bool{}}
	s := newScheduler(f)

	s.Tick(ctx, at("2026-12-03", "06:29"))
	if len(f.runs) != 0 {
		t.Fatal("ran before 06:30")
	}
	s.Tick(ctx, at("2026-12-03", "06:30"))
	s.Tick(ctx, at("2026-12-03", "06:31"))
	s.Tick(ctx, at("2026-12-03", "23:59"))
	if len(f.runs) != 1 {
		t.Fatalf("ran %d times on one day", len(f.runs))
	}
	// Down at 06:30 the next day: catches up when it's back.
	s.Tick(ctx, at("2026-12-04", "11:12"))
	if len(f.runs) != 2 {
		t.Fatalf("didn't catch up a missed day")
	}
}

func TestRetriesAFailedDayAFewTimes(t *testing.T) {
	ctx := context.Background()
	f := &fake{done: map[string]bool{}, fail: true}
	s := newScheduler(f)

	for _, hhmm := range []string{"06:30", "06:31", "07:14", "07:15", "08:00", "08:45", "09:30", "12:00"} {
		s.Tick(ctx, at("2026-12-03", hhmm))
	}
	// 06:30, then 07:15 and 08:00 (45 minutes apart); then it gives up for the day.
	if len(f.runs) != 3 {
		t.Fatalf("made %d attempts, want 3", len(f.runs))
	}
	s.Tick(ctx, at("2026-12-04", "06:30"))
	if len(f.runs) != 4 {
		t.Fatal("a new day should get fresh attempts")
	}
}

func TestAlreadyDoneTodaySkips(t *testing.T) {
	f := &fake{done: map[string]bool{"2026-12-03": true}}
	s := newScheduler(f)
	s.Tick(context.Background(), at("2026-12-03", "09:00"))
	if len(f.runs) != 0 {
		t.Fatal("re-ran a day that already succeeded (by an earlier process, say)")
	}
}

func TestNextAcrossTheClockChange(t *testing.T) {
	s := &Scheduler{At: Clock{6, 30}, Location: london}
	// The clocks go forward at 01:00 UTC on Sunday 28 March 2027.
	next := s.Next(at("2027-03-27", "07:00"))
	if got := next.Format("2006-01-02 15:04 MST"); got != "2027-03-28 06:30 BST" {
		t.Fatalf("next = %s", got)
	}
	if _, err := ParseClock("6.30"); err == nil {
		t.Fatal("ParseClock accepted 6.30")
	}
}
