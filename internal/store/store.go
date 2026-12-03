// Package store keeps each day's picks and a record of every curation run in
// a SQLite file.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrBusy means another curation run is already under way.
var ErrBusy = errors.New("a curation run is already in progress")

// Pick is one recommended article.
type Pick struct {
	Day       string // YYYY-MM-DD, the reader's local date of the run
	Rank      int    // 1 is the best of the day
	Tag       string // FUN, WORK or WILDCARD
	Title     string
	Source    string
	URL       string
	Key       string // the URL with the parts that don't identify the article removed
	Domain    string
	Why       string
	Published string // YYYY-MM-DD, or "" when the article shows no date
	Evergreen bool
	CreatedAt time.Time
}

// Run is one attempt at a day's picks.
type Run struct {
	ID                  int64
	Day                 string
	StartedAt           time.Time
	FinishedAt          time.Time // zero while running
	Status              string    // running, ok or failed
	Error               string
	Model               string
	Picks               int
	Dropped             int
	CostUSD             float64 // what the run would cost at API prices
	Turns               int
	CredentialExpiresAt time.Time // when Claude's sign-in runs out, if it said
}

// Outcome is what a successful run records alongside its picks.
type Outcome struct {
	Model               string
	Dropped             int
	CostUSD             float64
	Turns               int
	CredentialExpiresAt time.Time
}

const (
	StatusRunning = "running"
	StatusOK      = "ok"
	StatusFailed  = "failed"
)

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS runs (
	id                    INTEGER PRIMARY KEY,
	day                   TEXT NOT NULL,
	started_at            TEXT NOT NULL,
	finished_at           TEXT,
	status                TEXT NOT NULL,
	error                 TEXT NOT NULL DEFAULT '',
	model                 TEXT NOT NULL DEFAULT '',
	picks                 INTEGER NOT NULL DEFAULT 0,
	dropped               INTEGER NOT NULL DEFAULT 0,
	cost_usd              REAL NOT NULL DEFAULT 0,
	turns                 INTEGER NOT NULL DEFAULT 0,
	credential_expires_at TEXT
);
CREATE INDEX IF NOT EXISTS runs_day ON runs (day, status);

CREATE TABLE IF NOT EXISTS picks (
	id         INTEGER PRIMARY KEY,
	run_id     INTEGER NOT NULL REFERENCES runs (id),
	day        TEXT NOT NULL,
	rank       INTEGER NOT NULL,
	tag        TEXT NOT NULL,
	title      TEXT NOT NULL,
	source     TEXT NOT NULL,
	url        TEXT NOT NULL,
	url_key    TEXT NOT NULL UNIQUE,
	domain     TEXT NOT NULL,
	why        TEXT NOT NULL,
	published  TEXT NOT NULL DEFAULT '',
	evergreen  INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS picks_day ON picks (day, rank);
`

// Open opens (creating if needed) the database at path.
func Open(path string) (*Store, error) {
	// Writes take the lock up front, so StartRun's check-then-insert can't race
	// a run started from another process (kubectl exec ... curio curate).
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// StartRun records that a run for day has begun. It returns ErrBusy if another
// run started within staleAfter and hasn't finished.
func (s *Store) StartRun(ctx context.Context, day, model string, now time.Time, staleAfter time.Duration) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var running int
	err = tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runs WHERE status = ? AND started_at > ?`,
		StatusRunning, ts(now.Add(-staleAfter))).Scan(&running)
	if err != nil {
		return 0, err
	}
	if running > 0 {
		return 0, ErrBusy
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO runs (day, started_at, status, model) VALUES (?, ?, ?, ?)`,
		day, ts(now), StatusRunning, model)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// FinishRun replaces day's picks with picks and marks the run successful.
func (s *Store) FinishRun(ctx context.Context, id int64, day string, picks []Pick, o Outcome, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM picks WHERE day = ?`, day); err != nil {
		return err
	}
	for _, p := range picks {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO picks (run_id, day, rank, tag, title, source, url, url_key, domain, why, published, evergreen, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, day, p.Rank, p.Tag, p.Title, p.Source, p.URL, p.Key, p.Domain, p.Why, p.Published, p.Evergreen, ts(now))
		if err != nil {
			return fmt.Errorf("save pick %q: %w", p.URL, err)
		}
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE runs SET status = ?, finished_at = ?, model = ?, picks = ?, dropped = ?, cost_usd = ?, turns = ?, credential_expires_at = ?
		WHERE id = ?`,
		StatusOK, ts(now), o.Model, len(picks), o.Dropped, o.CostUSD, o.Turns, nullTS(o.CredentialExpiresAt), id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// FailRun marks a run as failed with the reason.
func (s *Store) FailRun(ctx context.Context, id int64, reason string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status = ?, finished_at = ?, error = ? WHERE id = ?`,
		StatusFailed, ts(now), reason, id)
	return err
}

