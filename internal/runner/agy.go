package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxOutputBytes = 4 << 20 // 4 MiB cap per stream

// ErrAuthRequired indicates that agy requires interactive OAuth re-authentication.
var ErrAuthRequired = errors.New("agy authentication required")

// interactiveAuthPromptPatterns match exact CLI login prompts emitted when agy
// pauses waiting for interactive OAuth input, avoiding false positives on review text.
var interactiveAuthPromptPatterns = []string{
	"please visit the url to log in",
	"waiting for authentication (timeout",
	"paste the authorization code here",
	"run 'agy login' to sign in",
}

// authErrorPatterns are broader indicators checked ONLY on stderr after a non-zero
// exit code or empty stdout.
var authErrorPatterns = []string{
	"authentication required",
	"please visit the url to log in",
	"waiting for authentication",
	"unauthenticated",
	"not authenticated",
	"not logged in",
	"login required",
	"please log in",
	"please login",
	"re-authenticate",
	"reauthenticate",
	"session expired",
	"token expired",
	"sign in",
	"401 unauthorized",
}

// RunRequest describes one headless agy invocation.
type RunRequest struct {
	WorkDir string
	Model   string
	Prompt  string
}

// RunResult holds captured stdout and stderr from agy.
type RunResult struct {
	Stdout string
	Stderr string
}

// Runner abstracts invoking agy (allows fake runners in tests).
type Runner interface {
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// AgyRunner invokes the local agy CLI (1.6.5+) in headless mode with a sanitized environment.
type AgyRunner struct {
	Binary               string
	Timeout              time.Duration
	SkipPermissions      bool
	DisableSlashCommands bool
	NoServer             bool
	Mode                 string
	Effort               string
	Sandbox              bool
	OutputFormat         string
	PromptMode           string // "auto" | "arg" | "stdin"
	MaxArgBytes          int
	ExtraArgs            []string
}

// BuildCleanEnv returns a strictly whitelisted environment containing NO GITHUB_TOKEN
// or secret variables.
func BuildCleanEnv(home, path, term, lang, xdgCache string) []string {
	if term == "" {
		term = "dumb"
	}
	if lang == "" {
		lang = "C.UTF-8"
	}
	env := []string{
		"HOME=" + home,
		"PATH=" + path,
		"TERM=" + term,
		"LANG=" + lang,
	}
	if xdgCache != "" {
		env = append(env, "XDG_CACHE_HOME="+xdgCache)
	}
	return env
}

// BuildArgs constructs the command-line flags for agy 1.6.5+ headless invocation.
func (r *AgyRunner) BuildArgs(model, prompt string, useStdin bool, timeout time.Duration) []string {
	args := make([]string, 0, 16+len(r.ExtraArgs))
	if useStdin {
		args = append(args, "-p", "Follow the instructions and PR context provided on stdin.")
	} else {
		args = append(args, "-p", prompt)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if r.Effort != "" {
		args = append(args, "--effort", r.Effort)
	}
	if r.Mode != "" {
		args = append(args, "--mode", r.Mode)
	}
	if r.SkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if r.DisableSlashCommands {
		args = append(args, "--disable-slash-commands")
	}
	if r.Sandbox {
		args = append(args, "--sandbox")
	}
	if r.NoServer {
		args = append(args, "--no-server")
	}
	if r.OutputFormat != "" {
		args = append(args, "--output-format", r.OutputFormat)
	}
	if timeout > 0 {
		args = append(args, "--print-timeout", timeout.String())
	}
	args = append(args, r.ExtraArgs...)
	return args
}

// Run executes agy in req.WorkDir with timeout, clean env, and streaming OAuth prompt detection.
func (r *AgyRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	binary := r.Binary
	if binary == "" {
		binary = "agy"
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	maxArgBytes := r.MaxArgBytes
	if maxArgBytes <= 0 {
		maxArgBytes = 65536
	}
	mode := r.PromptMode
	if mode == "" {
		mode = "auto"
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	useStdin := mode == "stdin" || (mode == "auto" && len(req.Prompt) > maxArgBytes)
	args := r.BuildArgs(req.Model, req.Prompt, useStdin, timeout)

	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Dir = req.WorkDir
	cmd.Env = BuildCleanEnv(
		os.Getenv("HOME"),
		os.Getenv("PATH"),
		os.Getenv("TERM"),
		os.Getenv("LANG"),
		os.Getenv("XDG_CACHE_HOME"),
	)
	if useStdin {
		cmd.Stdin = strings.NewReader(req.Prompt)
	}

	var authDetected atomic.Bool
	onAuth := func() {
		if authDetected.CompareAndSwap(false, true) {
			cancel()
		}
	}

	stdoutBuf := &authWatchWriter{buf: cappedBuffer{limit: maxOutputBytes}, match: isInteractiveAuthPrompt, onAuth: onAuth}
	stderrBuf := &authWatchWriter{buf: cappedBuffer{limit: maxOutputBytes}, match: isInteractiveAuthPrompt, onAuth: onAuth}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	res := RunResult{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
	}

	// Check streaming auth prompt detection BEFORE timeout, so an unauthenticated CLI
	// waiting 60s for an OAuth code returns ErrAuthRequired immediately.
	if authDetected.Load() {
		return res, fmt.Errorf("%w: %s", ErrAuthRequired, snippet(firstNonEmpty(res.Stderr, res.Stdout)))
	}

	if err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return res, fmt.Errorf("agy timed out after %s: %s", timeout, snippet(res.Stderr))
		}
		if isAuthError(res.Stderr) || isInteractiveAuthPrompt(res.Stdout) {
			return res, fmt.Errorf("%w: %s", ErrAuthRequired, snippet(firstNonEmpty(res.Stderr, res.Stdout)))
		}
		return res, fmt.Errorf("agy exited with error: %w (stderr: %s)", err, snippet(res.Stderr))
	}

	if strings.TrimSpace(res.Stdout) == "" {
		if isAuthError(res.Stderr) {
			return res, fmt.Errorf("%w: %s", ErrAuthRequired, snippet(res.Stderr))
		}
		return res, fmt.Errorf("agy produced empty stdout (stderr: %s)", snippet(res.Stderr))
	}

	return res, nil
}

func isInteractiveAuthPrompt(s string) bool {
	return containsAnyFold(s, interactiveAuthPromptPatterns)
}

func isAuthError(s string) bool {
	return containsAnyFold(s, authErrorPatterns)
}

func containsAnyFold(s string, patterns []string) bool {
	lower := strings.ToLower(s)
	for _, pat := range patterns {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func snippet(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 500 {
		return trimmed[:500] + "..."
	}
	return trimmed
}

type authWatchWriter struct {
	mu     sync.Mutex
	buf    cappedBuffer
	tail   string
	match  func(string) bool
	onAuth func()
}

func (w *authWatchWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	// Keep a rolling window so patterns split across chunks are still detected.
	w.tail += string(p)
	if len(w.tail) > 2048 {
		w.tail = w.tail[len(w.tail)-2048:]
	}
	matched := w.match != nil && w.match(w.tail)
	w.mu.Unlock()

	if matched && w.onAuth != nil {
		w.onAuth()
	}
	return n, err
}

func (w *authWatchWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if c.limit > 0 && c.buf.Len() < c.limit {
		remaining := c.limit - c.buf.Len()
		if len(p) > remaining {
			p = p[:remaining]
			c.truncated = true
		}
		c.buf.Write(p)
	}
	return origLen, nil
}

func (c *cappedBuffer) String() string {
	if c.truncated {
		return c.buf.String() + "\n...(output truncated)"
	}
	return c.buf.String()
}
