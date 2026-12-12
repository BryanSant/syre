package login

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Default and maximum timeouts for declarative login flows.
const (
	DefaultStepTimeout    = 15 * time.Second
	DefaultSessionTimeout = 10 * time.Minute
	MaxStepTimeoutMS      = int(DefaultSessionTimeout / time.Millisecond)
)

// Flow is a declarative JSON state machine describing how to drive an agent CLI's
// sign-in screen. It is strictly data: no variables, no command execution, no env
// or file-path access, and send tokens are restricted to named keys, short strict
// literals (such as "/login" or "y"), and "{user_code}".
type Flow struct {
	ID            string                 `json:"id"`
	Agent         string                 `json:"agent"`
	Launch        string                 `json:"launch"`
	Kind          protocol.LoginFlowKind `json:"kind"`
	VersionRange  string                 `json:"version_range,omitempty"`
	ScreenPattern string                 `json:"screen_pattern,omitempty"`
	InitialState  string                 `json:"initial_state"`
	Extractors    Extractors             `json:"extractors,omitempty"`
	States        map[string]State       `json:"states"`
}

// Extractors are optional regular expressions run against the VT-rendered screen.
// If a pattern has a capturing group, group 1 is extracted; otherwise the full match.
type Extractors struct {
	URL       string `json:"url,omitempty"`
	UserCode  string `json:"user_code,omitempty"`
	NeedsCode string `json:"needs_code,omitempty"`
}

// State is one node in the declarative login state machine.
type State struct {
	TimeoutMS   int          `json:"timeout_ms,omitempty"`
	WaitForCode bool         `json:"wait_for_code,omitempty"`
	Send        []string     `json:"send,omitempty"`
	Next        string       `json:"next,omitempty"`
	Done        bool         `json:"done,omitempty"`
	Transitions []Transition `json:"transitions,omitempty"`
}

// Transition matches a pattern on the rendered VT screen and performs allowed actions.
type Transition struct {
	Match    string   `json:"match"`
	Send     []string `json:"send,omitempty"`
	Emit     []string `json:"emit,omitempty"`
	Next     string   `json:"next,omitempty"`
	Done     bool     `json:"done,omitempty"`
	Handover bool     `json:"handover,omitempty"`
}

// CompiledFlow is a validated, pre-compiled Flow ready for execution.
type CompiledFlow struct {
	Flow
	versionRange  []versionConstraint
	screenPattern *regexp.Regexp
	urlRe         *regexp.Regexp
	userCodeRe    *regexp.Regexp
	needsCodeRe   *regexp.Regexp
	states        map[string]compiledState
}

type compiledState struct {
	timeout     time.Duration
	waitForCode bool
	send        []sendToken
	next        string
	done        bool
	transitions []compiledTransition
}

type compiledTransition struct {
	match    *regexp.Regexp
	send     []sendToken
	emit     []string
	next     string
	done     bool
	handover bool
}

type sendToken struct {
	raw        string
	bytes      []byte
	isUserCode bool
}

var (
	identRe        = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	stateNameRe    = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	shortLiteralRe = regexp.MustCompile(`^/?[a-zA-Z0-9_-]{1,15}$`)
)

// namedKeys maps allowed named key tokens to their terminal byte sequences.
var namedKeys = map[string][]byte{
	"Enter":     []byte("\r"),
	"Tab":       []byte("\t"),
	"Esc":       []byte("\x1b"),
	"Space":     []byte(" "),
	"Backspace": []byte("\x7f"),
	"Up":        []byte("\x1b[A"),
	"Down":      []byte("\x1b[B"),
	"Right":     []byte("\x1b[C"),
	"Left":      []byte("\x1b[D"),
	"Ctrl-C":    []byte("\x03"),
	"Ctrl-D":    []byte("\x04"),
}

// allowedEmits lists the only valid values for Transition.Emit.
var allowedEmits = map[string]bool{
	"url":        true,
	"code":       true,
	"needs_code": true,
}

