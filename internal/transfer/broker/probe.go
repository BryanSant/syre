package broker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
)

// Reachability cache lifetimes: a pair that connected is trusted for longer than one
// that did not (a firewall or sshd may be fixed any time).
const (
	probeOKTTL   = 10 * time.Minute
	probeFailTTL = 2 * time.Minute
)

// probeEntry is one cached reachability result of a pair.
type probeEntry struct {
	ok     bool
	err    string
	millis int64
	at     time.Time
}

// ProbeResult is whether one machine can reach another's syred receive over ssh.
type ProbeResult struct {
	From      string    `json:"from"`
	To        string    `json:"to"`
	Target    string    `json:"target,omitempty"`
	Reachable bool      `json:"reachable"`
	Error     string    `json:"error,omitempty"`
	Millis    int64     `json:"millis"`
	At        time.Time `json:"at"`
	Cached    bool      `json:"cached"`
}

// SystemKnownHosts is the host key lines the hub's own known_hosts has for target (A
// trusts them on top of its own, so a pair needs no prior ssh between them).
func SystemKnownHosts(ctx context.Context, target string) []string {
	t, err := sshutil.ParseTarget(target)
	if err != nil {
		return nil
	}
	host := t.Host
	if t.Port != "" && t.Port != "22" {
		host = "[" + host + "]:" + t.Port
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := executil.Probe(cctx, 5*time.Second, "ssh-keygen", "-F", host)
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	return lines
}

// directTarget is how from should reach to over ssh: the override, the SSH target the
// hub installed to over, else the hostname to's daemon reported. Host-proxied guests
// (e.g. WSL) without an explicit SSHTarget do not fall back to hostname because their
// hostname is typically the parent host's.
func (s *Service) directTarget(ctx context.Context, to, override string) string {
	if override != "" {
		return override
	}
	if w, err := s.st.GetWorker(ctx, to); err == nil {
		if w.SSHTarget != "" {
			return w.SSHTarget
		}
		if w.GuestKind != "" {
			return ""
		}
	}
	if hostname := s.links.Hostname(to); hostname != "" {
		if _, err := sshutil.ParseTarget(hostname); err == nil {
			return hostname
		}
	}
	return ""
}

// sameHostGuestPair reports whether from and to are a host and its local guest (or
// sibling guests on the same host), where the hub relay is already local loopback/stdio.
func (s *Service) sameHostGuestPair(ctx context.Context, from, to string) bool {
	wf, errF := s.st.GetWorker(ctx, from)
	wt, errT := s.st.GetWorker(ctx, to)
	if errF != nil || errT != nil {
		return false
	}
	if wf.ParentWorkerID == wt.ID || wt.ParentWorkerID == wf.ID {
		return true
	}
	if wf.HostGroup != "" && wf.HostGroup == wt.HostGroup && (wf.GuestKind != "" || wt.GuestKind != "") {
		return true
	}
	return false
}

// cachedProbe is the pair's cached reachability while it is fresh.
func (s *Service) cachedProbe(from, to string) (probeEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.probes[[2]string{from, to}]
	if !ok {
		return e, false
	}
	ttl := probeFailTTL
	if e.ok {
		ttl = probeOKTTL
	}
	if time.Since(e.at) > ttl {
		delete(s.probes, [2]string{from, to})
		return e, false
	}
	return e, true
}

// noteProbe caches the pair's reachability.
func (s *Service) noteProbe(from, to string, ok bool, errText string, millis int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probes == nil {
		s.probes = map[[2]string]probeEntry{}
	}
	s.probes[[2]string{from, to}] = probeEntry{ok: ok, err: errText, millis: millis, at: time.Now()}
}

// Probe reports whether from can ssh to to with its transfer key (adding the peer line
// first), from the cache when fresh. fresh skips the cache.
func (s *Service) Probe(ctx context.Context, fromRef, toRef, directTarget string, fresh bool) (ProbeResult, error) {
	from := s.resolve(ctx, fromRef)
	to := s.resolve(ctx, toRef)
	if from == "" || to == "" || from == to {
		return ProbeResult{}, errors.New("a probe needs two different machines")
	}
	p := ProbeResult{From: from, To: to, Target: s.directTarget(ctx, to, directTarget)}
	if !fresh {
		if e, ok := s.cachedProbe(from, to); ok {
			p.Reachable, p.Error, p.Millis, p.At, p.Cached = e.ok, e.err, e.millis, e.at, true
			return p, nil
		}
	}
	p.At = time.Now().UTC()
	if p.Target == "" {
		p.Error = "no ssh address for the receiver"
		return p, nil
	}
	s.probeOnce(ctx, &p)
	s.noteProbe(from, to, p.Reachable, p.Error, p.Millis)
	s.audit.Record(audit.WithDefaultActor(ctx, "system", audit.SourceWS), store.AuditEvent{
		Action: AuditProbe, WorkerID: from, WorkerSID: s.sid(ctx, from),
		Message: fmt.Sprintf("Probed ssh from %s to %s: %s", s.name(ctx, from),
			s.name(ctx, to), map[bool]string{true: "reachable", false: "unreachable"}[p.Reachable]),
		MetaJSON: audit.Meta(map[string]any{"to": to, "target": p.Target, "reachable": p.Reachable, "error": p.Error, "millis": p.Millis}),
	})
	return p, nil
}

// probeOnce adds the peer line and has p.From try ssh to p.Target, filling in p.
func (s *Service) probeOnce(ctx context.Context, p *ProbeResult) {
	if err := s.EnsurePeerLine(ctx, p.To, p.From); err != nil {
		p.Error = "peer line: " + err.Error()
		return
	}
	res, err := request[protocol.TransferProbeResult](ctx, s, p.From, protocol.MsgTransferProbe,
		protocol.TransferProbePayload{To: p.To, Direct: protocol.TransferDirect{Target: p.Target, KnownHosts: s.knownHosts(ctx, p.Target)}}, time.Minute)
	switch {
	case err != nil:
		p.Error = err.Error()
	case !res.OK:
		p.Error, p.Millis = res.Error, res.Millis
	default:
		p.Reachable, p.Millis = true, res.Millis
	}
}
