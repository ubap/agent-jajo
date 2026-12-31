package source

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"pr-agy-bot/internal/config"
	"pr-agy-bot/internal/domain"
	gh "pr-agy-bot/internal/github"
)

// GitHubReader defines the GitHub REST methods required by PollerSource.
type GitHubReader interface {
	ListOpenPRs(ctx context.Context, useETag bool) ([]gh.PullRequest, bool, error)
	GetPR(ctx context.Context, prNumber int, useETag bool) (gh.PullRequest, bool, error)
	ListPRReviewComments(ctx context.Context, prNumber int, useETag bool) ([]gh.ReviewComment, bool, error)
	ListIssueComments(ctx context.Context, prNumber int, useETag bool) ([]gh.IssueComment, bool, error)
	ListPRReviews(ctx context.Context, prNumber int, useETag bool) ([]gh.PRReview, bool, error)
	ListPRCommits(ctx context.Context, prNumber int, useETag bool) ([]gh.PRCommit, bool, error)
	ListCommitComments(ctx context.Context, sha string, useETag bool) ([]gh.CommitComment, bool, error)
}

// JobChecker lets the poller skip comments already recorded in the local SQLite queue.
type JobChecker interface {
	HasActiveOrDoneJob(ctx context.Context, eventKey string) (bool, error)
}

