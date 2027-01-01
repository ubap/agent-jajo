package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"pr-agy-bot/internal/config"
	"pr-agy-bot/internal/domain"
	"pr-agy-bot/internal/prompt"
	"pr-agy-bot/internal/queue"
	"pr-agy-bot/internal/runner"
)

const (
	AuthStateOK       = "ok"
	AuthStateRequired = "auth_required"
	AuthHintText      = "Run: docker compose run --rm -it pr-bot agy login --no-browser (or: docker compose run --rm -it pr-bot agy)"

	defaultPollQueueInterval = 1 * time.Second
	baseRetryBackoff         = 30 * time.Second
	maxRetryBackoff          = 10 * time.Minute
)

// JobStore abstracts queue operations needed by Worker.
type JobStore interface {
	ClaimNext(ctx context.Context, now time.Time) (*queue.Job, error)
	MarkDone(ctx context.Context, id int64) error
	MarkRetryOrFailed(ctx context.Context, id int64, maxAttempts int, backoff time.Duration, errMsg string) (bool, error)
	RequeueWithoutPenalty(ctx context.Context, id int64, delay time.Duration, errMsg string) error
}

// GitHubAdapter abstracts GitHub side effects performed by Worker.
type GitHubAdapter interface {
	AddReaction(ctx context.Context, eventType domain.EventType, commentID int64, content string) error
	AddReactionByNodeID(ctx context.Context, nodeID, content string) error
	Hydrate(ctx context.Context, ev domain.CommentEvent) (domain.HydratedContext, error)
	ReplyToPRReviewComment(ctx context.Context, prNumber int, rootCommentID int64, body string) error
	CreateIssueComment(ctx context.Context, prNumber int, body string) error
	CreateCommitComment(ctx context.Context, sha, body, path string, position *int) error
}

// WorktreeManager abstracts git worktree lifecycle management.
type WorktreeManager interface {
	PrepareWorktree(ctx context.Context, jobID int64, targetSHA string) (string, func(), error)
	ShowCommitStat(ctx context.Context, worktreeDir, sha string) (string, error)
}

// AuthStatus exposes agy OAuth authentication status for /healthz.
type AuthStatus struct {
	State     string     `json:"state"`
	Hint      string     `json:"hint,omitempty"`
	LastError string     `json:"last_error,omitempty"`
	Since     *time.Time `json:"since,omitempty"`
}

// Worker consumes jobs from SQLite without knowing which EventSource produced them.
type Worker struct {
	cfg      *config.Config
	store    JobStore
	gh       GitHubAdapter
	git      WorktreeManager
	runner   runner.Runner
	logger   *slog.Logger
	sem      chan struct{}
	wakeCh   chan struct{}

	mu            sync.RWMutex
	authState     string
	authLastError string
	authSince     *time.Time
	nextAuthCheck time.Time
}

// New creates a new Worker instance.
func New(cfg *config.Config, store JobStore, gh GitHubAdapter, gitMgr WorktreeManager, agyRunner runner.Runner, logger *slog.Logger) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	concurrency := cfg.Agent.MaxConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	return &Worker{
		cfg:       cfg,
		store:     store,
		gh:        gh,
		git:       gitMgr,
		runner:    agyRunner,
		logger:    logger,
		sem:       make(chan struct{}, concurrency),
		wakeCh:    make(chan struct{}, 1),
		authState: AuthStateOK,
	}
}

// Notify wakes the worker immediately after a new job is enqueued.
func (w *Worker) Notify() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// AuthStatus returns the current agy auth state.
func (w *Worker) AuthStatus() AuthStatus {
	w.mu.RLock()
	defer w.mu.RUnlock()
	st := AuthStatus{
		State:     w.authState,
		LastError: w.authLastError,
		Since:     w.authSince,
	}
	if w.authState == AuthStateRequired {
		st.Hint = AuthHintText
	}
	return st
}

func (w *Worker) setAuthRequired(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now().UTC()
	if w.authState != AuthStateRequired {
		w.authSince = &now
	}
	w.authState = AuthStateRequired
	w.authLastError = err.Error()
	w.nextAuthCheck = now.Add(w.cfg.Agent.AuthRetryInterval)
}

func (w *Worker) setAuthOK() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.authState = AuthStateOK
	w.authLastError = ""
	w.authSince = nil
	w.nextAuthCheck = time.Time{}
}

func (w *Worker) isAuthPaused(now time.Time) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.authState == AuthStateRequired && now.Before(w.nextAuthCheck)
}

func (w *Worker) needsAuthReprobe(now time.Time) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.authState == AuthStateRequired && !now.Before(w.nextAuthCheck)
}

