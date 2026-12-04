package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

// ControllerConfig holds configuration for the central syre hub.
type ControllerConfig struct {
	// ListenAddr is the HTTP listen address. Empty means DefaultListenAddr:
	// 127.0.0.1:8420, this machine only (SYR-EBTWV). LAN or tailnet access is opt-in
	// (Tailscale Serve proxies to loopback, so it needs nothing here).
	ListenAddr string `yaml:"listen_addr" toml:"listen_addr"`
	DBPath     string `yaml:"db_path" toml:"db_path"`
	// RecoveryKey is the hidden emergency credential (Bearer token, or the login page's
	// "Use recovery key" fallback). Normally unset: the hub generates one into TokensFile
	// and never prints it. People sign in by pairing devices instead.
	RecoveryKey string `yaml:"recovery_key" toml:"recovery_key"`
	// TokensFile is where the generated recovery key is persisted
	// (0600). Empty means "syre-tokens.json" next to DBPath.
	TokensFile string `yaml:"tokens_file" toml:"tokens_file"`
	// RecoveryKeyInTokensFile is set when the recovery key came from (or was generated
	// into) TokensFile, so rotating it can rewrite the file.
	RecoveryKeyInTokensFile bool `yaml:"-" toml:"-"`
	// SecretKeyFile holds the master key that encrypts secrets (the LLM API key) in the
	// database. Empty means "syre-secret.key" next to DBPath. SYRE_SECRET_KEY
	// (base64 of 32 bytes) supplies the key directly instead.
	SecretKeyFile         string `yaml:"secret_key_file" toml:"secret_key_file"`
	NoAuth                bool   `yaml:"no_auth" toml:"no_auth"`
	TrustTailscaleHeaders bool   `yaml:"trust_tailscale_headers" toml:"trust_tailscale_headers"`
	EnableMCPHTTP         bool   `yaml:"enable_mcp_http" toml:"enable_mcp_http"`
	// PublicURL is the externally reachable base URL of this controller (e.g.
	// https://syre.example.ts.net). It is the URL join links and `syred join` commands
	// point at and is always an allowed browser origin.
	PublicURL string `yaml:"public_url" toml:"public_url"`
	// AllowedOrigins lists extra browser origins (e.g. "http://localhost:4200" or a
	// host pattern such as "*.example.ts.net") permitted to call the REST API and open
	// /ws/client. The request's own Host is always allowed.
	AllowedOrigins []string `yaml:"allowed_origins" toml:"allowed_origins"`
	// SyredHome is the Syre home of the syred the hub starts, installs and queries on
	// its own machine (SYR-9CXHJ; $SYRED_HOME overrides it). Empty, that syred uses its
	// default, ~/.syre: a hub never passes its own home (--home, $SYRE_HOME) on. In
	// hub.toml a relative path is relative to the file.
	SyredHome string `yaml:"syred_home,omitempty" toml:"syred_home,omitempty"`
	// SessionsDir is where saved sessions (chat Markdown, terminal text) are written
	// on the hub (SYR-3HRV2). Empty defaults to <home>/sessions (~/.syre/sessions);
	// overridable via --sessions-dir or $SYRE_SESSIONS_DIR.
	SessionsDir  string             `yaml:"sessions_dir,omitempty" toml:"sessions_dir,omitempty"`
	Orchestrator OrchestratorConfig `yaml:"orchestrator" toml:"orchestrator"`
	Forges       ForgesConfig       `yaml:"forges" toml:"forges"`
	Editor       EditorConfig       `yaml:"editor" toml:"editor"`
}

// EditorConfig configures "Open in editor" (SYR-KQNW8, SYR-1KFC1). Settings → Editor
// overrides both fields.
type EditorConfig struct {
	// App is the editor: "auto" (default: the first installed of VS Code, Cursor,
	// Notepad++, Neovide, Neovim Qt, Sublime Text, Zed, the JetBrains IDEs, Windsurf and
	// Kate, else the OS default app), an editor ID ("vscode", "zed", ...), "system" (the
	// OS default app) or "custom" (Command).
	App string `yaml:"app,omitempty" toml:"app,omitempty"`
	// Command is the custom editor, e.g. "code -g {path}:{line}" or "zed {path}". It is
	// split into arguments and run directly (no shell); {path} and {line} are
	// substituted, and a command with no {path} gets the path last. With App empty, a
	// Command means "custom". $SYRE_EDITOR_COMMAND overrides it.
	Command string `yaml:"command,omitempty" toml:"command,omitempty"`
}

// ForgesConfig configures forge host overrides and OAuth device-flow client IDs.
type ForgesConfig struct {
	// Hosts maps hostnames (e.g. "git.corp.example") to forge kinds ("github", "gitlab",
	// "forgejo") to override automatic detection.
	Hosts map[string]string `yaml:"hosts" toml:"hosts"`
	// GitHubClientID is the OAuth App client ID for GitHub device-flow sign-in.
	GitHubClientID string `yaml:"github_client_id" toml:"github_client_id"`
	// GitLabClientID is the OAuth Application ID for GitLab device-flow sign-in.
	GitLabClientID string `yaml:"gitlab_client_id" toml:"gitlab_client_id"`
}

