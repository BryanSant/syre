package runbook

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
)

// GuestDir is where a proof's scripts are in its guest.
const GuestDir = "/var/tmp/syre-runbook"

// Guest runs a runbook in a disposable guest: privileged commands as root, the others as
// guest.DisposableUser, the scripts under GuestDir.
type Guest struct {
	G guest.Disposable
}

var _ Runner = Guest{}

// Host reads the guest's architecture and os-release.
func (g Guest) Host(ctx context.Context) (spec.Host, error) {
	r := g.G.Exec(ctx, guest.ExecRequest{Argv: []string{"sh", "-c", "uname -m; cat /etc/os-release"}})
	if r.Err != nil {
		return spec.Host{}, r.Err
	}
	if r.Exit != 0 {
		return spec.Host{}, fmt.Errorf("reading the guest's os-release exited %d: %s", r.Exit, strings.TrimSpace(string(r.Output)))
	}
	first, rest, _ := strings.Cut(string(r.Output), "\n")
	h := spec.Host{OS: "linux", Arch: strings.TrimSpace(first)}
	h.Distro, h.Like, h.Version = ParseOSRelease([]byte(rest))
	return h, nil
}

// Elevate: the guest's root needs no password.
func (Guest) Elevate(context.Context) error { return nil }

// Prepare writes each script into the guest (readable by every user: the guest is
// thrown away after).
func (g Guest) Prepare(ctx context.Context, scripts []protocol.RunbookScript) error {
	for _, s := range scripts {
		dst := path.Join(GuestDir, s.Path)
		r := g.G.Exec(ctx, guest.ExecRequest{
			Argv:  []string{"sh", "-c", `mkdir -p "$(dirname "$1")" && chmod 0755 ` + GuestDir + ` && cat > "$1" && chmod 0755 "$1"`, "sh", dst},
			Stdin: []byte(s.Content),
		})
		if r.Err != nil {
			return r.Err
		}
		if r.Exit != 0 {
			return fmt.Errorf("writing %s exited %d: %s", s.Path, r.Exit, strings.TrimSpace(string(r.Output)))
		}
	}
	return nil
}

// Run runs c in the guest.
func (g Guest) Run(ctx context.Context, c Cmd) Output {
	argv := []string{"sh", "-c", c.Shell}
	dir := GuestDir
	switch {
	case c.Script != "":
		argv = []string{"sh", path.Join(GuestDir, c.Script)}
	case len(c.Exec) > 0:
		argv, dir = c.Exec, path.Join(GuestDir, c.Dir)
	}
	user := guest.DisposableUser
	if c.Privileged {
		user = "root"
	}
	rctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	r := g.G.Exec(rctx, guest.ExecRequest{Argv: argv, User: user, Dir: dir, Env: append([]string{EnvDir + "=" + GuestDir, EnvUser + "=" + guest.DisposableUser}, c.Env...)})
	out := Output{Exit: r.Exit, Output: r.Output}
	switch {
	case rctx.Err() != nil && ctx.Err() == nil:
		out.Exit, out.TimedOut = -1, true
	case ctx.Err() != nil:
		out.Exit, out.Err = -1, context.Cause(ctx)
	case r.Err != nil:
		out.Exit, out.Err = -1, r.Err
	}
	return out
}

// Guests makes the disposable guests proofs run in (guest.NewDisposable over this
// machine's provisioners; a fake in tests).
type Guests func(ctx context.Context, img guest.Image) (guest.Disposable, error)

// proveTimeout bounds a whole proof: making the guest and both passes.
const proveTimeout = 2 * time.Hour

// Prove applies p's runbook to a fresh guest of p.Image twice: the first pass must
// succeed and the second must find every step that runs there satisfied (a step applied
// again is not idempotent, or its check does not see what its script made). The guest is
// destroyed after, whatever happened.
func Prove(ctx context.Context, guests Guests, p protocol.RunbookProve) (res protocol.RunbookProof) {
	res = protocol.RunbookProof{ProofID: p.ProofID, StartedAt: time.Now().UTC()}
	end := func(st protocol.ProofState, msg string) protocol.RunbookProof {
		res.State, res.Error, res.FinishedAt = st, msg, time.Now().UTC()
		return res
	}
	if err := VerifyScripts(p.Steps, p.Scripts); err != nil {
		return end(protocol.ProofError, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, proveTimeout)
	defer cancel()
	g, err := guests(ctx, guest.Image{Ref: p.Image, Arch: p.Arch})
	if errors.Is(err, guest.ErrNoBackend) {
		return end(protocol.ProofUnavailable, err.Error())
	}
	if err != nil {
		return end(protocol.ProofError, "could not make a guest of "+p.Image+": "+err.Error())
	}
	res.Backend = string(g.Backend())
	defer func() {
		// The guest goes even when the proof's context ended.
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer dcancel()
		if err := g.Destroy(dctx); err != nil {
			res.Error = strings.TrimSpace(res.Error + " (the guest could not be removed: " + err.Error() + ")")
		}
	}()
	run := Guest{G: g}
	first := ApplyWith(ctx, run, p.Steps, p.Scripts, Options{Guest: true}, nil)
	res.First = first.Steps
	if first.Outcome != protocol.RunbookSucceeded {
		if ctx.Err() != nil {
			return end(protocol.ProofError, "the proof was stopped: "+first.Error)
		}
		return end(protocol.ProofFailed, "first pass: "+first.Error)
	}
	second := ApplyWith(ctx, run, p.Steps, p.Scripts, Options{Guest: true}, nil)
	res.Second = second.Steps
	if second.Outcome != protocol.RunbookSucceeded {
		if ctx.Err() != nil {
			return end(protocol.ProofError, "the proof was stopped: "+second.Error)
		}
		return end(protocol.ProofFailed, "second pass: "+second.Error)
	}
	var again []string
	for _, s := range second.Steps {
		if s.Outcome == protocol.RunbookStepApplied {
			again = append(again, s.Name)
		}
	}
	if len(again) > 0 {
		return end(protocol.ProofFailed, "not idempotent: the second pass applied "+strings.Join(again, ", ")+
			" again (its check did not pass on a host the first pass had prepared)")
	}
	return end(protocol.ProofPassed, "")
}
