package sshutil

import (
	"bytes"
	"strconv"
	"strings"
)

// A remote script runs every step of one phase (probe, setup, nohup start, status,
// uninstall) over a single SSH connection: the script goes to the remote shell on
// stdin (posixShell.command, windowsShell.command), and each step prints its output
// between two marker lines on stdout,
//
//	@@syre:begin <step>
//	<the step's output, stderr included>
//	@@syre:end <step> <exit code>
//
// which scriptRun parses as the lines arrive, so the caller reports each stage as it
// starts. A script stops after a failed step that the phase cannot go on without.

// scriptStep names a step of a remote script.
type scriptStep string

const (
	// Probe steps.
	stepUname   scriptStep = "uname"   // POSIX: `uname -s`, `uname -m`
	stepWinArch scriptStep = "winarch" // Windows: the OS platform and processor architecture
	stepFind    scriptStep = "find"    // findSyred's reply: found:/missing:, managed:
	stepStatus  scriptStep = "status"  // `syred status`
	stepVersion scriptStep = "version" // `syred --version`
	stepHash    scriptStep = "hash"    // the SHA-256 of the found syred
	stepAction  scriptStep = "action"  // the probe's own syred command (StatusRemote, UninstallRemote)

	// Setup steps.
	stepFinishCopy  scriptStep = "finish_copy"  // move the copied syred into place
	stepID          scriptStep = "id"           // `syred id`
	stepHooks       scriptStep = "hooks"        // `syred install-hooks`
	stepHubKey      scriptStep = "hub_key"      // `syred hub-key add`
	stepInstall     scriptStep = "install"      // `syred install`
	stepStartWait   scriptStep = "start_wait"   // Windows: `syred status --start --wait`
	stepNohupConfig scriptStep = "nohup_config" // write the detached daemon's config
	stepNohupStart  scriptStep = "nohup_start"  // `syred start-detached`
)

const (
	markerBegin = "@@syre:begin "
	markerEnd   = "@@syre:end "
)

// stepResult is what one step printed and how it exited.
type stepResult struct {
	out  string
	code int
}

// failure is the step's failure as an error message: its output, else its exit code.
func (s stepResult) failure() string {
	if out := strings.TrimSpace(s.out); out != "" {
		return out
	}
	return "exit status " + strconv.Itoa(s.code)
}

// scriptRun collects a remote script's steps from its output lines.
type scriptRun struct {
	// onBegin, if set, is told each step as it starts.
	onBegin func(scriptStep)

	steps map[scriptStep]stepResult
	cur   scriptStep
	open  bool
	out   strings.Builder
}

// line takes one line of the script's stdout.
func (r *scriptRun) line(l string) {
	l = strings.TrimRight(l, "\r")
	if name, ok := strings.CutPrefix(l, markerBegin); ok {
		r.cur, r.open = scriptStep(strings.TrimSpace(name)), true
		r.out.Reset()
		if r.onBegin != nil {
			r.onBegin(r.cur)
		}
		return
	}
	if rest, ok := strings.CutPrefix(l, markerEnd); ok && r.open {
		name, codeText, _ := strings.Cut(strings.TrimSpace(rest), " ")
		code, err := strconv.Atoi(strings.TrimSpace(codeText))
		if err != nil {
			code = -1
		}
		if r.steps == nil {
			r.steps = map[scriptStep]stepResult{}
		}
		r.steps[scriptStep(name)] = stepResult{out: r.out.String(), code: code}
		r.open = false
		return
	}
	if r.open {
		r.out.WriteString(l)
		r.out.WriteByte('\n')
	}
}

// parse takes a whole output at once.
func (r *scriptRun) parse(out string) {
	for _, l := range strings.Split(out, "\n") {
		r.line(l)
	}
}

// step returns the result of step s, and whether it finished.
func (r *scriptRun) step(s scriptStep) (stepResult, bool) {
	res, ok := r.steps[s]
	return res, ok
}

// ok reports whether step s finished with exit code 0.
func (r *scriptRun) ok(s scriptStep) bool {
	res, done := r.steps[s]
	return done && res.code == 0
}

// lineWriter calls fn with each complete line written to it.
type lineWriter struct {
	fn  func(string)
	buf []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

// flush hands over a last line without a newline.
func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.fn(string(w.buf))
		w.buf = nil
	}
}
