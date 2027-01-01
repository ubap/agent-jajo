package worker

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"pr-agy-bot/internal/config"
	"pr-agy-bot/internal/domain"
	"pr-agy-bot/internal/queue"
	"pr-agy-bot/internal/runner"
)

type fakeGHAdapter struct {
	reactions []string
	replied   []string
	hydrated  domain.HydratedContext
}

func (f *fakeGHAdapter) AddReaction(_ context.Context, _ domain.EventType, _ int64, content string) error {
	f.reactions = append(f.reactions, content)
	return nil
}
func (f *fakeGHAdapter) AddReactionByNodeID(_ context.Context, nodeID, content string) error {
	f.reactions = append(f.reactions, "graphql:"+nodeID+":"+content)
	return nil
}
func (f *fakeGHAdapter) Hydrate(_ context.Context, ev domain.CommentEvent) (domain.HydratedContext, error) {
	hc := f.hydrated
	hc.Event = ev
	if hc.CheckoutSHA == "" {
		hc.CheckoutSHA = ev.CommitSHA
	}
	return hc, nil
}
func (f *fakeGHAdapter) ReplyToPRReviewComment(_ context.Context, _ int, _ int64, body string) error {
	f.replied = append(f.replied, "review_comment:"+body)
	return nil
}
func (f *fakeGHAdapter) CreateIssueComment(_ context.Context, _ int, body string) error {
	f.replied = append(f.replied, "issue_comment:"+body)
	return nil
}
func (f *fakeGHAdapter) CreateCommitComment(_ context.Context, _, body, _ string, _ *int) error {
	f.replied = append(f.replied, "commit_comment:"+body)
	return nil
}

type fakeWorktree struct {
	cleaned bool
}

func (f *fakeWorktree) PrepareWorktree(_ context.Context, _ int64, _ string) (string, func(), error) {
	return "/tmp/fake-wt", func() { f.cleaned = true }, nil
}
func (f *fakeWorktree) ShowCommitStat(_ context.Context, _, _ string) (string, error) {
	return "1 file changed", nil
}

type fakeRunner struct {
	model        string
	res          runner.RunResult
	err          error
	checkAuthErr error
}

func (f *fakeRunner) CheckAuth(_ context.Context) error {
	return f.checkAuthErr
}

func (f *fakeRunner) Run(_ context.Context, req runner.RunRequest) (runner.RunResult, error) {
	f.model = req.Model
	return f.res, f.err
}

func testWorkerConfig() *config.Config {
	cfg := &config.Config{
		GitHub: config.GitHubConfig{
			Repo:           "ubap/go-shop",
			Token:          "tok",
			AllowedAuthors: []string{"ubap"},
			Trigger:        "@gemini",
			FastTrigger:    "@gemini-fast",
		},
		Sources: config.SourcesConfig{
			Poller: config.PollerSourceConfig{Enabled: true, Interval: 15 * time.Second},
		},
		Agent: config.AgentConfig{
			Model:             "Gemini Neon (High)",
			FastModel:         "Gemini Hydrogen (Medium)",
			MaxConcurrency:    1,
			MaxAttempts:       3,
			PromptMode:        "auto",
			AuthRetryInterval: 5 * time.Second,
		},
	}
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	return cfg
}