// DefaultPort is the controller's default TCP port.
const DefaultPort = "8420"

// DefaultListenAddr is the listen address used when none is configured: loopback
// only, with or without authentication. A hub reachable from the LAN is opt-in
// (--listen, listen_addr or `syre setup --lan`).
const DefaultListenAddr = "127.0.0.1:" + DefaultPort

// OrchestratorConfig configures the built-in Orchestrator Chat LLM backend.
type OrchestratorConfig struct {
	Provider    string `yaml:"provider" toml:"provider"`         // "openai", "anthropic", "gemini"
	BaseURL     string `yaml:"base_url" toml:"base_url"`         // Optional custom OpenAI-compatible / proxy URL
	APIKey      string `yaml:"api_key" toml:"api_key"`           // Or read from env
	Model       string `yaml:"model" toml:"model"`               // e.g. "gpt-4o", "claude-sonnet-4-20250514", "gemini-2.5-pro"
	SystemExtra string `yaml:"system_extra" toml:"system_extra"` // Optional additional system instructions
	// MaxTokens caps output tokens per LLM call; 0 uses the provider default.
	MaxTokens int `yaml:"max_tokens" toml:"max_tokens"`
}

// WorkerConfig holds configuration for the syred worker daemon.
type WorkerConfig struct {
	// ControllerURL is the hub's /ws/worker URL for a machine that connects outbound
	// (joined with a code). Empty: syred serves the hub on its local socket instead,
	// which the hub reaches directly or over SSH (SYR-K1B60).
	ControllerURL    string            `yaml:"controller_url" toml:"controller_url,omitempty"`
	WorkerID         string            `yaml:"worker_id" toml:"worker_id,omitempty"`
	Name             string            `yaml:"name" toml:"name,omitempty"`
	HostGroup        string            `yaml:"host_group" toml:"host_group,omitempty"`
	Isolation        string            `yaml:"isolation" toml:"isolation,omitempty"` // "host", "container", "vm"
	Sandbox          bool              `yaml:"sandbox" toml:"sandbox,omitempty"`     // Opt-in sandboxed mode (default false = full_access)
	AllowedRoots     []string          `yaml:"allowed_roots" toml:"allowed_roots,omitempty"`
	CheckoutRoots    []string          `yaml:"checkout_roots" toml:"checkout_roots,omitempty"`
	Tags             map[string]string `yaml:"tags" toml:"tags,omitempty"`
	MaxConcurrent    int               `yaml:"max_concurrent" toml:"max_concurrent,omitempty"`
	EnableMockDriver bool              `yaml:"enable_mock_driver" toml:"enable_mock_driver,omitempty"`
	// InheritShellEnv controls whether syred captures the user's login-shell
	// environment (macOS/Linux) or fresh registry environment (Windows) for chat
	// agents, verify commands, and CLI discovery (SYR-KC2P9). Nil defaults to true.
	InheritShellEnv *bool `yaml:"inherit_shell_env,omitempty" toml:"inherit_shell_env,omitempty"`
	// Guardrails is the machine's guardrail mode: auto (default; from the environment),
	// passthrough, adaptive, adaptive_strict or hermetic_container. See
	// docs/design/guardrails.md.
	Guardrails string `yaml:"guardrails,omitempty" toml:"guardrails,omitempty"`
	// ContainerImage / Containerfile are the machine's image for hermetic_container
	// sessions of projects that name none: an image reference, or a Containerfile path
	// relative to the session's repo (SYR-4HJ5Q). A project's own image wins.
	ContainerImage string `yaml:"container_image,omitempty" toml:"container_image,omitempty"`
	Containerfile  string `yaml:"containerfile,omitempty" toml:"containerfile,omitempty"`
	// Accounts are extra agent accounts (e.g. a second subscription of the same CLI) on
	// top of each installed CLI's default account. See docs/design/agent-chat.md.
	Accounts []AgentAccountConfig `yaml:"accounts" toml:"accounts,omitempty"`

	// Probes are capabilities this machine reports beyond the built-in tool list
	// (SYR-M7F13): an SDK found by running a command (its version from a regex) or by
	// a path that exists. A probe's name joins the machine's tools, so work can require
	// it like any tool.
	Probes []ProbeConfig `yaml:"probes,omitempty" toml:"probes,omitempty"`

	// Spool bounds the durable outbound spool that keeps hub-bound messages while the hub
	// is unreachable (docs/design/spool.md).
	Spool SpoolConfig `yaml:"spool" toml:"spool,omitempty"`

	// Scrollback bounds each terminal's output kept on disk, which browsers page through
	// (SYR-HXACJ).
	Scrollback ScrollbackConfig `yaml:"scrollback" toml:"scrollback,omitempty"`

	// Credential is this machine's own hub credential (SYR-RK9YD). It is never part of
	// the YAML config: syred keeps it in its state directory (worker.LoadCredential),
	// next to its identity, and `syred join` or the hub puts it there.
	Credential string `yaml:"-" toml:"-"`

	// StateDir overrides syred's state directory ($SYRE_STATE_DIR / ~/.syre)
	// for this daemon (spool, scrollback, link status, credential, worker id). Tests set
	// it to isolate daemons run in the same process.
	StateDir string `yaml:"-" toml:"-"`
}

