package queue

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"pr-agy-bot/internal/domain"
)

func TestSQLiteQueueLifecycle(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	ev := domain.CommentEvent{
		EventKey:  domain.MakeEventKey("ubap/go-shop", domain.EventTypeIssueComment, 42),
		Repo:      "ubap/go-shop",
		Type:      domain.EventTypeIssueComment,
		PRNumber:  20,
		CommentID: 42,
		RootID:    42,
		CommitSHA: "abc123",
		Author:    "ubap",
		Body:      "@gemini check this",
		CreatedAt: time.Now().UTC(),
	}

	// Idempotent enqueue.
	inserted, err := store.Enqueue(ctx, ev)
	if err != nil || !inserted {
		t.Fatalf("first Enqueue = (%v, %v), want (true, nil)", inserted, err)
	}
	inserted, err = store.Enqueue(ctx, ev)
	if err != nil || inserted {
		t.Fatalf("duplicate Enqueue = (%v, %v), want (false, nil)", inserted, err)
	}

	active, err := store.HasActiveOrDoneJob(ctx, ev.EventKey)
	if err != nil || !active {
		t.Fatalf("HasActiveOrDoneJob = (%v, %v), want (true, nil)", active, err)
	}

	// Claim and simulate crash recovery.
	job, err := store.ClaimNext(ctx, time.Now().UTC())
	if err != nil || job == nil {
		t.Fatalf("ClaimNext = (%v, %v), want non-nil job", job, err)
	}
	if job.Attempts != 1 || job.Status != StatusRunning {
		t.Fatalf("unexpected claimed job state: %+v", job)
	}

	recovered, err := store.RecoverOrphaned(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverOrphaned = (%d, %v), want (1, nil)", recovered, err)
	}

	// Re-claim and requeue without penalty (OAuth expiry scenario).
	job, err = store.ClaimNext(ctx, time.Now().UTC())
	if err != nil || job == nil || job.Attempts != 2 {
		t.Fatalf("ClaimNext after recover = (%+v, %v), want attempts=2", job, err)
	}
	if err := store.RequeueWithoutPenalty(ctx, job.ID, 0, "auth expired"); err != nil {
		t.Fatalf("RequeueWithoutPenalty: %v", err)
	}
	job, err = store.ClaimNext(ctx, time.Now().UTC())
	if err != nil || job == nil || job.Attempts != 2 {
		t.Fatalf("ClaimNext after requeue without penalty = (%+v, %v), want attempts=2", job, err)
	}

	// Retry then permanent failure on max_attempts=3.
	failed, err := store.MarkRetryOrFailed(ctx, job.ID, 3, 0, "transient error")
	if err != nil || failed {
		t.Fatalf("MarkRetryOrFailed(attempt 2/3) = (%v, %v), want (false, nil)", failed, err)
	}
	job, err = store.ClaimNext(ctx, time.Now().UTC())
	if err != nil || job == nil || job.Attempts != 3 {
		t.Fatalf("ClaimNext(attempt 3) = (%+v, %v)", job, err)
	}
	failed, err = store.MarkRetryOrFailed(ctx, job.ID, 3, 0, "fatal error")
	if err != nil || !failed {
		t.Fatalf("MarkRetryOrFailed(attempt 3/3) = (%v, %v), want (true, nil)", failed, err)
	}

	stats, err := store.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Failed != 1 || stats.Pending != 0 || stats.Running != 0 || stats.Done != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestETagAndMetaPersistence(t *testing.T) {
	ctx := context.Background()
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.SaveETag(ctx, ETagEntry{
		Endpoint: "https://api.github.com/repos/ubap/go-shop/pulls",
		ETag:     `W/"abc123"`,
		Body:     []byte(`[{"number":1}]`),
		NextURL:  "https://api.github.com/repos/ubap/go-shop/pulls?page=2",
	}); err != nil {
		t.Fatalf("SaveETag: %v", err)
	}

	got, ok, err := store.GetETag(ctx, "https://api.github.com/repos/ubap/go-shop/pulls")
	if err != nil || !ok {
		t.Fatalf("GetETag = (%+v, %v, %v)", got, ok, err)
	}
	if got.ETag != `W/"abc123"` || string(got.Body) != `[{"number":1}]` {
		t.Fatalf("unexpected etag entry: %+v", got)
	}

	t1, err := store.EnsureStartedAt(ctx, nil)
	if err != nil {
		t.Fatalf("EnsureStartedAt init: %v", err)
	}
	t2, err := store.EnsureStartedAt(ctx, nil)
	if err != nil {
		t.Fatalf("EnsureStartedAt reload: %v", err)
	}
	if !t1.Equal(t2) {
		t.Fatalf("EnsureStartedAt mismatch: %v vs %v", t1, t2)
	}
}
