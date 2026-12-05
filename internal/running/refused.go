package running

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// A process that cannot run until the user acts refuses to start, and its logon service
// must not start it again in a loop: a hub whose database was made by a different Syre
// build, a syred whose hub requires a machine credential it has none of, or a syred whose
// config file is invalid. It records why in its home, <home>/run/<kind>[-<instance>].refused,
// and exits with ExitRefused. The record names what was refused and what must change
// for it to run (Key and Data), so the service's next start declines at once, quietly,
// while the refusal stands (RefusalStands), and runs normally as soon as the input
// changes.
//
// A refusal is terminal for the service on every OS: the systemd units carry
// RestartPreventExitStatus=78, a process run by launchd unloads its own job (KeepAlive
// cannot tell one exit status from another; install.EndRefusedService), a Windows
// service reports a clean stop (its recovery actions restart only failures), and the
// Windows Scheduled Task's every-minute keep-alive declines at once.

// ExitRefused is the exit status of a process that refuses to run until the user acts,
// and of one its logon service starts while that refusal still stands. It is EX_CONFIG
// from sysexits.h.
const ExitRefused = 78

// Causes of a refusal.
const (
	// RefusedSchema: the hub's database was made by a different Syre build. Key is the
	// refusing build's schema checksum, Data the database.
	RefusedSchema = "schema"
	// RefusedNoCredential: the hub requires a machine credential and syred has none.
	// Key is the hub's URL, Data the credential file (absent, or empty).
	RefusedNoCredential = "no-credential"
	// RefusedConfig: syred's config file is invalid. Key is the syred version, Data the
	// config file.
	RefusedConfig = "config"
)

// Refused records that a process of the home would not run, and on what.
type Refused struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"`
	// Instance is a syred's instance ("" for the default one and for the hub).
	Instance string `json:"instance,omitempty"`
	// Cause is RefusedSchema, RefusedNoCredential or RefusedConfig.
	Cause  string `json:"cause"`
	Reason string `json:"reason"`
	// Key identifies what the refusal was made against besides the file: the refusing
	// build's schema checksum (hub), the hub's URL (no credential), the syred version
	// (an invalid config). Another key decides again.
	Key string `json:"key"`
	// Data is the file whose change lifts the refusal, and DataStamp its FileStamp when
	// it was refused (StampAbsent: it did not exist).
	Data      string `json:"data"`
	DataStamp string `json:"data_stamp"`
}

// Stands reports whether the refusal still applies to a process that would run against
// key and the file data: the same key, the same file, and the file unchanged (still
// absent, or the same size and modification time). A refusal without a key or a file
// never stands.
func (r Refused) Stands(key, data string) bool {
	if r.Key == "" || r.Key != key || r.Data == "" || r.DataStamp == "" || !SameFile(r.Data, data) {
		return false
	}
	return r.DataUnchanged()
}

// DataUnchanged reports whether the refused file is as it was when it was refused.
func (r Refused) DataUnchanged() bool {
	return r.Data != "" && r.DataStamp != "" && FileStamp(r.Data) == r.DataStamp
}

// Remedy is what the user does about a refusal, for messages.
func (r Refused) Remedy() string {
	switch r.Cause {
	case RefusedSchema:
		return "install another Syre build, or delete the Syre home and re-run `syre setup`"
	case RefusedNoCredential:
		return "run `syred join <hub-url> <code>` with a code from the hub's Add machine → Manual, which saves the credential and starts syred"
	case RefusedConfig:
		return "fix " + r.Data + ", then start syred with `syred status --start" + nameFlag(r.Instance) + "` (on Windows its task also starts it within a minute)"
	}
	return ""
}

func nameFlag(instance string) string {
	if instance == "" {
		return ""
	}
	return " --name " + instance
}

// StampAbsent is the FileStamp of a file that does not exist.
const StampAbsent = "absent"

// FileStamp identifies the contents of the file at path without reading it: its size
// and modification time, StampAbsent when there is no such file, "" when it cannot be
// read (a directory, a permission error). A file removed and created again, or replaced
// by another, gets another stamp; a refused database is never written to.
func FileStamp(path string) string {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return StampAbsent
	}
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
}

// SameFile compares two paths as the OS does (case-insensitively on Windows and macOS).
func SameFile(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func refusedName(kind, instance string) string {
	if instance == "" {
		return kind
	}
	return kind + "-" + instance
}

func refusedPath(home, kind, instance string) string {
	return filepath.Join(RunDir(home), refusedName(kind, instance)+".refused")
}

// MarkRefused records r, a refusal by kind's instance in home; At and DataStamp are
// filled in now.
func MarkRefused(home, kind, instance string, r Refused) error {
	if home == "" {
		return errors.New("no Syre home to record the refusal in")
	}
	if err := os.MkdirAll(RunDir(home), 0o700); err != nil {
		return err
	}
	r.At, r.Kind, r.Instance = time.Now().UTC(), kind, instance
	if r.Data != "" {
		r.DataStamp = FileStamp(r.Data)
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(refusedPath(home, kind, instance), append(raw, '\n'))
}

// ReadRefused reads the refusal of kind's instance in home (false when there is none).
func ReadRefused(home, kind, instance string) (Refused, bool) {
	if home == "" {
		return Refused{}, false
	}
	return readRefused(refusedPath(home, kind, instance))
}

func readRefused(path string) (Refused, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Refused{}, false
	}
	var r Refused
	if json.Unmarshal(raw, &r) != nil || r.Reason == "" {
		return Refused{}, false
	}
	return r, true
}

// ListRefused is every refusal of kind in home (each syred instance's), oldest first.
func ListRefused(home, kind string) []Refused {
	if home == "" {
		return nil
	}
	matches, _ := filepath.Glob(filepath.Join(RunDir(home), kind+"*.refused"))
	var out []Refused
	for _, p := range matches {
		if r, ok := readRefused(p); ok && r.Kind == kind && refusedPath(home, kind, r.Instance) == p {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// RefusalStands is the refusal of kind's instance in home when it still applies to a
// process that would run against key and data (Refused.Stands).
func RefusalStands(home, kind, instance, key, data string) (Refused, bool) {
	r, ok := ReadRefused(home, kind, instance)
	if !ok || !r.Stands(key, data) {
		return Refused{}, false
	}
	return r, true
}

// ClearRefused removes the refusal of kind's instance in home (it runs now).
func ClearRefused(home, kind, instance string) {
	if home != "" {
		_ = os.Remove(refusedPath(home, kind, instance))
	}
}

// Refusal is the error of a process that refuses to run until the user acts: it exits
// with ExitRefused, and a Windows service reports a clean stop so its recovery actions
// do not restart it. Err is why (nil: a quiet decline while a refusal stands, which
// prints and logs nothing).
type Refusal struct{ Err error }

func (e Refusal) Error() string {
	if e.Err == nil {
		return "refused to start (the refusal recorded in the Syre home still stands)"
	}
	return e.Err.Error()
}

func (e Refusal) Unwrap() error { return e.Err }

// IsRefusal reports whether err is (or wraps) a Refusal.
func IsRefusal(err error) bool {
	var r Refusal
	return errors.As(err, &r)
}