func TestWorkerProcessesFastTriggerAndPublishesMarker(t *testing.T) {
	ctx := context.Background()
	store, err := queue.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	_, err = store.Enqueue(ctx, domain.CommentEvent{
		EventKey:  domain.MakeEventKey("ubap/go-shop", domain.EventTypePRReviewComment, 202),
		Repo:      "ubap/go-shop",
		Type:      domain.EventTypePRReviewComment,
		PRNumber:  20,
		CommentID: 202,
		RootID:    200,
		CommitSHA: "sha1",
		Author:    "ubap",
		Body:      "@gemini-fast quick check",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	gh := &fakeGHAdapter{}
	wt := &fakeWorktree{}
	rn := &fakeRunner{res: runner.RunResult{Stdout: "Looks good!"}}
	w := New(testWorkerConfig(), store, gh, wt, rn, slog.New(slog.NewTextHandler(io.Discard, nil)))

	n, err := w.Drain(ctx)
	if err != nil || n != 1 {
		t.Fatalf("Drain = (%d, %v), want (1, nil)", n, err)
	}
	if !wt.cleaned {
		t.Fatal("expected worktree cleanup to run")
	}
	if rn.model != "Gemini Hydrogen (Medium)" {
		t.Fatalf("expected fast model, got %q", rn.model)
	}
	if len(gh.reactions) != 1 || gh.reactions[0] != "eyes" {
		t.Fatalf("expected eyes reaction, got %+v", gh.reactions)
	}
	if len(gh.replied) != 1 || !strings.Contains(gh.replied[0], domain.ReplyMarker(domain.EventTypePRReviewComment, 202)) {
		t.Fatalf("expected reply with bot marker, got %+v", gh.replied)
	}
}

func TestWorkerPausesOnAuthRequiredWithoutConsumingAttempts(t *testing.T) {
	ctx := context.Background()
	store, err := queue.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	_, _ = store.Enqueue(ctx, domain.CommentEvent{
		EventKey:  domain.MakeEventKey("ubap/go-shop", domain.EventTypeIssueComment, 10),
		Repo:      "ubap/go-shop",
		Type:      domain.EventTypeIssueComment,
		PRNumber:  20,
		CommentID: 10,
		RootID:    10,
		CommitSHA: "sha1",
		Author:    "ubap",
		Body:      "@gemini hello",
		CreatedAt: time.Now().UTC(),
	})

	gh := &fakeGHAdapter{}
	wt := &fakeWorktree{}
	rn := &fakeRunner{err: runner.ErrAuthRequired}
	w := New(testWorkerConfig(), store, gh, wt, rn, slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, _ = w.Drain(ctx)
	if w.AuthStatus().State != AuthStateRequired {
		t.Fatalf("expected auth_required state, got %+v", w.AuthStatus())
	}
	stats, _ := store.Stats(ctx)
	if stats.Pending != 1 || stats.Failed != 0 || stats.Done != 0 {
		t.Fatalf("expected job requeued as pending, got %+v", stats)
	}
}

func TestWorkerFollowUpInheritsModelFromThreadAndSkipsNonBotThread(t *testing.T) {
	ctx := context.Background()
	store, err := queue.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Case 1: follow-up without trigger in a bot thread started with @gemini-fast -> inherits fast model.
	_, err = store.Enqueue(ctx, domain.CommentEvent{
		EventKey:  domain.MakeEventKey("ubap/go-shop", domain.EventTypePRReviewComment, 202),
		Repo:      "ubap/go-shop",
		Type:      domain.EventTypePRReviewComment,
		PRNumber:  20,
		CommentID: 202,
		RootID:    200,
		CommitSHA: "sha1",
		Author:    "ubap",
		Body:      "why is that?",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	gh := &fakeGHAdapter{
		hydrated: domain.HydratedContext{
			ThreadHasBotReply: true,
			ThreadComments: []domain.ThreadComment{
				{ID: 200, Author: "ubap", Body: "@gemini-fast check this", IsBot: false},
				{ID: 201, Author: "bot-jajo[bot]", Body: "ok\n" + domain.ReplyMarker(domain.EventTypePRReviewComment, 200), IsBot: true},
				{ID: 202, Author: "ubap", Body: "why is that?", IsBot: false},
			},
		},
	}
	wt := &fakeWorktree{}
	rn := &fakeRunner{res: runner.RunResult{Stdout: "Because of X."}}
	w := New(testWorkerConfig(), store, gh, wt, rn, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := w.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if rn.model != "Gemini Hydrogen (Medium)" {
		t.Fatalf("expected inherited fast model, got %q", rn.model)
	}
	if len(gh.replied) != 1 || len(gh.reactions) != 1 {
		t.Fatalf("expected 1 reply and 1 reaction, got replied=%d reactions=%d", len(gh.replied), len(gh.reactions))
	}

	// Case 2: follow-up without trigger where bot has NOT replied -> skipped without reaction or runner call.
	_, err = store.Enqueue(ctx, domain.CommentEvent{
		EventKey:  domain.MakeEventKey("ubap/go-shop", domain.EventTypePRReviewComment, 305),
		Repo:      "ubap/go-shop",
		Type:      domain.EventTypePRReviewComment,
		PRNumber:  20,
		CommentID: 305,
		RootID:    300,
		CommitSHA: "sha1",
		Author:    "ubap",
		Body:      "not for the bot",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gh2 := &fakeGHAdapter{hydrated: domain.HydratedContext{ThreadHasBotReply: false}}
	rn2 := &fakeRunner{res: runner.RunResult{Stdout: "should not run"}}
	w2 := New(testWorkerConfig(), store, gh2, &fakeWorktree{}, rn2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := w2.Drain(ctx); err != nil {
		t.Fatalf("Drain case 2: %v", err)
	}
	if len(gh2.replied) != 0 || len(gh2.reactions) != 0 || rn2.model != "" {
		t.Fatalf("expected skipped non-bot thread, got replied=%d reactions=%d model=%q", len(gh2.replied), len(gh2.reactions), rn2.model)
	}
	stats, _ := store.Stats(ctx)
	if stats.Done != 2 {
		t.Fatalf("expected 2 done jobs, got %+v", stats)
	}
}

func TestWorkerAddsGraphQLReactionToPRReview(t *testing.T) {
	ctx := context.Background()
	store, err := queue.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	_, err = store.Enqueue(ctx, domain.CommentEvent{
		EventKey:  domain.MakeEventKey("ubap/go-shop", domain.EventTypePRReview, 6573),
		Repo:      "ubap/go-shop",
		Type:      domain.EventTypePRReview,
		PRNumber:  20,
		CommentID: 6573,
		RootID:    6573,
		CommitSHA: "sha1",
		Author:    "ubap",
		Body:      "@gemini do you approve?",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	gh := &fakeGHAdapter{hydrated: domain.HydratedContext{ReviewNodeID: "PRR_kwDO_abc"}}
	rn := &fakeRunner{res: runner.RunResult{Stdout: "Yes!"}}
	w := New(testWorkerConfig(), store, gh, &fakeWorktree{}, rn, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := w.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(gh.reactions) != 1 || gh.reactions[0] != "graphql:PRR_kwDO_abc:eyes" {
		t.Fatalf("expected GraphQL eyes reaction, got %+v", gh.reactions)
	}
}

func TestWorkerProbeAuthUpdatesState(t *testing.T) {
	rn := &fakeRunner{checkAuthErr: runner.ErrAuthRequired}
	w := New(testWorkerConfig(), nil, &fakeGHAdapter{}, &fakeWorktree{}, rn, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if ok := w.ProbeAuth(context.Background()); ok {
		t.Fatal("expected ProbeAuth to return false when ErrAuthRequired")
	}
	if w.AuthStatus().State != AuthStateRequired {
		t.Fatalf("expected auth_required state, got %+v", w.AuthStatus())
	}

	rn.checkAuthErr = nil
	if ok := w.ProbeAuth(context.Background()); !ok {
		t.Fatal("expected ProbeAuth to return true when CheckAuth succeeds")
	}
	if w.AuthStatus().State != AuthStateOK {
		t.Fatalf("expected ok state, got %+v", w.AuthStatus())
	}
}
