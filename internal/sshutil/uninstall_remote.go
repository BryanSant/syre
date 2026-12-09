package sshutil

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrUnreachable marks an uninstall that could not reach the host (try again later),
// as opposed to one the host refused or that failed there.
var ErrUnreachable = errors.New("host unreachable")

// UninstallRemote removes syred identity workerID from target over the user's own
// SSH access (the hub key itself may only attach), when the hub removes the machine:
// `syred uninstall --worker <id> --hub <hub id>` removes its service (so nothing
// restarts it), its config, credential and state, hubID's key grant for it, and the
// agent hooks if no other syred remains on the account. It returns what the remote
// uninstall printed. A host without syred has nothing to remove.
func UninstallRemote(parent context.Context, target, hubID, workerID string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	args := []string{"uninstall", "--worker", workerID}
	if hubID != "" {
		args = append(args, "--hub", hubID)
	}
	found, res, err := runRemoteSyred(ctx, target, args)
	if err != nil {
		return "", err
	}
	if !found {
		return "syred is not installed on " + target, nil
	}
	out := strings.TrimSpace(res.out)
	if res.code != 0 {
		return out, fmt.Errorf("syred uninstall on %s: %s", target, res.failure())
	}
	return out, nil
}

// ErrNoSyred marks a host where syred is not installed.
var ErrNoSyred = errors.New("syred is not installed there")

// StatusRemote runs `syred status --json --name <name>` on target over the user's own
// SSH access (the hub key may only attach) and returns what it printed: the hub asks a
// machine it manages why its syred is not running (running.Report). An unreachable host
// is ErrUnreachable, one without syred ErrNoSyred.
func StatusRemote(parent context.Context, target, name string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	args := []string{"status", "--json"}
	if name != "" {
		args = append(args, "--name", name)
	}
	found, res, err := runRemoteSyred(ctx, target, args)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("%s: %w", target, ErrNoSyred)
	}
	out := strings.TrimSpace(res.out)
	if res.code != 0 {
		return out, fmt.Errorf("syred status on %s: %s", target, res.failure())
	}
	return out, nil
}

// runRemoteSyred opens target over the user's SSH and runs syred with args in the
// probe that detects its OS and looks for syred: one connection (a second for a
// Windows host). found is false when the host has no syred.
func runRemoteSyred(ctx context.Context, target string, args []string) (found bool, res stepResult, err error) {
	t, err := ParseTarget(target)
	if err != nil {
		return false, stepResult{}, err
	}
	sess := &session{t: t}
	spec := probeSpec{steps: []probeStep{{step: stepAction, args: args}}}
	posixRun, err := sess.runScript(ctx, posixShell{}, posixShell{}.probe(spec), nil)
	if classifyHostKeyError(err) != hostKeyOK {
		return false, stepResult{}, fmt.Errorf("ssh %s: %w", target, err)
	}
	p, ok := sess.identify(ctx, spec, posixRun, err)
	if !ok {
		if err != nil {
			return false, stepResult{}, fmt.Errorf("ssh %s: %w: %w", target, ErrUnreachable, err)
		}
		return false, stepResult{}, fmt.Errorf("ssh %s: unable to detect the remote OS", target)
	}
	if _, done := p.run.step(stepFind); !done {
		return false, stepResult{}, fmt.Errorf("look for syred on %s: the connection ended before it answered", target)
	}
	if _, found, _ := p.find(); !found {
		return false, stepResult{}, nil
	}
	res, done := p.run.step(stepAction)
	if !done {
		return true, stepResult{}, fmt.Errorf("syred %s on %s: the connection ended before it ran", args[0], target)
	}
	return true, res, nil
}
