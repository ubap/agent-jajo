package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"pr-agy-bot/internal/config"
	"pr-agy-bot/internal/domain"
	gitmgr "pr-agy-bot/internal/git"
	gh "pr-agy-bot/internal/github"
	"pr-agy-bot/internal/queue"
	"pr-agy-bot/internal/runner"
	"pr-agy-bot/internal/server"
	"pr-agy-bot/internal/source"
	"pr-agy-bot/internal/worker"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	subcmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch subcmd {
	case "watch":
		err = runWatch(args)
	case "once":
		err = runOnce(args)
	case "healthcheck":
		err = runHealthcheck(args)
	case "agy":
		err = execAgy(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", subcmd)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `Usage:
  pr-agy-bot watch [--config /config/config.yaml] [--since RFC3339]
  pr-agy-bot once [--config /config/config.yaml] [--since RFC3339]
  pr-agy-bot healthcheck [--url http://127.0.0.1:8080/healthz] [--config /config/config.yaml]
  pr-agy-bot agy [args...]`)
}

// execAgy replaces the current process with the agy binary so that
// "docker compose run --rm -it pr-bot agy" works cleanly with ENTRYPOINT ["pr-agy-bot"].
func execAgy(args []string) error {
	binPath, err := exec.LookPath("agy")
	if err != nil {
		return fmt.Errorf("locate agy binary: %w", err)
	}
	argv := append([]string{"agy"}, args...)
	return syscall.Exec(binPath, argv, os.Environ())
}

type githubAdapter struct {
	client   *gh.Client
	hydrator *gh.Hydrator
}

func (a *githubAdapter) AddReaction(ctx context.Context, eventType domain.EventType, commentID int64, content string) error {
	return a.client.AddReaction(ctx, eventType, commentID, content)
}

func (a *githubAdapter) AddReactionByNodeID(ctx context.Context, nodeID, content string) error {
	return a.client.AddReactionByNodeID(ctx, nodeID, content)
}

func (a *githubAdapter) Hydrate(ctx context.Context, ev domain.CommentEvent) (domain.HydratedContext, error) {
	return a.hydrator.Hydrate(ctx, ev)
}

func (a *githubAdapter) ReplyToPRReviewComment(ctx context.Context, prNumber int, rootCommentID int64, body string) error {
	return a.client.ReplyToPRReviewComment(ctx, prNumber, rootCommentID, body)
}

func (a *githubAdapter) CreateIssueComment(ctx context.Context, prNumber int, body string) error {
	return a.client.CreateIssueComment(ctx, prNumber, body)
}

func (a *githubAdapter) CreateCommitComment(ctx context.Context, sha, body, path string, position *int) error {
	return a.client.CreateCommitComment(ctx, sha, body, path, position)
}

func newLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func parseSinceFlag(raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("invalid --since timestamp %q (expected RFC3339): %w", raw, err)
	}
	utc := t.UTC()
	return &utc, nil
}

func buildDependencies(ctx context.Context, cfgPath, sinceRaw string, logger *slog.Logger) (
	*config.Config, *queue.Store, *gh.Client, *gitmgr.Manager, *worker.Worker, time.Time, error,
) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, nil, nil, nil, time.Time{}, err
	}
	sinceOverride, err := parseSinceFlag(sinceRaw)
	if err != nil {
		return nil, nil, nil, nil, nil, time.Time{}, err
	}

	store, err := queue.Open(cfg.Storage.SQLitePath)
	if err != nil {
		return nil, nil, nil, nil, nil, time.Time{}, err
	}

	recovered, err := store.RecoverOrphaned(ctx)
	if err != nil {
		_ = store.Close()
		return nil, nil, nil, nil, nil, time.Time{}, err
	}
	if recovered > 0 {
		logger.Info("recovered orphaned running jobs", "count", recovered)
	}

	startedAt, err := store.EnsureStartedAt(ctx, sinceOverride)
	if err != nil {
		_ = store.Close()
		return nil, nil, nil, nil, nil, time.Time{}, err
	}
	logger.Info("bot cursor initialized", "started_at", startedAt.Format(time.RFC3339), "repo", cfg.GitHub.Repo)

	owner, repo := cfg.OwnerRepo()
	var tokenProvider gh.TokenProvider
	if cfg.UsesGitHubApp() {
		appProvider, err := gh.NewAppTokenProvider(
			cfg.GitHub.App.AppID,
			cfg.GitHub.App.InstallationID,
			owner,
			repo,
			cfg.GitHub.APIBaseURL,
			cfg.GitHub.App.PrivateKeyPEM,
			nil,
			logger,
		)
		if err != nil {
			_ = store.Close()
			return nil, nil, nil, nil, nil, time.Time{}, fmt.Errorf("init github app auth: %w", err)
		}
		tokenProvider = appProvider
		logger.Info("using github app authentication",
			"app_id", cfg.GitHub.App.AppID,
			"installation_id", cfg.GitHub.App.InstallationID,
			"repo", cfg.GitHub.Repo,
		)
	} else {
		tokenProvider = gh.NewStaticTokenProvider(cfg.GitHub.Token)
		logger.Info("using github PAT authentication", "repo", cfg.GitHub.Repo)
	}

	ghClient := gh.NewClientWithTokenProvider(owner, repo, tokenProvider, cfg.GitHub.APIBaseURL, store, nil, logger)
	hydrator := gh.NewHydrator(ghClient)
	adapter := &githubAdapter{client: ghClient, hydrator: hydrator}

	gitMgr := gitmgr.NewManagerWithTokenProvider(owner, repo, tokenProvider.Token, cfg.Storage.RepoCacheDir, cfg.Storage.WorktreeBaseDir, logger)
	if err := gitMgr.Init(ctx); err != nil {
		_ = store.Close()
		return nil, nil, nil, nil, nil, time.Time{}, fmt.Errorf("init git bare repo: %w", err)
	}

	agyRunner := &runner.AgyRunner{
		Binary:               cfg.Agent.Binary,
		Timeout:              cfg.Agent.Timeout,
		SkipPermissions:      config.BoolValue(cfg.Agent.SkipPermissions, true),
		DisableSlashCommands: config.BoolValue(cfg.Agent.DisableSlashCommands, true),
		NoServer:             config.BoolValue(cfg.Agent.NoServer, true),
		Mode:                 cfg.Agent.Mode,
		Effort:               cfg.Agent.Effort,
		Sandbox:              cfg.Agent.Sandbox,
		OutputFormat:         cfg.Agent.OutputFormat,
		PromptMode:           cfg.Agent.PromptMode,
		MaxArgBytes:          cfg.Agent.MaxArgBytes,
		ExtraArgs:            cfg.Agent.ExtraArgs,
	}

	wrk := worker.New(cfg, store, adapter, gitMgr, agyRunner, logger)
	return cfg, store, ghClient, gitMgr, wrk, startedAt, nil
}

func runWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	cfgPath := fs.String("config", "/config/config.yaml", "path to YAML config file")
	sinceRaw := fs.String("since", "", "override initial timestamp cursor (RFC3339)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := newLogger()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, store, ghClient, _, wrk, startedAt, err := buildDependencies(ctx, *cfgPath, *sinceRaw, logger)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	emit := func(ev domain.CommentEvent) error {
		inserted, err := store.Enqueue(ctx, ev)
		if err != nil {
			return err
		}
		if inserted {
			logger.Info("enqueued event", "event_key", ev.EventKey, "type", ev.Type, "pr", ev.PRNumber, "author", ev.Author)
			wrk.Notify()
		}
		return nil
	}

	var sources []domain.EventSource
	var pollerSrc *source.PollerSource
	var webhookSrc *source.WebhookSource

	if cfg.Sources.Poller.Enabled {
		pollerSrc = source.NewPollerSource(cfg, ghClient, store, startedAt, logger)
		sources = append(sources, pollerSrc)
	}
	if cfg.Sources.Webhook.Enabled {
		webhookSrc = source.NewWebhookSource(cfg, logger)
		sources = append(sources, webhookSrc)
	}

	httpSrv := server.New(server.Options{
		ListenAddr:     cfg.Server.Listen,
		Queue:          store,
		Worker:         wrk,
		Poller:         pollerSrc,
		Webhook:        webhookSrc,
		WebhookPath:    cfg.Sources.Webhook.Path,
		WebhookEnabled: cfg.Sources.Webhook.Enabled,
		Logger:         logger,
	})

	errCh := make(chan error, len(sources)+2)
	var wg sync.WaitGroup

	// Start HTTP server.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := httpSrv.Run(ctx); err != nil {
			errCh <- fmt.Errorf("http server: %w", err)
			stop()
		}
	}()

	// Start all enabled EventSources concurrently.
	for _, src := range sources {
		wg.Add(1)
		go func(s domain.EventSource) {
			defer wg.Done()
			if err := s.Run(ctx, emit); err != nil && !errors.Is(err, context.Canceled) {
				errCh <- fmt.Errorf("source %s: %w", s.Name(), err)
				stop()
			}
		}(src)
	}

	// Start Worker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := wrk.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- fmt.Errorf("worker: %w", err)
			stop()
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return err
		}
	}
	return nil
}

func runOnce(args []string) error {
	fs := flag.NewFlagSet("once", flag.ContinueOnError)
	cfgPath := fs.String("config", "/config/config.yaml", "path to YAML config file")
	sinceRaw := fs.String("since", "", "override initial timestamp cursor (RFC3339)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := newLogger()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, store, ghClient, _, wrk, startedAt, err := buildDependencies(ctx, *cfgPath, *sinceRaw, logger)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	pollerSrc := source.NewPollerSource(cfg, ghClient, store, startedAt, logger)
	emitted, pollErr := pollerSrc.PollOnce(ctx, func(ev domain.CommentEvent) error {
		inserted, err := store.Enqueue(ctx, ev)
		if inserted {
			logger.Info("enqueued event", "event_key", ev.EventKey, "type", ev.Type, "pr", ev.PRNumber)
		}
		return err
	})
	if pollErr != nil {
		logger.Warn("poll cycle finished with error", "error", pollErr)
	}
	logger.Info("poll complete", "emitted", emitted)

	processed, err := wrk.Drain(ctx)
	if err != nil {
		return err
	}
	logger.Info("drain complete", "processed", processed)
	return nil
}

func runHealthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	rawURL := fs.String("url", "", "healthz URL (default derived from config or http://127.0.0.1:8080/healthz)")
	cfgPath := fs.String("config", "", "optional config file path to read server.listen")
	if err := fs.Parse(args); err != nil {
		return err
	}

	target := strings.TrimSpace(*rawURL)
	if target == "" {
		listen := ":8080"
		if *cfgPath != "" {
			if cfg, err := config.Load(*cfgPath); err == nil && cfg.Server.Listen != "" {
				listen = cfg.Server.Listen
			}
		}
		if strings.HasPrefix(listen, ":") {
			target = "http://127.0.0.1" + listen + "/healthz"
		} else {
			target = "http://" + listen + "/healthz"
		}
	}

	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		return fmt.Errorf("GET %s: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s returned HTTP %d", target, resp.StatusCode)
	}
	return nil
}