// ParseFlow decodes JSON strictly (rejecting unknown fields) and validates the flow.
func ParseFlow(data []byte) (*CompiledFlow, error) {
	var f Flow
	if err := json.Unmarshal(data, &f, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("parse login flow: %w", err)
	}
	return CompileFlow(f)
}

// CompileFlow validates f against the declarative login flow rules and compiles all patterns.
func CompileFlow(f Flow) (*CompiledFlow, error) {
	if !identRe.MatchString(f.ID) {
		return nil, fmt.Errorf("invalid flow id %q", f.ID)
	}
	if !identRe.MatchString(f.Agent) {
		return nil, fmt.Errorf("invalid agent %q", f.Agent)
	}
	if !identRe.MatchString(f.Launch) {
		return nil, fmt.Errorf("invalid launch entry %q", f.Launch)
	}
	if err := validateKind(f.Kind); err != nil {
		return nil, err
	}
	if len(f.States) == 0 {
		return nil, errors.New("flow must declare at least one state")
	}
	if _, ok := f.States[f.InitialState]; !ok {
		return nil, fmt.Errorf("initial_state %q is not defined in states", f.InitialState)
	}

	cf := &CompiledFlow{
		Flow:   f,
		states: make(map[string]compiledState, len(f.States)),
	}

	if err := cf.compilePatterns(); err != nil {
		return nil, err
	}

	for name, st := range f.States {
		cs, err := compileState(f, name, st)
		if err != nil {
			return nil, err
		}
		cf.states[name] = cs
	}

	return cf, nil
}

// validateKind checks that a flow declares one of the known sign-in kinds.
func validateKind(k protocol.LoginFlowKind) error {
	switch k {
	case protocol.LoginFlowDeviceCode, protocol.LoginFlowDeviceLink, protocol.LoginFlowPasteBack, protocol.LoginFlowBrowserLink:
		return nil
	}
	if k == "" {
		return errors.New("flow must declare kind (device_code, device_link, paste_back, browser_link)")
	}
	return fmt.Errorf("invalid flow kind %q (allowed: device_code, device_link, paste_back, browser_link)", k)
}

// compilePatterns parses the flow's version_range and compiles its screen_pattern
// and extractor regular expressions into cf.
func (cf *CompiledFlow) compilePatterns() error {
	f := cf.Flow
	if f.VersionRange != "" {
		vr, err := parseVersionRange(f.VersionRange)
		if err != nil {
			return fmt.Errorf("invalid version_range %q: %w", f.VersionRange, err)
		}
		cf.versionRange = vr
	}
	if f.ScreenPattern != "" {
		re, err := regexp.Compile(f.ScreenPattern)
		if err != nil {
			return fmt.Errorf("invalid screen_pattern: %w", err)
		}
		cf.screenPattern = re
	}
	if f.Extractors.URL != "" {
		re, err := regexp.Compile(f.Extractors.URL)
		if err != nil {
			return fmt.Errorf("invalid extractors.url: %w", err)
		}
		cf.urlRe = re
	}
	if f.Extractors.UserCode != "" {
		re, err := regexp.Compile(f.Extractors.UserCode)
		if err != nil {
			return fmt.Errorf("invalid extractors.user_code: %w", err)
		}
		cf.userCodeRe = re
	}
	if f.Extractors.NeedsCode != "" {
		re, err := regexp.Compile(f.Extractors.NeedsCode)
		if err != nil {
			return fmt.Errorf("invalid extractors.needs_code: %w", err)
		}
		cf.needsCodeRe = re
	}
	return nil
}

