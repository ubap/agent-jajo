package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func generateTestKeys(t *testing.T) (key *rsa.PrivateKey, pkcs1PEM []byte, pkcs8PEM []byte) {
	t.Helper()
	var err error
	key, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pkcs1PEM = pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pkcs8PEM = pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8Bytes,
	})
	return key, pkcs1PEM, pkcs8PEM
}

func verifyTestJWT(t *testing.T, pub *rsa.PublicKey, token string, wantAppID string, now time.Time) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("invalid JWT format: %q", token)
	}
	signingInput := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode JWT sig: %v", err)
	}
	digest := sha256.Sum256([]byte(signingInput))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("invalid RS256 signature: %v", err)
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT claims: %v", err)
	}
	var claims struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims.ISS != wantAppID {
		t.Errorf("JWT iss = %q, want %q", claims.ISS, wantAppID)
	}
	if claims.IAT > now.Unix() || claims.EXP <= now.Unix() {
		t.Errorf("unexpected JWT timestamps: iat=%d exp=%d now=%d", claims.IAT, claims.EXP, now.Unix())
	}
}

func TestAppTokenProviderDiscoveryCacheAndRefresh(t *testing.T) {
	key, pkcs1PEM, pkcs8PEM := generateTestKeys(t)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)

	installCalls := 0
	tokenCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			t.Errorf("expected Bearer JWT, got %q", auth)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		verifyTestJWT(t, &key.PublicKey, strings.TrimPrefix(auth, "Bearer "), "6480551", now)

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/ubap/go-shop/installation":
			installCalls++
			_, _ = w.Write([]byte(`{"id":999123}`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999123/access_tokens":
			tokenCalls++
			exp := now.Add(1 * time.Hour).Format(time.RFC3339)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"ghs_token_%d","expires_at":"%s"}`, tokenCalls, exp)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Verify PKCS#8 key parses cleanly too.
	if _, err := NewAppTokenProvider(6480551, 0, "ubap", "go-shop", srv.URL, pkcs8PEM, srv.Client(), slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("PKCS#8 parse failed: %v", err)
	}

	provider, err := NewAppTokenProvider(6480551, 0, "ubap", "go-shop", srv.URL, pkcs1PEM, srv.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewAppTokenProvider: %v", err)
	}
	provider.nowFn = func() time.Time { return now }

	// 1. First call discovers installation_id and exchanges JWT.
	tok1, err := provider.Token(context.Background())
	if err != nil || tok1 != "ghs_token_1" {
		t.Fatalf("first Token = (%q, %v), want (ghs_token_1, nil)", tok1, err)
	}
	if provider.InstallationID() != 999123 || installCalls != 1 || tokenCalls != 1 {
		t.Fatalf("unexpected state: installID=%d installCalls=%d tokenCalls=%d", provider.InstallationID(), installCalls, tokenCalls)
	}

	// 2. Cached call 30m later must reuse token without hitting HTTP.
	now = now.Add(30 * time.Minute)
	tok2, err := provider.Token(context.Background())
	if err != nil || tok2 != "ghs_token_1" || tokenCalls != 1 {
		t.Fatalf("cached Token = (%q, %v), tokenCalls=%d", tok2, err, tokenCalls)
	}

	// 3. Within 5m of expiry (56m elapsed) must automatically refresh token without re-discovering installation_id.
	now = now.Add(26 * time.Minute)
	tok3, err := provider.Token(context.Background())
	if err != nil || tok3 != "ghs_token_2" || installCalls != 1 || tokenCalls != 2 {
		t.Fatalf("refreshed Token = (%q, %v), installCalls=%d tokenCalls=%d", tok3, err, installCalls, tokenCalls)
	}
}
