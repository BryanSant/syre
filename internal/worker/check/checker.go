package check

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/incident/signature"
	"github.com/BryanSant/syre/internal/protocol"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// Debounce and bounds (the package comment says what they mean).
const (
	// confirm is how many observations in a row a health or unit check needs to report
	// a new state.
	confirm = 2
	// flapChanges changes within flapWindow intervals make a check flapping; it is ok
	// again after flapHold good observations (or quiet intervals) in a row.
	flapChanges = 4
	flapWindow  = 10
	flapHold    = 10
	// maxSignatures is how many log signatures a service tracks at once.
	maxSignatures = 20
	// logPoll is how often a service's journal is read (at most; its interval when
	// shorter).
	logPoll = 5 * time.Second
	// journalMax bounds the journal lines one read takes.
	journalMax = 2000
	// stateFile is where an environment's checks are kept, beside its state.json.
	stateFile = "checks.json"
)

// Checker runs the checks. Tick does one pass; Module.Run calls it on a ticker.
type Checker struct {
	deployed func() ([]wdeploy.Deployed, error)
	run      wdeploy.Runner
	http     *http.Client
	send     func(protocol.CheckReport)
	logger   *slog.Logger

	mu   sync.Mutex
	envs map[string]*envChecks
	res  map[string]*regexp.Regexp
}

// NewChecker returns a checker of what deployed lists, sending reports with send.
func NewChecker(deployed func() ([]wdeploy.Deployed, error), run wdeploy.Runner, send func(protocol.CheckReport), logger *slog.Logger) *Checker {
	if logger == nil {
		logger = slog.Default()
	}
	return &Checker{deployed: deployed, run: run, send: send, logger: logger,
		envs: map[string]*envChecks{}, res: map[string]*regexp.Regexp{},
		// Health URLs are the machine's own services: never through a proxy, never kept open.
		http: &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}},
	}
}

// check is one check's record.
type check struct {
	Service   string             `json:"service"`
	Kind      protocol.CheckKind `json:"kind"`
	Signature string             `json:"signature,omitempty"`
	// Reported is the state last sent ("" none yet).
	Reported protocol.CheckState `json:"reported,omitempty"`
	// Changes are when the reported state changed lately (the flap window).
	Changes  []time.Time `json:"changes,omitempty"`
	Flapping bool        `json:"flapping,omitzero"`
	// LastMatch is a log check's last matching line.
	LastMatch time.Time `json:"last_match,omitzero"`

	// What was observed last and how many times in a row; when it runs next.
	seen   protocol.CheckState
	streak int
	next   time.Time
}

// envChecks are one environment's checks (persisted: Checks, Cursors).
type envChecks struct {
	Checks map[string]*check `json:"checks"`
	// Cursors are each unit's journal cursor: where the next read starts.
	Cursors map[string]string `json:"cursors,omitempty"`
	// Since is when the release the cursors read was switched to.
	Since time.Time `json:"since,omitzero"`

	dir   string
	dirty bool
	// rings are each unit's last journal lines (redacted): a log check's tail.
	rings   map[string][]string
	nextLog map[string]time.Time
	// full names the services whose new signatures were dropped (logged once).
	full map[string]bool
}

func checkKey(service string, kind protocol.CheckKind, sig string) string {
	return service + "|" + string(kind) + "|" + sig
}

// env returns an environment's checks, read from its file the first time.
func (c *Checker) env(dir string) *envChecks {
	if es, ok := c.envs[dir]; ok {
		return es
	}
	es := &envChecks{}
	raw, err := os.ReadFile(filepath.Join(dir, stateFile))
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, es); err != nil {
			c.logger.Warn("check: the checks' state does not read; starting afresh", "dir", dir, "err", err)
			es = &envChecks{}
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		c.logger.Warn("check: reading the checks' state failed", "dir", dir, "err", err)
	}
	if es.Checks == nil {
		es.Checks = map[string]*check{}
	}
	if es.Cursors == nil {
		es.Cursors = map[string]string{}
	}
	es.dir, es.rings, es.nextLog, es.full = dir, map[string][]string{}, map[string]time.Time{}, map[string]bool{}
	c.envs[dir] = es
	return es
}

