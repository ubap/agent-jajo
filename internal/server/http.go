package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"pr-agy-bot/internal/queue"
	"pr-agy-bot/internal/source"
	"pr-agy-bot/internal/worker"
)

// QueueInspector provides queue health/stats for /healthz.
type QueueInspector interface {
	Ping(ctx context.Context) error
	Stats(ctx context.Context) (queue.QueueStats, error)
}

// HealthResponse is the JSON payload returned by GET /healthz.
type HealthResponse struct {
	Status    string                `json:"status"`
	Timestamp time.Time             `json:"timestamp"`
	Auth      worker.AuthStatus     `json:"auth"`
	Queue     *queue.QueueStats     `json:"queue,omitempty"`
	Poller    *source.PollerStatus  `json:"poller,omitempty"`
	Webhook   *source.WebhookStatus `json:"webhook,omitempty"`
	Error     string                `json:"error,omitempty"`
}

// Server hosts /healthz and (optionally) POST /webhooks/github on one http.Server.
type Server struct {
	httpServer *http.Server
	logger     *slog.Logger
}

// Options configures the shared HTTP server.
type Options struct {
	ListenAddr     string
	Queue          QueueInspector
	Worker         *worker.Worker
	Poller         *source.PollerSource
	Webhook        *source.WebhookSource
	WebhookPath    string
	WebhookEnabled bool
	Logger         *slog.Logger
}

// New builds the HTTP server with /healthz and optional webhook route.
func New(opts Options) *Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		resp := HealthResponse{
			Status:    "ok",
			Timestamp: time.Now().UTC(),
			Auth:      worker.AuthStatus{State: worker.AuthStateOK},
		}
		httpCode := http.StatusOK

		if opts.Worker != nil {
			resp.Auth = opts.Worker.AuthStatus()
			if resp.Auth.State == worker.AuthStateRequired {
				resp.Status = worker.AuthStateRequired
				httpCode = http.StatusServiceUnavailable
			}
		}

		if opts.Queue != nil {
			if err := opts.Queue.Ping(ctx); err != nil {
				resp.Status = "db_error"
				resp.Error = err.Error()
				httpCode = http.StatusServiceUnavailable
			} else if stats, err := opts.Queue.Stats(ctx); err == nil {
				resp.Queue = &stats
			} else {
				resp.Status = "db_error"
				resp.Error = err.Error()
				httpCode = http.StatusServiceUnavailable
			}
		}

		if opts.Poller != nil {
			st := opts.Poller.Status()
			resp.Poller = &st
		}
		if opts.Webhook != nil {
			st := opts.Webhook.Status()
			resp.Webhook = &st
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(httpCode)
		_ = json.NewEncoder(w).Encode(resp)
	})

	if opts.WebhookEnabled && opts.Webhook != nil && opts.WebhookPath != "" {
		mux.Handle(opts.WebhookPath, opts.Webhook)
		logger.Info("webhook endpoint mounted", "path", opts.WebhookPath)
	}

	return &Server{
		httpServer: &http.Server{
			Addr:              opts.ListenAddr,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		},
		logger: logger,
	}
}

// Run starts listening and shuts down gracefully when ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("http server listening", "addr", s.httpServer.Addr)
		if err := s.httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return s.httpServer.Shutdown(shutdownCtx)
	}
}
