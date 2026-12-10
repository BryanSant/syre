package chat

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// MockAgent is the agent name of the in-process mock engine (--enable-mock-driver).
const MockAgent = "mock"

// agentInfo describes one agent CLI.
type agentInfo struct {
	Agent  string // driver name (account Agent)
	Binary string // executable name
	Label  string // the CLI's name
	// ConfigEnv are the variables that select the CLI's state directory.
	ConfigEnv []string
	// TokenEnv is the variable a token-based login is passed in ("" = none).
	TokenEnv string
	// KeychainBound means a login with no token lives in a global OS keychain item on
	// macOS (keychain_backoff.go).
	KeychainBound bool
	// LoginEntries maps declarative login flow "launch" names to CLI arguments passed
	// after the agent binary (and ArgsPrefix). Flows name an entry here and never
	// choose the executable or arbitrary flags.
	LoginEntries map[string][]string
}

// knownAgents lists the agent CLIs Syre runs subscriptions on.
var knownAgents = []agentInfo{
	{Agent: "claude", Binary: "claude", Label: "Claude",
		ConfigEnv: []string{"CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR"}, TokenEnv: "CLAUDE_CODE_OAUTH_TOKEN",
		LoginEntries: map[string][]string{
			"login":    {"auth", "login", "--claudeai"},
			"claudeai": {"auth", "login", "--claudeai"},
		}},
	{Agent: "codex", Binary: "codex", Label: "Codex", ConfigEnv: []string{"CODEX_HOME"},
		LoginEntries: map[string][]string{
			"login":       {"login", "--device-auth"},
			"device_auth": {"login", "--device-auth"},
		}},
	{Agent: "grok", Binary: "grok", Label: "Grok", ConfigEnv: []string{"GROK_HOME"},
		LoginEntries: map[string][]string{
			"login":       {"login"},
			"device_auth": {"login", "--device-auth"},
		}},
	{Agent: "agy", Binary: "agy", Label: "Antigravity", TokenEnv: "GEMINI_API_KEY", KeychainBound: true,
		LoginEntries: map[string][]string{
			"login":       {"acp", "--login"},
			"acp_login":   {"acp", "--login"},
			"interactive": {},
		}},
	{Agent: "copilot", Binary: "copilot", Label: "Copilot", ConfigEnv: []string{"COPILOT_HOME", "GH_CONFIG_DIR"},
		TokenEnv: "COPILOT_GITHUB_TOKEN", KeychainBound: true,
		LoginEntries: map[string][]string{
			"login":       {"login", "--device-code"},
			"device_code": {"login", "--device-code"},
		}},
	// muse keeps its login in one file (MUSE_AUTH_PATH); META_API_KEY overrides it.
	{Agent: "muse", Binary: "muse", Label: "Muse", ConfigEnv: []string{"MUSE_AUTH_PATH"},
		TokenEnv: "META_API_KEY", KeychainBound: true,
		LoginEntries: map[string][]string{"login": {"login"}}},
	// opencode is multi-provider / BYOK (XDG config + data dirs).
	{Agent: "opencode", Binary: "opencode", Label: "OpenCode", ConfigEnv: []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME"},
		TokenEnv:     "OPENROUTER_API_KEY",
		LoginEntries: map[string][]string{"login": {"auth", "login"}}},
	// kiro-cli isolates its state in KIRO_HOME; KIRO_API_KEY overrides interactive login.
	{Agent: "kiro", Binary: "kiro-cli", Label: "Kiro", ConfigEnv: []string{"KIRO_HOME"},
		TokenEnv:     "KIRO_API_KEY",
		LoginEntries: map[string][]string{"login": {"login"}}},
	// pi isolates its agent config/auth in PI_CODING_AGENT_DIR (BYOK / multi-provider).
	{Agent: "pi", Binary: "pi", Label: "Pi", ConfigEnv: []string{"PI_CODING_AGENT_DIR"},
		TokenEnv:     "OPENAI_API_KEY",
		LoginEntries: map[string][]string{"login": {"auth", "login"}}},
}

// LoginCommandArgs returns the fixed CLI arguments for an agent's named login entry
// (e.g. "login"). Returning ok=false means the agent or entry is not in Syre's table.
func LoginCommandArgs(agent, launch string) ([]string, bool) {
	info, ok := lookupAgent(agent)
	if !ok {
		return nil, false
	}
	args, ok := info.LoginEntries[launch]
	if !ok {
		return nil, false
	}
	out := make([]string, len(args))
	copy(out, args)
	return out, true
}

func lookupAgent(agent string) (agentInfo, bool) {
	for _, a := range knownAgents {
		if a.Agent == agent {
			return a, true
		}
	}
	return agentInfo{}, false
}

