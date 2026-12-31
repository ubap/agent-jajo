# `pr-agy-bot`

Lokalny / self-hosted bot w Go do code review i odpowiadania na pytania pod Pull Requestami na GitHubie, uruchamiany w kontenerze Docker. Wykorzystuje **Antigravity CLI (`agy`)** w trybie headless na koncie **Google AI Pro** (OAuth, bez `GEMINI_API_KEY`).

---

## Najważniejsze cechy

- **Pełna separacja odpowiedzialności:** `agy` nigdy nie dostaje `GITHUB_TOKEN`, nie komunikuje się z GitHubem i działa w odizolowanym `git worktree` (na `tmpfs`) z jawnie wyczyszczonym środowiskiem (`HOME`, `PATH`, `TERM`, `LANG`).
- **4 typy komentarzy GitHub REST API:**
  1. `pull_request_review_comment` — inline na linii diffa (świadomość wątków po `root_id`, checkout `comment.commit_id`, odpowiedź do `/pulls/{pr}/comments/{root_id}/replies`).
  2. `issue_comment` — główne komentarze pod PR (checkout `pr.head.sha`, odpowiedź do `/issues/{pr}/comments`).
  3. `pull_request_review` — podsumowanie przy „Submit review” (checkout `pr.head.sha`, odpowiedź do `/issues/{pr}/comments`).
  4. `commit_comment` — komentarze bezpośrednio pod commitem PR (checkout `comment.commit_id`, odpowiedź do `/commits/{sha}/comments` z zachowaniem `path` i `position`).
- **Brak pętli nieskończonej i idempotencja:** każda odpowiedź bota zawiera stopkę z ukrytym markerem `<!-- agy-bot reply-to:<type>:<comment_id> -->`, który jest sprawdzany zarówno w kolejce SQLite (`UNIQUE(event_key)`), jak i w komentarzach pobranych z GitHuba.
- **ETag caching (`If-None-Match` / `304 Not Modified`)** zapisywany w SQLite — minimalne zużycie rate limitu GitHuba.
- **Architektura gotowa pod webhooki:** `PollerSource` (MVP) i `WebhookSource` (`internal/source/webhook.go` z weryfikacją HMAC-SHA256) emitują ten sam `domain.CommentEvent` do kolejki SQLite (`modernc.org/sqlite`, czyste Go bez CGO). `Worker` nie zna źródła zdarzeń.
- **Zero tokenu w `.git/config`:** `git fetch` przekazuje token wyłącznie w pamięci przez `http.extraHeader`.
- **Ochrona przed starymi komentarzami:** przy pierwszym starcie zapisywany jest aktualny timestamp (`started_at` w SQLite); można go nadpisać flagą `--since` (RFC3339).
- **Reakcja 👀 (`eyes`)** dodawana od razu po pobraniu zadania (tam gdzie wspiera ją GitHub API).
- **Obsługa wygaśnięcia sesji OAuth:** wykrywa błąd logowania `agy`, przechodzi w stan `auth_required` widoczny w `/healthz` (HTTP `503`), wstrzymuje retry bez zużywania prób i podaje komendę do ponownego zalogowania.

---

## Architektura

```text
PollerSource (MVP) ──┐
                     ├─► SQLite Queue (UNIQUE event_key) ─► Worker ─► Hydrate ─► git worktree (tmpfs) ─► agy (clean env) ─► GitHub API reply
WebhookSource (opt) ─┘
```

Struktura katalogów:

```text
pr-agy-bot/
├── Dockerfile
├── docker-compose.yml
├── config.example.yaml
├── cmd/pr-agy-bot/main.go       # watch, once, healthcheck, agy
└── internal/
    ├── config/config.go
    ├── domain/event.go
    ├── source/
    │   ├── poller.go
    │   └── webhook.go
    ├── queue/sqlite.go
    ├── github/
    │   ├── client.go
    │   └── hydrator.go
    ├── git/worktree.go
    ├── prompt/builder.go
    ├── runner/agy.go
    ├── worker/worker.go
    └── server/http.go
```

---

## Szybki start krok po kroku

### 1. Skonfiguruj dostęp do GitHuba: GitHub App (rekomendowane) lub Fine-grained PAT

#### Opcja A — Prywatna GitHub App (bot odpowiada jako `<nazwa-app>[bot]`)
1. Wejdź w **GitHub → Settings → Developer settings → GitHub Apps → New GitHub App**.
2. Ustaw nazwę (np. `bot-jajo`), **Homepage URL** (np. `https://github.com/ubap/go-shop`), **odznacz** *Webhook → Active* i wybierz **Only on this account**.
3. Nadaj uprawnienia **Repository permissions**:
   - **Pull requests:** `Read and write`
   - **Issues:** `Read and write`
   - **Contents:** `Read and write` (jeśli używasz `watch_commit_comments: true`) lub `Read-only`
4. Kliknij **Create GitHub App**, zanotuj **App ID**, wygeneruj **Private key (`.pem`)** i zapisz jako:
   ```bash
   secrets/github_app.pem
   chmod 600 secrets/github_app.pem
   ```
5. W menu **Install App** zainstaluj aplikację na docelowym repozytorium (np. `ubap/go-shop`). `installation_id` wykryje się automatycznie przy starcie (możesz je też wpisać ręcznie).

