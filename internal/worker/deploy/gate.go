package deploy

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// The health gate (docs/design/factory.md, "The applier"). Once a release's services
// started, each service is judged on its own:
//
//   - it waits its start grace (health.start_grace; a service without a health check
//     waits the deploy file's default start grace, NoHealthGrace);
//   - a service without a health check passes when its unit is active then;
//   - a service with one is probed: a GET of health.http with health.timeout, at the end
//     of the grace and then every health.interval, at most gateProbes times. It passes
//     at the first 2xx answer while its unit is active, and fails after gateProbes
//     probes that did not pass, or at once when its unit is not active (it exited, or
//     systemd is restarting it after a crash). So a service has at most
//     start_grace + (gateProbes − 1) × interval + timeout to become healthy.
//
// The release passes when every service passed. Its verdict is passed when any service
// declares a health check, none when none does, failed when a service failed.

// gateProbes is how many probes a service with a health check gets.
const gateProbes = 3

// tailLines is how many journal lines a failing service's log tail holds.
const tailLines = 30

// gateOutcome is a health gate's verdict.
type gateOutcome struct {
	Health   protocol.HealthVerdict
	Services []protocol.DeployServiceResult
	// Failed is the first service that failed ("" none) and Error why.
	Failed string
	Error  string
}

func (g gateOutcome) passed() bool { return g.Failed == "" }

// gate judges services, which started at started. Its error is only the context's
// (syred is stopping): the gate did not end.
func (a *Applier) gate(ctx context.Context, e envDir, services []protocol.DeployService, started time.Time) (gateOutcome, error) {
	out := gateOutcome{Health: protocol.HealthNone}
	for _, sv := range services {
		unit := UnitName(e.project, e.environment, sv.Name)
		grace := a.noHealthGrace
		if sv.Health != nil {
			grace = time.Duration(sv.Health.StartGraceMS) * time.Millisecond
		}
		if err := sleepUntil(ctx, started.Add(grace)); err != nil {
			return out, err
		}
		res := protocol.DeployServiceResult{Name: sv.Name}
		if sv.Health == nil {
			res.Health = protocol.HealthNone
			if state := a.unitState(ctx, unit); state != "active" {
				res.Health, res.Error = protocol.HealthFailed, fmt.Sprintf("%s is not running (systemd: %s)", sv.Name, state)
			}
		} else {
			if out.Health == protocol.HealthNone {
				out.Health = protocol.HealthPassed
			}
			verdict, why, err := a.probeService(ctx, unit, sv)
			if err != nil {
				return out, err
			}
			res.Health, res.Error = verdict, why
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out.Services = append(out.Services, res)
		if res.Health == protocol.HealthFailed && out.Failed == "" {
			out.Failed, out.Error = sv.Name, res.Error
		}
	}
	if out.Failed != "" {
		out.Health = protocol.HealthFailed
	}
	return out, nil
}

// probeService probes a service's health check until it passes or the gate gives up.
func (a *Applier) probeService(ctx context.Context, unit string, sv protocol.DeployService) (protocol.HealthVerdict, string, error) {
	h := sv.Health
	interval := cmp.Or(time.Duration(h.IntervalMS)*time.Millisecond, spec.DefaultInterval)
	timeout := cmp.Or(time.Duration(h.TimeoutMS)*time.Millisecond, spec.DefaultTimeout)
	var last string
	next := a.now()
	for i := range gateProbes {
		if i > 0 {
			if err := sleepUntil(ctx, next); err != nil {
				return "", "", err
			}
		}
		next = a.now().Add(interval)
		if state := a.unitState(ctx, unit); state != "active" {
			return protocol.HealthFailed, fmt.Sprintf("%s is not running (systemd: %s)", sv.Name, state), ctx.Err()
		}
		code, err := a.probe(ctx, h.HTTP, timeout)
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if err == nil && code >= 200 && code < 300 {
			return protocol.HealthPassed, "", nil
		}
		if err != nil {
			last = err.Error()
		} else {
			last = "answered " + strconv.Itoa(code)
		}
	}
	return protocol.HealthFailed, fmt.Sprintf("%s failed its health check: GET %s %s (%d probes)", sv.Name, h.HTTP, last, gateProbes), nil
}

// probe GETs url within timeout and returns the status code.
func (a *Applier) probe(ctx context.Context, url string, timeout time.Duration) (int, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		if pctx.Err() != nil && ctx.Err() == nil {
			return 0, fmt.Errorf("did not answer within %s", timeout)
		}
		return 0, err
	}
	// The body says nothing the gate needs; reading a little lets the connection close
	// cleanly.
	_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
	if err := resp.Body.Close(); err != nil {
		a.logger.Debug("deploy: closing a health answer failed", "url", url, "err", err)
	}
	return resp.StatusCode, nil
}

// unitState is a unit's active state (active, activating, failed, inactive, ...).
func (a *Applier) unitState(ctx context.Context, unit string) string {
	out, err := a.run.Run(ctx, "systemctl", "--user", "is-active", unit)
	if s := strings.TrimSpace(string(out)); s != "" {
		return s // is-active exits non-zero for every state but active, and prints it
	}
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return "unknown"
}

// logTail is the end of a unit's journal since since (tailLines lines), redacted:
// secrets' values and anything that looks like a credential are replaced, and it is cut
// to protocol.DeployTailMax.
func (a *Applier) logTail(ctx context.Context, unit string, since time.Time, secrets []string) string {
	out, err := a.run.Run(ctx, "journalctl", "--user", "-u", unit, "--since=@"+strconv.FormatInt(since.Unix(), 10),
		"-n", strconv.Itoa(tailLines), "--no-pager", "-o", "cat")
	if err != nil && len(out) == 0 {
		a.logger.Warn("deploy: reading a unit's journal failed", "unit", unit, "err", err)
		return ""
	}
	return tailOf(redactSecrets(string(out), secrets))
}

// tailOf cuts text to its last protocol.DeployTailMax bytes, at a line start.
func tailOf(text string) string {
	if len(text) <= protocol.DeployTailMax {
		return text
	}
	text = text[len(text)-protocol.DeployTailMax:]
	if i := strings.IndexByte(text, '\n'); i >= 0 && i < len(text)-1 {
		text = text[i+1:]
	}
	return text
}

// redactSecrets replaces each secret value (of 4 bytes or more, longest first, as the
// hub does) and then anything that looks like a credential.
func redactSecrets(text string, secrets []string) string {
	vals := slices.Clone(secrets)
	slices.SortFunc(vals, func(a, b string) int { return len(b) - len(a) })
	for _, v := range vals {
		if len(v) >= 4 {
			text = strings.ReplaceAll(text, v, redact.Mark)
		}
	}
	return redact.Secrets(text)
}

// secretValues are every value of every service's secret set in p.
func secretValues(p protocol.DeployApply) []string {
	var out []string
	for _, sv := range p.Services {
		for _, v := range sv.Secrets {
			out = append(out, v)
		}
	}
	return out
}

// sleepUntil waits until t or the context ends.
func sleepUntil(ctx context.Context, t time.Time) error {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
