package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFakeAgy(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	return p
}

func TestAgyRunnerFlagsMatchAgy165(t *testing.T) {
	r := &AgyRunner{
		SkipPermissions:      true,
		DisableSlashCommands: true,
		NoServer:             true,
		OutputFormat:         "text",
		Effort:               "high",
		Mode:                 "auto",
	}

	args := r.BuildArgs("Gemini Neon (High)", "review this", false, 5*time.Minute)
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"-p review this",
		"--model Gemini Neon (High)",
		"--effort high",
		"--mode auto",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"--no-server",
		"--output-format text",
		"--print-timeout 5m0s",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected args to contain %q, got: %s", want, joined)
		}
	}
	if strings.Contains(joined, "--approval-mode") {
		t.Errorf("legacy --approval-mode flag must not be passed, got: %s", joined)
	}
}

func TestAgyRunnerCheckAuth(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_secret_leak")
	t.Setenv("GEMINI_API_KEY", "AIza_secret_leak")

	okBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  env
  exit 0
fi
exit 2`)
	okRunner := &AgyRunner{Binary: okBin, AuthCheckTimeout: 5 * time.Second}
	if err := okRunner.CheckAuth(context.Background()); err != nil {
		t.Fatalf("CheckAuth expected nil, got %v", err)
	}

	// Verify sanitized env on CheckAuth too (ensure env output doesn't leak secrets via error on fail).
	failBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  env >&2
  exit 1
fi
exit 2`)
	failRunner := &AgyRunner{Binary: failBin, AuthCheckTimeout: 5 * time.Second}
	err := failRunner.CheckAuth(context.Background())
	if !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("CheckAuth expected ErrAuthRequired, got %v", err)
	}
	for _, forbidden := range []string{"GITHUB_TOKEN", "ghp_secret_leak", "GEMINI_API_KEY", "AIza_secret_leak"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("CheckAuth env leaked %q: %s", forbidden, err.Error())
		}
	}
}

func TestAgyRunnerSanitizesEnvironment(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_super_secret_token")
	t.Setenv("GEMINI_API_KEY", "AIza_should_not_leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws_should_not_leak")

	fakeBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  exit 0
fi
env`)
	r := &AgyRunner{
		Binary:               fakeBin,
		Timeout:              5 * time.Second,
		SkipPermissions:      true,
		DisableSlashCommands: true,
		NoServer:             true,
		OutputFormat:         "text",
		PromptMode:           "arg",
	}

	res, err := r.Run(context.Background(), RunRequest{
		WorkDir: t.TempDir(),
		Model:   "Gemini Neon (High)",
		Prompt:  "hello",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	for _, forbidden := range []string{"GITHUB_TOKEN", "ghp_super_secret_token", "GEMINI_API_KEY", "AWS_SECRET_ACCESS_KEY"} {
		if strings.Contains(res.Stdout, forbidden) {
			t.Fatalf("sanitized env leaked %q:\n%s", forbidden, res.Stdout)
		}
	}
	for _, allowed := range []string{"HOME=", "PATH=", "TERM=", "LANG="} {
		if !strings.Contains(res.Stdout, allowed) {
			t.Fatalf("expected %q in sanitized env:\n%s", allowed, res.Stdout)
		}
	}
}

func TestAgyRunnerRunFailsFastWhenUnauthenticated(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "should-not-run")
	fakeBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  echo "Error: not signed in; run 'agy login' to sign in" >&2
  exit 1
fi
touch "`+marker+`"
sleep 30`)
	r := &AgyRunner{Binary: fakeBin, Timeout: 20 * time.Second}

	start := time.Now()
	_, err := r.Run(context.Background(), RunRequest{
		WorkDir: t.TempDir(),
		Model:   "Gemini Neon (High)",
		Prompt:  "review",
	})
	elapsed := time.Since(start)

	if !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("expected ErrAuthRequired, got %v (elapsed %s)", err, elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected fast failure (< 3s), took %s", elapsed)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("agy -p must not be invoked when CheckAuth fails")
	}
}

func TestAgyRunnerPostFailureAuthVerification(t *testing.T) {
	t.Run("mid-run session expiry returns ErrAuthRequired", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "logged-in")
		if err := os.WriteFile(marker, []byte("1"), 0o600); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		fakeBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  test -f "`+marker+`"
  exit $?
fi
rm -f "`+marker+`"
echo "unexpected failure" >&2
exit 1`)
		r := &AgyRunner{Binary: fakeBin, Timeout: 5 * time.Second}

		_, err := r.Run(context.Background(), RunRequest{
			WorkDir: t.TempDir(),
			Model:   "Gemini Neon (High)",
			Prompt:  "review",
		})
		if !errors.Is(err, ErrAuthRequired) {
			t.Fatalf("expected ErrAuthRequired after mid-run expiry, got %v", err)
		}
	})

	t.Run("runtime error mentioning 401 while authenticated is NOT ErrAuthRequired", func(t *testing.T) {
		fakeBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  exit 0
fi
echo "upstream returned 401 unauthorized" >&2
exit 1`)
		r := &AgyRunner{Binary: fakeBin, Timeout: 5 * time.Second}

		_, err := r.Run(context.Background(), RunRequest{
			WorkDir: t.TempDir(),
			Model:   "Gemini Neon (High)",
			Prompt:  "review",
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if errors.Is(err, ErrAuthRequired) {
			t.Fatalf("did not expect ErrAuthRequired while login --status passes: %v", err)
		}
	})
}

func TestAgyRunnerDoesNotFalsePositiveAuthOnReviewStdout(t *testing.T) {
	reviewText := strings.Join([]string{
		"Overall solid. Issues found:",
		"- Unauthenticated public /metrics endpoint",
		"- Should return 401 Unauthorized when token expired",
		"- Ensure authentication required middleware covers sign in callback",
		"- Handle 'Please visit the URL to log in' redirect cleanly",
	}, "\n")
	fakeBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  exit 0
fi
cat <<'EOF'
`+reviewText+`
EOF`)
	r := &AgyRunner{Binary: fakeBin, Timeout: 5 * time.Second}

	res, err := r.Run(context.Background(), RunRequest{
		WorkDir: t.TempDir(),
		Model:   "Gemini Neon (High)",
		Prompt:  "review",
	})
	if err != nil {
		t.Fatalf("unexpected error for normal review stdout: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != reviewText {
		t.Fatalf("stdout mismatch:\ngot:\n%s\nwant:\n%s", res.Stdout, reviewText)
	}
}

func TestAgyRunnerUsesStdinForLargePrompts(t *testing.T) {
	fakeBin := writeFakeAgy(t, `
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  exit 0
fi
cat`)
	r := &AgyRunner{
		Binary:      fakeBin,
		Timeout:     5 * time.Second,
		PromptMode:  "auto",
		MaxArgBytes: 10,
	}

	largePrompt := strings.Repeat("x", 100)
	res, err := r.Run(context.Background(), RunRequest{
		WorkDir: t.TempDir(),
		Model:   "Gemini Hydrogen (Medium)",
		Prompt:  largePrompt,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != largePrompt {
		t.Fatalf("expected stdin prompt echoed back, got len=%d", len(res.Stdout))
	}
}
