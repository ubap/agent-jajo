package source

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"pr-agy-bot/internal/config"
	"pr-agy-bot/internal/domain"
)

const maxWebhookBodyBytes = 10 << 20 // 10 MiB

// WebhookStatus exposes webhook source status for /healthz.
type WebhookStatus struct {
	Enabled        bool       `json:"enabled"`
	Path           string     `json:"path,omitempty"`
	LastReceivedAt *time.Time `json:"last_received_at,omitempty"`
	AcceptedCount  int64      `json:"accepted_count"`
}

// WebhookSource receives GitHub webhook deliveries, verifies HMAC-SHA256 signatures,
// and emits normalized domain.CommentEvents into the same SQLite queue as PollerSource.
type WebhookSource struct {
	cfg    *config.Config
	logger *slog.Logger

	mu             sync.RWMutex
	emitFn         func(domain.CommentEvent) error
	lastReceivedAt *time.Time
	acceptedCount  int64
}

// NewWebhookSource creates a new WebhookSource (ready to be mounted on the shared http.Server).
func NewWebhookSource(cfg *config.Config, logger *slog.Logger) *WebhookSource {
	if logger == nil {
		logger = slog.Default()
	}
	return &WebhookSource{
		cfg:    cfg,
		logger: logger,
	}
}

func (w *WebhookSource) Name() string {
	return "webhook"
}

func (w *WebhookSource) Status() WebhookStatus {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return WebhookStatus{
		Enabled:        w.cfg.Sources.Webhook.Enabled,
		Path:           w.cfg.Sources.Webhook.Path,
		LastReceivedAt: w.lastReceivedAt,
		AcceptedCount:  w.acceptedCount,
	}
}

// SetEmitter configures the callback used by ServeHTTP to enqueue events.
func (w *WebhookSource) SetEmitter(emit func(domain.CommentEvent) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.emitFn = emit
}

// Run registers emit and waits for ctx cancellation.
func (w *WebhookSource) Run(ctx context.Context, emit func(domain.CommentEvent) error) error {
	w.SetEmitter(emit)
	w.logger.Info("webhook source ready", "path", w.cfg.Sources.Webhook.Path)
	<-ctx.Done()
	return nil
}

// VerifySignature validates GitHub's X-Hub-Signature-256 header using constant-time HMAC-SHA256.
func VerifySignature(secret string, payload []byte, signatureHeader string) bool {
	if secret == "" || !strings.HasPrefix(signatureHeader, "sha256=") {
		return false
	}
	sigHex := strings.TrimPrefix(signatureHeader, "sha256=")
	got, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	expected := mac.Sum(nil)
	return hmac.Equal(got, expected)
}