// save writes an environment's checks (0600, atomically).
func (c *Checker) save(es *envChecks) {
	raw, err := json.Marshal(es, json.Deterministic(true))
	if err == nil {
		err = atomicfile.Write(filepath.Join(es.dir, stateFile), raw, 0o600)
	}
	if err != nil {
		c.logger.Warn("check: writing the checks' state failed", "dir", es.dir, "err", err)
		return
	}
	es.dirty = false
}

// get returns a check, made when it is new.
func (es *envChecks) get(service string, kind protocol.CheckKind, sig string) *check {
	k := checkKey(service, kind, sig)
	ck, ok := es.Checks[k]
	if !ok {
		ck = &check{Service: service, Kind: kind, Signature: sig}
		es.Checks[k] = ck
		es.dirty = true
	}
	return ck
}

// Tick runs every check that is due at now and reports what changed.
func (c *Checker) Tick(ctx context.Context, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	deps, err := c.deployed()
	if err != nil {
		c.logger.Warn("check: listing what runs here failed", "err", err)
		return
	}
	live := map[string]bool{}
	for _, d := range deps {
		live[d.Dir] = true
		es := c.env(d.Dir)
		if d.Busy {
			continue // an apply or a rollback: its gate, not the checks, judges it
		}
		c.tickEnv(ctx, es, d, now)
		if es.dirty {
			c.save(es)
		}
	}
	for dir := range c.envs {
		if !live[dir] {
			delete(c.envs, dir) // the environment runs nothing any more
		}
	}
}

// intervalOf is how often a service's checks run.
func intervalOf(sv wdeploy.DeployedService) time.Duration {
	if sv.Health != nil && sv.Health.IntervalMS > 0 {
		return time.Duration(sv.Health.IntervalMS) * time.Millisecond
	}
	return spec.DefaultInterval
}

func (c *Checker) tickEnv(ctx context.Context, es *envChecks, d wdeploy.Deployed, now time.Time) {
	if !d.Since.Equal(es.Since) {
		// Another release runs (or the same one again, after an apply that was rolled
		// back): what the services printed before it started is not its, so the journal
		// is read from its start, not on from the cursors.
		es.Since, es.dirty = d.Since, true
		clear(es.Cursors)
	}
	live := map[string]bool{}
	for _, sv := range d.Services {
		interval := intervalOf(sv)
		u := es.get(sv.Name, protocol.CheckUnit, "")
		live[checkKey(sv.Name, protocol.CheckUnit, "")] = true
		if !now.Before(u.next) {
			u.next = now.Add(interval)
			if state, detail, known := c.unitState(ctx, sv.Unit); known {
				c.observe(ctx, es, d, sv, u, state, detail, interval, now)
			}
		}
		if sv.Health != nil {
			h := es.get(sv.Name, protocol.CheckHealth, "")
			live[checkKey(sv.Name, protocol.CheckHealth, "")] = true
			if !now.Before(h.next) {
				h.next = now.Add(interval)
				// A unit that is down is the unit check's failure; its probe says nothing more.
				if u.seen == protocol.CheckOK {
					state, detail := c.probe(ctx, sv)
					c.observe(ctx, es, d, sv, h, state, detail, interval, now)
				}
			}
		}
		if len(sv.Logs) > 0 {
			c.readLogs(ctx, es, d, sv, interval, now, live)
		}
	}
	for k := range es.Checks {
		if !live[k] {
			delete(es.Checks, k) // its service (or its health check) is gone
			es.dirty = true
		}
	}
}

