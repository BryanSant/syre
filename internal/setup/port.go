package setup

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/install"
	"github.com/pelletier/go-toml/v2"
)

// The hub's port (SYR-X3J64). Every user who runs setup on a machine gets their own
// hub, and only one of them can have the default port. Setup picks the port once and
// pins it in hub.toml (listen_addr), which the logon service runs with and `syre open`
// and the CLI read, so a second user's hub moves aside instead of failing to bind.
//
// The rule: 8420 when it is free or this user's own hub already holds it (a previous
// setup or `syre open`); otherwise the first free port above it (8421, 8422, ...). A
// per-uid offset was considered and not chosen: Windows has no numeric uid, an offset
// can land on another program's port anyway, and counting up from 8420 keeps the
// first user on the documented default. Once in hub.toml the port never changes on a
// re-run; a pinned port another program took meanwhile is a warning, since moving a
// hub breaks phones and links that know its URL.

// DefaultHubPort is the hub's default port (config.DefaultPort).
const DefaultHubPort = 8420

// hubPortTries is how many ports from DefaultHubPort setup tries.
const hubPortTries = 100

// PortHolder is what listens on a TCP port of this machine.
type PortHolder int

const (
	// PortFree: nothing listens; the hub can bind it.
	PortFree PortHolder = iota
	// PortOwnHub: this user's hub (it accepts this user's recovery key).
	PortOwnHub
	// PortOtherHub: a Syre hub this user cannot sign in to: another user's, or one run
	// by hand with its data elsewhere (setup cannot tell them apart and moves aside
	// from both).
	PortOtherHub
	// PortOther: some other program.
	PortOther
)

func (h PortHolder) String() string {
	switch h {
	case PortFree:
		return "free"
	case PortOwnHub:
		return "your hub"
	case PortOtherHub:
		return "another Syre hub"
	}
	return "another program"
}

// Ports finds out who holds a port on this machine.
type Ports interface {
	Holder(ctx context.Context, port int) PortHolder
}

// HubPort is the port setup gives the hub.
type HubPort struct {
	Port int
	// Pinned: hub.toml already has a listen_addr (setup keeps it).
	Pinned bool
	// ListenAddr is hub.toml's listen_addr, or the one setup writes: "127.0.0.1:<port>",
	// this machine only like the hub's default, or ":<port>" with --lan.
	ListenAddr string
	// Holder is who listens on Port now.
	Holder PortHolder
	// Note says why the port is not the default ("" when it is).
	Note string
}

// URL is where a CLI on this machine reaches the hub.
func (p HubPort) URL() string {
	host, _, err := net.SplitHostPort(p.ListenAddr)
	if ip := net.ParseIP(host); err != nil || host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(p.Port))
}

// Conflict reports a pinned port that something other than this user's hub holds.
func (p HubPort) Conflict() bool { return p.Holder == PortOtherHub || p.Holder == PortOther }

func (p HubPort) describe() string {
	d := p.URL()
	if p.Note != "" {
		d += "; " + p.Note
	}
	if p.Pinned && p.Conflict() {
		d += fmt.Sprintf("; port %d is held by %s: change listen_addr in hub.toml", p.Port, p.Holder)
	}
	return d
}

// hubPort returns the port, deciding it on first use in a run.
func (s *Setup) hubPort(ctx context.Context) (HubPort, error) {
	if s.port != nil {
		return *s.port, nil
	}
	p, err := s.choosePort(ctx)
	if err != nil {
		return p, err
	}
	s.port = &p
	return p, nil
}

func (s *Setup) holder(ctx context.Context, port int) PortHolder {
	if s.Ports == nil {
		return PortFree
	}
	return s.Ports.Holder(ctx, port)
}

// choosePort applies the rule at the top of this file.
func (s *Setup) choosePort(ctx context.Context) (HubPort, error) {
	return ChooseHubPort(ctx, s.holder, s.Layout.ExistingHubConfigPath(), s.Opts.LAN)
}

