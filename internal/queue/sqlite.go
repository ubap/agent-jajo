package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"pr-agy-bot/internal/domain"
)

const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusFailed  = "failed"

	MetaStartedAt = "started_at"
)

// Job represents a persisted queue item in SQLite.
type Job struct {
	ID         int64
	EventKey   string
	Repo       string
	EventType  domain.EventType
	PRNumber   int
	CommentID  int64
	RootID     int64
	CommitSHA  string
	Author     string
	Body       string
	Path       string
	Position   *int
	Line       *int
	CreatedAt  time.Time
	Status     string
	Attempts   int
	NextRunAt  time.Time
	LastError  string
	EnqueuedAt time.Time
	UpdatedAt  time.Time
}

// ToEvent converts a Job back into a domain.CommentEvent.
func (j *Job) ToEvent() domain.CommentEvent {
	return domain.CommentEvent{
		EventKey:  j.EventKey,
		Repo:      j.Repo,
		Type:      j.EventType,
		PRNumber:  j.PRNumber,
		CommentID: j.CommentID,
		RootID:    j.RootID,
		CommitSHA: j.CommitSHA,
		Author:    j.Author,
		Body:      j.Body,
		Path:      j.Path,
		Position:  j.Position,
		Line:      j.Line,
		CreatedAt: j.CreatedAt,
	}
}

// QueueStats holds counts of jobs by status.
type QueueStats struct {
	Pending int64 `json:"pending"`
	Running int64 `json:"running"`
	Done    int64 `json:"done"`
	Failed  int64 `json:"failed"`
}

// ETagEntry caches a GitHub HTTP response alongside its ETag and next-page link.
type ETagEntry struct {
	Endpoint  string
	ETag      string
	Body      []byte
	NextURL   string
	UpdatedAt time.Time
}