// observe records one observation of a health or unit check and reports a change once
// it is confirmed.
func (c *Checker) observe(ctx context.Context, es *envChecks, d wdeploy.Deployed, sv wdeploy.DeployedService, ck *check,
	state protocol.CheckState, detail string, interval time.Duration, now time.Time) {
	if state == ck.seen {
		ck.streak++
	} else {
		ck.seen, ck.streak = state, 1
	}
	if state == ck.Reported {
		return
	}
	need := confirm
	if state == protocol.CheckOK && ck.Flapping {
		need = flapHold
	}
	if ck.streak < need {
		return
	}
	tail := ""
	if state == protocol.CheckFailing {
		tail = c.journalTail(ctx, sv)
	}
	c.change(es, d, sv, ck, state, detail, tail, interval, now)
}

// change reports a check's new state.
func (c *Checker) change(es *envChecks, d wdeploy.Deployed, sv wdeploy.DeployedService, ck *check,
	state protocol.CheckState, detail, tail string, interval time.Duration, now time.Time) {
	if ck.Reported != "" {
		cutoff := now.Add(-flapWindow * interval)
		ck.Changes = slices.DeleteFunc(ck.Changes, func(t time.Time) bool { return t.Before(cutoff) })
		if state == protocol.CheckFailing && len(ck.Changes) >= flapChanges {
			ck.Flapping = true
		}
		ck.Changes = append(ck.Changes, now)
	}
	if state == protocol.CheckOK {
		ck.Flapping = false
	}
	ck.Reported = state
	es.dirty = true
	rep := protocol.CheckReport{Project: d.Project, Environment: d.Environment, Service: sv.Name, ReleaseID: d.ReleaseID,
		ReleaseSID: d.ReleaseSID, Kind: ck.Kind, State: state, Signature: ck.Signature,
		Detail: tailOf(redactLine(detail, sv.SecretValues)), LogTail: tailOf(tail), IntervalMS: interval.Milliseconds(),
		Flapping: ck.Flapping && state == protocol.CheckFailing, ObservedAt: now.UTC()}
	c.logger.Info("check: state changed", "project", d.Project, "env", d.Environment, "service", sv.Name, "kind", ck.Kind,
		"state", state, "flapping", rep.Flapping)
	c.send(rep)
}

// unitState observes a unit: ok when active. known is false when systemd did not say
// (no state is better than a wrong one).
func (c *Checker) unitState(ctx context.Context, unit string) (protocol.CheckState, string, bool) {
	out, err := c.run.Run(ctx, "systemctl", "--user", "is-active", unit)
	s := strings.TrimSpace(string(out)) // is-active exits non-zero for every state but active, and prints it
	switch {
	case s == "active":
		return protocol.CheckOK, "", true
	case s != "":
		return protocol.CheckFailing, unit + " is " + s + " (systemd)", true
	}
	if err != nil {
		c.logger.Debug("check: systemctl did not say how a unit is", "unit", unit, "err", err)
	}
	return "", "", false
}

// probe GETs a service's health URL.
func (c *Checker) probe(ctx context.Context, sv wdeploy.DeployedService) (protocol.CheckState, string) {
	h := sv.Health
	timeout := cmp.Or(time.Duration(h.TimeoutMS)*time.Millisecond, spec.DefaultTimeout)
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, h.HTTP, nil)
	if err != nil {
		return protocol.CheckFailing, "GET " + h.HTTP + ": " + err.Error()
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if pctx.Err() != nil && ctx.Err() == nil {
			return protocol.CheckFailing, fmt.Sprintf("GET %s did not answer within %s", h.HTTP, timeout)
		}
		return protocol.CheckFailing, "GET " + h.HTTP + ": " + err.Error()
	}
	// The body says nothing the check needs; reading a little lets the connection close
	// cleanly.
	_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
	if err := resp.Body.Close(); err != nil {
		c.logger.Debug("check: closing a health answer failed", "url", h.HTTP, "err", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return protocol.CheckOK, ""
	}
	return protocol.CheckFailing, "GET " + h.HTTP + " answered " + strconv.Itoa(resp.StatusCode)
}