// KnownAgents returns the driver names of the agent CLIs Syre runs.
func KnownAgents() []string {
	out := make([]string, 0, len(knownAgents))
	for _, a := range knownAgents {
		out = append(out, a.Agent)
	}
	return out
}

// ErrAccountNotFound is returned by Resolve for a subscription this worker doesn't keep.
var ErrAccountNotFound = errors.New("agent account not found")

// AccountEntry is a subscription this worker keeps (protocol.CredentialKeep): Env is its
// probe slot's environment and holds secrets; it must never be sent to the hub.
type AccountEntry struct {
	Account
	// Problem explains why the subscription can't be probed here (its CLI is not
	// installed, its slot could not be written). Resolve fails while it is set.
	Problem string

	slotDir string
	sig     string
	cleanup func()
}

// AccountOptions configures the registry. Zero values use the real environment.
type AccountOptions struct {
	// SlotRoot holds one probe slot per kept subscription; it is emptied at start, so a
	// crashed syred leaves no credentials behind. Empty: a fresh temporary directory.
	SlotRoot string
	// LookPath finds an agent binary (default drivers.FindBinary).
	LookPath func(name string) (string, bool)
	Logger   *slog.Logger
}

// AccountRegistry holds the subscriptions this worker keeps: the hub hands them over
// with a probe lease, and the registry writes each into its own slot directory under
// SlotRoot for the capabilities prober to read its login, usage and models with. Runs
// don't use these slots: every chat and task gets its own lease and slot.
type AccountRegistry struct {
	opts AccountOptions
	log  *slog.Logger

	mu       sync.RWMutex
	accounts []AccountEntry
}

// NewAccountRegistry creates an empty registry and wipes SlotRoot.
func NewAccountRegistry(opts AccountOptions) *AccountRegistry {
	if opts.LookPath == nil {
		opts.LookPath = drivers.FindBinary
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.SlotRoot != "" {
		_ = os.RemoveAll(opts.SlotRoot)
	} else if dir, err := scratch.MkdirTemp("syre-keep-"); err == nil {
		opts.SlotRoot = dir
	}
	return &AccountRegistry{opts: opts, log: opts.Logger}
}

var slotNameRe = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// leaseSig identifies a lease's content, so an unchanged subscription keeps its slot.
func leaseSig(l protocol.CredentialLease) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", l.SubscriptionID, l.SubscriptionName, l.Provider)
	files := make([]string, 0, len(l.Files))
	for k := range l.Files {
		files = append(files, k)
	}
	sort.Strings(files)
	for _, k := range files {
		fmt.Fprintf(h, "f%s\x00%x\x00", k, sha256.Sum256(l.Files[k]))
	}
	env := make([]string, 0, len(l.EnvVars))
	for k := range l.EnvVars {
		env = append(env, k)
	}
	sort.Strings(env)
	for _, k := range env {
		fmt.Fprintf(h, "e%s\x00%s\x00", k, l.EnvVars[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Keep replaces the set of kept subscriptions. A subscription no longer kept has its
// slot wiped; a new or changed one is written now. It reports whether the set changed.
func (r *AccountRegistry) Keep(leases []protocol.CredentialLease) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := map[string]AccountEntry{}
	for _, e := range r.accounts {
		old[e.ID] = e
	}
	changed := false
	seen := map[string]bool{}
	out := make([]AccountEntry, 0, len(leases))
	for _, l := range leases {
		if l.SubscriptionID == "" || seen[l.SubscriptionID] {
			continue
		}
		seen[l.SubscriptionID] = true
		sig := leaseSig(l)
		if e, ok := old[l.SubscriptionID]; ok && e.sig == sig {
			delete(old, l.SubscriptionID)
			out = append(out, e)
			continue
		}
		changed = true
		if e, ok := old[l.SubscriptionID]; ok {
			e.wipe()
			delete(old, l.SubscriptionID)
		}
		out = append(out, r.materialize(l, sig))
	}
	for _, e := range old {
		changed = true
		e.wipe()
	}
	sortAccounts(out)
	r.accounts = out
	return changed
}

// materialize writes one lease into its probe slot.
func (r *AccountRegistry) materialize(l protocol.CredentialLease, sig string) AccountEntry {
	e := AccountEntry{
		Account: Account{ID: l.SubscriptionID, Agent: l.Provider, Label: l.SubscriptionName},
		sig:     sig,
	}
	if l.Provider != MockAgent {
		info, ok := lookupAgent(l.Provider)
		if !ok {
			e.Problem = "Syre does not run " + l.Provider
			return e
		}
		bin, ok := r.opts.LookPath(info.Binary)
		if !ok {
			e.Problem = info.Binary + " is not installed on this worker"
			return e
		}
		e.Binary = bin
	}
	prov, ok := providers.Get(l.Provider)
	if !ok {
		e.Problem = "no credential provider for " + l.Provider
		return e
	}
	e.slotDir = filepath.Join(r.opts.SlotRoot, slotNameRe.ReplaceAllString(l.SubscriptionID, "_"))
	if err := os.MkdirAll(e.slotDir, 0o700); err != nil {
		e.Problem = "write probe slot: " + err.Error()
		return e
	}
	env, cleanup, err := prov.PrepareSlot(e.slotDir, &protocol.CredentialBundle{Files: l.Files, EnvVars: l.EnvVars}, providers.SlotOptions{PersistentDir: true})
	if err != nil {
		_ = os.RemoveAll(e.slotDir)
		e.Problem = "write probe slot: " + err.Error()
		return e
	}
	e.cleanup = cleanup
	e.Env = map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			e.Env[k] = v
		}
	}
	return e
}

// wipe removes a slot and its credentials.
func (e AccountEntry) wipe() {
	if e.cleanup != nil {
		e.cleanup()
	}
	if e.slotDir != "" {
		_ = os.RemoveAll(e.slotDir)
	}
}

// Close wipes every slot (syred shutdown).
func (r *AccountRegistry) Close() {
	r.Keep(nil)
	if r.opts.SlotRoot != "" {
		_ = os.RemoveAll(r.opts.SlotRoot)
	}
}

// sortAccounts orders accounts by agent, then label.
func sortAccounts(out []AccountEntry) {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Agent != out[j].Agent {
			return agentOrder(out[i].Agent) < agentOrder(out[j].Agent)
		}
		return out[i].Label < out[j].Label
	})
}

