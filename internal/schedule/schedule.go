// Package schedule runs the day's curation once a day, at a set local time,
// catching up when the app was down at that time and retrying when a run
// fails.
package schedule

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Clock is a time of day.
type Clock struct{ Hour, Minute int }

// ParseClock reads "HH:MM".
func ParseClock(s string) (Clock, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return Clock{}, fmt.Errorf("time of day %q: want HH:MM", s)
	}
	return Clock{t.Hour(), t.Minute()}, nil
}

func (c Clock) String() string { return fmt.Sprintf("%02d:%02d", c.Hour, c.Minute) }

type Scheduler struct {
	At       Clock
	Location *time.Location
	// Attempts is how many runs a day may make in this process before giving up
	// until tomorrow. It isn't kept across restarts: a restart (after a new
	// token is stored, say) gets a fresh go.
	Attempts   int
	RetryAfter time.Duration
	Succeeded  func(ctx context.Context, day string) (bool, error)
	Run        func(ctx context.Context, now time.Time) error
	Log        *slog.Logger

	mu       sync.Mutex
	tries    map[string]int
	lastTry  time.Time
	inFlight bool
}

// Next returns the next scheduled time after now.
func (s *Scheduler) Next(now time.Time) time.Time {
	local := now.In(s.Location)
	slot := time.Date(local.Year(), local.Month(), local.Day(), s.At.Hour, s.At.Minute, 0, 0, s.Location)
	if !slot.After(local) {
		slot = time.Date(local.Year(), local.Month(), local.Day()+1, s.At.Hour, s.At.Minute, 0, 0, s.Location)
	}
	return slot
}

// due says whether a run should start now, and for which day.
func (s *Scheduler) due(ctx context.Context, now time.Time) (string, bool, error) {
	local := now.In(s.Location)
	day := local.Format("2006-01-02")
	slot := time.Date(local.Year(), local.Month(), local.Day(), s.At.Hour, s.At.Minute, 0, 0, s.Location)
	if local.Before(slot) {
		return day, false, nil
	}
	s.mu.Lock()
	busy, tries, last := s.inFlight, s.tries[day], s.lastTry
	s.mu.Unlock()
	if busy || tries >= s.Attempts || (tries > 0 && now.Sub(last) < s.RetryAfter) {
		return day, false, nil
	}
	done, err := s.Succeeded(ctx, day)
	if err != nil || done {
		return day, false, err
	}
	return day, true, nil
}

// Tick starts the day's run if one is due, and waits for it.
func (s *Scheduler) Tick(ctx context.Context, now time.Time) {
	day, ok, err := s.due(ctx, now)
	if err != nil {
		s.Log.Error("checking the schedule", "err", err)
		return
	}
	if !ok {
		return
	}
	s.mu.Lock()
	if s.tries == nil {
		s.tries = map[string]int{}
	}
	s.tries[day]++
	attempt := s.tries[day]
	s.lastTry = now
	s.inFlight = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight = false
		s.mu.Unlock()
	}()

	s.Log.Info("curating", "day", day, "attempt", attempt)
	if err := s.Run(ctx, now); err != nil {
		s.Log.Error("curation failed", "day", day, "attempt", attempt, "of", s.Attempts, "err", err)
		return
	}
	s.Log.Info("curated", "day", day)
}

// Loop checks every minute until ctx ends, starting straight away so a run
// missed while the app was down happens at startup.
func (s *Scheduler) Loop(ctx context.Context) {
	s.Log.Info("scheduled", "at", s.At.String(), "timezone", s.Location.String(), "next", s.Next(time.Now()).Format(time.RFC3339))
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		s.Tick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