// ShouldInheritShellEnv reports whether syred should capture and inherit the
// user's shell environment (true unless explicitly set to false).
func (c WorkerConfig) ShouldInheritShellEnv() bool {
	return c.InheritShellEnv == nil || *c.InheritShellEnv
}

// ProbeConfig declares one capability probe:
//
//	probes:
//	  - name: android-sdk
//	    path: ~/Android/Sdk/platform-tools/adb    # present: "installed"
//	  - name: xcode
//	    command: [xcodebuild, -version]
//	    version_regex: 'Xcode (\d+\.\d+)'       # first group, else the match
//	  - name: cuda
//	    command: [nvcc, --version]
//	    version_regex: 'release (\d+\.\d+)'
type ProbeConfig struct {
	Name         string   `yaml:"name" toml:"name,omitempty"`
	Command      []string `yaml:"command,omitempty" toml:"command,omitempty"`
	VersionRegex string   `yaml:"version_regex,omitempty" toml:"version_regex,omitempty"`
	Path         string   `yaml:"path,omitempty" toml:"path,omitempty"`
}

// SpoolConfig is the outbound spool's budget:
//
//	spool:
//	  max_mb: 256        # default 256
//	  max_age_days: 14   # default 14
//
// Over budget, vitals are compacted first, then activity; transcripts, task events,
// statuses and questions are never dropped (the spool reports itself full instead).
type SpoolConfig struct {
	MaxMB      int `yaml:"max_mb" toml:"max_mb,omitempty"`
	MaxAgeDays int `yaml:"max_age_days" toml:"max_age_days,omitempty"`
}

// ScrollbackConfig is the on-disk terminal scrollback kept per task:
//
//	scrollback:
//	  max_mb: 8   # default 8 (about 100k lines); at least 1
//
// A browser holds only a window of it and pages the rest in as the user scrolls back.
type ScrollbackConfig struct {
	MaxMB int `yaml:"max_mb" toml:"max_mb,omitempty"`
}

// AgentAccountConfig is one extra agent account in syred's YAML config:
//
//	accounts:
//	  - id: claude2
//	    agent: claude
//	    label: Claude 2
//	    env:
//	      CLAUDE_CONFIG_DIR: ~/.claude2
//	    token_file: ~/.claude2-oauth-token  # read into the agent's token env var; must be 0600
//
// Env values and the token never leave the worker.
type AgentAccountConfig struct {
	ID        string            `yaml:"id" toml:"id,omitempty"`
	Agent     string            `yaml:"agent" toml:"agent,omitempty"`
	Label     string            `yaml:"label" toml:"label,omitempty"`
	Env       map[string]string `yaml:"env" toml:"env,omitempty"`
	TokenFile string            `yaml:"token_file" toml:"token_file,omitempty"`
}

// DefaultControllerConfig returns sensible MVP defaults.
func DefaultControllerConfig() ControllerConfig {
	return ControllerConfig{
		// `syre serve` replaces this with syre.db in the Syre home (an absolute path),
		// so a hub never resolves it against its working directory.
		DBPath:        "syre.db",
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
		Name:          host,
		HostGroup:     host,
		Isolation:     detectIsolation(),
		Sandbox:       false, // Full-Access ("YOLO") by default
		MaxConcurrent: 2,
		Tags:          map[string]string{},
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

// LoadControllerConfig loads TOML or legacy YAML (if path != "") and applies environment variable overrides.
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
		if err := Decode(path, data, &cfg); err != nil {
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

// LoadWorkerConfig loads TOML or legacy YAML (if path != "") and applies environment variable overrides.
func LoadWorkerConfig(path string) (WorkerConfig, error) {
	cfg := DefaultWorkerConfig()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read worker config %s: %w", path, err)
		}
		if err := Decode(path, data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse worker config %s: %w", path, err)
		}
	}
	applyWorkerEnv(&cfg)
	if cfg.Tags == nil {
		cfg.Tags = map[string]string{}
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 2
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

// LegacyPath selects the old filename only when the preferred file is missing.
func LegacyPath(path, legacy string) string {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if _, err := os.Stat(legacy); !os.IsNotExist(err) {
			return legacy
		}
	}
	return path
}

// Decode reads a Syre config with the decoder appropriate to its filename.
// Older configurations could have arbitrary filenames.
func Decode(path string, data []byte, dst any) error {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".toml":
		return toml.Unmarshal(data, dst)
	case ".yaml", ".yml":
		return yaml.Unmarshal(data, dst)
	default:
		var doc map[string]any
		if toml.Unmarshal(data, &doc) == nil {
			return toml.Unmarshal(data, dst)
		}
		return yaml.Unmarshal(data, dst)
	}
}