// PollerStatus exposes runtime health metrics for /healthz.
type PollerStatus struct {
	Enabled       bool       `json:"enabled"`
	Interval      string     `json:"interval"`
	LastPollAt    *time.Time `json:"last_poll_at,omitempty"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
}

// PollerSource polls the GitHub REST API with ETag caching across all 4 comment types.
type PollerSource struct {
	cfg       *config.Config
	gh        GitHubReader
	jobs      JobChecker
	startedAt time.Time
	logger    *slog.Logger

	mu            sync.RWMutex
	lastPollAt    *time.Time
	lastSuccessAt *time.Time
	lastError     string
}

// NewPollerSource creates a new PollerSource.
func NewPollerSource(cfg *config.Config, ghClient GitHubReader, jobs JobChecker, startedAt time.Time, logger *slog.Logger) *PollerSource {
	if logger == nil {
		logger = slog.Default()
	}
	return &PollerSource{
		cfg:       cfg,
		gh:        ghClient,
		jobs:      jobs,
		startedAt: startedAt.UTC(),
		logger:    logger,
	}
}

func (p *PollerSource) Name() string {
	return "poller"
}

func (p *PollerSource) Status() PollerStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return PollerStatus{
		Enabled:       p.cfg.Sources.Poller.Enabled,
		Interval:      p.cfg.Sources.Poller.Interval.String(),
		LastPollAt:    p.lastPollAt,
		LastSuccessAt: p.lastSuccessAt,
		LastError:     p.lastError,
	}
}

func (p *PollerSource) setStatus(pollAt time.Time, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := pollAt.UTC()
	p.lastPollAt = &t
	if err != nil {
		p.lastError = err.Error()
	} else {
		p.lastSuccessAt = &t
		p.lastError = ""
	}
}

// Run polls immediately and then repeats on cfg.Sources.Poller.Interval until ctx is cancelled.
func (p *PollerSource) Run(ctx context.Context, emit func(domain.CommentEvent) error) error {
	interval := p.cfg.Sources.Poller.Interval
	p.logger.Info("poller source started", "repo", p.cfg.GitHub.Repo, "interval", interval)

	if _, err := p.PollOnce(ctx, emit); err != nil && ctx.Err() == nil {
		p.logger.Warn("initial poll completed with error", "error", err)
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			p.logger.Info("poller source stopping")
			return nil
		case <-ticker.C:
			if _, err := p.PollOnce(ctx, emit); err != nil && ctx.Err() == nil {
				p.logger.Warn("poll cycle completed with error", "error", err)
			}
		}
	}
}

// PollOnce performs a single poll cycle across watched PRs and emits actionable CommentEvents.
func (p *PollerSource) PollOnce(ctx context.Context, emit func(domain.CommentEvent) error) (int, error) {
	now := time.Now().UTC()
	prs, err := p.listTargetPRs(ctx)
	if err != nil {
		p.setStatus(now, err)
		return 0, err
	}

	emitted := 0
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	seenCommits := make(map[string]struct{})

	for _, pr := range prs {
		if ctx.Err() != nil {
			return emitted, ctx.Err()
		}

		// 1. PR inline review comments (thread-aware via root_id).
		n, err := p.pollPRReviewComments(ctx, pr, emit)
		emitted += n
		recordErr(err)

		// 2. PR issue comments (and collect reply markers for PR review summaries).
		n, issueMarkers, err := p.pollIssueComments(ctx, pr, emit)
		emitted += n
		recordErr(err)

		// 3. PR review summaries ("Submit review").
		n, err = p.pollPRReviews(ctx, pr, issueMarkers, emit)
		emitted += n
		recordErr(err)

		// 4. Commit comments on commits belonging to the PR.
		if p.cfg.GitHub.WatchCommitComments {
			n, err = p.pollPRCommitComments(ctx, pr, seenCommits, emit)
			emitted += n
			recordErr(err)
		}
	}

	p.setStatus(now, firstErr)
	return emitted, firstErr
}

func (p *PollerSource) listTargetPRs(ctx context.Context) ([]gh.PullRequest, error) {
	if len(p.cfg.GitHub.WatchPRs) > 0 {
		prs := make([]gh.PullRequest, 0, len(p.cfg.GitHub.WatchPRs))
		for _, prNum := range p.cfg.GitHub.WatchPRs {
			pr, _, err := p.gh.GetPR(ctx, prNum, true)
			if err != nil {
				return nil, fmt.Errorf("get PR #%d: %w", prNum, err)
			}
			prs = append(prs, pr)
		}
		return prs, nil
	}
	prs, _, err := p.gh.ListOpenPRs(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("list open PRs: %w", err)
	}
	return prs, nil
}

func (p *PollerSource) shouldEmit(ctx context.Context, ev domain.CommentEvent, repliedMarkers map[string]struct{}, allowWithoutTrigger bool) bool {
	if domain.IsBotComment(ev.Body) {
		return false
	}
	if !p.cfg.IsAllowedAuthor(ev.Author) {
		return false
	}
	if !ev.CreatedAt.IsZero() && ev.CreatedAt.Before(p.startedAt) {
		return false
	}
	if !allowWithoutTrigger {
		matched, _ := domain.MatchTrigger(ev.Body, p.cfg.GitHub.Trigger, p.cfg.GitHub.FastTrigger)
		if !matched {
			return false
		}
	}
	if _, replied := repliedMarkers[domain.MarkerKey(ev.Type, ev.CommentID)]; replied {
		return false
	}
	if p.jobs != nil {
		exists, err := p.jobs.HasActiveOrDoneJob(ctx, ev.EventKey)
		if err != nil {
			p.logger.Warn("failed checking existing job", "event_key", ev.EventKey, "error", err)
		} else if exists {
			return false
		}
	}
	return true
}

func (p *PollerSource) pollPRReviewComments(ctx context.Context, pr gh.PullRequest, emit func(domain.CommentEvent) error) (int, error) {
	comments, notModified, err := p.gh.ListPRReviewComments(ctx, pr.Number, true)
	if err != nil {
		return 0, fmt.Errorf("list review comments PR #%d: %w", pr.Number, err)
	}
	if notModified {
		return 0, nil
	}

	replied := make(map[string]struct{})
	threads := make(map[int64][]gh.ReviewComment)

	for _, c := range comments {
		for _, mk := range domain.ExtractReplyMarkers(c.Body) {
			replied[mk] = struct{}{}
		}
		rootID := c.ID
		if c.InReplyToID != nil && *c.InReplyToID > 0 {
			rootID = *c.InReplyToID
		}
		threads[rootID] = append(threads[rootID], c)
	}

	// Deterministic order by rootID.
	rootIDs := make([]int64, 0, len(threads))
	for rootID := range threads {
		rootIDs = append(rootIDs, rootID)
	}
	sort.Slice(rootIDs, func(i, j int) bool { return rootIDs[i] < rootIDs[j] })

	emitted := 0
	for _, rootID := range rootIDs {
		group := threads[rootID]
		sort.Slice(group, func(i, j int) bool {
			if !group[i].CreatedAt.Equal(group[j].CreatedAt) {
				return group[i].CreatedAt.Before(group[j].CreatedAt)
			}
			return group[i].ID < group[j].ID
		})
		// Trigger ONLY if the latest comment in the thread satisfies all rules.
		last := group[len(group)-1]
		hasBotReply := false
		for _, prev := range group[:len(group)-1] {
			if domain.IsBotComment(prev.Body) {
				hasBotReply = true
				break
			}
		}
		line := last.Line
		if line == nil {
			line = last.OriginalLine
		}
		commitSHA := last.CommitID
		if commitSHA == "" {
			commitSHA = pr.Head.SHA
		}
		ev := domain.CommentEvent{
			EventKey:  domain.MakeEventKey(p.cfg.GitHub.Repo, domain.EventTypePRReviewComment, last.ID),
			Repo:      p.cfg.GitHub.Repo,
			Type:      domain.EventTypePRReviewComment,
			PRNumber:  pr.Number,
			CommentID: last.ID,
			RootID:    rootID,
			CommitSHA: commitSHA,
			Author:    last.User.Login,
			Body:      last.Body,
			Path:      last.Path,
			Position:  last.Position,
			Line:      line,
			CreatedAt: last.CreatedAt.UTC(),
		}
		if !p.shouldEmit(ctx, ev, replied, p.cfg.AutoReplyInThreads() && hasBotReply) {
			continue
		}
		if err := emit(ev); err != nil {
			return emitted, err
		}
		emitted++
	}
	return emitted, nil
}

func (p *PollerSource) pollIssueComments(ctx context.Context, pr gh.PullRequest, emit func(domain.CommentEvent) error) (int, map[string]struct{}, error) {
	comments, notModified, err := p.gh.ListIssueComments(ctx, pr.Number, true)
	if err != nil {
		return 0, nil, fmt.Errorf("list issue comments PR #%d: %w", pr.Number, err)
	}

	// Always collect reply markers (even on 304) so PR review summaries can check idempotency.
	replied := make(map[string]struct{})
	for _, c := range comments {
		for _, mk := range domain.ExtractReplyMarkers(c.Body) {
			replied[mk] = struct{}{}
		}
	}
	if notModified {
		return 0, replied, nil
	}

	emitted := 0
	for _, c := range comments {
		ev := domain.CommentEvent{
			EventKey:  domain.MakeEventKey(p.cfg.GitHub.Repo, domain.EventTypeIssueComment, c.ID),
			Repo:      p.cfg.GitHub.Repo,
			Type:      domain.EventTypeIssueComment,
			PRNumber:  pr.Number,
			CommentID: c.ID,
			RootID:    c.ID,
			CommitSHA: pr.Head.SHA,
			Author:    c.User.Login,
			Body:      c.Body,
			CreatedAt: c.CreatedAt.UTC(),
		}
		if !p.shouldEmit(ctx, ev, replied, false) {
			continue
		}
		if err := emit(ev); err != nil {
			return emitted, replied, err
		}
		emitted++
	}
	return emitted, replied, nil
}

func (p *PollerSource) pollPRReviews(ctx context.Context, pr gh.PullRequest, issueMarkers map[string]struct{}, emit func(domain.CommentEvent) error) (int, error) {
	reviews, notModified, err := p.gh.ListPRReviews(ctx, pr.Number, true)
	if err != nil {
		return 0, fmt.Errorf("list PR reviews PR #%d: %w", pr.Number, err)
	}
	if notModified {
		return 0, nil
	}

	emitted := 0
	for _, r := range reviews {
		if strings.EqualFold(r.State, "PENDING") || strings.TrimSpace(r.Body) == "" {
			continue
		}
		ev := domain.CommentEvent{
			EventKey:  domain.MakeEventKey(p.cfg.GitHub.Repo, domain.EventTypePRReview, r.ID),
			Repo:      p.cfg.GitHub.Repo,
			Type:      domain.EventTypePRReview,
			PRNumber:  pr.Number,
			CommentID: r.ID,
			RootID:    r.ID,
			CommitSHA: pr.Head.SHA,
			Author:    r.User.Login,
			Body:      r.Body,
			CreatedAt: r.SubmittedAt.UTC(),
		}
		if !p.shouldEmit(ctx, ev, issueMarkers, false) {
			continue
		}
		if err := emit(ev); err != nil {
			return emitted, err
		}
		emitted++
	}
	return emitted, nil
}

func (p *PollerSource) pollPRCommitComments(ctx context.Context, pr gh.PullRequest, seenCommits map[string]struct{}, emit func(domain.CommentEvent) error) (int, error) {
	commits, _, err := p.gh.ListPRCommits(ctx, pr.Number, true)
	if err != nil {
		return 0, fmt.Errorf("list commits PR #%d: %w", pr.Number, err)
	}

	emitted := 0
	var firstErr error
	for _, cm := range commits {
		if cm.SHA == "" {
			continue
		}
		if _, seen := seenCommits[cm.SHA]; seen {
			continue
		}
		seenCommits[cm.SHA] = struct{}{}

		comments, notModified, err := p.gh.ListCommitComments(ctx, cm.SHA, true)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("list commit comments %s: %w", cm.SHA, err)
			}
			continue
		}
		if notModified {
			continue
		}

		replied := make(map[string]struct{})
		for _, c := range comments {
			for _, mk := range domain.ExtractReplyMarkers(c.Body) {
				replied[mk] = struct{}{}
			}
		}

		// Partition commit comments into inline threads (path + position) and non-inline comments.
		inlineThreads := make(map[string][]gh.CommitComment)
		var standalone []gh.CommitComment
		for _, c := range comments {
			if c.Path != "" && c.Position != nil {
				key := fmt.Sprintf("%s:%d", c.Path, *c.Position)
				inlineThreads[key] = append(inlineThreads[key], c)
			} else {
				standalone = append(standalone, c)
			}
		}

		threadKeys := make([]string, 0, len(inlineThreads))
		for k := range inlineThreads {
			threadKeys = append(threadKeys, k)
		}
		sort.Strings(threadKeys)

		for _, key := range threadKeys {
			group := inlineThreads[key]
			sort.Slice(group, func(i, j int) bool {
				if !group[i].CreatedAt.Equal(group[j].CreatedAt) {
					return group[i].CreatedAt.Before(group[j].CreatedAt)
				}
				return group[i].ID < group[j].ID
			})
			last := group[len(group)-1]
			hasBotReply := false
			for _, prev := range group[:len(group)-1] {
				if domain.IsBotComment(prev.Body) {
					hasBotReply = true
					break
				}
			}
			sha := last.CommitID
			if sha == "" {
				sha = cm.SHA
			}
			ev := domain.CommentEvent{
				EventKey:  domain.MakeEventKey(p.cfg.GitHub.Repo, domain.EventTypeCommitComment, last.ID),
				Repo:      p.cfg.GitHub.Repo,
				Type:      domain.EventTypeCommitComment,
				PRNumber:  pr.Number,
				CommentID: last.ID,
				RootID:    last.ID,
				CommitSHA: sha,
				Author:    last.User.Login,
				Body:      last.Body,
				Path:      last.Path,
				Position:  last.Position,
				Line:      last.Line,
				CreatedAt: last.CreatedAt.UTC(),
			}
			if !p.shouldEmit(ctx, ev, replied, p.cfg.AutoReplyInThreads() && hasBotReply) {
				continue
			}
			if err := emit(ev); err != nil {
				return emitted, err
			}
			emitted++
		}

		for _, c := range standalone {
			sha := c.CommitID
			if sha == "" {
				sha = cm.SHA
			}
			ev := domain.CommentEvent{
				EventKey:  domain.MakeEventKey(p.cfg.GitHub.Repo, domain.EventTypeCommitComment, c.ID),
				Repo:      p.cfg.GitHub.Repo,
				Type:      domain.EventTypeCommitComment,
				PRNumber:  pr.Number,
				CommentID: c.ID,
				RootID:    c.ID,
				CommitSHA: sha,
				Author:    c.User.Login,
				Body:      c.Body,
				Path:      c.Path,
				Position:  c.Position,
				Line:      c.Line,
				CreatedAt: c.CreatedAt.UTC(),
			}
			if !p.shouldEmit(ctx, ev, replied, false) {
				continue
			}
			if err := emit(ev); err != nil {
				return emitted, err
			}
			emitted++
		}
	}
	return emitted, firstErr
}