#### Opcja B — Fine-grained PAT (alternatywnie)
1. Wejdź w **GitHub → Settings → Developer settings → Personal access tokens → Fine-grained tokens → Generate new token**.
2. Wybierz **Repository access: Only select repositories** i wskaż jedno docelowe repozytorium (np. `ubap/go-shop`).
3. Nadaj minimalne uprawnienia **Repository permissions**:
   - **Contents:** `Read-only` (clone/fetch w `git` i komentarze commitów)
   - **Pull requests:** `Read and write` (odczyt PR/review/komentarzy i odpowiedzi inline)
   - **Issues:** `Read and write` (komentarze pod PR i reakcje 👀)
4. Zapisz token do `secrets/github_token.txt` (`chmod 600`), zakomentuj `github.app` w `config.yaml`, odkomentuj `token_file` oraz `github_token` w `docker-compose.yml`.

### 2. Przygotuj `config.yaml` oraz sekrety

```bash
cp config.example.yaml config.yaml
mkdir -p secrets
chmod 600 secrets/github_app.pem
```

Edytuj `config.yaml`:
- ustaw `github.repo` (np. `"ubap/go-shop"`),
- ustaw `github.allowed_authors` (lista zaufanych loginów GitHub — pusta lista blokuje start aplikacji),
- opcjonalnie ustaw `github.watch_prs` (np. `[20]`) albo zostaw `[]`, aby obserwować wszystkie otwarte PR-y,
- dostosuj nazwy modeli `agent.model` (`@gemini`) oraz `agent.fast_model` (`@gemini-fast`).

> **Apple Silicon (M1/M2/M3/M4):**
> Zweryfikowano, że instalator `agy 1.6.5` dostarcza natywną binarkę `linux/arm64` — obraz buduje się i działa natywnie bez emulacji. Jeśli w przyszłości instalator przestałby wspierać `arm64`, odkomentuj `platform: linux/amd64` w `docker-compose.yml`.

### 3. Zbuduj obraz i zaloguj `agy` (jednorazowo)

Sesja OAuth zapisuje się w nazwanym wolumenie `agy_auth:/home/bot/.gemini`, więc przeżywa restarty i rebuildy obrazu:

```bash
docker compose build
docker compose run --rm -it pr-bot agy login --no-browser
```

*(Alternatywnie można uruchomić pełne TUI przez `docker compose run --rm -it pr-bot agy`. Wewnątrz `ENTRYPOINT ["pr-agy-bot"]` subkomenda `agy` wykonuje `exec` na binarce `agy` z pełnym przekazaniem terminala.)*

Sprawdzenie stanu logowania i dostępnych modeli:

```bash
docker compose run --rm pr-bot agy login --status
docker compose run --rm pr-bot agy models
```

> **Po wygaśnięciu sesji OAuth:** gdy `/healthz` zwróci `auth_required` lub zobaczysz stosowny log, uruchom ponownie `docker compose run --rm -it pr-bot agy login --no-browser`. Bot wykrywa komunikat `Authentication required` strumieniowo (przerywa wiszące oczekiwanie 60s), nie zużywa limitu prób i automatycznie wznawia kolejkę po zalogowaniu.

### 4. Uruchom bota i sprawdź stan

```bash
docker compose up -d
docker compose logs -f pr-bot
curl -s http://127.0.0.1:8080/healthz | jq .
```

Pojedynczy przebieg (np. do debugowania lub uruchomienia z crona):

```bash
docker compose run --rm pr-bot once --config /config/config.yaml
```

Aby przy pierwszym starcie uwzględnić starsze komentarze, możesz przekazać `--since`:

```bash
docker compose run --rm pr-bot once --config /config/config.yaml --since 2026-12-01T00:00:00Z
```

---

## Użycie w Pull Requestach

Dodaj komentarz od użytkownika z `allowed_authors`:
- `@gemini` — uruchamia model z `agent.model` (domyślnie `Gemini Neon (High)`).
- `@gemini-fast` — uruchamia model z `agent.fast_model` (domyślnie `Gemini Hydrogen (Medium)`).

---

## Przyszłe włączenie webhooków GitHuba

Bot ma już gotowy handler `internal/source/webhook.go` z weryfikacją HMAC-SHA256 (`X-Hub-Signature-256`). Aby go włączyć:

1. Wygeneruj losowy sekret i zapisz go do `secrets/github_webhook_secret.txt`:
   ```bash
   openssl rand -hex 32 > secrets/github_webhook_secret.txt
   chmod 600 secrets/github_webhook_secret.txt
   ```
2. Odkomentuj `github_webhook_secret` w `docker-compose.yml`.
3. W `config.yaml` ustaw:
   ```yaml
   sources:
     poller:
       enabled: true
       interval: 5m        # bezpieczny fallback na wypadek utraconych dostaw webhooka
     webhook:
       enabled: true
       path: "/webhooks/github"
       secret_file: "/run/secrets/github_webhook_secret"
   ```
4. Wystaw `http://127.0.0.1:8080/webhooks/github` na świat przez **Cloudflare Tunnel** (`cloudflared tunnel`) lub **Tailscale Funnel** (`tailscale funnel 8080`).
5. W ustawieniach repozytorium na GitHubie (**Settings → Webhooks → Add webhook**):
   - **Payload URL:** `https://<twoj-host>/webhooks/github`
   - **Content type:** `application/json`
   - **Secret:** zawartość `secrets/github_webhook_secret.txt`
   - **Events:** `Issue comments`, `Pull request reviews`, `Pull request review comments`, `Commit comments`.
6. Zrestartuj kontener: `docker compose up -d`.

---

## Testy lokalne (bez Dockera)

```bash
go mod tidy
go vet ./...
go test -race ./...
```
