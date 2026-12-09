// Package shellenv captures the user's real shell environment for syred so that
// chat agents (agy via ACP, claude, codex, grok, copilot, muse), auth checks,
// verify commands, and CLI binary discovery see the same PATH and exported
// variables a user's terminal has, even when syred is started by launchd,
// systemd --user, or Windows Task Scheduler.
package shellenv

import (
	"bytes"
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// ProbeEnvVar is set to "1" while syred probes the user's login shell so
	// rc files can skip interactive-only hooks (e.g. tmux auto-attach).
	ProbeEnvVar = "SYRE_ENV_PROBE"

	// DefaultTTL is how long a captured shell environment is reused before
	// re-probing (unless an rc file changes sooner).
	DefaultTTL = 5 * time.Minute

	// ErrorBackoff is how long a failed probe result is cached so a broken rc
	// file does not stall every subsequent session open.
	ErrorBackoff = 1 * time.Minute

	// DefaultTimeout bounds a login-shell probe.
	DefaultTimeout = 5 * time.Second

	// rcCheckEvery is how often the rc files are stat'ed for a change: Environ is
	// called for every agent, check and step, and an rc edit is seen within this.
	rcCheckEvery = time.Second

	startMarker = "__SYRE_SHELLENV_START__"
	endMarker   = "__SYRE_SHELLENV_END__"
)

// Status describes the last shell-environment capture attempt (for logging and
// `syred doctor`).
type Status struct {
	Enabled    bool
	Source     string // e.g. "shell (/bin/zsh -l -i)", "registry", "disabled", "fallback"
	Vars       int
	PATH       string
	CapturedAt time.Time
	Duration   time.Duration
	Err        string
}

// Options configures a Resolver. Zero values select platform defaults.
type Options struct {
	Disabled bool
	TTL      time.Duration
	Timeout  time.Duration
	Probe    func(ctx context.Context) (env map[string]string, source string, err error)
	Base     func() []string
	RCStamp  func() string
	Now      func() time.Time
}

// Resolver captures, caches, and merges the user's shell environment on top of
// the daemon's own process environment.
type Resolver struct {
	mu       sync.Mutex
	disabled bool
	ttl      time.Duration
	timeout  time.Duration
	probe    func(ctx context.Context) (map[string]string, string, error)
	base     func() []string
	rcStamp  func() string
	now      func() time.Time

	hasCache   bool
	cached     map[string]string
	gen        uint64 // bumped when cached is replaced
	lastStamp  string
	stampAt    time.Time // when lastStamp was read
	lastStatus Status
	inFlight   chan struct{}

	// merged is Merge(mergedBase, cached) as of generation mergedGen.
	merged     []string
	mergedBase []string
	mergedGen  uint64
}