// compileState validates and compiles state name of flow f.
func compileState(f Flow, name string, st State) (compiledState, error) {
	if !stateNameRe.MatchString(name) {
		return compiledState{}, fmt.Errorf("invalid state name %q", name)
	}
	if st.TimeoutMS < 0 || st.TimeoutMS > MaxStepTimeoutMS {
		return compiledState{}, fmt.Errorf("state %q timeout_ms %d out of range [0, %d]", name, st.TimeoutMS, MaxStepTimeoutMS)
	}
	timeout := DefaultStepTimeout
	if st.TimeoutMS > 0 {
		timeout = time.Duration(st.TimeoutMS) * time.Millisecond
	}

	cs := compiledState{
		timeout:     timeout,
		waitForCode: st.WaitForCode,
		next:        st.Next,
		done:        st.Done,
	}

	if st.WaitForCode {
		toks, err := compileCodeStateSend(f, name, st)
		if err != nil {
			return compiledState{}, err
		}
		cs.send = toks
		return cs, nil
	}

	if len(st.Send) > 0 || st.Next != "" || st.Done {
		return compiledState{}, fmt.Errorf("state %q: send/next/done on state are only allowed when wait_for_code is true", name)
	}
	if len(st.Transitions) == 0 {
		return compiledState{}, fmt.Errorf("state %q must declare at least one transition", name)
	}
	for i, tr := range st.Transitions {
		ct, err := compileTransition(f, name, i, tr)
		if err != nil {
			return compiledState{}, err
		}
		cs.transitions = append(cs.transitions, ct)
	}
	return cs, nil
}

// compileCodeStateSend validates wait_for_code state name and compiles its send
// tokens, defaulting to the user code followed by Enter.
func compileCodeStateSend(f Flow, name string, st State) ([]sendToken, error) {
	if len(st.Transitions) > 0 {
		return nil, fmt.Errorf("state %q: wait_for_code state cannot also declare transitions", name)
	}
	if st.Done && st.Next != "" {
		return nil, fmt.Errorf("state %q: cannot set both next and done", name)
	}
	if !st.Done && st.Next == "" {
		return nil, fmt.Errorf("state %q: wait_for_code state must set next or done", name)
	}
	if st.Next != "" {
		if _, ok := f.States[st.Next]; !ok {
			return nil, fmt.Errorf("state %q: unknown next state %q", name, st.Next)
		}
	}
	toks, err := compileSendTokens(st.Send, true)
	if err != nil {
		return nil, fmt.Errorf("state %q: %w", name, err)
	}
	if len(toks) == 0 {
		toks = []sendToken{
			{raw: "{user_code}", isUserCode: true},
			{raw: "Enter", bytes: namedKeys["Enter"]},
		}
	}
	return toks, nil
}

// compileTransition validates and compiles transition i of state name in flow f.
func compileTransition(f Flow, name string, i int, tr Transition) (compiledTransition, error) {
	if tr.Match == "" {
		return compiledTransition{}, fmt.Errorf("state %q transition %d: match pattern is required", name, i)
	}
	re, err := regexp.Compile(tr.Match)
	if err != nil {
		return compiledTransition{}, fmt.Errorf("state %q transition %d: invalid match regex: %w", name, i, err)
	}
	outcomes := 0
	if tr.Next != "" {
		outcomes++
	}
	if tr.Done {
		outcomes++
	}
	if tr.Handover {
		outcomes++
	}
	if outcomes != 1 {
		return compiledTransition{}, fmt.Errorf("state %q transition %d: must specify exactly one of next, done, or handover", name, i)
	}
	if tr.Next != "" {
		if _, ok := f.States[tr.Next]; !ok {
			return compiledTransition{}, fmt.Errorf("state %q transition %d: unknown next state %q", name, i, tr.Next)
		}
	}
	for _, e := range tr.Emit {
		if !allowedEmits[e] {
			return compiledTransition{}, fmt.Errorf("state %q transition %d: unsupported emit %q (allowed: url, code, needs_code)", name, i, e)
		}
	}
	toks, err := compileSendTokens(tr.Send, false)
	if err != nil {
		return compiledTransition{}, fmt.Errorf("state %q transition %d: %w", name, i, err)
	}
	return compiledTransition{
		match:    re,
		send:     toks,
		emit:     append([]string(nil), tr.Emit...),
		next:     tr.Next,
		done:     tr.Done,
		handover: tr.Handover,
	}, nil
}