// ServeHTTP handles incoming GitHub webhook POST requests.
func (w *WebhookSource) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		http.Error(rw, "failed reading body", http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBodyBytes {
		http.Error(rw, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	sig := r.Header.Get("X-Hub-Signature-256")
	if !VerifySignature(w.cfg.Sources.Webhook.Secret, body, sig) {
		http.Error(rw, "invalid signature", http.StatusUnauthorized)
		return
	}

	now := time.Now().UTC()
	w.mu.Lock()
	w.lastReceivedAt = &now
	emit := w.emitFn
	w.mu.Unlock()

	eventType := r.Header.Get("X-GitHub-Event")
	if eventType == "ping" {
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte(`{"ok":true,"event":"ping"}`))
		return
	}

	ev, ok, err := ParseWebhookPayload(eventType, body)
	if err != nil {
		w.logger.Warn("invalid webhook payload", "event", eventType, "error", err)
		http.Error(rw, "invalid payload", http.StatusBadRequest)
		return
	}
	if !ok {
		rw.WriteHeader(http.StatusOK)
		return
	}

	if !strings.EqualFold(ev.Repo, w.cfg.GitHub.Repo) {
		rw.WriteHeader(http.StatusOK)
		return
	}
	if ev.PRNumber > 0 && !w.cfg.IsWatchedPR(ev.PRNumber) {
		rw.WriteHeader(http.StatusOK)
		return
	}
	if domain.IsBotComment(ev.Body) || !w.cfg.IsAllowedAuthor(ev.Author) {
		rw.WriteHeader(http.StatusOK)
		return
	}
	matched, _ := domain.MatchTrigger(ev.Body, w.cfg.GitHub.Trigger, w.cfg.GitHub.FastTrigger)
	if !matched {
		allowCandidate := w.cfg.AutoReplyInThreads() &&
			((ev.Type == domain.EventTypePRReviewComment && ev.RootID != ev.CommentID) ||
				(ev.Type == domain.EventTypeCommitComment && ev.Path != "" && ev.Position != nil))
		if !allowCandidate {
			rw.WriteHeader(http.StatusOK)
			return
		}
	}

	if emit == nil {
		http.Error(rw, "webhook source not initialized", http.StatusServiceUnavailable)
		return
	}
	if err := emit(ev); err != nil {
		w.logger.Error("failed enqueuing webhook event", "event_key", ev.EventKey, "error", err)
		http.Error(rw, "failed enqueueing event", http.StatusInternalServerError)
		return
	}

	w.mu.Lock()
	w.acceptedCount++
	w.mu.Unlock()

	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(http.StatusAccepted)
	_, _ = rw.Write([]byte(`{"accepted":true}`))
}

type webhookRepo struct {
	FullName string `json:"full_name"`
}

type webhookUser struct {
	Login string `json:"login"`
}

type webhookPR struct {
	Number int `json:"number"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// ParseWebhookPayload maps a GitHub webhook delivery into a thin domain.CommentEvent.
// Returns ok=false for ignored event types or actions.
func ParseWebhookPayload(githubEvent string, payload []byte) (domain.CommentEvent, bool, error) {
	switch githubEvent {
	case "pull_request_review_comment":
		var p struct {
			Action      string      `json:"action"`
			Repository  webhookRepo `json:"repository"`
			PullRequest webhookPR   `json:"pull_request"`
			Comment     struct {
				ID           int64       `json:"id"`
				InReplyToID  *int64      `json:"in_reply_to_id"`
				User         webhookUser `json:"user"`
				Body         string      `json:"body"`
				CommitID     string      `json:"commit_id"`
				Path         string      `json:"path"`
				Position     *int        `json:"position"`
				Line         *int        `json:"line"`
				OriginalLine *int        `json:"original_line"`
				CreatedAt    time.Time   `json:"created_at"`
			} `json:"comment"`
		}
		if err := json.Unmarshal(payload, &p); err != nil {
			return domain.CommentEvent{}, false, err
		}
		if p.Action != "created" || p.Comment.ID == 0 {
			return domain.CommentEvent{}, false, nil
		}
		rootID := p.Comment.ID
		if p.Comment.InReplyToID != nil && *p.Comment.InReplyToID > 0 {
			rootID = *p.Comment.InReplyToID
		}
		line := p.Comment.Line
		if line == nil {
			line = p.Comment.OriginalLine
		}
		commitSHA := p.Comment.CommitID
		if commitSHA == "" {
			commitSHA = p.PullRequest.Head.SHA
		}
		return domain.CommentEvent{
			EventKey:  domain.MakeEventKey(p.Repository.FullName, domain.EventTypePRReviewComment, p.Comment.ID),
			Repo:      p.Repository.FullName,
			Type:      domain.EventTypePRReviewComment,
			PRNumber:  p.PullRequest.Number,
			CommentID: p.Comment.ID,
			RootID:    rootID,
			CommitSHA: commitSHA,
			Author:    p.Comment.User.Login,
			Body:      p.Comment.Body,
			Path:      p.Comment.Path,
			Position:  p.Comment.Position,
			Line:      line,
			CreatedAt: p.Comment.CreatedAt.UTC(),
		}, true, nil

	case "issue_comment":
		var p struct {
			Action     string      `json:"action"`
			Repository webhookRepo `json:"repository"`
			Issue      struct {
				Number      int             `json:"number"`
				PullRequest json.RawMessage `json:"pull_request"`
			} `json:"issue"`
			Comment struct {
				ID        int64       `json:"id"`
				User      webhookUser `json:"user"`
				Body      string      `json:"body"`
				CreatedAt time.Time   `json:"created_at"`
			} `json:"comment"`
		}
		if err := json.Unmarshal(payload, &p); err != nil {
			return domain.CommentEvent{}, false, err
		}
		if p.Action != "created" || p.Comment.ID == 0 || len(p.Issue.PullRequest) == 0 || string(p.Issue.PullRequest) == "null" {
			return domain.CommentEvent{}, false, nil
		}
		return domain.CommentEvent{
			EventKey:  domain.MakeEventKey(p.Repository.FullName, domain.EventTypeIssueComment, p.Comment.ID),
			Repo:      p.Repository.FullName,
			Type:      domain.EventTypeIssueComment,
			PRNumber:  p.Issue.Number,
			CommentID: p.Comment.ID,
			RootID:    p.Comment.ID,
			Author:    p.Comment.User.Login,
			Body:      p.Comment.Body,
			CreatedAt: p.Comment.CreatedAt.UTC(),
		}, true, nil

	case "pull_request_review":
		var p struct {
			Action      string      `json:"action"`
			Repository  webhookRepo `json:"repository"`
			PullRequest webhookPR   `json:"pull_request"`
			Review      struct {
				ID          int64       `json:"id"`
				User        webhookUser `json:"user"`
				Body        string      `json:"body"`
				State       string      `json:"state"`
				CommitID    string      `json:"commit_id"`
				SubmittedAt time.Time   `json:"submitted_at"`
			} `json:"review"`
		}
		if err := json.Unmarshal(payload, &p); err != nil {
			return domain.CommentEvent{}, false, err
		}
		if p.Action != "submitted" || p.Review.ID == 0 || strings.TrimSpace(p.Review.Body) == "" {
			return domain.CommentEvent{}, false, nil
		}
		commitSHA := p.PullRequest.Head.SHA
		if commitSHA == "" {
			commitSHA = p.Review.CommitID
		}
		return domain.CommentEvent{
			EventKey:  domain.MakeEventKey(p.Repository.FullName, domain.EventTypePRReview, p.Review.ID),
			Repo:      p.Repository.FullName,
			Type:      domain.EventTypePRReview,
			PRNumber:  p.PullRequest.Number,
			CommentID: p.Review.ID,
			RootID:    p.Review.ID,
			CommitSHA: commitSHA,
			Author:    p.Review.User.Login,
			Body:      p.Review.Body,
			CreatedAt: p.Review.SubmittedAt.UTC(),
		}, true, nil

	case "commit_comment":
		var p struct {
			Action     string      `json:"action"`
			Repository webhookRepo `json:"repository"`
			Comment    struct {
				ID        int64       `json:"id"`
				User      webhookUser `json:"user"`
				Body      string      `json:"body"`
				CommitID  string      `json:"commit_id"`
				Path      string      `json:"path"`
				Position  *int        `json:"position"`
				Line      *int        `json:"line"`
				CreatedAt time.Time   `json:"created_at"`
			} `json:"comment"`
		}
		if err := json.Unmarshal(payload, &p); err != nil {
			return domain.CommentEvent{}, false, err
		}
		if p.Action != "created" || p.Comment.ID == 0 || p.Comment.CommitID == "" {
			return domain.CommentEvent{}, false, nil
		}
		return domain.CommentEvent{
			EventKey:  domain.MakeEventKey(p.Repository.FullName, domain.EventTypeCommitComment, p.Comment.ID),
			Repo:      p.Repository.FullName,
			Type:      domain.EventTypeCommitComment,
			CommentID: p.Comment.ID,
			RootID:    p.Comment.ID,
			CommitSHA: p.Comment.CommitID,
			Author:    p.Comment.User.Login,
			Body:      p.Comment.Body,
			Path:      p.Comment.Path,
			Position:  p.Comment.Position,
			Line:      p.Comment.Line,
			CreatedAt: p.Comment.CreatedAt.UTC(),
		}, true, nil

	default:
		return domain.CommentEvent{}, false, nil
	}
}
