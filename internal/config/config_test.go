package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadGitHubAppConfigWithoutPAT(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, []byte("-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := `
github:
  repo: "ubap/go-shop"
  app:
    app_id: 6480551
    private_key_file: "` + keyPath + `"
  allowed_authors: ["ubap"]
sources:
  poller:
    enabled: true
    interval: 15s
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	t.Setenv("GITHUB_TOKEN", "")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !cfg.UsesGitHubApp() {
		t.Fatal("expected UsesGitHubApp() == true")
	}
	if cfg.GitHub.App.AppID != 6480551 {
		t.Fatalf("unexpected app_id: %d", cfg.GitHub.App.AppID)
	}
	if len(cfg.GitHub.App.PrivateKeyPEM) == 0 {
		t.Fatal("expected PrivateKeyPEM to be loaded")
	}
}
