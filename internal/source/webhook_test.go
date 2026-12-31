package source

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"pr-agy-bot/internal/config"
	"pr-agy-bot/internal/domain"
)

func signPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func webhookTestConfig(secret string) *config.Config {
	cfg := &config.Config{
		GitHub: config.GitHubConfig{
			Repo:           "ubap/go-shop",
			Token:          "tok",
			AllowedAuthors: []string{"ubap"},
			Trigger:        "@gemini",
			FastTrigger:    "@gemini-fast",
		},
		Sources: config.SourcesConfig{
			Webhook: config.WebhookSourceConfig{
				Enabled: true,
				Path:    "/webhooks/github",
				Secret:  secret,
			},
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

func TestWebhookSignatureVerification(t *testing.T) {
	const secret = "super-secret"
	payload := []byte(`{"action":"created"}`)
	validSig := signPayload(secret, payload)

	if !VerifySignature(secret, payload, validSig) {
		t.Fatal("expected valid signature to pass")
	}
	if VerifySignature(secret, payload, "sha256=deadbeef") {
		t.Fatal("expected wrong signature to fail")
	}
	if VerifySignature(secret, payload, "") {
		t.Fatal("expected empty signature to fail")
	}

	wh := NewWebhookSource(webhookTestConfig(secret), slog.New(slog.NewTextHandler(io.Discard, nil)))
	wh.SetEmitter(func(ev domain.CommentEvent) error { return nil })

	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-Hub-Signature-256", "sha256=0000")
	rec := httptest.NewRecorder()
	wh.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
	req2.Header.Set("X-GitHub-Event", "ping")
	req2.Header.Set("X-Hub-Signature-256", validSig)
	rec2 := httptest.NewRecorder()
	wh.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for ping, got %d", rec2.Code)
	}
}

func TestWebhookAcceptsAndMapsAllEventTypes(t *testing.T) {
	const secret = "whsec"
	cases := []struct {
		name      string
		event     string
		body      string
		wantCode  int
		wantEmit  bool
		wantType  domain.EventType
		wantPR    int
		wantRoot  int64
		wantSHA   string
		wantPath  string
	}{
		{
			name:     "inline review comment reply",
			event:    "pull_request_review_comment",
			body:     `{"action":"created","repository":{"full_name":"ubap/go-shop"},"pull_request":{"number":20,"head":{"sha":"head"}},"comment":{"id":202,"in_reply_to_id":200,"user":{"login":"ubap"},"body":"@gemini check","commit_id":"abc","path":"a.go","line":10,"created_at":"2026-12-29T12:00:00Z"}}`,
			wantCode: http.StatusAccepted,
			wantEmit: true,
			wantType: domain.EventTypePRReviewComment,
			wantPR:   20,
			wantRoot: 200,
			wantSHA:  "abc",
			wantPath: "a.go",
		},
		{
			name:     "PR issue comment",
			event:    "issue_comment",
			body:     `{"action":"created","repository":{"full_name":"ubap/go-shop"},"issue":{"number":20,"pull_request":{"url":"https://api.github.com/..."}} ,"comment":{"id":300,"user":{"login":"ubap"},"body":"@gemini-fast hi","created_at":"2026-12-29T12:00:00Z"}}`,
			wantCode: http.StatusAccepted,
			wantEmit: true,
			wantType: domain.EventTypeIssueComment,
			wantPR:   20,
			wantRoot: 300,
		},
		{
			name:     "plain issue comment ignored",
			event:    "issue_comment",
			body:     `{"action":"created","repository":{"full_name":"ubap/go-shop"},"issue":{"number":5},"comment":{"id":301,"user":{"login":"ubap"},"body":"@gemini hi","created_at":"2026-12-29T12:00:00Z"}}`,
			wantCode: http.StatusOK,
			wantEmit: false,
		},
		{
			name:     "PR review summary",
			event:    "pull_request_review",
			body:     `{"action":"submitted","repository":{"full_name":"ubap/go-shop"},"pull_request":{"number":20,"head":{"sha":"headsha"}},"review":{"id":400,"user":{"login":"ubap"},"body":"@gemini review summary","state":"COMMENTED","submitted_at":"2026-12-29T12:00:00Z"}}`,
			wantCode: http.StatusAccepted,
			wantEmit: true,
			wantType: domain.EventTypePRReview,
			wantPR:   20,
			wantRoot: 400,
			wantSHA:  "headsha",
		},
		{
			name:     "inline review reply without trigger allowed for worker check",
			event:    "pull_request_review_comment",
			body:     `{"action":"created","repository":{"full_name":"ubap/go-shop"},"pull_request":{"number":20,"head":{"sha":"head"}},"comment":{"id":205,"in_reply_to_id":200,"user":{"login":"ubap"},"body":"why is that?","commit_id":"abc","path":"a.go","line":10,"created_at":"2026-12-29T12:00:00Z"}}`,
			wantCode: http.StatusAccepted,
			wantEmit: true,
			wantType: domain.EventTypePRReviewComment,
			wantPR:   20,
			wantRoot: 200,
			wantSHA:  "abc",
			wantPath: "a.go",
		},
		{
			name:     "root review comment without trigger ignored",
			event:    "pull_request_review_comment",
			body:     `{"action":"created","repository":{"full_name":"ubap/go-shop"},"pull_request":{"number":20,"head":{"sha":"head"}},"comment":{"id":206,"user":{"login":"ubap"},"body":"just a note","commit_id":"abc","path":"a.go","line":10,"created_at":"2026-12-29T12:00:00Z"}}`,
			wantCode: http.StatusOK,
			wantEmit: false,
		},
		{
			name:     "commit comment",
			event:    "commit_comment",
			body:     `{"action":"created","repository":{"full_name":"ubap/go-shop"},"comment":{"id":500,"user":{"login":"ubap"},"body":"@gemini check commit","commit_id":"deadbeef","path":"b.go","position":3,"created_at":"2026-12-29T12:00:00Z"}}`,
			wantCode: http.StatusAccepted,
			wantEmit: true,
			wantType: domain.EventTypeCommitComment,
			wantRoot: 500,
			wantSHA:  "deadbeef",
			wantPath: "b.go",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wh := NewWebhookSource(webhookTestConfig(secret), slog.New(slog.NewTextHandler(io.Discard, nil)))
			var got *domain.CommentEvent
			wh.SetEmitter(func(ev domain.CommentEvent) error {
				cp := ev
				got = &cp
				return nil
			})

			raw := []byte(tc.body)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(raw))
			req.Header.Set("X-GitHub-Event", tc.event)
			req.Header.Set("X-Hub-Signature-256", signPayload(secret, raw))
			rec := httptest.NewRecorder()
			wh.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantEmit && got == nil {
				t.Fatal("expected emitted event, got nil")
			}
			if !tc.wantEmit && got != nil {
				t.Fatalf("expected no emitted event, got %+v", got)
			}
			if tc.wantEmit {
				if got.Type != tc.wantType || got.PRNumber != tc.wantPR || got.RootID != tc.wantRoot || got.CommitSHA != tc.wantSHA || got.Path != tc.wantPath {
					t.Fatalf("unexpected mapped event: %+v", got)
				}
			}
		})
	}
}