// New creates a Resolver with platform defaults for any unset Options fields.
func New(opts Options) *Resolver {
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	probe := opts.Probe
	if probe == nil {
		probe = defaultProbe
	}
	base := opts.Base
	if base == nil {
		base = os.Environ
	}
	rcStamp := opts.RCStamp
	if rcStamp == nil {
		rcStamp = defaultRCStamp
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Resolver{
		disabled: opts.Disabled,
		ttl:      ttl,
		timeout:  timeout,
		probe:    probe,
		base:     base,
		rcStamp:  rcStamp,
		now:      now,
	}
}

var (
	defaultMu sync.RWMutex
	// Under `go test`, keep the process-wide default resolver disabled so tests
	// remain hermetic and fast; tests exercising shellenv construct a Resolver
	// via New(...) or install one with SetDefault(...).
	def = New(Options{Disabled: testing.Testing()})
)

// Default returns the process-wide Resolver used by syred.
func Default() *Resolver {
	defaultMu.RLock()
	r := def
	defaultMu.RUnlock()
	return r
}

// SetDefault replaces the process-wide Resolver (intended for tests) and
// returns a function that restores the previous one.
func SetDefault(r *Resolver) func() {
	defaultMu.Lock()
	prev := def
	def = r
	defaultMu.Unlock()
	return func() {
		defaultMu.Lock()
		def = prev
		defaultMu.Unlock()
	}
}

// Environ returns the merged daemon + user shell environment from Default().
func Environ() []string { return Default().Environ() }

// PATH returns the effective PATH from Default().Environ().
func PATH() string { return Default().PATH() }

// SetDisabled enables or disables shell environment capture on Default().
func SetDisabled(disabled bool) { Default().SetDisabled(disabled) }

// SetDisabled enables or disables shell environment capture on r.
func (r *Resolver) SetDisabled(disabled bool) {
	r.mu.Lock()
	r.disabled = disabled
	if disabled {
		r.lastStatus = Status{Enabled: false, Source: "disabled"}
	}
	r.mu.Unlock()
}

// Environ returns the daemon's base environment overlaid with the cached (or
// freshly captured) user shell environment.
func (r *Resolver) Environ() []string {
	overlay, gen := r.getOverlay(false)
	base := r.base()
	r.mu.Lock()
	hit := r.merged != nil && r.mergedGen == gen && slices.Equal(r.mergedBase, base)
	merged := r.merged
	r.mu.Unlock()
	if !hit {
		merged = Merge(base, overlay)
		r.mu.Lock()
		r.merged, r.mergedBase, r.mergedGen = merged, base, gen
		r.mu.Unlock()
	}
	return slices.Clone(merged) // callers append to it
}

// PATH returns the PATH value from r.Environ().
func (r *Resolver) PATH() string {
	return LookupEnv(r.Environ(), "PATH")
}

// Refresh forces a new shell-environment probe and returns its Status.
func (r *Resolver) Refresh(ctx context.Context) Status {
	r.mu.Lock()
	disabled := r.disabled
	r.mu.Unlock()
	if disabled {
		st := Status{Enabled: false, Source: "disabled", PATH: LookupEnv(r.base(), "PATH")}
		r.mu.Lock()
		r.lastStatus = st
		r.mu.Unlock()
		return st
	}
	return r.runProbe(ctx)
}

// Status returns the most recent capture status, running a capture if none has
// run yet.
func (r *Resolver) Status() Status {
	r.mu.Lock()
	disabled := r.disabled
	has := r.hasCache
	st := r.lastStatus
	r.mu.Unlock()
	if disabled {
		return Status{Enabled: false, Source: "disabled", PATH: LookupEnv(r.base(), "PATH")}
	}
	if has {
		return st
	}
	_, _ = r.getOverlay(false)
	r.mu.Lock()
	st = r.lastStatus
	r.mu.Unlock()
	return st
}

// getOverlay returns the captured overlay and its generation (0: none, as when
// disabled), probing when the cache is stale.
func (r *Resolver) getOverlay(force bool) (map[string]string, uint64) {
	for {
		r.mu.Lock()
		if r.disabled {
			r.mu.Unlock()
			return nil, 0
		}
		stamp := r.lastStamp
		if now := r.now(); !r.hasCache || now.Sub(r.stampAt) >= rcCheckEvery || now.Before(r.stampAt) {
			stamp, r.stampAt = r.rcStamp(), now
		}
		if !force && r.hasCache && stamp == r.lastStamp {
			ttl := r.ttl
			if r.lastStatus.Err != "" && ErrorBackoff < ttl {
				ttl = ErrorBackoff
			}
			if r.now().Sub(r.lastStatus.CapturedAt) < ttl {
				out, gen := r.cached, r.gen
				r.mu.Unlock()
				return out, gen
			}
		}
		if ch := r.inFlight; ch != nil {
			r.mu.Unlock()
			<-ch
			force = false
			continue
		}
		ch := make(chan struct{})
		r.inFlight = ch
		r.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		r.doProbeLockedRelease(ctx, stamp, ch)
		cancel()

		r.mu.Lock()
		out, gen := r.cached, r.gen
		r.mu.Unlock()
		return out, gen
	}
}

func (r *Resolver) runProbe(ctx context.Context) Status {
	for {
		r.mu.Lock()
		if ch := r.inFlight; ch != nil {
			r.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return Status{Enabled: true, Source: "fallback", Err: ctx.Err().Error()}
			}
			continue
		}
		ch := make(chan struct{})
		r.inFlight = ch
		stamp := r.rcStamp()
		r.mu.Unlock()

		pctx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			pctx, cancel = context.WithTimeout(ctx, r.timeout)
		}
		st := r.doProbeLockedRelease(pctx, stamp, ch)
		if cancel != nil {
			cancel()
		}
		return st
	}
}

func (r *Resolver) doProbeLockedRelease(ctx context.Context, stamp string, ch chan struct{}) Status {
	start := r.now()
	env, source, err := r.probe(ctx)
	dur := r.now().Sub(start)

	overlay := filterOverlay(env)
	// Only the probe holding inFlight writes r.cached, so reading it unlocked
	// here is safe. A failed probe keeps the last good environment for the
	// error backoff instead of dropping to the bare daemon environment.
	if err != nil && r.cached != nil {
		overlay = r.cached
	}
	st := Status{
		Enabled:    true,
		Source:     source,
		Vars:       len(overlay),
		CapturedAt: r.now(),
		Duration:   dur,
	}
	if err != nil {
		st.Err = err.Error()
		if st.Source == "" {
			st.Source = "fallback"
		}
	}
	merged := Merge(r.base(), overlay)
	st.PATH = LookupEnv(merged, "PATH")

	r.mu.Lock()
	r.cached = overlay
	r.gen++
	r.lastStamp = stamp
	r.lastStatus = st
	r.hasCache = true
	r.inFlight = nil
	r.mu.Unlock()
	close(ch)
	return st
}

