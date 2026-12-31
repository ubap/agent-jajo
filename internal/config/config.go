package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultGitHubAPIBaseURL = "https://api.github.com"
	DefaultListenAddr       = ":8080"
	DefaultTrigger          = "@gemini"
	DefaultFastTrigger      = "@gemini-fast"
	DefaultPollInterval     = 15 * time.Second
	DefaultWebhookPath      = "/webhooks/github"
	DefaultAgentBinary      = "agy"
	DefaultAgentModel       = "Gemini Neon (High)"
	DefaultAgentFastModel   = "Gemini Hydrogen (Medium)"
	DefaultAgentTimeout   = 5 * time.Minute
	DefaultMaxConcurrency = 1
	DefaultMaxAttempts    = 3
	DefaultOutputFormat   = "text"
	DefaultPromptMode     = "auto"
	DefaultMaxArgBytes    = 65536
	DefaultAuthRetry      = 60 * time.Second
)

// Config holds the full application configuration loaded from YAML and secret files/env.
type Config struct {
	GitHub  GitHubConfig  `yaml:"github"`
	Sources SourcesConfig `yaml:"sources"`
	Server  ServerConfig  `yaml:"server"`
	Storage StorageConfig `yaml:"storage"`
	Agent   AgentConfig   `yaml:"agent"`

	allowedAuthors map[string]struct{}
	watchPRs       map[int]struct{}
	owner          string
	repoName       string
}

type GitHubAppConfig struct {
	AppID          int64  `yaml:"app_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyFile string `yaml:"private_key_file"`
	PrivateKeyPEM  []byte `yaml:"-"`
}

type GitHubConfig struct {
	Repo                string          `yaml:"repo"`
	App                 GitHubAppConfig `yaml:"app"`
	TokenFile           string          `yaml:"token_file"`
	Token               string          `yaml:"-"`
	AllowedAuthors      []string        `yaml:"allowed_authors"`
	Trigger             string          `yaml:"trigger"`
	FastTrigger         string          `yaml:"fast_trigger"`
	AutoReplyInThreads  *bool           `yaml:"auto_reply_in_threads"`
	WatchPRs            []int           `yaml:"watch_prs"`
	WatchCommitComments bool            `yaml:"watch_commit_comments"`
	APIBaseURL          string          `yaml:"api_base_url"`
}

// AutoReplyInThreads reports whether follow-up comments in inline threads where
// the bot has already replied should trigger a response without repeating the trigger.
func (c *Config) AutoReplyInThreads() bool {
	return BoolValue(c.GitHub.AutoReplyInThreads, true)
}

// UsesGitHubApp reports whether the configuration authenticates as a GitHub App instead of a PAT.
func (c *Config) UsesGitHubApp() bool {
	return c.GitHub.App.AppID > 0
}

type SourcesConfig struct {
	Poller  PollerSourceConfig  `yaml:"poller"`
	Webhook WebhookSourceConfig `yaml:"webhook"`
}

type PollerSourceConfig struct {
	Enabled  bool          `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
}

type WebhookSourceConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Path       string `yaml:"path"`
	SecretFile string `yaml:"secret_file"`
	Secret     string `yaml:"-"`
}

type ServerConfig struct {
	Listen string `yaml:"listen"`
}

type StorageConfig struct {
	SQLitePath      string `yaml:"sqlite_path"`
	RepoCacheDir    string `yaml:"repo_cache_dir"`
	WorktreeBaseDir string `yaml:"worktree_base_dir"`
}

type AgentConfig struct {
	Binary               string        `yaml:"binary"`
	Model                string        `yaml:"model"`
	FastModel            string        `yaml:"fast_model"`
	Timeout              time.Duration `yaml:"timeout"`
	MaxConcurrency       int           `yaml:"max_concurrency"`
	MaxAttempts          int           `yaml:"max_attempts"`
	SkipPermissions      *bool         `yaml:"skip_permissions"`
	DisableSlashCommands *bool         `yaml:"disable_slash_commands"`
	NoServer             *bool         `yaml:"no_server"`
	Mode                 string        `yaml:"mode"`
	Effort               string        `yaml:"effort"`
	Sandbox              bool          `yaml:"sandbox"`
	OutputFormat         string        `yaml:"output_format"`
	PromptMode           string        `yaml:"prompt_mode"`
	MaxArgBytes          int           `yaml:"max_arg_bytes"`
	AuthRetryInterval    time.Duration `yaml:"auth_retry_interval"`
	ExtraArgs            []string      `yaml:"extra_args"`
}

