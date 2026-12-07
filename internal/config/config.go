package config

import (
	"cmp"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// ControllerConfig holds configuration for the central syre hub.
type ControllerConfig struct {
	// ListenAddr is the HTTP listen address. Empty means DefaultListenAddr:
	// 127.0.0.1:8420, this machine only (SYR-EBTWV). LAN or tailnet access is opt-in
	// (Tailscale Serve proxies to loopback, so it needs nothing here).
	ListenAddr string `toml:"listen_addr"`
	DBPath     string `toml:"db_path"`
	// RecoveryKey is the hidden emergency credential (Bearer token, or the login page's
	// "Use recovery key" fallback). Normally unset: the hub generates one into TokensFile
	// and never prints it. People sign in by pairing devices instead.
	RecoveryKey string `toml:"recovery_key"`
	// TokensFile is where the generated recovery key is persisted
	// (0600). Empty means "syre-tokens.json" next to DBPath.
	TokensFile string `toml:"tokens_file"`
	// RecoveryKeyInTokensFile is set when the recovery key came from (or was generated
	// into) TokensFile, so rotating it can rewrite the file.
	RecoveryKeyInTokensFile bool `toml:"-"`
	// SecretKeyFile holds the master key that encrypts secrets (the LLM API key) in the
	// database. Empty means "syre-secret.key" next to DBPath. SYRE_SECRET_KEY
	// (base64 of 32 bytes) supplies the key directly instead.
	SecretKeyFile         string `toml:"secret_key_file"`
	NoAuth                bool   `toml:"no_auth"`
	TrustTailscaleHeaders bool   `toml:"trust_tailscale_headers"`
	EnableMCPHTTP         bool   `toml:"enable_mcp_http"`
	// PublicURL is the externally reachable base URL of this controller (e.g.
	// https://syre.example.ts.net). It is the URL join links and `syred join` commands
	// point at and is always an allowed browser origin.
	PublicURL string `toml:"public_url"`
	// AllowedOrigins lists extra browser origins (e.g. "http://localhost:4200" or a
	// host pattern such as "*.example.ts.net") permitted to call the REST API and open
	// /ws/client. The request's own Host is always allowed.
	AllowedOrigins []string `toml:"allowed_origins"`
	// SyredHome is the Syre home of the syred the hub starts, installs and queries on
	// its own machine (SYR-9CXHJ; $SYRED_HOME overrides it). Empty, that syred uses its
	// default, ~/.syre: a hub never passes its own home (--home, $SYRE_HOME) on. In
	// hub.toml a relative path is relative to the file.
	SyredHome string `toml:"syred_home,omitempty"`
	// SessionsDir is where saved sessions (chat Markdown, terminal text) are written
	// on the hub (SYR-3HRV2). Empty defaults to <home>/sessions (~/.syre/sessions);
	// overridable via --sessions-dir or $SYRE_SESSIONS_DIR.
	SessionsDir  string             `toml:"sessions_dir,omitempty"`
	Blobs        BlobsConfig        `toml:"blobs"`
	Git          GitConfig          `toml:"git"`
	Incidents    IncidentsConfig    `toml:"incidents"`
	Maintenance  MaintenanceConfig  `toml:"maintenance"`
	Snapshots    SnapshotsConfig    `toml:"snapshots"`
	Orchestrator OrchestratorConfig `toml:"orchestrator"`
	Forges       ForgesConfig       `toml:"forges"`
	Editor       EditorConfig       `toml:"editor"`
}

// BlobsConfig configures the hub's blob store (docs/design/blobs.md): where pipeline
// artifacts, images and the other domains' blobs are kept. The disk is the default; an
// S3-compatible bucket (Amazon S3, MinIO, Cloudflare R2, Backblaze B2) or a Google Cloud
// Storage bucket keeps them instead.
type BlobsConfig struct {
	// Backend is where the blobs are ("": BlobBackendDisk).
	Backend BlobBackend `toml:"backend,omitempty"`
	// Dir holds the blobs (<dir>/sha256/…) of the disk backend, and the registry's uploads
	// in progress whatever the backend. Empty defaults to <home>/blobs, next to the
	// database; overridable via $SYRE_BLOBS_DIR. In hub.toml a relative path is relative
	// to the file.
	Dir string `toml:"dir,omitempty"`
	// MaxSizeMB is the largest blob the hub accepts, in MiB (0: DefaultBlobMaxSizeMB).
	MaxSizeMB int `toml:"max_size_mb,omitempty"`
	// Bucket and Prefix name where an s3 or gcs backend keeps the blobs
	// (<prefix>/sha256/<hex>).
	Bucket string `toml:"bucket,omitempty"`
	Prefix string `toml:"prefix,omitempty"`
	// Endpoint is the store's URL ("": AWS's endpoint of Region for s3,
	// https://storage.googleapis.com for gcs); Region signs s3 requests ("": us-east-1).
	Endpoint string `toml:"endpoint,omitempty"`
	Region   string `toml:"region,omitempty"`
	// PathStyle puts the bucket in the URL's path, not its host name (nil: path style
	// with a custom Endpoint, as MinIO wants; virtual-host style on AWS).
	PathStyle *bool `toml:"path_style,omitempty"`
	// AccessKeyID and SecretAccessKey (with SessionToken for a temporary key) are the s3
	// backend's key; SecretAccessKey and SessionToken are sealed with the hub's secret key
	// (`syre blobs seal secret_access_key`). Without them the hub reads
	// $AWS_ACCESS_KEY_ID, $AWS_SECRET_ACCESS_KEY and $AWS_SESSION_TOKEN.
	AccessKeyID     string `toml:"access_key_id,omitempty"`
	SecretAccessKey string `toml:"secret_access_key,omitempty"`
	SessionToken    string `toml:"session_token,omitempty"`
	// ServiceAccount is the gcs backend's service account JSON key, sealed (`syre blobs
	// seal service_account`). Without it the hub reads the key file
	// $GOOGLE_APPLICATION_CREDENTIALS names.
	ServiceAccount string `toml:"service_account,omitempty"`
}

// BlobBackend is where the hub keeps its blobs.
type BlobBackend string

const (
	BlobBackendDisk BlobBackend = "disk"
	BlobBackendS3   BlobBackend = "s3"
	BlobBackendGCS  BlobBackend = "gcs"
)

// Kind is the backend ("" is the disk).
func (b BlobsConfig) Kind() BlobBackend { return cmp.Or(b.Backend, BlobBackendDisk) }

// Valid reports whether b names a backend.
func (b BlobBackend) Valid() bool {
	switch b {
	case BlobBackendDisk, BlobBackendS3, BlobBackendGCS:
		return true
	}
	return false
}

// DefaultBlobMaxSizeMB is the largest blob a hub accepts unless [blobs] max_size_mb says
// otherwise: 2 GiB, enough for a release binary or archive.
const DefaultBlobMaxSizeMB = 2048

// MaxBytes is the largest blob the hub accepts, in bytes.
func (b BlobsConfig) MaxBytes() int64 {
	mb := b.MaxSizeMB
	if mb <= 0 {
		mb = DefaultBlobMaxSizeMB
	}
	return int64(mb) << 20
}

// GitConfig configures the hub's git host (docs/design/githost.md): the bare repositories
// of the repos it hosts, served over smart HTTP on the hub's listener.
type GitConfig struct {
	// Dir holds the hosted repos (<dir>/<project sid>/<repo sid>.git). Empty defaults to
	// <home>/git, next to the database; overridable via $SYRE_GIT_DIR. In hub.toml a
	// relative path is relative to the file.
	Dir string `toml:"dir,omitempty"`
	// MaxRequestMB bounds one git request's body (a push), in MiB (0: DefaultGitMaxRequestMB).
	MaxRequestMB int `toml:"max_request_mb,omitempty"`
	// TimeoutMinutes bounds one git request (0: DefaultGitTimeoutMinutes).
	TimeoutMinutes int `toml:"timeout_minutes,omitempty"`
	// SSHListen is where the hub serves its hosted repos over SSH (e.g. ":2222"). Empty,
	// the default, serves no SSH.
	SSHListen string `toml:"ssh_listen,omitempty"`
	// PollSeconds is how often the hub reads the default branch of each repo with an
	// external remote, for pushes made outside Syre (0: DefaultGitPollSeconds; -1: never).
	PollSeconds int `toml:"poll_seconds,omitempty"`
}

// Defaults of [git].
const (
	DefaultGitMaxRequestMB   = 2048
	DefaultGitTimeoutMinutes = 30
	DefaultGitPollSeconds    = 60
)

// MaxRequestBytes is the largest git request body the hub accepts, in bytes.
func (g GitConfig) MaxRequestBytes() int64 {
	return int64(cmp.Or(max(g.MaxRequestMB, 0), DefaultGitMaxRequestMB)) << 20
}

// PollInterval is how often a repo's external remote is polled (negative: never).
func (g GitConfig) PollInterval() time.Duration {
	if g.PollSeconds < 0 {
		return -1
	}
	return time.Duration(cmp.Or(g.PollSeconds, DefaultGitPollSeconds)) * time.Second
}

// Timeout bounds one git request.
func (g GitConfig) Timeout() time.Duration {
	return time.Duration(cmp.Or(max(g.TimeoutMinutes, 0), DefaultGitTimeoutMinutes)) * time.Minute
}

// IncidentsConfig tunes how the hub turns failing checks of deployed services into
// incidents (docs/design/factory.md, "Checks and incidents"). Zero fields take the
// defaults.
type IncidentsConfig struct {
	// WatchWindowMinutes is how long after a deploy succeeded an incident that opens
	// rolls it back first (default 10; -1: never).
	WatchWindowMinutes int `toml:"watch_window_minutes,omitempty"`
	// ResolveAfter is how many of its check's intervals an incident's check must stay ok
	// before the incident resolves (default 3).
	ResolveAfter int `toml:"resolve_after,omitempty"`
	// MaxOpenIssues is how many open incident issues a project holds before new
	// incidents are recorded without one and wait for a person (default 5).
	MaxOpenIssues int `toml:"max_open_issues,omitempty"`
}

// MaintenanceConfig tunes the hub's scheduled maintenance checks
// (docs/design/maintenance.md). The schedules themselves, their thresholds and intervals
// are the hub's data (REST, the web app), not configuration. Zero fields take the
// defaults.
type MaintenanceConfig struct {
	// MaxOpenIssues is how many open maintenance issues a project holds before checks that
	// trip are recorded without one and wait for a person (default 5).
	MaxOpenIssues int `toml:"max_open_issues,omitempty"`
}

// SnapshotsConfig tunes turn snapshots and what is built on them (docs/design/snapshots.md).
type SnapshotsConfig struct {
	// ReplayTokens caps the raw-tail history a forked chat, or a chat switched to another
	// machine without its agent's session, starts with (0: 40,000 tokens).
	ReplayTokens int `toml:"replay_tokens,omitempty"`
}

// EditorConfig configures "Open in editor" (SYR-KQNW8, SYR-1KFC1). Settings → Editor
// overrides both fields.
type EditorConfig struct {
	// App is the editor: "auto" (default: the first installed of VS Code, Cursor,
	// Notepad++, Neovide, Neovim Qt, Sublime Text, Zed, the JetBrains IDEs, Windsurf and
	// Kate, else the OS default app), an editor ID ("vscode", "zed", ...), "system" (the
	// OS default app) or "custom" (Command).
	App string `toml:"app,omitempty"`
	// Command is the custom editor, e.g. "code -g {path}:{line}" or "zed {path}". It is
	// split into arguments and run directly (no shell); {path} and {line} are
	// substituted, and a command with no {path} gets the path last. With App empty, a
	// Command means "custom". $SYRE_EDITOR_COMMAND overrides it.
	Command string `toml:"command,omitempty"`
}

// ForgesConfig configures forge host overrides and OAuth device-flow client IDs.
type ForgesConfig struct {
	// Hosts maps hostnames (e.g. "git.corp.example") to forge kinds ("github", "gitlab",
	// "forgejo") to override automatic detection.
	Hosts map[string]string `toml:"hosts"`
	// GitHubClientID is the OAuth App client ID for GitHub device-flow sign-in.
	GitHubClientID string `toml:"github_client_id"`
	// GitLabClientID is the OAuth Application ID for GitLab device-flow sign-in.
	GitLabClientID string `toml:"gitlab_client_id"`
}

// DefaultPort is the controller's default TCP port.
const DefaultPort = "8420"

// DefaultListenAddr is the listen address used when none is configured: loopback
// only, with or without authentication. A hub reachable from the LAN is opt-in
// (--listen, listen_addr or `syre setup --lan`).
const DefaultListenAddr = "127.0.0.1:" + DefaultPort

// OrchestratorConfig configures the built-in Orchestrator Chat LLM backend.
type OrchestratorConfig struct {
	Provider    string `toml:"provider"`     // "openai", "anthropic", "gemini"
	BaseURL     string `toml:"base_url"`     // Optional custom OpenAI-compatible / proxy URL
	APIKey      string `toml:"api_key"`      // Or read from env
	Model       string `toml:"model"`        // e.g. "gpt-4o", "claude-sonnet-4-20250514", "gemini-2.5-pro"
	SystemExtra string `toml:"system_extra"` // Optional additional system instructions
	// MaxTokens caps output tokens per LLM call; 0 uses the provider default.
	MaxTokens int `toml:"max_tokens"`
}

// WorkerConfig holds configuration for the syred worker daemon.
type WorkerConfig struct {
	// ControllerURL is the hub's /ws/worker URL for a machine that connects outbound
	// (joined with a code). Empty: syred serves the hub on its local socket instead,
	// which the hub reaches directly or over SSH (SYR-K1B60).
	ControllerURL    string            `toml:"controller_url,omitempty"`
	WorkerID         string            `toml:"worker_id,omitempty"`
	Name             string            `toml:"name,omitempty"`
	HostGroup        string            `toml:"host_group,omitempty"`
	Isolation        string            `toml:"isolation,omitempty"` // "host", "container", "vm"
	Sandbox          bool              `toml:"sandbox,omitempty"`   // Opt-in sandboxed mode (default false = full_access)
	AllowedRoots     []string          `toml:"allowed_roots,omitempty"`
	CheckoutRoots    []string          `toml:"checkout_roots,omitempty"`
	Tags             map[string]string `toml:"tags,omitempty"`
	EnableMockDriver bool              `toml:"enable_mock_driver,omitempty"`
	// InheritShellEnv controls whether syred captures the user's login-shell
	// environment (macOS/Linux) or fresh registry environment (Windows) for chat
	// agents, verify commands, and CLI discovery (SYR-KC2P9). Nil defaults to true.
	InheritShellEnv *bool `toml:"inherit_shell_env,omitempty"`
	// Guardrails is the machine's guardrail mode: auto (default; from the environment),
	// passthrough, adaptive, adaptive_strict or hermetic_container. See
	// docs/design/guardrails.md.
	Guardrails string `toml:"guardrails,omitempty"`
	// ContainerImage / Containerfile are the machine's image for hermetic_container
	// sessions of projects that name none: an image reference, or a Containerfile path
	// relative to the session's repo (SYR-4HJ5Q). A project's own image wins.
	ContainerImage string `toml:"container_image,omitempty"`
	Containerfile  string `toml:"containerfile,omitempty"`
	// Probes are capabilities this machine reports beyond the built-in tool list
	// (SYR-M7F13): an SDK found by running a command (its version from a regex) or by
	// a path that exists. A probe's name joins the machine's tools, so work can require
	// it like any tool.
	Probes []ProbeConfig `toml:"probes,omitempty"`

	// Spool bounds the durable outbound spool that keeps hub-bound messages while the hub
	// is unreachable (docs/design/spool.md).
	Spool SpoolConfig `toml:"spool,omitempty"`

	// Scrollback bounds each terminal's output kept on disk, which browsers page through
	// (SYR-HXACJ).
	Scrollback ScrollbackConfig `toml:"scrollback,omitempty"`

	// Credential is this machine's own hub credential (SYR-RK9YD). It is never part of
	// the config file: syred keeps it in its state directory (worker.LoadCredential),
	// next to its identity, and `syred join` or the hub puts it there.
	Credential string `toml:"-"`

	// GitCredentialHelper is the credential helper syred configures in its clones of the
	// hub's hosted repos (git config credential.helper): `syred git-credential` for this
	// identity, which hands git the machine credential. Set by `syred run`; empty (an
	// in-process test daemon), the clones get none.
	GitCredentialHelper string `toml:"-"`

	// StateDir overrides syred's state directory ($SYRE_STATE_DIR / ~/.syre)
	// for this daemon (spool, scrollback, link status, credential, worker id). Tests set
	// it to isolate daemons run in the same process.
	StateDir string `toml:"-"`
}

// ShouldInheritShellEnv reports whether syred should capture and inherit the
// user's shell environment (true unless explicitly set to false).
func (c WorkerConfig) ShouldInheritShellEnv() bool {
	return c.InheritShellEnv == nil || *c.InheritShellEnv
}

// ProbeConfig declares one capability probe:
//
//	[[probes]]
//	name = "android-sdk"
//	path = "~/Android/Sdk/platform-tools/adb"   # present: "installed"
//
//	[[probes]]
//	name = "xcode"
//	command = ["xcodebuild", "-version"]
//	version_regex = 'Xcode (\d+\.\d+)'         # first group, else the match
//
//	[[probes]]
//	name = "cuda"
//	command = ["nvcc", "--version"]
//	version_regex = 'release (\d+\.\d+)'
type ProbeConfig struct {
	Name         string   `toml:"name,omitempty"`
	Command      []string `toml:"command,omitempty"`
	VersionRegex string   `toml:"version_regex,omitempty"`
	Path         string   `toml:"path,omitempty"`
}

// SpoolConfig is the outbound spool's budget:
//
//	[spool]
//	max_mb = 256        # default 256
//	max_age_days = 14   # default 14
//
// Over budget, vitals are compacted first, then activity; transcripts, task events,
// statuses and questions are never dropped (the spool reports itself full instead).
type SpoolConfig struct {
	MaxMB      int `toml:"max_mb,omitempty"`
	MaxAgeDays int `toml:"max_age_days,omitempty"`
}

// ScrollbackConfig is the on-disk terminal scrollback kept per task:
//
//	[scrollback]
//	max_mb = 8   # default 8 (about 100k lines); at least 1
//
// A browser holds only a window of it and pages the rest in as the user scrolls back.
type ScrollbackConfig struct {
	MaxMB int `toml:"max_mb,omitempty"`
}

// DefaultControllerConfig returns sensible MVP defaults.
func DefaultControllerConfig() ControllerConfig {
	return ControllerConfig{
		// No DBPath: `syre serve` sets syre.db in the Syre home (an absolute path); a hub
		// never resolves a path against its working directory.
		EnableMCPHTTP: true,
		Orchestrator: OrchestratorConfig{
			Provider: "openai",
		},
	}
}

// DefaultWorkerConfig returns sensible MVP defaults (full_access by default).
func DefaultWorkerConfig() WorkerConfig {
	host, _ := os.Hostname()
	if host == "" {
		host = "worker"
	}
	return WorkerConfig{
		Name:      host,
		HostGroup: host,
		Isolation: detectIsolation(),
		Sandbox:   false, // Full-Access ("YOLO") by default
		Tags:      map[string]string{},
	}
}

func detectIsolation() string {
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return "container"
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "container"
	}
	return "host"
}