// Store wraps a pure-Go SQLite database for jobs, ETags, and metadata.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the SQLite database and applies schema migrations.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("sqlite path must not be empty")
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, fmt.Errorf("create sqlite dir: %w", err)
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}

	// Single connection eliminates concurrent SQLITE_BUSY writer contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
	}
	if path != ":memory:" {
		pragmas = append([]string{"PRAGMA journal_mode = WAL;"}, pragmas...)
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS jobs (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	event_key   TEXT NOT NULL UNIQUE,
	repo        TEXT NOT NULL,
	event_type  TEXT NOT NULL,
	pr_number   INTEGER NOT NULL DEFAULT 0,
	comment_id  INTEGER NOT NULL,
	root_id     INTEGER NOT NULL,
	commit_sha  TEXT NOT NULL DEFAULT '',
	author      TEXT NOT NULL,
	body        TEXT NOT NULL,
	path        TEXT NOT NULL DEFAULT '',
	position    INTEGER,
	line        INTEGER,
	created_at  TEXT NOT NULL,
	status      TEXT NOT NULL DEFAULT 'pending',
	attempts    INTEGER NOT NULL DEFAULT 0,
	next_run_at TEXT NOT NULL,
	last_error  TEXT NOT NULL DEFAULT '',
	enqueued_at TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_jobs_status_next_run ON jobs(status, next_run_at, id);

CREATE TABLE IF NOT EXISTS etags (
	endpoint   TEXT PRIMARY KEY,
	etag       TEXT NOT NULL,
	body       BLOB NOT NULL,
	next_url   TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	return nil
}

// Enqueue inserts a CommentEvent idempotently using UNIQUE(event_key).
// Returns true if a new job was inserted, false if it already existed.
func (s *Store) Enqueue(ctx context.Context, ev domain.CommentEvent) (bool, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	eventKey := ev.EventKey
	if eventKey == "" {
		eventKey = domain.MakeEventKey(ev.Repo, ev.Type, ev.CommentID)
	}
	rootID := ev.RootID
	if rootID == 0 {
		rootID = ev.CommentID
	}
	createdAt := ev.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	var pos, line sql.NullInt64
	if ev.Position != nil {
		pos = sql.NullInt64{Int64: int64(*ev.Position), Valid: true}
	}
	if ev.Line != nil {
		line = sql.NullInt64{Int64: int64(*ev.Line), Valid: true}
	}

	res, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO jobs (
	event_key, repo, event_type, pr_number, comment_id, root_id,
	commit_sha, author, body, path, position, line,
	created_at, status, attempts, next_run_at, last_error, enqueued_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, '', ?, ?)`,
		eventKey, ev.Repo, string(ev.Type), ev.PRNumber, ev.CommentID, rootID,
		ev.CommitSHA, ev.Author, ev.Body, ev.Path, pos, line,
		createdAt.Format(time.RFC3339Nano), StatusPending, now, now, now,
	)
	if err != nil {
		return false, fmt.Errorf("enqueue job %s: %w", eventKey, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// HasActiveOrDoneJob returns true if eventKey already exists with pending, running, or done status.
func (s *Store) HasActiveOrDoneJob(ctx context.Context, eventKey string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
SELECT 1 FROM jobs WHERE event_key = ? AND status IN (?, ?, ?) LIMIT 1`,
		eventKey, StatusPending, StatusRunning, StatusDone,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// RecoverOrphaned resets any jobs left in "running" state (e.g. after a crash) back to "pending".
func (s *Store) RecoverOrphaned(ctx context.Context) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, next_run_at = ?, updated_at = ? WHERE status = ?`,
		StatusPending, now, now, StatusRunning,
	)
	if err != nil {
		return 0, fmt.Errorf("recover orphaned jobs: %w", err)
	}
	return res.RowsAffected()
}

// ClaimNext atomically picks the earliest runnable pending job and marks it running.
// Returns (nil, nil) if no job is currently ready.
func (s *Store) ClaimNext(ctx context.Context, now time.Time) (*Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	nowStr := now.UTC().Format(time.RFC3339Nano)

	var (
		j          Job
		eventType  string
		pos, line  sql.NullInt64
		createdStr string
		nextRunStr string
		enqStr     string
		updStr     string
	)
	err = tx.QueryRowContext(ctx, `
SELECT id, event_key, repo, event_type, pr_number, comment_id, root_id,
       commit_sha, author, body, path, position, line,
       created_at, status, attempts, next_run_at, last_error, enqueued_at, updated_at
FROM jobs
WHERE status = ? AND next_run_at <= ?
ORDER BY next_run_at ASC, id ASC
LIMIT 1`, StatusPending, nowStr).Scan(
		&j.ID, &j.EventKey, &j.Repo, &eventType, &j.PRNumber, &j.CommentID, &j.RootID,
		&j.CommitSHA, &j.Author, &j.Body, &j.Path, &pos, &line,
		&createdStr, &j.Status, &j.Attempts, &nextRunStr, &j.LastError, &enqStr, &updStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select next job: %w", err)
	}

	j.EventType = domain.EventType(eventType)
	if pos.Valid {
		v := int(pos.Int64)
		j.Position = &v
	}
	if line.Valid {
		v := int(line.Int64)
		j.Line = &v
	}
	j.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	j.NextRunAt, _ = time.Parse(time.RFC3339Nano, nextRunStr)
	j.EnqueuedAt, _ = time.Parse(time.RFC3339Nano, enqStr)
	j.UpdatedAt = now.UTC()
	j.Status = StatusRunning
	j.Attempts++

	if _, err := tx.ExecContext(ctx, `
UPDATE jobs SET status = ?, attempts = ?, updated_at = ? WHERE id = ?`,
		StatusRunning, j.Attempts, nowStr, j.ID,
	); err != nil {
		return nil, fmt.Errorf("claim job %d: %w", j.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &j, nil
}

// MarkDone marks a job as completed.
func (s *Store) MarkDone(ctx context.Context, id int64) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, last_error = '', updated_at = ? WHERE id = ?`,
		StatusDone, now, id,
	)
	return err
}

// MarkRetryOrFailed either schedules a retry with backoff or marks the job permanently failed
// when attempts >= maxAttempts. Returns failed=true when marked failed.
func (s *Store) MarkRetryOrFailed(ctx context.Context, id int64, maxAttempts int, backoff time.Duration, errMsg string) (bool, error) {
	now := time.Now().UTC()
	var attempts int
	if err := s.db.QueryRowContext(ctx, `SELECT attempts FROM jobs WHERE id = ?`, id).Scan(&attempts); err != nil {
		return false, err
	}
	if attempts >= maxAttempts {
		_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, last_error = ?, updated_at = ? WHERE id = ?`,
			StatusFailed, truncateErr(errMsg), now.Format(time.RFC3339Nano), id,
		)
		return true, err
	}
	nextRun := now.Add(backoff).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, next_run_at = ?, last_error = ?, updated_at = ? WHERE id = ?`,
		StatusPending, nextRun, truncateErr(errMsg), now.Format(time.RFC3339Nano), id,
	)
	return false, err
}

// RequeueWithoutPenalty returns a job to pending without consuming an attempt (e.g. OAuth expired).
func (s *Store) RequeueWithoutPenalty(ctx context.Context, id int64, delay time.Duration, errMsg string) error {
	now := time.Now().UTC()
	nextRun := now.Add(delay).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?,
    attempts = CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
    next_run_at = ?,
    last_error = ?,
    updated_at = ?
WHERE id = ?`,
		StatusPending, nextRun, truncateErr(errMsg), now.Format(time.RFC3339Nano), id,
	)
	return err
}

// Stats returns the current job counts grouped by status.
func (s *Store) Stats(ctx context.Context) (QueueStats, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM jobs GROUP BY status`)
	if err != nil {
		return QueueStats{}, err
	}
	defer func() { _ = rows.Close() }()

	var stats QueueStats
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return QueueStats{}, err
		}
		switch status {
		case StatusPending:
			stats.Pending = count
		case StatusRunning:
			stats.Running = count
		case StatusDone:
			stats.Done = count
		case StatusFailed:
			stats.Failed = count
		}
	}
	return stats, rows.Err()
}