func boolPtr(v bool) *bool { return &v }

// BoolValue returns *p if non-nil, otherwise def.
func BoolValue(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// Load reads, applies defaults, resolves secrets, and validates a YAML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}

	cfg.applyDefaults()

	if err := cfg.resolveSecrets(); err != nil {
		return nil, err
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.GitHub.Trigger == "" {
		c.GitHub.Trigger = DefaultTrigger
	}
	if c.GitHub.FastTrigger == "" {
		c.GitHub.FastTrigger = DefaultFastTrigger
	}
	if c.GitHub.AutoReplyInThreads == nil {
		c.GitHub.AutoReplyInThreads = boolPtr(true)
	}
	if c.GitHub.APIBaseURL == "" {
		c.GitHub.APIBaseURL = DefaultGitHubAPIBaseURL
	}
	c.GitHub.APIBaseURL = strings.TrimRight(c.GitHub.APIBaseURL, "/")

	if c.Sources.Poller.Interval <= 0 {
		c.Sources.Poller.Interval = DefaultPollInterval
	}
	if c.Sources.Webhook.Path == "" {
		c.Sources.Webhook.Path = DefaultWebhookPath
	}
	if !strings.HasPrefix(c.Sources.Webhook.Path, "/") {
		c.Sources.Webhook.Path = "/" + c.Sources.Webhook.Path
	}

	if c.Server.Listen == "" {
		c.Server.Listen = DefaultListenAddr
	}
	if c.Storage.SQLitePath == "" {
		c.Storage.SQLitePath = "/data/state/state.db"
	}
	if c.Storage.RepoCacheDir == "" {
		c.Storage.RepoCacheDir = "/data/repo.git"
	}
	if c.Storage.WorktreeBaseDir == "" {
		c.Storage.WorktreeBaseDir = "/tmp"
	}

	if c.Agent.Binary == "" {
		c.Agent.Binary = DefaultAgentBinary
	}
	if c.Agent.Model == "" {
		c.Agent.Model = DefaultAgentModel
	}
	if c.Agent.FastModel == "" {
		c.Agent.FastModel = DefaultAgentFastModel
	}
	if c.Agent.Timeout <= 0 {
		c.Agent.Timeout = DefaultAgentTimeout
	}
	if c.Agent.MaxConcurrency <= 0 {
		c.Agent.MaxConcurrency = DefaultMaxConcurrency
	}
	if c.Agent.MaxAttempts <= 0 {
		c.Agent.MaxAttempts = DefaultMaxAttempts
	}
	if c.Agent.SkipPermissions == nil {
		c.Agent.SkipPermissions = boolPtr(true)
	}
	if c.Agent.DisableSlashCommands == nil {
		c.Agent.DisableSlashCommands = boolPtr(true)
	}
	if c.Agent.NoServer == nil {
		c.Agent.NoServer = boolPtr(true)
	}
	if c.Agent.OutputFormat == "" {
		c.Agent.OutputFormat = DefaultOutputFormat
	}
	if c.Agent.PromptMode == "" {
		c.Agent.PromptMode = DefaultPromptMode
	}
	if c.Agent.MaxArgBytes <= 0 {
		c.Agent.MaxArgBytes = DefaultMaxArgBytes
	}
	if c.Agent.AuthRetryInterval <= 0 {
		c.Agent.AuthRetryInterval = DefaultAuthRetry
	}
}

func (c *Config) resolveSecrets() error {
	if c.UsesGitHubApp() {
		pemStr, err := loadSecret(c.GitHub.App.PrivateKeyFile, "GITHUB_APP_PRIVATE_KEY")
		if err != nil {
			return fmt.Errorf("load github app private key: %w", err)
		}
		c.GitHub.App.PrivateKeyPEM = []byte(pemStr)
	} else {
		tok, err := loadSecret(c.GitHub.TokenFile, "GITHUB_TOKEN")
		if err != nil {
			return fmt.Errorf("load github token: %w", err)
		}
		c.GitHub.Token = tok
	}

	if c.Sources.Webhook.Enabled {
		sec, err := loadSecret(c.Sources.Webhook.SecretFile, "GITHUB_WEBHOOK_SECRET")
		if err != nil {
			return fmt.Errorf("load github webhook secret: %w", err)
		}
		c.Sources.Webhook.Secret = sec
	}
	return nil
}

func loadSecret(filePath, envKey string) (string, error) {
	if filePath != "" {
		data, err := os.ReadFile(filePath)
		if err == nil {
			if val := strings.TrimSpace(string(data)); val != "" {
				return val, nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	if val := strings.TrimSpace(os.Getenv(envKey)); val != "" {
		return val, nil
	}
	if filePath != "" {
		return "", fmt.Errorf("secret not found in %q or env %s", filePath, envKey)
	}
	return "", fmt.Errorf("secret not found in env %s", envKey)
}

// Validate checks configuration invariants and initializes fast lookup sets.
func (c *Config) Validate() error {
	repo := strings.TrimSpace(c.GitHub.Repo)
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("invalid github.repo %q: expected \"owner/repo\"", c.GitHub.Repo)
	}
	c.owner = parts[0]
	c.repoName = parts[1]

	if c.UsesGitHubApp() {
		if len(c.GitHub.App.PrivateKeyPEM) == 0 {
			return errors.New("github app private key must not be empty when github.app.app_id is set")
		}
	} else if strings.TrimSpace(c.GitHub.Token) == "" {
		return errors.New("github token must not be empty (or configure github.app)")
	}

	// Fail closed: require an explicit non-empty allowed_authors list.
	c.allowedAuthors = make(map[string]struct{}, len(c.GitHub.AllowedAuthors))
	for _, a := range c.GitHub.AllowedAuthors {
		trimmed := strings.ToLower(strings.TrimSpace(a))
		if trimmed != "" {
			c.allowedAuthors[trimmed] = struct{}{}
		}
	}
	if len(c.allowedAuthors) == 0 {
		return errors.New("github.allowed_authors must contain at least one login")
	}

	c.watchPRs = make(map[int]struct{}, len(c.GitHub.WatchPRs))
	for _, pr := range c.GitHub.WatchPRs {
		if pr <= 0 {
			return fmt.Errorf("invalid PR number %d in github.watch_prs", pr)
		}
		c.watchPRs[pr] = struct{}{}
	}

	if !c.Sources.Poller.Enabled && !c.Sources.Webhook.Enabled {
		return errors.New("at least one source (sources.poller or sources.webhook) must be enabled")
	}
	if c.Sources.Poller.Enabled && c.Sources.Poller.Interval <= 0 {
		return errors.New("sources.poller.interval must be positive")
	}
	if c.Sources.Webhook.Enabled && strings.TrimSpace(c.Sources.Webhook.Secret) == "" {
		return errors.New("webhook secret must not be empty when sources.webhook.enabled is true")
	}
	if c.Agent.MaxConcurrency <= 0 {
		return errors.New("agent.max_concurrency must be positive")
	}
	if c.Agent.MaxAttempts <= 0 {
		return errors.New("agent.max_attempts must be positive")
	}
	switch c.Agent.PromptMode {
	case "auto", "arg", "stdin":
	default:
		return fmt.Errorf("invalid agent.prompt_mode %q: expected auto, arg, or stdin", c.Agent.PromptMode)
	}
	switch c.Agent.Mode {
	case "", "auto", "accept-edits", "plan":
	default:
		return fmt.Errorf("invalid agent.mode %q: expected \"\", auto, accept-edits, or plan", c.Agent.Mode)
	}
	switch c.Agent.Effort {
	case "", "none", "low", "medium", "high", "xhigh", "max":
	default:
		return fmt.Errorf("invalid agent.effort %q: expected \"\", none, low, medium, high, xhigh, or max", c.Agent.Effort)
	}
	return nil
}

// OwnerRepo returns the parsed repository owner and name.
func (c *Config) OwnerRepo() (string, string) {
	if c.owner == "" || c.repoName == "" {
		parts := strings.Split(strings.TrimSpace(c.GitHub.Repo), "/")
		if len(parts) == 2 {
			return parts[0], parts[1]
		}
	}
	return c.owner, c.repoName
}

// IsAllowedAuthor performs a case-insensitive check against allowed_authors.
func (c *Config) IsAllowedAuthor(login string) bool {
	if c.allowedAuthors == nil {
		for _, a := range c.GitHub.AllowedAuthors {
			if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(login)) {
				return true
			}
		}
		return false
	}
	_, ok := c.allowedAuthors[strings.ToLower(strings.TrimSpace(login))]
	return ok
}

// IsWatchedPR returns true if watch_prs is empty or contains prNumber.
func (c *Config) IsWatchedPR(prNumber int) bool {
	if len(c.GitHub.WatchPRs) == 0 {
		return true
	}
	if c.watchPRs == nil {
		for _, pr := range c.GitHub.WatchPRs {
			if pr == prNumber {
				return true
			}
		}
		return false
	}
	_, ok := c.watchPRs[prNumber]
	return ok
}
