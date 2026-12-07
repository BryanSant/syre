package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// LLM providers the orchestrator supports.
const (
	ProviderOpenAI    = "openai"
	ProviderAnthropic = "anthropic"
	ProviderGemini    = "gemini"
)

// SupportedProviders lists the accepted orchestrator.provider values.
var SupportedProviders = []string{ProviderOpenAI, ProviderAnthropic, ProviderGemini}

// SupportedIsolation lists the accepted worker isolation values.
var SupportedIsolation = []string{"host", "container", "vm"}

// Validate checks the controller config and returns every problem found, joined.
// An empty ListenAddr is allowed (it means DefaultListenAddr).
func (c ControllerConfig) Validate() error {
	var errs []error
	if c.ListenAddr != "" {
		if err := validateListenAddr(c.ListenAddr); err != nil {
			errs = append(errs, err)
		}
	}
	if strings.TrimSpace(c.DBPath) == "" {
		errs = append(errs, errors.New("db_path must not be empty"))
	} else if !filepath.IsAbs(c.DBPath) {
		errs = append(errs, fmt.Errorf("db_path %q is not absolute", c.DBPath))
	}
	if c.Blobs.MaxSizeMB < 0 {
		errs = append(errs, fmt.Errorf("blobs.max_size_mb %d is negative", c.Blobs.MaxSizeMB))
	}
	switch k := c.Blobs.Kind(); k {
	case BlobBackendDisk:
		if c.Blobs.Bucket != "" || c.Blobs.Endpoint != "" || c.Blobs.AccessKeyID != "" || c.Blobs.SecretAccessKey != "" || c.Blobs.ServiceAccount != "" {
			errs = append(errs, fmt.Errorf("blobs: bucket, endpoint and credentials are an s3 or gcs backend's; set blobs.backend"))
		}
	case BlobBackendS3, BlobBackendGCS:
		if strings.TrimSpace(c.Blobs.Bucket) == "" {
			errs = append(errs, fmt.Errorf("blobs.backend %q needs blobs.bucket", k))
		}
		if k == BlobBackendS3 && c.Blobs.ServiceAccount != "" {
			errs = append(errs, fmt.Errorf("blobs.service_account is a gcs backend's"))
		}
		if k == BlobBackendGCS && (c.Blobs.AccessKeyID != "" || c.Blobs.SecretAccessKey != "" || c.Blobs.SessionToken != "" || c.Blobs.Region != "") {
			errs = append(errs, fmt.Errorf("blobs.access_key_id, secret_access_key, session_token and region are an s3 backend's"))
		}
		if k == BlobBackendS3 && (c.Blobs.AccessKeyID == "") != (c.Blobs.SecretAccessKey == "") {
			errs = append(errs, fmt.Errorf("blobs: set access_key_id and secret_access_key together, or neither (the hub then reads $AWS_ACCESS_KEY_ID and $AWS_SECRET_ACCESS_KEY)"))
		}
	default:
		errs = append(errs, fmt.Errorf("blobs.backend %q is not %s, %s or %s", k, BlobBackendDisk, BlobBackendS3, BlobBackendGCS))
	}
	if c.Git.MaxRequestMB < 0 || c.Git.TimeoutMinutes < 0 {
		errs = append(errs, fmt.Errorf("git.max_request_mb and git.timeout_minutes must not be negative"))
	}
	if c.Git.SSHListen != "" {
		if err := validateListenAddr(c.Git.SSHListen); err != nil {
			errs = append(errs, fmt.Errorf("git.ssh_listen: %w", err))
		}
	}
	if c.Incidents.WatchWindowMinutes < -1 {
		errs = append(errs, fmt.Errorf("incidents.watch_window_minutes %d is below -1 (never)", c.Incidents.WatchWindowMinutes))
	}
	if c.Incidents.ResolveAfter < 0 || c.Incidents.MaxOpenIssues < 0 {
		errs = append(errs, errors.New("incidents.resolve_after and incidents.max_open_issues must not be negative"))
	}
	if c.Snapshots.ReplayTokens < 0 {
		errs = append(errs, fmt.Errorf("snapshots.replay_tokens %d is negative", c.Snapshots.ReplayTokens))
	}
	if c.Maintenance.MaxOpenIssues < 0 {
		errs = append(errs, fmt.Errorf("maintenance.max_open_issues %d is negative", c.Maintenance.MaxOpenIssues))
	}
	if c.PublicURL != "" {
		if err := validateURL("public_url", c.PublicURL, "http", "https"); err != nil {
			errs = append(errs, err)
		}
	}
	for _, o := range c.AllowedOrigins {
		if err := validateOriginPattern(o); err != nil {
			errs = append(errs, err)
		}
	}
	if err := c.Orchestrator.Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.Forges.Validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Validate checks forge host overrides.
func (f ForgesConfig) Validate() error {
	var errs []error
	for host, kind := range f.Hosts {
		if strings.TrimSpace(host) == "" {
			errs = append(errs, errors.New("forges.hosts contains an empty host"))
			continue
		}
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "github", "gitlab", "forgejo":
		default:
			errs = append(errs, fmt.Errorf("forges.hosts[%q]: unsupported forge kind %q (want github, gitlab, or forgejo)", host, kind))
		}
	}
	return errors.Join(errs...)
}

