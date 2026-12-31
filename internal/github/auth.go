package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const installationTokenRefreshMargin = 5 * time.Minute

// TokenProvider supplies a bearer/basic token for GitHub REST and git HTTPS calls.
type TokenProvider interface {
	Token(ctx context.Context) (string, error)
}

// StaticTokenProvider always returns a fixed Personal Access Token.
type StaticTokenProvider struct {
	token string
}

// NewStaticTokenProvider creates a TokenProvider backed by a static PAT.
func NewStaticTokenProvider(token string) *StaticTokenProvider {
	return &StaticTokenProvider{token: token}
}

func (p *StaticTokenProvider) Token(_ context.Context) (string, error) {
	return p.token, nil
}

// AppTokenProvider authenticates as a GitHub App using an RS256-signed JWT
// and caches/refreshes short-lived installation access tokens (ghs_...).
type AppTokenProvider struct {
	appID      int64
	owner      string
	repo       string
	baseURL    string
	privateKey *rsa.PrivateKey
	httpClient *http.Client
	logger     *slog.Logger
	nowFn      func() time.Time

	mu             sync.Mutex
	installationID int64
	cachedToken    string
	expiresAt      time.Time
}

// NewAppTokenProvider parses privateKeyPEM (PKCS#1 or PKCS#8) and initializes a
// GitHub App token provider. If installationID is 0, it is auto-discovered from
// GET /repos/{owner}/{repo}/installation on first token request.
func NewAppTokenProvider(appID, installationID int64, owner, repo, baseURL string, privateKeyPEM []byte, httpClient *http.Client, logger *slog.Logger) (*AppTokenProvider, error) {
	if appID <= 0 {
		return nil, errors.New("github app_id must be positive")
	}
	if owner == "" || repo == "" {
		return nil, errors.New("github owner and repo must not be empty")
	}
	key, err := parseRSAPrivateKey(privateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse github app private key: %w", err)
	}
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &AppTokenProvider{
		appID:          appID,
		owner:          owner,
		repo:           repo,
		baseURL:        strings.TrimRight(baseURL, "/"),
		privateKey:     key,
		httpClient:     httpClient,
		logger:         logger,
		nowFn:          time.Now,
		installationID: installationID,
	}, nil
}

// InstallationID returns the configured or auto-discovered installation ID.
func (p *AppTokenProvider) InstallationID() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.installationID
}

// Token returns a valid installation access token, refreshing it automatically
// when missing or within 5 minutes of expiry.
func (p *AppTokenProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.nowFn().UTC()
	if p.cachedToken != "" && now.Add(installationTokenRefreshMargin).Before(p.expiresAt) {
		return p.cachedToken, nil
	}

	jwt, err := signAppJWT(p.appID, p.privateKey, now)
	if err != nil {
		return "", fmt.Errorf("sign github app JWT: %w", err)
	}

	if p.installationID == 0 {
		id, err := p.discoverInstallationIDLocked(ctx, jwt)
		if err != nil {
			return "", err
		}
		p.installationID = id
		p.logger.Info("discovered github app installation",
			"app_id", p.appID,
			"installation_id", id,
			"repo", p.owner+"/"+p.repo,
		)
	}

	tok, exp, err := p.exchangeInstallationTokenLocked(ctx, jwt, p.installationID)
	if err != nil {
		return "", err
	}
	p.cachedToken = tok
	p.expiresAt = exp
	p.logger.Info("refreshed github app installation token",
		"app_id", p.appID,
		"installation_id", p.installationID,
		"expires_at", exp.UTC().Format(time.RFC3339),
	)
	return p.cachedToken, nil
}

func (p *AppTokenProvider) discoverInstallationIDLocked(ctx context.Context, jwt string) (int64, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/installation",
		p.baseURL, url.PathEscape(p.owner), url.PathEscape(p.repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "pr-agy-bot")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("discover installation for %s/%s: %w", p.owner, p.repo, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return 0, fmt.Errorf("github app %d is not installed on %s/%s (HTTP 404); install the app in GitHub App settings -> Install App", p.appID, p.owner, p.repo)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, &APIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodGet,
			URL:        endpoint,
			Body:       strings.TrimSpace(string(body)),
		}
	}

	var payload struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0, fmt.Errorf("decode installation response: %w", err)
	}
	if payload.ID <= 0 {
		return 0, fmt.Errorf("invalid installation id %d returned for %s/%s", payload.ID, p.owner, p.repo)
	}
	return payload.ID, nil
}

func (p *AppTokenProvider) exchangeInstallationTokenLocked(ctx context.Context, jwt string, installationID int64) (string, time.Time, error) {
	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", p.baseURL, installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "pr-agy-bot")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("create installation access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", time.Time{}, &APIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodPost,
			URL:        endpoint,
			Body:       strings.TrimSpace(string(body)),
		}
	}

	var payload struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", time.Time{}, fmt.Errorf("decode installation access token response: %w", err)
	}
	if payload.Token == "" {
		return "", time.Time{}, errors.New("empty installation access token returned by github")
	}
	exp := payload.ExpiresAt.UTC()
	if exp.IsZero() {
		exp = p.nowFn().UTC().Add(1 * time.Hour)
	}
	return payload.Token, exp, nil
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed parsing PKCS#1 and PKCS#8 private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is %T, expected *rsa.PrivateKey", parsed)
	}
	return rsaKey, nil
}

func signAppJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	header := `{"alg":"RS256","typ":"JWT"}`
	claims, err := json.Marshal(struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}{
		// GitHub recommends backdating iat by 60s for clock drift and max 10m exp.
		IAT: now.Add(-60 * time.Second).Unix(),
		EXP: now.Add(540 * time.Second).Unix(),
		ISS: strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", err
	}

	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(header)) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}