// Merge overlays captured shell variables onto base (os.Environ()), returning a
// sorted KEY=VALUE slice. Ephemeral shell-internal variables are ignored, and
// Syre's own control variables (SYRE_* / SYRED_*) already present in base are
// never overwritten by the overlay.
func Merge(base []string, overlay map[string]string) []string {
	if len(overlay) == 0 {
		out := make([]string, len(base))
		copy(out, base)
		return out
	}
	norm := normKey
	m := make(map[string]string, len(base)+len(overlay))
	origKey := make(map[string]string, len(base)+len(overlay))
	baseProtected := make(map[string]bool)

	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		nk := norm(k)
		m[nk] = v
		origKey[nk] = k
		if isSyreProtected(k) {
			baseProtected[nk] = true
		}
	}

	for k, v := range overlay {
		if k == "" || isEphemeral(k) {
			continue
		}
		nk := norm(k)
		if baseProtected[nk] {
			continue
		}
		m[nk] = v
		if _, exists := origKey[nk]; !exists {
			origKey[nk] = k
		}
	}

	keys := make([]string, 0, len(m))
	for nk := range m {
		keys = append(keys, nk)
	}
	sort.Slice(keys, func(i, j int) bool {
		return origKey[keys[i]] < origKey[keys[j]]
	})
	out := make([]string, 0, len(keys))
	for _, nk := range keys {
		out = append(out, origKey[nk]+"="+m[nk])
	}
	return out
}

// LookupEnv returns the value of key from a KEY=VALUE slice (case-insensitive
// on Windows).
func LookupEnv(env []string, key string) string {
	want := normKey(key)
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && normKey(k) == want {
			return v
		}
	}
	return ""
}

func normKey(k string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(k)
	}
	return k
}

func isSyreProtected(k string) bool {
	u := strings.ToUpper(k)
	return strings.HasPrefix(u, "SYRE_") || strings.HasPrefix(u, "SYRED_")
}

var ephemeralKeys = map[string]bool{
	"PWD":                  true,
	"OLDPWD":               true,
	"SHLVL":                true,
	"_":                    true,
	"PS1":                  true,
	"PS2":                  true,
	"PS3":                  true,
	"PS4":                  true,
	"PROMPT":               true,
	"RPROMPT":              true,
	"PROMPT_COMMAND":       true,
	"LINES":                true,
	"COLUMNS":              true,
	"TTY":                  true,
	"SSH_TTY":              true,
	"TERM":                 true,
	"TERM_PROGRAM":         true,
	"TERM_PROGRAM_VERSION": true,
	"TERM_SESSION_ID":      true,
	"COLORTERM":            true,
	ProbeEnvVar:            true,
}

func isEphemeral(k string) bool {
	if k == "" || strings.HasPrefix(k, "=") {
		return true
	}
	return ephemeralKeys[strings.ToUpper(k)]
}

func filterOverlay(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if isEphemeral(k) {
			continue
		}
		out[k] = v
	}
	return out
}

// ParseSentinelEnv extracts KEY=VALUE pairs printed between startMark and
// endMark. It supports NUL-delimited (`env -0`) output and falls back to
// newline-delimited (`env`) output when NUL bytes are absent.
func ParseSentinelEnv(out []byte, startMark, endMark string) (map[string]string, error) {
	sm := []byte(startMark)
	em := []byte(endMark)
	i := bytes.Index(out, sm)
	if i < 0 {
		return nil, errors.New("shellenv: start marker not found in shell output")
	}
	rest := out[i+len(sm):]
	j := bytes.LastIndex(rest, em)
	if j < 0 {
		return nil, errors.New("shellenv: end marker not found in shell output")
	}
	payload := rest[:j]
	if len(payload) == 0 {
		return map[string]string{}, nil
	}
	if bytes.IndexByte(payload, 0) >= 0 {
		return parseNullEnv(payload), nil
	}
	return parseLineEnv(string(payload)), nil
}

func parseNullEnv(payload []byte) map[string]string {
	res := make(map[string]string)
	for _, entry := range bytes.Split(payload, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		k, v, ok := strings.Cut(string(entry), "=")
		if !ok || !isValidEnvKey(k) || isEphemeral(k) {
			continue
		}
		res[k] = v
	}
	return res
}

func parseLineEnv(payload string) map[string]string {
	payload = strings.TrimSuffix(strings.TrimSuffix(payload, "\n"), "\r")
	res := make(map[string]string)
	var lastKey string
	for _, rawLine := range strings.Split(payload, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if k, v, ok := strings.Cut(line, "="); ok && isValidEnvKey(k) {
			lastKey = k
			if !isEphemeral(k) {
				res[k] = v
			}
			continue
		}
		if lastKey != "" && !isEphemeral(lastKey) {
			res[lastKey] = res[lastKey] + "\n" + line
		}
	}
	return res
}

func isValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}