// GetETag retrieves a cached ETag entry for an endpoint URL.
func (s *Store) GetETag(ctx context.Context, endpoint string) (ETagEntry, bool, error) {
	var (
		e      ETagEntry
		updStr string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT endpoint, etag, body, next_url, updated_at FROM etags WHERE endpoint = ?`, endpoint,
	).Scan(&e.Endpoint, &e.ETag, &e.Body, &e.NextURL, &updStr)
	if errors.Is(err, sql.ErrNoRows) {
		return ETagEntry{}, false, nil
	}
	if err != nil {
		return ETagEntry{}, false, err
	}
	e.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updStr)
	return e, true, nil
}

// SaveETag persists an ETag response entry for an endpoint URL.
func (s *Store) SaveETag(ctx context.Context, e ETagEntry) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO etags (endpoint, etag, body, next_url, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(endpoint) DO UPDATE SET
	etag = excluded.etag,
	body = excluded.body,
	next_url = excluded.next_url,
	updated_at = excluded.updated_at`,
		e.Endpoint, e.ETag, e.Body, e.NextURL, now,
	)
	return err
}

// GetMeta retrieves a string value from the meta table.
func (s *Store) GetMeta(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetMeta upserts a key/value pair into the meta table.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO meta (key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// EnsureStartedAt returns the effective minimum timestamp for ignoring old comments.
// If sinceOverride is provided, it takes precedence (and is stored if no started_at exists yet).
// Otherwise, it reads started_at from meta or initializes it to now (UTC) and persists it.
func (s *Store) EnsureStartedAt(ctx context.Context, sinceOverride *time.Time) (time.Time, error) {
	if sinceOverride != nil {
		t := sinceOverride.UTC()
		if _, ok, err := s.GetMeta(ctx, MetaStartedAt); err == nil && !ok {
			_ = s.SetMeta(ctx, MetaStartedAt, t.Format(time.RFC3339Nano))
		}
		return t, nil
	}

	raw, ok, err := s.GetMeta(ctx, MetaStartedAt)
	if err != nil {
		return time.Time{}, err
	}
	if ok {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err == nil {
			return parsed.UTC(), nil
		}
	}

	now := time.Now().UTC()
	if err := s.SetMeta(ctx, MetaStartedAt, now.Format(time.RFC3339Nano)); err != nil {
		return time.Time{}, err
	}
	return now, nil
}

func truncateErr(s string) string {
	const maxLen = 2000
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "...(truncated)"
}