// Load re-checks which kept subscriptions' CLIs are installed (one may have been
// installed or removed since). It never spawns processes.
func (r *AccountRegistry) Load() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, e := range r.accounts {
		if e.Agent == MockAgent {
			continue
		}
		info, ok := lookupAgent(e.Agent)
		if !ok {
			continue
		}
		bin, installed := r.opts.LookPath(info.Binary)
		switch {
		case installed:
			r.accounts[i].Binary = bin
			if strings.HasSuffix(e.Problem, " is not installed on this worker") {
				r.accounts[i].Problem = ""
			}
		case e.Problem == "":
			r.accounts[i].Binary = ""
			r.accounts[i].Problem = info.Binary + " is not installed on this worker"
		}
	}
}

func agentOrder(agent string) int {
	for i, a := range knownAgents {
		if a.Agent == agent {
			return i
		}
	}
	return len(knownAgents)
}

// Binary finds agent's executable on this worker.
func (r *AccountRegistry) Binary(agent string) (string, bool) {
	info, ok := lookupAgent(agent)
	if !ok {
		return "", false
	}
	return r.opts.LookPath(info.Binary)
}

// List returns every kept subscription (Env holds secrets: never send it to the hub).
func (r *AccountRegistry) List() []AccountEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]AccountEntry, len(r.accounts))
	for i, e := range r.accounts {
		e.Env = copyEnv(e.Env)
		out[i] = e
	}
	return out
}

// Entry returns one kept subscription by ID.
func (r *AccountRegistry) Entry(id string) (AccountEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, e := range r.accounts {
		if e.ID == id {
			e.Env = copyEnv(e.Env)
			return e, true
		}
	}
	return AccountEntry{}, false
}

// Resolve returns the runnable probe account of a kept subscription. agent, when set,
// must match. The result's Env holds secrets.
func (r *AccountRegistry) Resolve(agent, accountID string) (Account, error) {
	e, ok := r.Entry(accountID)
	if !ok {
		return Account{}, fmt.Errorf("%w: %q", ErrAccountNotFound, accountID)
	}
	if agent != "" && e.Agent != agent {
		return Account{}, fmt.Errorf("account %q belongs to %s, not %s", e.ID, e.Agent, agent)
	}
	if e.Problem != "" {
		return Account{}, errors.New(e.Problem)
	}
	return e.Account, nil
}

func copyEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

// EnvList renders an account's Env as sorted KEY=VALUE entries, to append after the
// daemon's environment (later entries win in os/exec).
func EnvList(acct Account) []string {
	keys := make([]string, 0, len(acct.Env))
	for k := range acct.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+acct.Env[k])
	}
	return out
}

// AccountEnviron returns base with the account's Env applied (overriding existing keys).
func AccountEnviron(base []string, acct Account) []string {
	if len(acct.Env) == 0 {
		return append([]string(nil), base...)
	}
	fold := runtime.GOOS == "windows"
	key := func(k string) string {
		if fold {
			return strings.ToUpper(k)
		}
		return k
	}
	override := map[string]bool{}
	for k := range acct.Env {
		override[key(k)] = true
	}
	out := make([]string, 0, len(base)+len(acct.Env))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if !override[key(k)] {
			out = append(out, kv)
		}
	}
	return append(out, EnvList(acct)...)
}