// FailRunning marks every unfinished run as failed. A run only lives as long
// as the process that started it, so at startup any left over were cut short.
func (s *Store) FailRunning(ctx context.Context, reason string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status = ?, finished_at = ?, error = ? WHERE status = ?`,
		StatusFailed, ts(now), reason, StatusRunning)
	return err
}

// Succeeded reports whether day already has a successful run.
func (s *Store) Succeeded(ctx context.Context, day string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runs WHERE day = ? AND status = ?`, day, StatusOK).Scan(&n)
	return n > 0, err
}

// LastRun returns the most recently started run, if there is one.
func (s *Store) LastRun(ctx context.Context) (Run, bool, error) {
	return s.oneRun(ctx, `SELECT `+runCols+` FROM runs ORDER BY started_at DESC, id DESC LIMIT 1`)
}

// LastSuccess returns the most recent successful run, if there is one.
func (s *Store) LastSuccess(ctx context.Context) (Run, bool, error) {
	return s.oneRun(ctx, `SELECT `+runCols+` FROM runs WHERE status = ? ORDER BY started_at DESC, id DESC LIMIT 1`, StatusOK)
}

// RunCounts returns how many runs have ended in each status.
func (s *Store) RunCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM runs GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

// Days returns up to limit days that have picks, newest first.
func (s *Store) Days(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT day FROM picks ORDER BY day DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		days = append(days, d)
	}
	return days, rows.Err()
}

// DayPicks returns day's picks in rank order.
func (s *Store) DayPicks(ctx context.Context, day string) ([]Pick, error) {
	return s.picks(ctx, `WHERE day = ? ORDER BY rank`, day)
}

// PicksBetween returns picks from days in [from, to), newest day first, each
// day in rank order.
func (s *Store) PicksBetween(ctx context.Context, from, to string) ([]Pick, error) {
	return s.picks(ctx, `WHERE day >= ? AND day < ? ORDER BY day DESC, rank`, from, to)
}

// KnownKeys returns the key of every article ever picked, except on day
// (whose picks a new run for that day replaces).
func (s *Store) KnownKeys(ctx context.Context, exceptDay string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT url_key FROM picks WHERE day <> ?`, exceptDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys[k] = true
	}
	return keys, rows.Err()
}

const runCols = `id, day, started_at, COALESCE(finished_at, ''), status, error, model, picks, dropped, cost_usd, turns, COALESCE(credential_expires_at, '')`

func (s *Store) oneRun(ctx context.Context, query string, args ...any) (Run, bool, error) {
	var r Run
	var started, finished, expires string
	err := s.db.QueryRowContext(ctx, query, args...).Scan(
		&r.ID, &r.Day, &started, &finished, &r.Status, &r.Error, &r.Model,
		&r.Picks, &r.Dropped, &r.CostUSD, &r.Turns, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, false, nil
	}
	if err != nil {
		return Run{}, false, err
	}
	r.StartedAt = parseTS(started)
	r.FinishedAt = parseTS(finished)
	r.CredentialExpiresAt = parseTS(expires)
	return r, true, nil
}

func (s *Store) picks(ctx context.Context, where string, args ...any) ([]Pick, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT day, rank, tag, title, source, url, url_key, domain, why, published, evergreen, created_at
		FROM picks `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var picks []Pick
	for rows.Next() {
		var p Pick
		var created string
		if err := rows.Scan(&p.Day, &p.Rank, &p.Tag, &p.Title, &p.Source, &p.URL, &p.Key,
			&p.Domain, &p.Why, &p.Published, &p.Evergreen, &created); err != nil {
			return nil, err
		}
		p.CreatedAt = parseTS(created)
		picks = append(picks, p)
	}
	return picks, rows.Err()
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func nullTS(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

func parseTS(s string) time.Time {
	if strings.TrimSpace(s) == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
