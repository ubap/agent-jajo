package git

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// Manager maintains a bare git clone (with zero persisted credentials) and creates
// isolated detached git worktrees per job on tmpfs.
type Manager struct {
	repoURL         string
	tokenFn         func(ctx context.Context) (string, error)
	bareDir         string
	worktreeBaseDir string
	logger          *slog.Logger

	mu sync.Mutex
}

// NewManager creates a Manager for https://github.com/<owner>/<repo>.git using a static token
// without storing credentials in git config or remote URLs.
func NewManager(owner, repo, token, bareDir, worktreeBaseDir string, logger *slog.Logger) *Manager {
	return NewManagerWithTokenProvider(owner, repo, func(context.Context) (string, error) {
		return token, nil
	}, bareDir, worktreeBaseDir, logger)
}

// NewManagerWithTokenProvider creates a Manager that retrieves a fresh token on each
// authenticated git operation (supporting auto-refreshed GitHub App tokens).
func NewManagerWithTokenProvider(owner, repo string, tokenFn func(ctx context.Context) (string, error), bareDir, worktreeBaseDir string, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		repoURL:         fmt.Sprintf("https://github.com/%s/%s.git", owner, repo),
		tokenFn:         tokenFn,
		bareDir:         bareDir,
		worktreeBaseDir: worktreeBaseDir,
		logger:          logger,
	}
}

func authExtraHeader(token string) string {
	creds := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return "http.extraHeader=Authorization: Basic " + creds
}

func sanitizeToken(s, token string) string {
	if token == "" {
		return s
	}
	s = strings.ReplaceAll(s, token, "[REDACTED]")
	b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	s = strings.ReplaceAll(s, b64, "[REDACTED]")
	return s
}

func (m *Manager) runGit(ctx context.Context, dir string, withAuth bool, args ...string) (string, error) {
	fullArgs := make([]string, 0, len(args)+6)
	if dir != "" {
		fullArgs = append(fullArgs, "-C", dir)
	}
	var tok string
	if withAuth {
		var err error
		tok, err = m.tokenFn(ctx)
		if err != nil {
			return "", fmt.Errorf("obtain github token for git: %w", err)
		}
		fullArgs = append(fullArgs,
			"-c", "credential.helper=",
			"-c", authExtraHeader(tok),
		)
	}
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	outStr := stdout.String()
	if err != nil {
		errDetail := strings.TrimSpace(sanitizeToken(stderr.String(), tok))
		if errDetail == "" {
			errDetail = err.Error()
		}
		return outStr, fmt.Errorf("git %s failed: %s", strings.Join(args, " "), errDetail)
	}
	return outStr, nil
}

// Init initializes the bare repository (safe when bareDir is a pre-existing Docker volume),
// enforces a token-free origin URL, prunes stale worktrees, and performs an initial fetch.
func (m *Manager) Init(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := os.MkdirAll(m.bareDir, 0o750); err != nil {
		return fmt.Errorf("create bare repo dir: %w", err)
	}
	if err := os.MkdirAll(m.worktreeBaseDir, 0o750); err != nil {
		return fmt.Errorf("create worktree base dir: %w", err)
	}

	headFile := filepath.Join(m.bareDir, "HEAD")
	if _, err := os.Stat(headFile); errors.Is(err, os.ErrNotExist) {
		m.logger.Info("initializing bare repository", "dir", m.bareDir, "remote", m.repoURL)
		if _, err := m.runGit(ctx, "", false, "init", "--bare", m.bareDir); err != nil {
			return err
		}
		if _, err := m.runGit(ctx, m.bareDir, false, "remote", "add", "origin", m.repoURL); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("stat bare repo HEAD: %w", err)
	} else {
		// Ensure origin URL is clean (never contains credentials).
		if _, err := m.runGit(ctx, m.bareDir, false, "remote", "set-url", "origin", m.repoURL); err != nil {
			if _, addErr := m.runGit(ctx, m.bareDir, false, "remote", "add", "origin", m.repoURL); addErr != nil {
				return err
			}
		}
	}

	if _, err := m.runGit(ctx, m.bareDir, false, "worktree", "prune"); err != nil {
		m.logger.Warn("git worktree prune failed during init", "error", err)
	}

	return m.fetchAllLocked(ctx)
}

func (m *Manager) fetchAllLocked(ctx context.Context) error {
	_, err := m.runGit(ctx, m.bareDir, true,
		"fetch", "--prune", "origin",
		"+refs/heads/*:refs/remotes/origin/*",
		"+refs/pull/*/head:refs/remotes/origin/pr/*",
	)
	return err
}

func (m *Manager) hasCommitLocked(ctx context.Context, sha string) bool {
	if sha == "" {
		return false
	}
	_, err := m.runGit(ctx, m.bareDir, false, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// PrepareWorktree fetches the repository, ensures targetSHA exists locally, and checks out
// an isolated detached worktree at <worktreeBaseDir>/wt-<jobID>. Always call the returned cleanup.
func (m *Manager) PrepareWorktree(ctx context.Context, jobID int64, targetSHA string) (string, func(), error) {
	if strings.TrimSpace(targetSHA) == "" {
		return "", nil, errors.New("target commit SHA must not be empty")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.fetchAllLocked(ctx); err != nil {
		m.logger.Warn("git fetch all failed, checking if target SHA exists locally", "sha", targetSHA, "error", err)
		if !m.hasCommitLocked(ctx, targetSHA) {
			return "", nil, err
		}
	}

	if !m.hasCommitLocked(ctx, targetSHA) {
		m.logger.Info("fetching missing commit SHA", "sha", targetSHA)
		if _, err := m.runGit(ctx, m.bareDir, true, "fetch", "origin", targetSHA); err != nil {
			return "", nil, fmt.Errorf("fetch target SHA %s: %w", targetSHA, err)
		}
	}

	wtPath := filepath.Join(m.worktreeBaseDir, fmt.Sprintf("wt-%d", jobID))
	// Clean any leftover directory from an abrupt termination.
	_ = os.RemoveAll(wtPath)
	_, _ = m.runGit(ctx, m.bareDir, false, "worktree", "prune")

	if _, err := m.runGit(ctx, m.bareDir, false, "worktree", "add", "--detach", wtPath, targetSHA); err != nil {
		_ = os.RemoveAll(wtPath)
		return "", nil, err
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			cleanCtx := context.Background()
			if _, err := m.runGit(cleanCtx, m.bareDir, false, "worktree", "remove", "--force", wtPath); err != nil {
				m.logger.Warn("git worktree remove failed", "path", wtPath, "error", err)
				_ = os.RemoveAll(wtPath)
				_, _ = m.runGit(cleanCtx, m.bareDir, false, "worktree", "prune")
			} else {
				_ = os.RemoveAll(wtPath)
			}
		})
	}

	return wtPath, cleanup, nil
}

// ShowCommitStat returns `git show --stat --format=medium <sha>` inside worktreeDir.
func (m *Manager) ShowCommitStat(ctx context.Context, worktreeDir, sha string) (string, error) {
	if strings.TrimSpace(sha) == "" {
		return "", nil
	}
	return m.runGit(ctx, worktreeDir, false, "show", "--stat", "--format=medium", sha)
}