// LoadControllerConfig loads the TOML config (if path != "") and applies environment variable overrides.
func LoadControllerConfig(path string) (ControllerConfig, error) {
	return LoadControllerConfigOver(path, DefaultControllerConfig())
}

// LoadControllerConfigOver is LoadControllerConfig starting from cfg instead of
// DefaultControllerConfig: `syre serve` passes defaults with an absolute DBPath in the
// per-user data dir, so a config file or env var still overrides it (SYR-M11SV).
func LoadControllerConfigOver(path string, cfg ControllerConfig) (ControllerConfig, error) {
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read controller config %s: %w", path, err)
		}
		if err := Decode(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse controller config %s: %w", path, err)
		}
	}
	applyControllerEnv(&cfg)
	return cfg, nil
}

func applyControllerEnv(cfg *ControllerConfig) {
	if v := os.Getenv("SYRE_LISTEN_ADDR"); v != "" {
		cfg.ListenAddr = v
	}
	if v := os.Getenv("SYRE_DB_PATH"); v != "" {
		cfg.DBPath = v
	}
	if v := os.Getenv("SYRE_RECOVERY_KEY"); v != "" {
		cfg.RecoveryKey = v
	}
	if v := os.Getenv("SYRE_TOKENS_FILE"); v != "" {
		cfg.TokensFile = v
	}
	if v := os.Getenv("SYRE_SECRET_KEY_FILE"); v != "" {
		cfg.SecretKeyFile = v
	}
	if v := os.Getenv("SYRE_PUBLIC_URL"); v != "" {
		cfg.PublicURL = v
	}
	if v := os.Getenv("SYRE_ALLOWED_ORIGINS"); v != "" {
		cfg.AllowedOrigins = SplitList(v)
	}
	if v := strings.TrimSpace(os.Getenv("SYRED_HOME")); v != "" { // syrehome.SyredHomeEnv
		cfg.SyredHome = v
	}
	if v := strings.TrimSpace(os.Getenv("SYRE_SESSIONS_DIR")); v != "" {
		cfg.SessionsDir = v
	}
	if v := strings.TrimSpace(os.Getenv("SYRE_BLOBS_DIR")); v != "" {
		cfg.Blobs.Dir = v
	}
	if v := strings.TrimSpace(os.Getenv("SYRE_GIT_DIR")); v != "" {
		cfg.Git.Dir = v
	}
	if v := strings.TrimSpace(os.Getenv("SYRE_EDITOR_COMMAND")); v != "" {
		cfg.Editor.Command = v
	}
	if v := os.Getenv("SYRE_LLM_PROVIDER"); v != "" {
		cfg.Orchestrator.Provider = v
	}
	if v := os.Getenv("SYRE_LLM_BASE_URL"); v != "" {
		cfg.Orchestrator.BaseURL = v
	}
	if v := os.Getenv("SYRE_LLM_API_KEY"); v != "" {
		cfg.Orchestrator.APIKey = v
	}
	if v := os.Getenv("SYRE_LLM_MODEL"); v != "" {
		cfg.Orchestrator.Model = v
	}
	if v := os.Getenv("SYRE_LLM_MAX_TOKENS"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.Orchestrator.MaxTokens = n
		} else {
			cfg.Orchestrator.MaxTokens = -1 // rejected by Validate
		}
	}
	if v := os.Getenv("SYRE_GITHUB_CLIENT_ID"); v != "" {
		cfg.Forges.GitHubClientID = strings.TrimSpace(v)
	}
	if v := os.Getenv("SYRE_GITLAB_CLIENT_ID"); v != "" {
		cfg.Forges.GitLabClientID = strings.TrimSpace(v)
	}
	// Fallback provider-specific API keys if SYRE_LLM_API_KEY is unset.
	if cfg.Orchestrator.APIKey == "" {
		switch strings.ToLower(cfg.Orchestrator.Provider) {
		case "anthropic":
			cfg.Orchestrator.APIKey = os.Getenv("ANTHROPIC_API_KEY")
		case "gemini":
			if v := os.Getenv("GEMINI_API_KEY"); v != "" {
				cfg.Orchestrator.APIKey = v
			} else {
				cfg.Orchestrator.APIKey = os.Getenv("GOOGLE_API_KEY")
			}
		default:
			cfg.Orchestrator.APIKey = os.Getenv("OPENAI_API_KEY")
		}
	}
}