// Validate checks the orchestrator LLM settings: a known provider and, if set, a
// well-formed http(s) base URL. An unknown provider is rejected rather than silently
// treated as OpenAI, which would send the configured key to api.openai.com.
func (o OrchestratorConfig) Validate() error {
	var errs []error
	if err := ValidateProvider(o.Provider); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(o.BaseURL) != "" {
		if err := validateURL("orchestrator.base_url", o.BaseURL, "http", "https"); err != nil {
			errs = append(errs, err)
		}
	}
	if o.MaxTokens < 0 {
		errs = append(errs, fmt.Errorf("orchestrator.max_tokens must be zero or positive, got %d", o.MaxTokens))
	}
	return errors.Join(errs...)
}

// ValidateProvider reports whether p names a supported LLM provider (case-insensitive;
// empty means openai). It mirrors orchestrator.ValidateProvider, which config cannot
// import (orchestrator imports config); a controller test keeps the lists in sync.
func ValidateProvider(p string) error {
	norm := strings.ToLower(strings.TrimSpace(p))
	if norm == "" {
		norm = ProviderOpenAI
	}
	for _, s := range SupportedProviders {
		if norm == s {
			return nil
		}
	}
	return fmt.Errorf("orchestrator.provider %q is not supported (want one of %s)", p, strings.Join(SupportedProviders, ", "))
}

// Validate checks the worker config. Callers (syred) should invoke it after loading.
func (w WorkerConfig) Validate() error {
	var errs []error
	if strings.TrimSpace(w.ControllerURL) != "" {
		if err := validateURL("controller_url", w.ControllerURL, "ws", "wss"); err != nil {
			errs = append(errs, err)
		}
	}
	iso := strings.ToLower(strings.TrimSpace(w.Isolation))
	found := false
	for _, s := range SupportedIsolation {
		if iso == s {
			found = true
			break
		}
	}
	if !found {
		errs = append(errs, fmt.Errorf("isolation %q is not supported (want one of %s)", w.Isolation, strings.Join(SupportedIsolation, ", ")))
	}
	return errors.Join(errs...)
}

func validateListenAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen_addr %q is invalid: %w", addr, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("listen_addr %q has an invalid port", addr)
	}
	return nil
}

func validateURL(field, raw string, schemes ...string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%s %q is not a valid URL: %w", field, raw, err)
	}
	ok := false
	for _, s := range schemes {
		if strings.EqualFold(u.Scheme, s) {
			ok = true
			break
		}
	}
	if !ok {
		return fmt.Errorf("%s %q must use scheme %s", field, raw, strings.Join(schemes, " or "))
	}
	if u.Host == "" {
		return fmt.Errorf("%s %q has no host", field, raw)
	}
	return nil
}

func validateOriginPattern(o string) error {
	o = strings.TrimSpace(o)
	if o == "" {
		return errors.New("allowed_origins contains an empty entry")
	}
	pattern := o
	if strings.Contains(o, "://") {
		u, err := url.Parse(o)
		if err != nil || u.Host == "" {
			return fmt.Errorf("allowed_origins entry %q is not a valid origin", o)
		}
		pattern = u.Scheme + "://" + u.Host
	}
	if _, err := path.Match(pattern, ""); err != nil {
		return fmt.Errorf("allowed_origins entry %q is not a valid pattern: %w", o, err)
	}
	return nil
}
