# Stage 1: build static Go binary (pure Go, CGO disabled)
FROM golang:1.24-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/pr-agy-bot ./cmd/pr-agy-bot

# Stage 2: hardened non-root runtime with Antigravity CLI (agy)
FROM debian:bookworm-slim AS runtime

RUN apt-get update && apt-get install -y --no-install-recommends \
    git \
    ca-certificates \
    curl \
    ripgrep \
    && rm -rf /var/lib/apt/lists/*

RUN groupadd --gid 1000 bot \
    && useradd --uid 1000 --gid 1000 --create-home --home-dir /home/bot --shell /bin/bash bot \
    && mkdir -p /data/state /data/repo.git /config /home/bot/.gemini /home/bot/.local/bin \
    && chown -R bot:bot /data /config /home/bot

COPY --from=builder /out/pr-agy-bot /usr/local/bin/pr-agy-bot

USER 1000:1000
WORKDIR /home/bot
ENV HOME="/home/bot" \
    PATH="/home/bot/.local/bin:/usr/local/bin:${PATH}"

RUN curl -fsSL https://antigravity.google/cli/install.sh | bash

EXPOSE 8080

ENTRYPOINT ["pr-agy-bot"]
CMD ["watch", "--config", "/config/config.yaml"]