// ProbeAuth checks runner authentication deterministically via CheckAuth and updates
// the worker's AuthStatus (visible on /healthz). Returns true when authenticated.
func (w *Worker) ProbeAuth(ctx context.Context) bool {
	err := w.runner.CheckAuth(ctx)
	if err == nil {
		if w.AuthStatus().State == AuthStateRequired {
			w.logger.Info("agy authentication restored; resuming queue consumption")
		}
		w.setAuthOK()
		return true
	}
	if errors.Is(err, runner.ErrAuthRequired) {
		w.setAuthRequired(err)
		w.logger.Error("agy authentication required; pausing queue consumption",
			"action", AuthHintText,
			"retry_after", w.cfg.Agent.AuthRetryInterval,
			"error", err,
		)
		return false
	}
	w.logger.Warn("agy auth status probe failed", "error", err)
	return false
}

// Run continuously claims and executes pending jobs until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) error {
	w.logger.Info("worker started", "max_concurrency", cap(w.sem))
	w.ProbeAuth(ctx)

	var wg sync.WaitGroup
	ticker := time.NewTicker(defaultPollQueueInterval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			wg.Wait()
			w.logger.Info("worker stopped")
			return nil
		}

		now := time.Now().UTC()
		if w.needsAuthReprobe(now) {
			w.ProbeAuth(ctx)
		}
		if !w.isAuthPaused(now) {
			// Acquire semaphore slot before claiming so we don't hold jobs in "running" waiting for a slot.
			select {
			case w.sem <- struct{}{}:
				job, err := w.store.ClaimNext(ctx, now)
				if err != nil {
					<-w.sem
					w.logger.Error("failed claiming next job", "error", err)
				} else if job != nil {
					wg.Add(1)
					go func(j *queue.Job) {
						defer wg.Done()
						defer func() { <-w.sem }()
						w.processJob(ctx, j)
					}(job)
					continue
				} else {
					<-w.sem
				}
			default:
				// All worker slots are busy.
			}
		}

		select {
		case <-ctx.Done():
			wg.Wait()
			w.logger.Info("worker stopped")
			return nil
		case <-w.wakeCh:
		case <-ticker.C:
		}
	}
}

// Drain processes all currently runnable jobs once and returns when the queue is empty
// or when agy requires re-authentication.
func (w *Worker) Drain(ctx context.Context) (processed int, err error) {
	for {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		if w.AuthStatus().State == AuthStateRequired {
			return processed, runner.ErrAuthRequired
		}
		job, err := w.store.ClaimNext(ctx, time.Now().UTC())
		if err != nil {
			return processed, err
		}
		if job == nil {
			return processed, nil
		}
		w.processJob(ctx, job)
		processed++
	}
}

func (w *Worker) processJob(ctx context.Context, job *queue.Job) {
	log := w.logger.With(
		"job_id", job.ID,
		"event_key", job.EventKey,
		"type", job.EventType,
		"pr", job.PRNumber,
		"comment_id", job.CommentID,
		"attempt", job.Attempts,
	)
	log.Info("processing job")

	// 1. Hydrate full context from GitHub API first so webhook follow-ups outside
	// bot threads can be skipped before adding any 👀 reaction.
	hydrated, err := w.gh.Hydrate(ctx, job.ToEvent())
	if err != nil {
		w.handleRetry(ctx, job, log, fmt.Errorf("hydrate context: %w", err))
		return
	}

	if hydrated.AlreadyReplied {
		log.Info("reply marker already present on GitHub; marking job done")
		if err := w.store.MarkDone(ctx, job.ID); err != nil {
			log.Error("failed marking job done", "error", err)
		}
		return
	}

	matched, _ := domain.MatchTrigger(hydrated.Event.Body, w.cfg.GitHub.Trigger, w.cfg.GitHub.FastTrigger)
	if !matched && (!w.cfg.AutoReplyInThreads() || !hydrated.ThreadHasBotReply) {
		log.Info("ignoring non-trigger comment outside bot thread")
		if err := w.store.MarkDone(ctx, job.ID); err != nil {
			log.Error("failed marking job done", "error", err)
		}
		return
	}

	// 2. Add 👀 reaction (best effort; errors are logged but do not abort the job).
	if job.EventType == domain.EventTypePRReview {
		if hydrated.ReviewNodeID != "" {
			if err := w.gh.AddReactionByNodeID(ctx, hydrated.ReviewNodeID, "eyes"); err != nil {
				log.Warn("failed adding eyes reaction to PR review", "error", err)
			}
		}
	} else {
		if err := w.gh.AddReaction(ctx, job.EventType, job.CommentID, "eyes"); err != nil {
			log.Warn("failed adding eyes reaction", "error", err)
		}
	}

	// 3. Select model based on current comment trigger, or inherit from the thread's latest trigger.
	model := w.selectModel(hydrated)

	// 4. Create isolated detached git worktree on tmpfs.
	wtPath, cleanup, err := w.git.PrepareWorktree(ctx, job.ID, hydrated.CheckoutSHA)
	if err != nil {
		w.handleRetry(ctx, job, log, fmt.Errorf("prepare worktree for %s: %w", hydrated.CheckoutSHA, err))
		return
	}
	defer cleanup()

	if job.EventType == domain.EventTypeCommitComment && hydrated.CheckoutSHA != "" {
		if stat, statErr := w.git.ShowCommitStat(ctx, wtPath, hydrated.CheckoutSHA); statErr == nil {
			hydrated.CommitStat = stat
		} else {
			log.Warn("failed collecting git show --stat", "error", statErr)
		}
	}

	// 5. Build prompt with strict untrusted-data boundaries.
	promptText := prompt.Build(hydrated)

	// 6. Run agy in headless mode with sanitized environment (no GITHUB_TOKEN).
	res, err := w.runner.Run(ctx, runner.RunRequest{
		WorkDir: wtPath,
		Model:   model,
		Prompt:  promptText,
	})
	if err != nil {
		if errors.Is(err, runner.ErrAuthRequired) {
			w.setAuthRequired(err)
			log.Error("agy authentication required; pausing queue consumption",
				"action", AuthHintText,
				"retry_after", w.cfg.Agent.AuthRetryInterval,
				"error", err,
			)
			if requeueErr := w.store.RequeueWithoutPenalty(ctx, job.ID, w.cfg.Agent.AuthRetryInterval, err.Error()); requeueErr != nil {
				log.Error("failed requeuing job after auth error", "error", requeueErr)
			}
			return
		}
		w.handleRetry(ctx, job, log, fmt.Errorf("run agy: %w", err))
		return
	}

	w.setAuthOK()

	// 7. Format and publish reply to the exact GitHub thread/location.
	replyBody := domain.FormatReplyBody(res.Stdout, model, job.EventType, job.CommentID)
	if err := w.publishReply(ctx, job, hydrated, replyBody); err != nil {
		w.handleRetry(ctx, job, log, fmt.Errorf("publish reply: %w", err))
		return
	}

	// 8. Mark job done.
	if err := w.store.MarkDone(ctx, job.ID); err != nil {
		log.Error("reply published, but failed marking job done", "error", err)
		return
	}
	log.Info("job completed", "model", model)
}