// ChooseHubPort applies the rule at the top of this file to the hub config at
// hubConfig: setup uses it, and so does `syre open` without a hub config (SYR-264ZE),
// so a first `syre open` on a shared machine never adopts another user's hub. holder
// says who listens on a port; lan picks ":<port>" over "127.0.0.1:<port>".
func ChooseHubPort(ctx context.Context, holder func(context.Context, int) PortHolder, hubConfig string, lan bool) (HubPort, error) {
	if addr, ok := configListenAddr(hubConfig); ok {
		_, ps, err := net.SplitHostPort(addr)
		port, perr := strconv.Atoi(ps)
		if err != nil || perr != nil || port <= 0 || port > 65535 {
			return HubPort{}, fmt.Errorf("%s: listen_addr %q has no valid port", hubConfig, addr)
		}
		return HubPort{Port: port, Pinned: true, ListenAddr: addr, Holder: holder(ctx, port)}, nil
	}
	first := holder(ctx, DefaultHubPort)
	if first == PortFree || first == PortOwnHub {
		return HubPort{Port: DefaultHubPort, ListenAddr: listenAddrFor(DefaultHubPort, lan), Holder: first}, nil
	}
	for port := DefaultHubPort + 1; port < DefaultHubPort+hubPortTries; port++ {
		if h := holder(ctx, port); h == PortFree {
			return HubPort{
				Port: port, ListenAddr: listenAddrFor(port, lan), Holder: h,
				Note: fmt.Sprintf("%d is used by %s", DefaultHubPort, first),
			}, nil
		}
	}
	return HubPort{}, fmt.Errorf("no free port for the hub in %d-%d (%d is used by %s); set listen_addr in %s",
		DefaultHubPort, DefaultHubPort+hubPortTries-1, DefaultHubPort, first, hubConfig)
}

// listenAddrFor is the listen address setup writes for port: loopback, or all
// interfaces with --lan.
func listenAddrFor(port int, lan bool) string {
	if lan {
		return ":" + strconv.Itoa(port)
	}
	return "127.0.0.1:" + strconv.Itoa(port)
}

// configListenAddr reads listen_addr from a hub config (false when the file or the key
// is missing).
func configListenAddr(path string) (string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var c struct {
		ListenAddr string `yaml:"listen_addr" toml:"listen_addr"`
	}
	if config.Decode(path, raw, &c) != nil || strings.TrimSpace(c.ListenAddr) == "" {
		return "", false
	}
	return strings.TrimSpace(c.ListenAddr), true
}

func portLines(addr string) string {
	return "# The hub's port, chosen by `syre setup`; the CLI and `syre open` read it here.\n" +
		"listen_addr = " + tomlQuote(addr) + "\n"
}

// configSyredHome reads syred_home from a hub config ("" when the file or the key is
// missing).
func configSyredHome(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var c struct {
		SyredHome string `yaml:"syred_home" toml:"syred_home"`
	}
	if config.Decode(path, raw, &c) != nil {
		return ""
	}
	return strings.TrimSpace(c.SyredHome)
}

// syredHomeLines record the home of the syred setup installs, so the hub service
// manages that one (SYR-9CXHJ: a hub never passes its own home to syred).
func syredHomeLines(home string) string {
	return "# The Syre home of this machine's syred, which `syre setup` installed with the\n" +
		"# hub's home. Without it the hub would manage the syred in ~/.syre.\n" +
		"syred_home = " + tomlQuote(home) + "\n"
}

// updateHubConfig adds root keys ahead of any TOML tables. A legacy source
// is converted into a separate TOML file, leaving the old file available to services.
func updateHubConfig(source, path, lines string) error {
	raw, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if source != path {
		var values map[string]any
		if err := config.Decode(source, raw, &values); err != nil {
			return err
		}
		raw, err = toml.Marshal(values)
		if err != nil {
			return err
		}
	}
	raw = append([]byte(lines), raw...)
	var values map[string]any
	if err := toml.Unmarshal(raw, &values); err != nil {
		return err
	}
	return install.WriteSecretFile(path, raw)
}

// PinHubPort updates an existing config without losing other settings, or migrates
// a legacy config to the preferred path as part of the update.
func PinHubPort(source, path, addr string) error {
	return updateHubConfig(source, path, portLines(addr))
}

// SetHubListenAddr sets or replaces the top-level listen_addr key in hub.toml (creating
// the file if it does not exist), preserving existing comments and other keys.
func SetHubListenAddr(path, addr string) error {
	line := "listen_addr = " + tomlQuote(addr)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		content := "# Syre hub config; edit freely.\n" + line + "\n"
		return install.WriteSecretFile(path, []byte(content))
	}
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	replaced := false
	inSection := false
	for i, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, "[[") {
			inSection = true
		}
		if !inSection && !strings.HasPrefix(trimmed, "#") {
			if key, _, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(key) == "listen_addr" {
				lines[i] = line
				replaced = true
				break
			}
		}
	}
	var updated []byte
	if replaced {
		updated = []byte(strings.Join(lines, "\n"))
	} else {
		updated = append([]byte(line+"\n"), raw...)
	}
	var values map[string]any
	if err := toml.Unmarshal(updated, &values); err != nil {
		return fmt.Errorf("validate hub config: %w", err)
	}
	return install.WriteSecretFile(path, updated)
}