// journalTail is a unit's last journal lines, redacted.
func (c *Checker) journalTail(ctx context.Context, sv wdeploy.DeployedService) string {
	out, err := c.run.Run(ctx, "journalctl", "--user", "-u", sv.Unit, "-n", strconv.Itoa(protocol.CheckTailLines), "--no-pager", "-q", "-o", "cat")
	if err != nil && len(out) == 0 {
		c.logger.Debug("check: reading a unit's journal failed", "unit", sv.Unit, "err", err)
		return ""
	}
	return redactLine(string(out), sv.SecretValues)
}

// readLogs reads a service's journal since its cursor and runs its log matchers: a
// matching line's signature fails at once; a signature quiet for an interval is ok again.
func (c *Checker) readLogs(ctx context.Context, es *envChecks, d wdeploy.Deployed, sv wdeploy.DeployedService, interval time.Duration,
	now time.Time, live map[string]bool) {
	for k, ck := range es.Checks {
		if ck.Service == sv.Name && ck.Kind == protocol.CheckLog {
			live[k] = true
		}
	}
	if now.Before(es.nextLog[sv.Unit]) {
		return
	}
	es.nextLog[sv.Unit] = now.Add(min(logPoll, interval))
	lines, cursor, err := c.journal(ctx, sv.Unit, es.Cursors[sv.Unit], d.Since, now)
	if err != nil {
		c.logger.Debug("check: reading a unit's journal failed", "unit", sv.Unit, "err", err)
	}
	if cursor != "" && cursor != es.Cursors[sv.Unit] {
		es.Cursors[sv.Unit], es.dirty = cursor, true
	}
	matchers := c.matchers(sv.Logs)
	for _, raw := range lines {
		line := redactLine(raw, sv.SecretValues)
		ring := append(es.rings[sv.Unit], line)
		if len(ring) > protocol.CheckTailLines {
			ring = ring[len(ring)-protocol.CheckTailLines:]
		}
		es.rings[sv.Unit] = ring
		if !slices.ContainsFunc(matchers, func(re *regexp.Regexp) bool { return re.MatchString(raw) }) {
			continue
		}
		// The signature is of the redacted line: it never holds a secret.
		sig := signature.Normalize(line)
		k := checkKey(sv.Name, protocol.CheckLog, sig)
		ck, ok := es.Checks[k]
		if !ok {
			if c.logChecks(es, sv.Name) >= maxSignatures {
				if !es.full[sv.Name] {
					es.full[sv.Name] = true
					c.logger.Warn("check: a service prints too many different failures; new ones are not tracked", "service", sv.Name, "line", line)
				}
				continue
			}
			ck = es.get(sv.Name, protocol.CheckLog, sig)
			live[k] = true
		}
		ck.LastMatch, es.dirty = now, true
		if ck.Reported != protocol.CheckFailing {
			c.change(es, d, sv, ck, protocol.CheckFailing, line, strings.Join(ring, "\n"), interval, now)
		}
	}
	for k, ck := range es.Checks {
		if ck.Service != sv.Name || ck.Kind != protocol.CheckLog {
			continue
		}
		quiet := now.Sub(ck.LastMatch)
		need := interval
		if ck.Flapping {
			need = flapHold * interval
		}
		switch ck.Reported {
		case protocol.CheckFailing:
			if quiet >= need {
				c.change(es, d, sv, ck, protocol.CheckOK, "", "", interval, now)
			}
		case protocol.CheckOK, "":
			// Kept for the flap window, then forgotten.
			if quiet > flapWindow*interval {
				delete(es.Checks, k)
				delete(live, k)
				es.dirty = true
			}
		}
	}
}

// logChecks counts a service's log signatures.
func (c *Checker) logChecks(es *envChecks, service string) int {
	n := 0
	for _, ck := range es.Checks {
		if ck.Service == service && ck.Kind == protocol.CheckLog {
			n++
		}
	}
	return n
}