func (w *Worker) selectModel(hydrated domain.HydratedContext) string {
	if matched, isFast := domain.MatchTrigger(hydrated.Event.Body, w.cfg.GitHub.Trigger, w.cfg.GitHub.FastTrigger); matched {
		if isFast {
			return w.cfg.Agent.FastModel
		}
		return w.cfg.Agent.Model
	}
	// Follow-up without explicit trigger: inherit model from the most recent triggering user comment in the thread.
	for i := len(hydrated.ThreadComments) - 1; i >= 0; i-- {
		tc := hydrated.ThreadComments[i]
		if tc.IsBot || tc.ID == hydrated.Event.CommentID {
			continue
		}
		if matched, isFast := domain.MatchTrigger(tc.Body, w.cfg.GitHub.Trigger, w.cfg.GitHub.FastTrigger); matched {
			if isFast {
				return w.cfg.Agent.FastModel
			}
			return w.cfg.Agent.Model
		}
	}
	return w.cfg.Agent.Model
}

func (w *Worker) publishReply(ctx context.Context, job *queue.Job, hydrated domain.HydratedContext, body string) error {
	switch job.EventType {
	case domain.EventTypePRReviewComment:
		rootID := job.RootID
		if rootID == 0 {
			rootID = job.CommentID
		}
		return w.gh.ReplyToPRReviewComment(ctx, job.PRNumber, rootID, body)
	case domain.EventTypeIssueComment, domain.EventTypePRReview:
		return w.gh.CreateIssueComment(ctx, job.PRNumber, body)
	case domain.EventTypeCommitComment:
		sha := hydrated.CheckoutSHA
		if sha == "" {
			sha = job.CommitSHA
		}
		return w.gh.CreateCommitComment(ctx, sha, body, hydrated.Path, hydrated.Position)
	default:
		return fmt.Errorf("unsupported event type: %s", job.EventType)
	}
}

func (w *Worker) handleRetry(ctx context.Context, job *queue.Job, log *slog.Logger, err error) {
	backoff := retryBackoff(job.Attempts)
	failed, dbErr := w.store.MarkRetryOrFailed(ctx, job.ID, w.cfg.Agent.MaxAttempts, backoff, err.Error())
	if dbErr != nil {
		log.Error("failed updating job retry state", "error", dbErr, "original_error", err)
		return
	}
	if failed {
		log.Error("job permanently failed (max attempts reached)", "max_attempts", w.cfg.Agent.MaxAttempts, "error", err)
	} else {
		log.Warn("job failed; scheduled retry", "backoff", backoff, "error", err)
	}
}

func retryBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return baseRetryBackoff
	}
	shift := attempt - 1
	if shift > 6 {
		shift = 6
	}
	b := baseRetryBackoff * time.Duration(1<<shift)
	if b > maxRetryBackoff {
		return maxRetryBackoff
	}
	return b
}
