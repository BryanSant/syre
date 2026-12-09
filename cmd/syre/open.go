package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/spf13/cobra"
)

// syre open (SYR-1TDWB): the one action a desktop launcher runs. It starts the hub if it
// isn't running, makes sure this machine's syred is up, and opens the UI already signed
// in, with nothing to copy or type. Run again while everything is up, it only opens the
// UI (about a second). Its own log goes to <home>/logs/open.log, since a launcher
// shows no terminal.

const (
	hubStartTimeout = 30 * time.Second
	healthTimeout   = time.Second
	// defaultOpenListen is where a hub listens without a listen_addr in hub.toml
	// (config.DefaultListenAddr): loopback, so nothing on the LAN sees a hub nobody
	// configured.
	defaultOpenListen = config.DefaultListenAddr
)

// openURL opens a link with the desktop's default handler (tests replace it). With an
// installed Syre PWA, the web manifest's launch handler brings that window forward.
var openURL = func(link string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = executil.CommandNoConsole("open", link)
	case "windows":
		cmd = executil.CommandNoConsole("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		cmd = executil.CommandNoConsole("xdg-open", link)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// startHubProcess runs `syre <args>` detached in dir, logging to logFile (tests replace
// it).
var startHubProcess = func(dir string, args []string, logFile string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := executil.Command(self, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = logf, logf
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

type openOptions struct {
	noBrowser bool
	// json prints {"url","origin"} for the desktop app (SYR-MAZXQ), and logs only to
	// open.log.
	json bool
	// browser opens the default browser even when the desktop app is installed.
	browser bool
	// fallback opens a Chromium-family browser's app window (--app), else the default
	// browser: the desktop app's last resort when its web view can't start.
	fallback bool
	// path is a deep link to open (/updates, /settings, /fleet/<sid>; SYR-4X3J3): the
	// tray's menu items.
	path string
}

func newOpenCmd() *cobra.Command {
	var o openOptions
	cmd := &cobra.Command{
		Use:   "open",
		Short: "Start Syre if needed and open it, already signed in",
		Long: "Start the hub on this machine if it isn't running, make sure this machine's syred\n" +
			"is up, and open Syre in the Syre app (or, without it, the default browser), signed in.\n" +
			"Nothing to copy: the browser gets a single-use sign-in link that only works on\n" +
			"this machine and expires in a minute. Run it again to bring Syre back up front.\n\n" +
			"After `syre stop` stopped the hub's logon service, syre open starts that service\n" +
			"again. Without a hub.toml, a hub on port 8420 that does not accept this home's\n" +
			"recovery key (another user's) is left alone: this home's hub gets the next free\n" +
			"port, recorded in hub.toml.\n\n" +
			"A syre:// URL as the one argument (Linux desktops pass the link they open) is\n" +
			"ignored: syre open does the same thing whatever the link says.",
		Args: openArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runOpen(cmd.Context(), cmd.OutOrStdout(), o)
		},
	}
	cmd.Flags().BoolVar(&o.noBrowser, "no-browser", false, "Print the sign-in link instead of opening it")
	cmd.Flags().BoolVar(&o.browser, "browser", false, "Open the default browser, even with the Syre app installed")
	cmd.Flags().BoolVar(&o.json, "json", false, "Print the sign-in link and the hub's origin as JSON (the Syre app runs this)")
	cmd.Flags().BoolVar(&o.fallback, "fallback", false, "Open a Chromium-family app window, else the default browser")
	cmd.Flags().StringVar(&o.path, "path", "", "Open Syre on this page: /updates, /settings or /fleet/<machine>")
	_ = cmd.Flags().MarkHidden("json")
	_ = cmd.Flags().MarkHidden("fallback")
	return cmd
}

// openArgs accepts no argument or one syre: URL, which the desktop's scheme handler
// passes (SYR-RAA5X). The URL is never read beyond its scheme: a link cannot change what
// syre open does.
func openArgs(_ *cobra.Command, args []string) error {
	switch {
	case len(args) == 0:
		return nil
	case len(args) == 1 && strings.HasPrefix(strings.ToLower(args[0]), setup.URLScheme+":"):
		return nil
	}
	return fmt.Errorf("syre open takes no arguments (got %q)", strings.Join(args, " "))
}

func runOpen(ctx context.Context, out io.Writer, o openOptions) error {
	if o.path != "" && desktop.DeepLink(o.path) == "" {
		return fmt.Errorf("--path %q: Syre opens /updates, /settings or /fleet/<machine>", o.path)
	}
	dir, err := configDir()
	if err != nil {
		return err
	}
	logs := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		return err
	}
	logw := out
	if o.json {
		// stdout is the link alone: the app reads it.
		logw = io.Discard
	}
	if f, err := os.OpenFile(filepath.Join(logs, "open.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		defer f.Close()
		if o.json {
			logw = f
		} else {
			logw = io.MultiWriter(out, f)
		}
	}
	r := &openRun{out: out, o: o, dir: dir, logs: logs, logw: logw}

	if err := r.locateHub(ctx); err != nil {
		return err
	}
	if !hubHealthy(ctx, r.hubURL) {
		if err := r.startHub(ctx); err != nil {
			return err
		}
	}

	client := newHubClient(resolveHub(r.hubURL, "", ""), audit.SourceCLI)
	if note := ensureLocalMachine(ctx, client); note != "" {
		r.logf("%s", note)
	}
	if r.openApp() {
		return nil
	}
	return r.signIn(ctx, client)
}

// openRun is one syre open: its options, the Syre home and its logs directory, where it
// logs, and the hub's config and URL as it finds them.
type openRun struct {
	out       io.Writer
	o         openOptions
	dir, logs string
	logw      io.Writer
	hubConfig string
	hubURL    string
}

// logf logs a time-stamped line.
func (r *openRun) logf(format string, args ...any) {
	fmt.Fprintf(r.logw, "%s "+format+"\n", append([]any{time.Now().Format(time.RFC3339)}, args...)...)
}

// locateHub finds the hub's config and URL, moving this home's hub to a free port when
// another user's hub holds its own.
func (r *openRun) locateHub(ctx context.Context) error {
	dir := r.dir
	// The hub's config, <home>/hub.toml, says where it listens (another user's hub may
	// hold the default port: SYR-X3J64); without one it listens on the default.
	r.hubConfig = setupHubConfig(dir)
	if _, err := os.Stat(r.hubConfig); err != nil {
		r.hubConfig = ""
	}
	r.hubURL = setupHubURL(r.hubConfig)
	if r.hubConfig == "" {
		// No hub config: the default port, or where this home's hub last ran, may be
		// held by another user's hub, which this user cannot sign in to (SYR-264ZE). Use
		// setup's rule: that hub is this user's only if it accepts their recovery key;
		// otherwise this user's hub moves to a free port, kept in hub.toml.
		moved, err := ensureOwnHubPort(ctx, dir, r.hubURL)
		if err != nil {
			return err
		}
		if moved.URL != "" {
			r.logf("%s; this home's hub listens on %s instead, recorded in %s", moved.Why, moved.URL, setupHubConfig(dir))
			r.hubConfig, r.hubURL = setupHubConfig(dir), moved.URL
		}
	}
	return nil
}

// startHub starts the hub (its stopped logon service again, else a detached syre serve)
// and waits for it to come up.
func (r *openRun) startHub(ctx context.Context) error {
	dir, logs := r.dir, r.logs
	// The hub keeps its data in the Syre home, whatever the caller's cwd (SYR-M11SV: a
	// launch from a test's temp dir, or a stale local-hub.json, put the user's hub
	// and its database there), and runs in the user's home directory: never the
	// caller's cwd, and never the Syre home, which a working directory there would
	// keep `syre uninstall --purge` from removing on Windows. A plain `syre serve`
	// reads <home>/hub.toml, exactly as the logon service does, and without one
	// listens on loopback only.
	data, err := hubDataDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	// A hub started from here on that refuses its database says why (noteHubRefusal).
	since := time.Now()
	// `syre stop` stopped the hub's logon service: start that again rather than a
	// second hub beside it.
	started, err := restartStoppedHub(ctx, dir, r.logw)
	if err != nil {
		r.logf("%v; starting the hub directly", err)
	}
	if len(started) > 0 {
		for _, s := range started {
			r.logf("starting the hub's %s again (syre stop had stopped it)", s)
		}
	} else {
		args := []string{"serve"}
		r.logf("starting the hub on %s (log: %s)", data, filepath.Join(logs, "hub.log"))
		if configHubURL(r.hubConfig) == "" {
			r.logf("no listen_addr in %s, so the hub listens on %s, this machine only. "+
				"For LAN access, run syre setup --lan, or set listen_addr (for example \":8420\") there",
				setupHubConfig(dir), defaultOpenListen)
		}
		if err := startHubProcess(syrehome.StartDir(), args, filepath.Join(logs, "hub.log")); err != nil {
			return fmt.Errorf("start the hub: %w", err)
		}
	}
	return r.awaitHub(ctx, since)
}

// awaitHub waits for the hub started at since to answer healthy, failing when it refuses
// to start or does not come up in time.
func (r *openRun) awaitHub(ctx context.Context, since time.Time) error {
	deadline := time.Now().Add(hubStartTimeout)
	for {
		r.hubURL = setupHubURL(r.hubConfig)
		if hubHealthy(ctx, r.hubURL) {
			return nil
		}
		if why := hubRefusal(r.dir, since); why != "" {
			// A launcher shows no terminal: open.log keeps the reason too.
			r.logf("the hub refused to start: %s", why)
			return fmt.Errorf("the hub refused to start: %s", why)
		}
		if time.Now().After(deadline) {
			if why := hubRefusal(r.dir, time.Time{}); why != "" {
				return fmt.Errorf("the hub didn't come up within %s; it last refused to start: %s", hubStartTimeout, why)
			}
			return fmt.Errorf("the hub didn't come up within %s: see %s", hubStartTimeout, filepath.Join(r.logs, "hub.log"))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// openApp starts the Syre app, or brings it forward, when this open is for it; done is
// true when the app opened.
func (r *openRun) openApp() (done bool) {
	o := r.o
	// The Syre app (SYR-MAZXQ) signs its own window in: start it, or bring it forward.
	// The app's own `syre open --json` carries desktop.EnvApp, so it never loops back.
	if !o.json && !o.noBrowser && !o.browser && !o.fallback && os.Getenv(desktop.EnvApp) == "" {
		if o.path != "" {
			// The running app takes it when it shows its window; a starting one when it
			// signs in (below, with --json).
			_ = desktop.WriteOpenPath(r.dir, o.path)
		}
		if started, err := startDesktopApp(r.dir, o.path); started {
			r.logf("opening the Syre app")
			return true
		} else if err != nil {
			r.logf("the Syre app did not start (%v); opening the browser", err)
		}
	}
	return false
}

// signIn makes a single-use sign-in link and hands it on: as JSON to the app, printed,
// in a fallback app window, or opened in the default browser.
func (r *openRun) signIn(ctx context.Context, client *fleetapi.RemoteFleetClient) error {
	o, out, hubURL := r.o, r.out, r.hubURL
	var pc controller.PairingCode
	if err := client.DoJSON(ctx, http.MethodPost, "/api/pairing-codes", map[string]any{"launcher": true}, &pc); err != nil {
		return friendlyAPIError(fmt.Errorf("sign-in link: %w", err))
	}
	link := pc.URL
	if o.json {
		// A deep link left for the app (the tray started it): it opens once signed in.
		link = desktop.WithNext(link, desktop.TakeOpenPath(r.dir))
	} else {
		link = desktop.WithNext(link, o.path)
	}
	pc.URL = link
	if o.json {
		b, err := json.Marshal(desktop.Link{URL: pc.URL, Origin: desktop.OriginOf(pc.URL)})
		if err != nil {
			return err
		}
		r.logf("signing the Syre app in at %s", hubURL)
		fmt.Fprintln(out, string(b))
		return nil
	}
	if o.noBrowser {
		fmt.Fprintln(out, pc.URL)
		return nil
	}
	if o.fallback {
		how, err := desktop.Fallback(ctx, pc.URL)
		if err != nil {
			return fmt.Errorf("open the browser: %w (sign in at %s within a minute)", err, pc.URL)
		}
		r.logf("opening Syre at %s in %s", hubURL, how)
		return nil
	}
	r.logf("opening Syre at %s", hubURL)
	if err := openURL(pc.URL); err != nil {
		return fmt.Errorf("open the browser: %w (sign in at %s within a minute)", err, pc.URL)
	}
	return nil
}

// openPorts tells who holds a port, for `syre open` in the home dir (tests replace it).
var openPorts = func(dir string) setup.Ports {
	return systemPorts{tokensFiles: hubTokensFiles(setup.Layout{HubDir: dir, ConfigDir: dir})}
}

// movedHub is where `syre open` put this home's hub, and why ("" URL: not moved).
type movedHub struct{ URL, Why string }

// urlPort is the port of an http://host:port hub URL, or 0 when it names none.
func urlPort(hubURL string) int {
	_, ps, err := net.SplitHostPort(strings.TrimPrefix(hubURL, "http://"))
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(ps)
	if err != nil {
		return 0
	}
	return port
}

// ensureOwnHubPort applies setup's port rule (setup.ChooseHubPort) when the home has no
// hub config: a port held by a hub that does not accept this user's recovery key, or by
// another program, is not this user's hub, so it picks the first free port from the
// default and writes it to <home>/hub.toml as listen_addr, where `syre serve`, the CLI
// and later runs find it. A free port, or this user's own hub, changes nothing.
func ensureOwnHubPort(ctx context.Context, dir, hubURL string) (movedHub, error) {
	port := urlPort(hubURL)
	if port <= 0 {
		return movedHub{}, nil
	}
	ports := openPorts(dir)
	h := ports.Holder(ctx, port)
	if h == setup.PortFree || h == setup.PortOwnHub {
		return movedHub{}, nil
	}
	path := setupHubConfig(dir)
	p, err := setup.ChooseHubPort(ctx, ports.Holder, path, false)
	if err != nil {
		return movedHub{}, err
	}
	if p.Pinned || p.Port == port {
		return movedHub{}, nil
	}
	content := "# Syre hub config written by `syre open`; edit freely. `syre setup` keeps it.\n" +
		"# The hub's address: port " + strconv.Itoa(port) + " was held by " + h.String() + " when `syre open` first\n" +
		"# ran, so this home's hub got the next free port. The CLI and `syre open` read it here.\n" +
		"# 127.0.0.1 is this machine only: use \":<port>\" for the LAN.\n" +
		"listen_addr = \"" + p.ListenAddr + "\"\n"
	if _, err := os.Stat(path); err == nil {
		err = setup.PinHubPort(path, p.ListenAddr)
		if err != nil {
			return movedHub{}, err
		}
	} else if !os.IsNotExist(err) {
		return movedHub{}, err
	} else if err := install.WriteSecretFile(path, []byte(content)); err != nil {
		return movedHub{}, err
	}
	why := fmt.Sprintf("%s is %s", hubURL, h)
	if h == setup.PortOtherHub {
		why += " (a hub that does not accept this home's recovery key: another user's)"
	}
	return movedHub{URL: p.URL(), Why: why}, nil
}

// hubHealthy reports whether a hub answers at hubURL.
// hubHealthy reports whether a hub answers at hubURL (tests replace it).
var hubHealthy = probeHubHealthy

func probeHubHealthy(ctx context.Context, hubURL string) bool {
	hctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, hubURL+"/api/health", nil)
	if err != nil {
		return false
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = res.Body.Close()
	return res.StatusCode == http.StatusOK
}

// ensureLocalMachine starts this machine's syred through the hub when it should run and
// doesn't: the hub has no machine yet (first run), or this machine is one the hub
// launches locally and it is offline. A machine the user removed, or a fleet without
// this machine, is left alone. It returns a note for the log ("" when nothing to say).
func ensureLocalMachine(ctx context.Context, c *fleetapi.RemoteFleetClient) string {
	fleet, err := c.FleetStatus(ctx)
	if err != nil {
		return "could not read the fleet: " + err.Error()
	}
	start := len(fleet.Workers) == 0
	for _, w := range fleet.Workers {
		if w.Launch == "local" {
			start = w.Status != store.WorkerOnline
			break
		}
	}
	if !start {
		return ""
	}
	if err := c.DoJSON(ctx, http.MethodPost, "/api/workers/local", struct{}{}, nil); err != nil {
		var apiErr *fleetapi.APIError
		if errors.As(err, &apiErr) && apiErr.Message != "" {
			return "this machine's syred was not started: " + apiErr.Message
		}
		return "this machine's syred was not started: " + err.Error()
	}
	return "starting this machine's syred"
}
