package running

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/textutil"
)

// A daemon its service or the hub starts can end at once, and nobody watches its
// terminal: a syred that cannot listen on its socket, cannot open its log, or whose
// hub refuses it. So each `syred run` that ends with an error records why in its home,
// <home>/run/<kind>[-<instance>].exited (Exited), next to the refusal marker a refusing
// one writes (Refused), and removes the record once it runs. LastFailure reads both,
// and the process records a crashed daemon leaves behind, and says why the daemon is
// not running: `syred status`, `syre setup`'s wait for this machine's syred, the hub
// waiting for a syred it started, and the hub asking a machine why it is offline all
// use it.

// Exited records the last error exit of a process of the home.
type Exited struct {
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"`
	Instance string    `json:"instance,omitempty"`
	PID      int       `json:"pid"`
	// Code is its exit status.
	Code   int    `json:"code"`
	Reason string `json:"reason"`
	// Log is the log file it wrote ("" when it logged to stderr or the journal).
	Log string `json:"log,omitempty"`
}

func exitedPath(home, kind, instance string) string {
	return filepath.Join(RunDir(home), refusedName(kind, instance)+".exited")
}

// MarkExited records e, an error exit of kind's instance in home; At is filled in now.
func MarkExited(home, kind, instance string, e Exited) error {
	if home == "" {
		return errors.New("no Syre home to record the exit in")
	}
	if err := os.MkdirAll(RunDir(home), 0o700); err != nil {
		return err
	}
	e.At, e.Kind, e.Instance = time.Now().UTC(), kind, instance
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(exitedPath(home, kind, instance), append(raw, '\n'))
}

// ReadExited reads the last error exit of kind's instance in home.
func ReadExited(home, kind, instance string) (Exited, bool) {
	if home == "" {
		return Exited{}, false
	}
	raw, err := os.ReadFile(exitedPath(home, kind, instance))
	if err != nil {
		return Exited{}, false
	}
	var e Exited
	if json.Unmarshal(raw, &e) != nil || e.Reason == "" {
		return Exited{}, false
	}
	return e, true
}

// ClearExited removes the error exit of kind's instance in home (it runs now).
func ClearExited(home, kind, instance string) {
	if home != "" {
		_ = os.Remove(exitedPath(home, kind, instance))
	}
}

// Failure is why a daemon is not running, as it recorded it.
type Failure struct {
	At  time.Time `json:"at"`
	PID int       `json:"pid,omitempty"`
	// Code is its exit status: ExitRefused for a refusal, 0 when it is not known (the
	// process ended without saying why: it crashed or was killed).
	Code int `json:"code,omitempty"`
	// Refused: it refused to run until the user acts (Refused); Remedy says what to do.
	Refused bool   `json:"refused,omitempty"`
	Reason  string `json:"reason"`
	Remedy  string `json:"remedy,omitempty"`
	// Log is its log file, LogTail the last lines in it.
	Log     string   `json:"log,omitempty"`
	LogTail []string `json:"log_tail,omitempty"`
}

// Message is the failure in one line, for an error or a status.
func (f Failure) Message(what string) string {
	var b strings.Builder
	switch {
	case f.Refused:
		fmt.Fprintf(&b, "%s refused to start: %s", what, f.Reason)
	case f.Code != 0:
		fmt.Fprintf(&b, "%s exited with status %d: %s", what, f.Code, f.Reason)
	default:
		fmt.Fprintf(&b, "%s ended without saying why: %s", what, f.Reason)
	}
	if f.Remedy != "" {
		fmt.Fprintf(&b, "; %s", f.Remedy)
	}
	if f.Log != "" {
		fmt.Fprintf(&b, " (log: %s)", f.Log)
	}
	return b.String()
}

// logTailLines is how many of the log's last lines a Failure carries.
const logTailLines = 5

// LastFailure is why kind's instance in home is not running, from what it recorded at
// or after since (zero: whenever): its refusal, its last error exit, or the process
// record of one that ended without removing it (it crashed or was killed), whichever is
// latest. It is false while a process of the instance runs (it is starting, or running)
// and when nothing was recorded.
func LastFailure(p Procs, home, kind, instance string, since time.Time) (Failure, bool) {
	if home == "" {
		return Failure{}, false
	}
	var dead []Entry
	for _, e := range List(home, kind) {
		if e.Instance != instance {
			continue
		}
		if start, err := p.Start(e.PID); err == nil && start == e.Start {
			return Failure{}, false
		}
		dead = append(dead, e)
	}
	var f Failure
	found := false
	take := func(c Failure) {
		if c.At.Before(since) || (found && !c.At.After(f.At)) {
			return
		}
		f, found = c, true
	}
	if r, ok := ReadRefused(home, kind, instance); ok {
		remedy := r.Remedy()
		if r.Data != "" && !r.DataUnchanged() {
			remedy = r.Data + " has changed since; its next start decides again"
		}
		take(Failure{At: r.At, Code: ExitRefused, Refused: true, Reason: r.Reason, Remedy: remedy})
	}
	if e, ok := ReadExited(home, kind, instance); ok {
		take(Failure{At: e.At, PID: e.PID, Code: e.Code, Reason: e.Reason, Log: e.Log})
	}
	for _, e := range dead {
		take(Failure{At: e.StartedAt, PID: e.PID,
			Reason: fmt.Sprintf("the %s started at %s (pid %d) is gone and left its process record", kind, e.StartedAt.Local().Format(time.RFC3339), e.PID),
			Log:    flagValue(e.Args, "--log-file")})
	}
	if found && f.Log != "" {
		f.LogTail = tailLines(f.Log, logTailLines)
	}
	return f, found
}

// flagValue is the value of flag in args (--flag value or --flag=value).
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
	}
	return ""
}

// tailLines is the last n non-empty lines of the file at path (each at most 400
// bytes), read from its last 64 KiB.
func tailLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	const window = 64 << 10
	if fi, err := f.Stat(); err == nil && fi.Size() > window {
		if _, err := f.Seek(fi.Size()-window, 0); err != nil {
			return nil
		}
	}
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), window)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines = append(lines, textutil.EllipsizeBytes(line, 400))

		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines
}

// Report is what `syred status --json` prints: whether an instance is installed and
// runs, and, when it does not run, its LastFailure. The hub reads it from machines it
// manages to say why one is offline.
type Report struct {
	Instance  string `json:"instance,omitempty"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	PID       int    `json:"pid,omitempty"`
	// State is the service manager's own words about it.
	State   string   `json:"state,omitempty"`
	Log     string   `json:"log,omitempty"`
	Failure *Failure `json:"failure,omitempty"`
}
