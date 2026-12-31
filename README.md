# `agent-jajo` (`pr-agy-bot`)

Self-hosted GitHub PR review & Q&A bot in Go, running in a hardened Docker container. Executes a headless local AI CLI (`agy` by default via OAuth, no API keys; swappable via `runner.Runner`) inside ephemeral `git worktree`s on `tmpfs`, and posts replies directly through the GitHub API as a GitHub App (`[bot]`) or PAT.

## Architecture

```text
PollerSource (ETag/304) ──┐
                          ├─► SQLite Queue (UNIQUE event_key) ─► Worker ─► Hydrator ─► git worktree (tmpfs) ─► agy (clean env) ─► GitHub API
WebhookSource (HMAC)   ───┘
```

- **Decoupled sources & worker:** `PollerSource` (default) and `WebhookSource` (`internal/source/webhook.go`) emit the same thin `domain.CommentEvent`. Pure-Go SQLite (`modernc.org/sqlite`, `CGO_ENABLED=0`) handles deduplication, crash recovery (`running` -> `pending`), retries with backoff, and ETag caching.
- **4 GitHub comment surfaces:**

  | Type | Checkout | Reply target | Eyes reaction |
  | :--- | :--- | :--- | :--- |
  | `pull_request_review_comment` | `comment.commit_id` | `/pulls/{pr}/comments/{root_id}/replies` | REST |
  | `issue_comment` | `pr.head.sha` | `/issues/{pr}/comments` | REST |
  | `pull_request_review` | `pr.head.sha` | `/issues/{pr}/comments` | GraphQL `addReaction` (`node_id`) |
  | `commit_comment` | `comment.commit_id` | `/commits/{sha}/comments` (`path`, `position`) | REST |

- **Thread auto-reply (`auto_reply_in_threads: true`):** Once the bot replies in an inline thread (`pull_request_review_comment` or inline `commit_comment` with `path` + `position`), follow-ups from `allowed_authors` no longer need the trigger and inherit the thread's latest model tier. Top-level PR comments and non-bot threads stay trigger-gated.
- **Short, direct prompt:** Enforces concise, plain-language replies (1–4 sentences or 3–5 tight bullets, inline `suggestion` blocks when applicable) with XML delimiter isolation for untrusted PR/comment data.

## Security & Reliability

- **No GitHub creds in agent:** `agy` runs with an explicit allowlisted env (`HOME`, `PATH`, `TERM`, `LANG`, `XDG_CACHE_HOME`), never receives `GITHUB_TOKEN`/`.pem`, and never calls `gh`.
- **Zero creds in `.git/config`:** Bare repo in `/data/repo.git` fetches via in-memory `http.extraHeader`; tokens are redacted from git errors.
- **GitHub App auth (`internal/github/auth.go`):** Signs RS256 JWTs (PKCS#1 or PKCS#8), auto-discovers `installation_id` (`0` in config), and caches/refreshes 1h installation tokens 5m before expiry. Static PAT remains supported.
- **Loop & replay prevention:** Every reply carries `<!-- agy-bot reply-to:<type>:<comment_id> -->`, checked in both SQLite and fetched GitHub comments. First run stores a `started_at` cursor (override with `--since <RFC3339>`).
- **Streaming OAuth expiry handling:** Detects interactive `agy` login prompts immediately (cancels the 60s hang), pauses queue consumption without burning attempts, and reports `auth_required` (`503`) on `GET /healthz`.
- **Container hardening:** Non-root (`1000:1000`), `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges`, `tmpfs /tmp` (`exec,uid=1000,gid=1000`).

## Quick Start

### 1. Create & install a GitHub App (recommended)

1. **GitHub → Settings → Developer settings → GitHub Apps → New GitHub App**:
   - **Homepage URL:** your repo URL (e.g. `https://github.com/owner/repo`)
   - **Webhook:** uncheck **Active** (not needed for polling)
   - **Repository permissions:**
     - **Pull requests:** `Read and write`
     - **Issues:** `Read and write`
     - **Contents:** `Read and write` (or `Read-only` if `watch_commit_comments: false`)
   - **Where can this GitHub App be installed?:** `Only on this account`
2. Note the **App ID**, generate a **Private key (`.pem`)**, and install the app on your repo (**Install App → Only select repositories**).
3. Save the key locally:
   ```bash
   mkdir -p secrets
   # move downloaded .pem here
   mv ~/Downloads/*.private-key.pem secrets/github_app.pem
   chmod 600 secrets/github_app.pem
   ```

> **PAT fallback:** Set `app.app_id: 0`, uncomment `token_file` in `config.yaml` and `github_token` in `docker-compose.yml`, and store a fine-grained PAT (`Contents: Read`, `Pull requests: R/W`, `Issues: R/W`) in `secrets/github_token.txt` (`chmod 600`).

### 2. Configure

```bash
cp config.example.yaml config.yaml
```

Key fields in `config.yaml`:
- `github.repo`: `"owner/repo"`
- `github.app.app_id`: your App ID (`installation_id: 0` auto-discovers)
- `github.allowed_authors`: explicit login allowlist (empty list fails closed)
- `github.trigger` / `github.fast_trigger`: e.g. `"/jajo"` / `"/jajo-fast"` (or `"@gemini"` / `"@gemini-fast"`)
- `github.auto_reply_in_threads`: `true`
- `agent.model` / `agent.fast_model`: display names or IDs from `agy models` (defaults: `"Gemini Neon (High)"`, `"Gemini Hydrogen (Medium)"`)

### 3. Build & authenticate `agy` (one-time)

Session persists in the `agy_auth` named volume across restarts/rebuilds. Native `linux/arm64` is supported on Apple Silicon (uncomment `platform: linux/amd64` in `docker-compose.yml` only if needed).

```bash
docker compose build
docker compose run --rm -it pr-bot agy login --no-browser
docker compose run --rm pr-bot agy login --status
docker compose run --rm pr-bot agy models
```

### 4. Run & inspect

```bash
docker compose up -d
docker compose logs -f --tail=50 pr-bot
curl -s http://127.0.0.1:8080/healthz
```

One-shot run (e.g. debugging or backfilling with `--since`):

```bash
docker compose run --rm pr-bot once --config /config/config.yaml --since 2026-12-01T00:00:00Z
```

If OAuth expires (`/healthz` returns `503` with `auth_required`), re-run `docker compose run --rm -it pr-bot agy login --no-browser` — queued jobs resume automatically.

## Enabling Webhooks (Optional)

1. Generate a secret: `openssl rand -hex 32 > secrets/github_webhook_secret.txt && chmod 600 secrets/github_webhook_secret.txt`.
2. Uncomment `github_webhook_secret` in `docker-compose.yml`.
3. In `config.yaml`, set `sources.webhook.enabled: true` and raise `sources.poller.interval` (e.g. `5m`) as a safety fallback.
4. Expose `http://127.0.0.1:8080/webhooks/github` via Cloudflare Tunnel or Tailscale Funnel and subscribe the GitHub App/repo webhook to `issue_comment`, `pull_request_review`, `pull_request_review_comment`, and `commit_comment`.

## Extending & Development

- **Swapping AI CLI providers:** `worker.Worker` depends only on the `runner.Runner` interface (`internal/runner/`). Add a new implementation (e.g. Claude Code, Codex CLI) without touching sources, SQLite, git, or GitHub logic.
- **Checks:**
  ```bash
  go vet ./...
  go test -race ./...
  ```
