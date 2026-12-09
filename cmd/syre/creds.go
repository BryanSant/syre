package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/syrehome"
)

// How the syre CLI finds a hub and a credential without anyone copying a token:
//
//   - URL: --url, else $SYRE_URL, else the hub last signed in to with `syre login`,
//     else the hub running on this machine (recorded by `syre serve` in local-hub.json),
//     else the listen address in the hub's config (hub.toml in the Syre home),
//     else http://127.0.0.1:8420.
//   - Credential: --token, else $SYRE_TOKEN, else the device credential `syre login`
//     saved for that URL (credentials.json), else, for a loopback URL only, the hub's
//     recovery key from its tokens file (readable only by the user running the hub).
//
// Both files live in the Syre home (~/.syre, or --home / $SYRE_HOME, or
// $SYRE_CONFIG_DIR) with mode 0600.

const (
	credentialsFileName = "credentials.json"
	localHubFileName    = "local-hub.json"
	defaultHubURL       = "http://127.0.0.1:8420"
)

// configDir is where the CLI keeps credentials and the hub its data: the Syre home,
// or $SYRE_CONFIG_DIR (internal/syrehome).
func configDir() (string, error) { return syrehome.ConfigDir() }

// savedCredential is one hub's device credential.
type savedCredential struct {
	Token     string    `json:"token"`
	DeviceSID string    `json:"device,omitempty"`
	Name      string    `json:"name,omitempty"`
	SavedAt   time.Time `json:"saved_at,omitzero"`
}

// credentialsFile maps hub URLs to device credentials.
type credentialsFile struct {
	// Current is the hub commands use when no --url or $SYRE_URL is given.
	Current string                     `json:"current,omitempty"`
	Hubs    map[string]savedCredential `json:"hubs,omitempty"`
}

// localHub is what `syre serve` records so the CLI on the same machine finds it.
type localHub struct {
	URL        string `json:"url"`
	TokensFile string `json:"tokens_file"`
}

// normalizeHubURL canonicalizes a hub URL for use as a key ("hub:8420" → "http://hub:8420").
func normalizeHubURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty hub URL")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid hub URL %q", raw)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/"), nil
}

// isLoopbackURL reports whether a hub URL points at this machine.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func readStateFile(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func writePrivateJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return install.WriteSecretFile(path, append(data, '\n'))
}

func loadCredentials() (credentialsFile, string, error) {
	var c credentialsFile
	dir, err := configDir()
	if err != nil {
		return c, "", err
	}
	path := filepath.Join(dir, credentialsFileName)
	if err := readStateFile(path, &c); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c, path, fmt.Errorf("read %s: %w", path, err)
	}
	if c.Hubs == nil {
		c.Hubs = map[string]savedCredential{}
	}
	return c, path, nil
}

func saveCredentials(c credentialsFile, path string) error {
	if err := writePrivateJSON(path, c); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	return nil
}

func loadLocalHub() localHub {
	var h localHub
	if dir, err := configDir(); err == nil {
		_ = readStateFile(filepath.Join(dir, localHubFileName), &h)
	}
	return h
}

// recordLocalHub notes where the hub on this machine listens and keeps its tokens.
func recordLocalHub(listenAddr, tokensFile string) error {
	dir, err := configDir()
	if err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return err
	}
	host := "127.0.0.1"
	if h, _, _ := net.SplitHostPort(listenAddr); h != "" && h != "::" && h != "0.0.0.0" {
		if ip := net.ParseIP(h); ip == nil || !ip.IsUnspecified() {
			host = h
		}
	}
	if abs, err := filepath.Abs(tokensFile); err == nil {
		tokensFile = abs
	}
	return writePrivateJSON(filepath.Join(dir, localHubFileName), localHub{
		URL: "http://" + net.JoinHostPort(host, port), TokensFile: tokensFile,
	})
}

// localTokensFile finds the tokens file of the hub on this machine.
func localTokensFile(flag string) string {
	if flag != "" {
		return flag
	}
	if v := strings.TrimSpace(os.Getenv("SYRE_TOKENS_FILE")); v != "" {
		return v
	}
	if h := loadLocalHub(); h.TokensFile != "" {
		return h.TokensFile
	}
	db := defaultDBPath()
	if v := strings.TrimSpace(os.Getenv("SYRE_DB_PATH")); v != "" {
		db = v
	}
	return filepath.Join(filepath.Dir(db), tokensFileName)
}

// hubTarget is a resolved hub URL and credential.
type hubTarget struct {
	URL   string
	Token string
	// Source says where the credential came from ("flag", "env", "login",
	// "tokens file") for error hints; "" when there is none.
	Source string
}

// resolveHub applies the lookup order documented at the top of this file.
func resolveHub(urlFlag, tokenFlag, tokensFileFlag string) hubTarget {
	creds, _, _ := loadCredentials()
	var t hubTarget
	switch {
	case urlFlag != "":
		t.URL = urlFlag
	case os.Getenv("SYRE_URL") != "":
		t.URL = os.Getenv("SYRE_URL")
	case creds.Current != "":
		t.URL = creds.Current
	default:
		if h := loadLocalHub(); h.URL != "" {
			t.URL = h.URL
		} else if dir, err := configDir(); err == nil && configHubURL(setupHubConfig(dir)) != "" {
			// `syre setup`'s hub, which may not be on the default port (SYR-X3J64).
			t.URL = configHubURL(setupHubConfig(dir))
		} else {
			t.URL = defaultHubURL
		}
	}
	if n, err := normalizeHubURL(t.URL); err == nil {
		t.URL = n
	}
	switch {
	case tokenFlag != "":
		t.Token, t.Source = tokenFlag, "flag"
	case os.Getenv("SYRE_TOKEN") != "":
		t.Token, t.Source = os.Getenv("SYRE_TOKEN"), "env"
	case creds.Hubs[t.URL].Token != "":
		t.Token, t.Source = creds.Hubs[t.URL].Token, "login"
	case isLoopbackURL(t.URL):
		// Only ever sent to this machine: the recovery key never leaves it.
		if saved, err := readTokensFile(localTokensFile(tokensFileFlag)); err == nil && saved.RecoveryKey != "" {
			t.Token, t.Source = saved.RecoveryKey, "tokens file"
		}
	}
	return t
}

// newHubClient returns a REST client for a resolved hub.
func newHubClient(t hubTarget, source audit.Source) *fleetapi.RemoteFleetClient {
	c := fleetapi.NewRemoteFleetClient(t.URL, t.Token)
	c.Source = source
	c.UserAgent = "syre/" + version
	return c
}
