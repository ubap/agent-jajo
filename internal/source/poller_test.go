package source

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"pr-agy-bot/internal/config"
	"pr-agy-bot/internal/domain"
	gh "pr-agy-bot/internal/github"
)

type fakeGHReader struct {
	prs            []gh.PullRequest
	reviewComments map[int][]gh.ReviewComment
	issueComments  map[int][]gh.IssueComment
	reviews        map[int][]gh.PRReview
	commits        map[int][]gh.PRCommit
	commitComments map[string][]gh.CommitComment
	issueNotMod    bool
}

func (f *fakeGHReader) ListOpenPRs(_ context.Context, _ bool) ([]gh.PullRequest, bool, error) {
	return f.prs, false, nil
}
func (f *fakeGHReader) GetPR(_ context.Context, prNumber int, _ bool) (gh.PullRequest, bool, error) {
	for _, pr := range f.prs {
		if pr.Number == prNumber {
			return pr, false, nil
		}
	}
	return gh.PullRequest{}, false, nil
}
func (f *fakeGHReader) ListPRReviewComments(_ context.Context, prNumber int, _ bool) ([]gh.ReviewComment, bool, error) {
	return f.reviewComments[prNumber], false, nil
}
func (f *fakeGHReader) ListIssueComments(_ context.Context, prNumber int, _ bool) ([]gh.IssueComment, bool, error) {
	return f.issueComments[prNumber], f.issueNotMod, nil
}
func (f *fakeGHReader) ListPRReviews(_ context.Context, prNumber int, _ bool) ([]gh.PRReview, bool, error) {
	return f.reviews[prNumber], false, nil
}
func (f *fakeGHReader) ListPRCommits(_ context.Context, prNumber int, _ bool) ([]gh.PRCommit, bool, error) {
	return f.commits[prNumber], false, nil
}
func (f *fakeGHReader) ListCommitComments(_ context.Context, sha string, _ bool) ([]gh.CommitComment, bool, error) {
	return f.commitComments[sha], false, nil
}

type fakeJobChecker struct {
	existing map[string]bool
}

func (f *fakeJobChecker) HasActiveOrDoneJob(_ context.Context, eventKey string) (bool, error) {
	return f.existing[eventKey], nil
}

func int64Ptr(v int64) *int64 { return &v }
func intPtr(v int) *int       { return &v }

func testConfig() *config.Config {
	cfg := &config.Config{
		GitHub: config.GitHubConfig{
			Repo:                "ubap/go-shop",
			Token:               "tok",
			AllowedAuthors:      []string{"ubap"},
			Trigger:             "@gemini",
			FastTrigger:         "@gemini-fast",
			WatchCommitComments: true,
		},
		Sources: config.SourcesConfig{
			Poller: config.PollerSourceConfig{Enabled: true, Interval: 15 * time.Second},
		},
		Agent: config.AgentConfig{
			MaxConcurrency: 1,
			MaxAttempts:    3,
			PromptMode:     "auto",
		},
	}
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	return cfg
}