// LoadWorkerConfig loads the TOML config (if path != "") and applies environment variable overrides.
func LoadWorkerConfig(path string) (WorkerConfig, error) {
	cfg := DefaultWorkerConfig()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read worker config %s: %w", path, err)
		}
		if err := Decode(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse worker config %s: %w", path, err)
		}
	}
	applyWorkerEnv(&cfg)
	if cfg.Tags == nil {
		cfg.Tags = map[string]string{}
	}
	return cfg, nil
}

func applyWorkerEnv(cfg *WorkerConfig) {
	if v := os.Getenv("SYRE_CONTROLLER_URL"); v != "" {
		cfg.ControllerURL = v
	}
	if v := os.Getenv("SYRE_WORKER_ID"); v != "" {
		cfg.WorkerID = v
	}
	if v := os.Getenv("SYRE_WORKER_NAME"); v != "" {
		cfg.Name = v
	}
	if v := os.Getenv("SYRE_HOST_GROUP"); v != "" {
		cfg.HostGroup = v
	}
	if v := os.Getenv("SYRE_ISOLATION"); v != "" {
		cfg.Isolation = v
	}
	if v := os.Getenv("SYRE_ALLOWED_ROOTS"); v != "" {
		cfg.AllowedRoots = SplitList(v)
	}
	if v := os.Getenv("SYRE_CHECKOUT_ROOTS"); v != "" {
		cfg.CheckoutRoots = SplitList(v)
	}
	if v := strings.ToLower(os.Getenv("SYRE_SANDBOX")); v == "1" || v == "true" {
		cfg.Sandbox = true
	}
	if v := strings.ToLower(os.Getenv("SYRE_ENABLE_MOCK_DRIVER")); v == "1" || v == "true" {
		cfg.EnableMockDriver = true
	}
}

// SplitList splits a comma-separated list, trimming whitespace and dropping empty items.
func SplitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Decode parses a Syre config file, which is TOML.
func Decode(data []byte, dst any) error {
	return toml.Unmarshal(data, dst)
}