// matchers compiles a service's log matchers (the deploy file's parser checked them).
func (c *Checker) matchers(patterns []string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, ok := c.res[p]
		if !ok {
			var err error
			if re, err = regexp.Compile(p); err != nil {
				c.logger.Warn("check: a log matcher does not compile", "pattern", p, "err", err)
			}
			c.res[p] = re
		}
		if re != nil {
			out = append(out, re)
		}
	}
	return out
}

// journalEntry is one entry of journalctl -o json: its cursor, when it was written
// (microseconds since the epoch, as text) and its message (a string, or an array of
// bytes when it is not UTF-8).
type journalEntry struct {
	Cursor   string         `json:"__CURSOR"`
	Realtime string         `json:"__REALTIME_TIMESTAMP"`
	Message  jsontext.Value `json:"MESSAGE"`
}

func (e journalEntry) text() string {
	var s string
	if err := json.Unmarshal(e.Message, &s); err == nil {
		return s
	}
	var bs []int
	if err := json.Unmarshal(e.Message, &bs); err == nil {
		b := make([]byte, len(bs))
		for i, v := range bs {
			b[i] = byte(v)
		}
		return strings.ToValidUTF8(string(b), "?")
	}
	return ""
}

// journal reads what a unit's service printed after cursor (with none: since the release
// started, or now), and returns its lines and the cursor to read on from. Only the
// service's own output is read (_SYSTEMD_USER_UNIT): systemd's lines about the unit (its
// command line, "Main process exited") are not the service's, and a matcher must not
// fail on them. Nothing written before since is the release's (another release, or this
// one before an apply that was rolled back, printed it).
func (c *Checker) journal(ctx context.Context, unit, cursor string, since, now time.Time) ([]string, string, error) {
	args := []string{"--user", "_SYSTEMD_USER_UNIT=" + unit, "--no-pager", "-q", "-o", "json", "--output-fields=MESSAGE", "-n", strconv.Itoa(journalMax)}
	from := since
	if from.IsZero() {
		from = now
	}
	if cursor != "" {
		args = append(args, "--after-cursor="+cursor)
	} else {
		args = append(args, "--since=@"+strconv.FormatInt(from.Unix(), 10))
	}
	out, err := c.run.Run(ctx, "journalctl", args...)
	if err != nil && len(out) == 0 {
		return nil, "", err
	}
	var lines []string
	next := ""
	for raw := range strings.SplitSeq(string(out), "\n") {
		if raw = strings.TrimSpace(raw); raw == "" || raw[0] != '{' {
			continue
		}
		var e journalEntry
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			c.logger.Debug("check: a journal entry does not read", "unit", unit, "err", err)
			continue
		}
		next = cmp.Or(e.Cursor, next)
		if us, err := strconv.ParseInt(e.Realtime, 10, 64); err == nil && time.UnixMicro(us).Before(from) {
			continue
		}
		lines = append(lines, strings.Split(strings.TrimRight(e.text(), "\n"), "\n")...)
	}
	return lines, next, nil
}

// redactLine replaces each secret value (of 4 bytes or more, longest first, as the hub
// does) and then anything that looks like a credential.
func redactLine(text string, secrets []string) string {
	if text == "" {
		return ""
	}
	vals := slices.Clone(secrets)
	slices.SortFunc(vals, func(a, b string) int { return len(b) - len(a) })
	for _, v := range vals {
		if len(v) >= 4 {
			text = strings.ReplaceAll(text, v, redact.Mark)
		}
	}
	return redact.Secrets(text)
}

// tailOf cuts text to its last protocol.CheckTailMax bytes, at a line start.
func tailOf(text string) string {
	if len(text) <= protocol.CheckTailMax {
		return text
	}
	text = text[len(text)-protocol.CheckTailMax:]
	if i := strings.IndexByte(text, '\n'); i >= 0 && i < len(text)-1 {
		text = text[i+1:]
	}
	return text
}
