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
	r, err := findRemoteSyred(ctx, target)
	if err != nil {
		return "", err
	}
	if r.exe == "" {
		return "syred is not installed on " + target, nil
	}
	args := []string{"uninstall", "--worker", workerID}
	if hubID != "" {
		args = append(args, "--hub", hubID)
	}
	res, err := r.sess.ssh(ctx, r.sh.syred(r.exe, args, false), nil)
	res = strings.TrimSpace(res)
	if err != nil {
		return res, fmt.Errorf("syred uninstall on %s: %w", target, err)
	}
	return res, nil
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
	r, err := findRemoteSyred(ctx, target)
	if err != nil {
		return "", err
	}
	if r.exe == "" {
		return "", fmt.Errorf("%s: %w", target, ErrNoSyred)
	}
	args := []string{"status", "--json"}
	if name != "" {
		args = append(args, "--name", name)
	}
	out, err := r.sess.ssh(ctx, r.sh.syred(r.exe, args, false), nil)
	if err != nil {
		return strings.TrimSpace(out), fmt.Errorf("syred status on %s: %w", target, err)
	}
	return strings.TrimSpace(out), nil
}

// remoteSyred is an SSH session to a host, its shell, and its syred ("" when none).
type remoteSyred struct {
	sess *session
	sh   remoteShell
	exe  string
}

// findRemoteSyred opens target over the user's SSH, detects its OS and looks for syred.
func findRemoteSyred(ctx context.Context, target string) (remoteSyred, error) {
	t, err := ParseTarget(target)
	if err != nil {
		return remoteSyred{}, err
	}
	r := remoteSyred{sess: &session{t: t}, sh: posixShell{}}
	out, err := r.sess.ssh(ctx, "uname -s", nil)
	if classifyHostKeyError(err) != hostKeyOK {
		return remoteSyred{}, fmt.Errorf("ssh %s: %w", target, err)
	}
	if err != nil || isWindowsUname(strings.ToLower(strings.TrimSpace(out))) {
		probe, perr := r.sess.ssh(ctx, encodePS(windowsProbeScript), nil)
		if _, ok := parseWindowsProbe(probe); perr != nil || !ok {
			if err != nil {
				return remoteSyred{}, fmt.Errorf("ssh %s: %w: %w", target, ErrUnreachable, err)
			}
			return remoteSyred{}, fmt.Errorf("ssh %s: unable to detect the remote OS", target)
		}
		r.sh = windowsShell{}
	}
	findOut, err := r.sess.ssh(ctx, r.sh.findSyred(), nil)
	if err != nil {
		return remoteSyred{}, fmt.Errorf("look for syred on %s: %w", target, err)
	}
	if exe, found, _ := parseFind(findOut); found {
		r.exe = exe
	}
	return r, nil
}