func TestPollerThreadRulesAndFiltering(t *testing.T) {
	startedAt := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	after := startedAt.Add(2 * time.Minute)
	before := startedAt.Add(-5 * time.Minute)

	reader := &fakeGHReader{
		prs: []gh.PullRequest{
			{Number: 20, Head: gh.GitRef{SHA: "headsha"}},
		},
		reviewComments: map[int][]gh.ReviewComment{
			20: {
				// Thread 1 (root 100): user triggers, bot already replied as last comment -> must NOT emit.
				{ID: 100, User: gh.User{Login: "ubap"}, Body: "@gemini check this", CommitID: "c1", CreatedAt: after},
				{ID: 101, InReplyToID: int64Ptr(100), User: gh.User{Login: "ubap"}, Body: "ok\n" + domain.ReplyMarker(domain.EventTypePRReviewComment, 100), CommitID: "c1", CreatedAt: after.Add(time.Second)},

				// Thread 2 (root 200): bot replied to 200, then ubap asked follow-up 202 with @gemini-fast -> MUST emit 202 with root_id=200.
				{ID: 200, User: gh.User{Login: "ubap"}, Body: "@gemini initial", CommitID: "c2", CreatedAt: after},
				{ID: 201, InReplyToID: int64Ptr(200), User: gh.User{Login: "ubap"}, Body: "reply\n" + domain.ReplyMarker(domain.EventTypePRReviewComment, 200), CommitID: "c2", CreatedAt: after.Add(time.Second)},
				{ID: 202, InReplyToID: int64Ptr(200), User: gh.User{Login: "ubap"}, Body: "@gemini-fast follow up", CommitID: "c2b", Path: "main.go", Line: intPtr(42), CreatedAt: after.Add(2 * time.Second)},

				// Thread 3 (root 300): created BEFORE startedAt -> must NOT emit.
				{ID: 300, User: gh.User{Login: "ubap"}, Body: "@gemini old question", CommitID: "c3", CreatedAt: before},

				// Thread 4 (root 400): unauthorized author -> must NOT emit.
				{ID: 400, User: gh.User{Login: "stranger"}, Body: "@gemini hack", CommitID: "c4", CreatedAt: after},

				// Thread 5 (root 500): already queued in SQLite -> must NOT emit.
				{ID: 500, User: gh.User{Login: "ubap"}, Body: "@gemini dup", CommitID: "c5", CreatedAt: after},

				// Thread 6 (root 600): user triggers, then ubap adds non-trigger reply 601 -> last comment has no trigger -> must NOT emit.
				{ID: 600, User: gh.User{Login: "ubap"}, Body: "@gemini help", CommitID: "c6", CreatedAt: after},
				{ID: 601, InReplyToID: int64Ptr(600), User: gh.User{Login: "ubap"}, Body: "never mind I fixed it", CommitID: "c6", CreatedAt: after.Add(time.Second)},
			},
		},
		issueComments: map[int][]gh.IssueComment{
			20: {
				{ID: 700, User: gh.User{Login: "ubap"}, Body: "@gemini summarize", CreatedAt: after},
				// Bot reply to review 800 already exists in issue comments -> review 800 must NOT emit.
				{ID: 701, User: gh.User{Login: "ubap"}, Body: "done\n" + domain.ReplyMarker(domain.EventTypePRReview, 800), CreatedAt: after.Add(time.Second)},
				// Bot comment containing trigger word -> must NOT emit.
				{ID: 702, User: gh.User{Login: "ubap"}, Body: "@gemini\n" + domain.ReplyMarker(domain.EventTypeIssueComment, 999), CreatedAt: after.Add(2 * time.Second)},
			},
		},
		reviews: map[int][]gh.PRReview{
			20: {
				{ID: 800, User: gh.User{Login: "ubap"}, Body: "@gemini already answered", State: "CHANGES_REQUESTED", SubmittedAt: after},
				{ID: 801, User: gh.User{Login: "ubap"}, Body: "@gemini please review overall", State: "COMMENTED", SubmittedAt: after},
				{ID: 802, User: gh.User{Login: "ubap"}, Body: "@gemini draft", State: "PENDING", SubmittedAt: after},
			},
		},
		commits: map[int][]gh.PRCommit{
			20: {{SHA: "commit123"}},
		},
		commitComments: map[string][]gh.CommitComment{
			"commit123": {
				{ID: 900, User: gh.User{Login: "ubap"}, Body: "@gemini commit question", CommitID: "commit123", Path: "pkg/a.go", Position: intPtr(5), CreatedAt: after},
			},
		},
	}

	checker := &fakeJobChecker{
		existing: map[string]bool{
			domain.MakeEventKey("ubap/go-shop", domain.EventTypePRReviewComment, 500): true,
		},
	}

	poller := NewPollerSource(testConfig(), reader, checker, startedAt, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var emitted []domain.CommentEvent
	count, err := poller.PollOnce(context.Background(), func(ev domain.CommentEvent) error {
		emitted = append(emitted, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("PollOnce error: %v", err)
	}
	if count != 4 || len(emitted) != 4 {
		t.Fatalf("expected 4 emitted events, got %d: %+v", len(emitted), emitted)
	}

	// Verify 1: inline thread follow-up 202 with root_id=200 and commit c2b.
	if emitted[0].Type != domain.EventTypePRReviewComment || emitted[0].CommentID != 202 || emitted[0].RootID != 200 || emitted[0].CommitSHA != "c2b" {
		t.Errorf("unexpected event[0]: %+v", emitted[0])
	}
	// Verify 2: issue comment 700.
	if emitted[1].Type != domain.EventTypeIssueComment || emitted[1].CommentID != 700 || emitted[1].CommitSHA != "headsha" {
		t.Errorf("unexpected event[1]: %+v", emitted[1])
	}
	// Verify 3: PR review summary 801 (800 already replied, 802 pending).
	if emitted[2].Type != domain.EventTypePRReview || emitted[2].CommentID != 801 {
		t.Errorf("unexpected event[2]: %+v", emitted[2])
	}
	// Verify 4: commit comment 900 preserving path and position.
	if emitted[3].Type != domain.EventTypeCommitComment || emitted[3].CommentID != 900 || emitted[3].Path != "pkg/a.go" || emitted[3].Position == nil || *emitted[3].Position != 5 {
		t.Errorf("unexpected event[3]: %+v", emitted[3])
	}
}

func TestMatchTrigger(t *testing.T) {
	cases := []struct {
		body    string
		matched bool
		isFast  bool
	}{
		{"@gemini please check", true, false},
		{"hey @GEMINI!", true, false},
		{"@gemini-fast quick check", true, true},
		{"@Gemini-Fast, look here", true, true},
		{"email me at foo@gemini.com", false, false},
		{"@gemini-other tool", false, false},
		{"no trigger here", false, false},
	}
	for _, tc := range cases {
		m, f := domain.MatchTrigger(tc.body, "@gemini", "@gemini-fast")
		if m != tc.matched || f != tc.isFast {
			t.Errorf("MatchTrigger(%q) = (%v, %v), want (%v, %v)", tc.body, m, f, tc.matched, tc.isFast)
		}
	}
}

func TestPollerUsesCachedIssueMarkersOn304(t *testing.T) {
	startedAt := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	after := startedAt.Add(time.Minute)

	reader := &fakeGHReader{
		prs:         []gh.PullRequest{{Number: 7, Head: gh.GitRef{SHA: "h"}}},
		issueNotMod: true,
		issueComments: map[int][]gh.IssueComment{
			7: {
				{ID: 1, User: gh.User{Login: "ubap"}, Body: domain.ReplyMarker(domain.EventTypePRReview, 55), CreatedAt: after},
			},
		},
		reviews: map[int][]gh.PRReview{
			7: {
				{ID: 55, User: gh.User{Login: "ubap"}, Body: "@gemini review", State: "COMMENTED", SubmittedAt: after},
			},
		},
	}
	poller := NewPollerSource(testConfig(), reader, nil, startedAt, slog.New(slog.NewTextHandler(io.Discard, nil)))
	count, err := poller.PollOnce(context.Background(), func(ev domain.CommentEvent) error {
		t.Fatalf("unexpected emitted event: %+v", ev)
		return nil
	})
	if err != nil {
		t.Fatalf("PollOnce error: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 emitted events, got %d", count)
	}
}

func TestPollerAutoReplyInBotThreads(t *testing.T) {
	startedAt := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	after := startedAt.Add(time.Minute)

	reader := &fakeGHReader{
		prs: []gh.PullRequest{{Number: 20, Head: gh.GitRef{SHA: "headsha"}}},
		reviewComments: map[int][]gh.ReviewComment{
			20: {
				// Bot already replied -> follow-up 202 WITHOUT trigger MUST emit.
				{ID: 200, User: gh.User{Login: "ubap"}, Body: "@gemini initial", CommitID: "c2", CreatedAt: after},
				{ID: 201, InReplyToID: int64Ptr(200), User: gh.User{Login: "bot-jajo[bot]"}, Body: "answer\n" + domain.ReplyMarker(domain.EventTypePRReviewComment, 200), CommitID: "c2", CreatedAt: after.Add(time.Second)},
				{ID: 202, InReplyToID: int64Ptr(200), User: gh.User{Login: "ubap"}, Body: "why is that?", CommitID: "c2", Path: "main.go", Line: intPtr(10), CreatedAt: after.Add(2 * time.Second)},

				// No bot reply in thread -> follow-up 301 WITHOUT trigger must NOT emit.
				{ID: 300, User: gh.User{Login: "ubap"}, Body: "normal comment", CommitID: "c2", CreatedAt: after},
				{ID: 301, InReplyToID: int64Ptr(300), User: gh.User{Login: "ubap"}, Body: "just talking", CommitID: "c2", CreatedAt: after.Add(time.Second)},
			},
		},
		issueComments: map[int][]gh.IssueComment{
			20: {
				// Top-level issue comment WITHOUT trigger must NOT emit even after bot reply.
				{ID: 400, User: gh.User{Login: "bot-jajo[bot]"}, Body: "answer\n" + domain.ReplyMarker(domain.EventTypeIssueComment, 399), CreatedAt: after},
				{ID: 401, User: gh.User{Login: "ubap"}, Body: "unrelated PR chat", CreatedAt: after.Add(time.Second)},
			},
		},
		commits: map[int][]gh.PRCommit{
			20: {{SHA: "cm1"}},
		},
		commitComments: map[string][]gh.CommitComment{
			"cm1": {
				// Inline commit comment thread with bot reply -> follow-up 502 MUST emit.
				{ID: 500, User: gh.User{Login: "ubap"}, Body: "@gemini check", CommitID: "cm1", Path: "a.go", Position: intPtr(4), CreatedAt: after},
				{ID: 501, User: gh.User{Login: "bot-jajo[bot]"}, Body: "ok\n" + domain.ReplyMarker(domain.EventTypeCommitComment, 500), CommitID: "cm1", Path: "a.go", Position: intPtr(4), CreatedAt: after.Add(time.Second)},
				{ID: 502, User: gh.User{Login: "ubap"}, Body: "can you elaborate?", CommitID: "cm1", Path: "a.go", Position: intPtr(4), CreatedAt: after.Add(2 * time.Second)},
			},
		},
	}

	// 1. Enabled (default true)
	poller := NewPollerSource(testConfig(), reader, nil, startedAt, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var emitted []domain.CommentEvent
	count, err := poller.PollOnce(context.Background(), func(ev domain.CommentEvent) error {
		emitted = append(emitted, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("PollOnce error: %v", err)
	}
	if count != 2 || len(emitted) != 2 {
		t.Fatalf("expected 2 auto-reply events, got %d: %+v", count, emitted)
	}
	if emitted[0].CommentID != 202 || emitted[1].CommentID != 502 {
		t.Fatalf("expected comment IDs [202, 502], got [%d, %d]", emitted[0].CommentID, emitted[1].CommentID)
	}

	// 2. Explicitly disabled -> 0 emitted.
	disabledCfg := testConfig()
	f := false
	disabledCfg.GitHub.AutoReplyInThreads = &f
	pollerOff := NewPollerSource(disabledCfg, reader, nil, startedAt, slog.New(slog.NewTextHandler(io.Discard, nil)))
	countOff, err := pollerOff.PollOnce(context.Background(), func(ev domain.CommentEvent) error {
		t.Fatalf("unexpected emitted event when auto_reply_in_threads=false: %+v", ev)
		return nil
	})
	if err != nil || countOff != 0 {
		t.Fatalf("expected 0 emitted when disabled, got (%d, %v)", countOff, err)
	}
}