// compileSendTokens validates each send token against the strict allowlist:
// named keys, "{user_code}" (only when allowUserCode is true), or short strict literals.
func compileSendTokens(raw []string, allowUserCode bool) ([]sendToken, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]sendToken, 0, len(raw))
	for _, tok := range raw {
		if b, ok := namedKeys[tok]; ok {
			out = append(out, sendToken{raw: tok, bytes: b})
			continue
		}
		if tok == "{user_code}" {
			if !allowUserCode {
				return nil, fmt.Errorf("send token %q is only allowed in wait_for_code states", tok)
			}
			out = append(out, sendToken{raw: tok, isUserCode: true})
			continue
		}
		if shortLiteralRe.MatchString(tok) {
			out = append(out, sendToken{raw: tok, bytes: []byte(tok)})
			continue
		}
		return nil, fmt.Errorf("disallowed send token %q (must be a named key, a short literal matching %s, or {user_code})", tok, shortLiteralRe.String())
	}
	return out, nil
}

// MatchesVersion reports whether version satisfies the flow's version_range.
// A flow with no version_range matches any version (including empty).
func (cf *CompiledFlow) MatchesVersion(version string) bool {
	if len(cf.versionRange) == 0 {
		return true
	}
	v, ok := ParseSemver(version)
	if !ok {
		return false
	}
	for _, c := range cf.versionRange {
		if !c.matches(v) {
			return false
		}
	}
	return true
}

// MatchesScreen reports whether screen matches the flow's screen_pattern (true if unset).
func (cf *CompiledFlow) MatchesScreen(screen string) bool {
	if cf.screenPattern == nil {
		return true
	}
	return cf.screenPattern.MatchString(screen)
}

// --- minimal semver parser & range matcher ----------------------------------------

type semver struct {
	major, minor, patch int
}

var semverRe = regexp.MustCompile(`v?(\d+)\.(\d+)(?:\.(\d+))?`)

// ParseSemver extracts the first major.minor[.patch] version from a CLI --version string.
func ParseSemver(s string) (semver, bool) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return semver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat := 0
	var err3 error
	if m[3] != "" {
		pat, err3 = strconv.Atoi(m[3])
	}
	if err1 != nil || err2 != nil || err3 != nil {
		return semver{}, false
	}
	return semver{major: maj, minor: min, patch: pat}, true
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	return 0
}

type versionConstraint struct {
	op string // "=", ">", ">=", "<", "<="
	v  semver
}

func (c versionConstraint) matches(v semver) bool {
	cmp := compareSemver(v, c.v)
	switch c.op {
	case "=":
		return cmp == 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	default:
		return false
	}
}

func parseVersionRange(expr string) ([]versionConstraint, error) {
	fields := strings.Fields(strings.ReplaceAll(expr, ",", " "))
	if len(fields) == 0 {
		return nil, errors.New("empty version range")
	}
	out := make([]versionConstraint, 0, len(fields))
	for _, f := range fields {
		op := "="
		rest := f
		for _, cand := range []string{">=", "<=", ">", "<", "="} {
			if strings.HasPrefix(f, cand) {
				op = cand
				rest = strings.TrimPrefix(f, cand)
				break
			}
		}
		if rest == "" || !regexp.MustCompile(`^v?\d+\.\d+(?:\.\d+)?$`).MatchString(rest) {
			return nil, fmt.Errorf("invalid version comparator %q", f)
		}
		v, ok := ParseSemver(rest)
		if !ok {
			return nil, fmt.Errorf("invalid version %q", rest)
		}
		out = append(out, versionConstraint{op: op, v: v})
	}
	return out, nil
}
