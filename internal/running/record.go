// Package running knows which hub and syred processes belong to a Syre home and stops
// them (SYR-9K2MB: `syre stop`, `syred stop`, `syre stop --all`).
//
// Every `syre serve` and `syred run` writes a process record into the run directory of
// its home when it starts, and removes it when it exits:
//
//	<home>/run/hub-<pid>.json     a hub
//	<home>/run/syred-<pid>.json   a syred
//
// A record holds the pid and the process's start time as the OS reports it, so a pid
// the OS has since given to another program is recognised (its start time differs)
// and never signalled. It also says whether a logon service (a LaunchAgent, a systemd
// user unit, a Scheduled Task or a Windows service) runs the process: such a process
// is stopped through its service manager, so the service's keep-alive does not start
// it again, and the service stays installed.
//
// Stopping a service leaves a stop marker, <home>/run/<kind>.stopped. `syre open` and
// `syre serve` read it to start the service again, the hub does not restart a stopped
// syred on its own, and on Windows, where a Scheduled Task's keep-alive trigger fires
// every minute, a process the task starts exits at once while the marker is newer than
// its logon session (SuppressedByStop).
package running

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kinds of process.
const (
	KindHub   = "hub"
	KindSyred = "syred"
)

// Service mechanisms.
const (
	Launchd  = "launchd"
	Systemd  = "systemd"
	Schtasks = "schtasks"
	WinSvc   = "winsvc"
)

// Service is the logon service that runs a process.
type Service struct {
	// Mechanism is Launchd, Systemd, Schtasks or WinSvc.
	Mechanism string `json:"mechanism"`
	// Name is the launchd label, systemd unit, task name or Windows service name.
	Name string `json:"name"`
}

func (s Service) String() string {
	switch s.Mechanism {
	case Launchd:
		return "LaunchAgent " + s.Name
	case Systemd:
		return "systemd user unit " + s.Name
	case Schtasks:
		return "Scheduled Task " + s.Name
	case WinSvc:
		return "Windows service " + s.Name
	}
	return s.Mechanism + " " + s.Name
}

// Record is one running process of a home.
type Record struct {
	Kind string `json:"kind"`
	PID  int    `json:"pid"`
	// Start is the process's start time as the OS reports it (ProcessStart): with PID,
	// it identifies the process.
	Start     string    `json:"start"`
	Home      string    `json:"home"`
	Exe       string    `json:"exe,omitempty"`
	Args      []string  `json:"args,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// Service runs the process (nil: started by hand, or by `syre open`).
	Service *Service `json:"service,omitempty"`
	// URL is where a hub listens; Instance is a syred's instance ("" for the default).
	URL      string `json:"url,omitempty"`
	Instance string `json:"instance,omitempty"`
}

// Entry is a record and the file it was read from.
type Entry struct {
	Path string
	Record
}

// RunDir is the home's run directory, where records and stop markers live.
func RunDir(home string) string { return filepath.Join(home, "run") }

func recordPath(home, kind string, pid int) string {
	return filepath.Join(RunDir(home), kind+"-"+strconv.Itoa(pid)+".json")
}

// Write records rec in its home (rec.Home) and returns a function that removes the
// record again, if it is still rec's.
func Write(rec Record) (func(), error) {
	if rec.Home == "" || rec.Kind == "" || rec.PID <= 0 {
		return func() {}, errors.New("a process record needs a home, a kind and a pid")
	}
	if err := os.MkdirAll(RunDir(rec.Home), 0o700); err != nil {
		return func() {}, err
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return func() {}, err
	}
	path := recordPath(rec.Home, rec.Kind, rec.PID)
	if err := writeFileAtomic(path, append(raw, '\n')); err != nil {
		return func() {}, err
	}
	return func() {
		if have, err := read(path); err == nil && have.PID == rec.PID && have.Start == rec.Start {
			_ = os.Remove(path)
		}
	}, nil
}

// Self is the record of this process.
func Self(kind, home string, svc *Service) Record {
	pid := os.Getpid()
	start, _ := ProcessStart(pid)
	exe, _ := os.Executable()
	return Record{
		Kind: kind, PID: pid, Start: start, Home: home, Exe: exe, Args: os.Args[1:],
		StartedAt: time.Now().UTC().Truncate(time.Second), Service: svc,
	}
}

func read(path string) (Record, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Record{}, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// List returns the records of kind in home. Unreadable files are skipped.
func List(home, kind string) []Entry {
	matches, _ := filepath.Glob(filepath.Join(RunDir(home), kind+"-*.json"))
	sort.Strings(matches)
	var out []Entry
	for _, p := range matches {
		stem := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), kind+"-"), ".json")
		if _, err := strconv.Atoi(stem); err != nil {
			continue
		}
		r, err := read(p)
		if err != nil || r.PID <= 0 || r.Kind != kind {
			continue
		}
		out = append(out, Entry{Path: p, Record: r})
	}
	return out
}

// Stopped is a stop marker: services of the home were stopped by `syre stop` or
// `syred stop` and stay stopped until they are started again.
type Stopped struct {
	At       time.Time `json:"at"`
	Services []Service `json:"services,omitempty"`
}

func stoppedPath(home, kind string) string { return filepath.Join(RunDir(home), kind+".stopped") }

// MarkStopped records that kind's services in home were stopped, adding to a marker
// already there.
func MarkStopped(home, kind string, svcs ...Service) error {
	m, _ := ReadStopped(home, kind)
	m.At = time.Now().UTC()
	for _, s := range svcs {
		dup := false
		for _, have := range m.Services {
			dup = dup || have == s
		}
		if !dup {
			m.Services = append(m.Services, s)
		}
	}
	if err := os.MkdirAll(RunDir(home), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(stoppedPath(home, kind), append(raw, '\n'))
}

// ReadStopped reads kind's stop marker in home (false when there is none).
func ReadStopped(home, kind string) (Stopped, bool) {
	if home == "" {
		return Stopped{}, false
	}
	raw, err := os.ReadFile(stoppedPath(home, kind))
	if err != nil {
		return Stopped{}, false
	}
	var m Stopped
	if json.Unmarshal(raw, &m) != nil {
		return Stopped{At: time.Now().UTC()}, true
	}
	return m, true
}

// ClearStopped removes kind's stop marker in home.
func ClearStopped(home, kind string) {
	if home != "" {
		_ = os.Remove(stoppedPath(home, kind))
	}
}

// ExitRefused is the exit status of a `syre serve` that refuses the home's data (a
// database made by a different Syre build), and of one its logon service starts while
// that refusal still stands (RefusalStands). It is EX_CONFIG from sysexits.h. A refusal
// is terminal for the service: nothing changes until the user acts, so the systemd
// units carry RestartPreventExitStatus=78, a hub run by launchd unloads its own job
// (launchd's KeepAlive cannot tell one exit status from another), and the Windows
// task's every-minute keep-alive declines at once without opening the database.
const ExitRefused = 78

// Refused records that a process of the home would not run on the home's data (a hub
// whose database was made by a different Syre build), so `syre open` and `syre setup`
// say why instead of waiting for a hub that never answers: <home>/run/<kind>.refused.
//
// Build and Data say what was refused, so a service's keep-alive can decline at once
// while the same build would refuse the same data again (RefusalStands), and runs
// normally as soon as either changes: another build was installed, or the data was
// removed or replaced.
type Refused struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
	// Build identifies the refusing build's view of the data: for the hub, its schema
	// checksum (a build with the same schema refuses the same database).
	Build string `json:"build"`
	// Data is the refused file (the hub's database), and DataStamp its FileStamp when
	// it was refused.
	Data      string `json:"data"`
	DataStamp string `json:"data_stamp"`
}

// Stands reports whether the refusal still applies to build: the same build, and the
// refused file is still there unchanged (same size and modification time). A refusal
// without a build or a file never stands.
func (r Refused) Stands(build string) bool {
	if r.Build == "" || r.Build != build || r.Data == "" || r.DataStamp == "" {
		return false
	}
	return FileStamp(r.Data) == r.DataStamp
}

// FileStamp identifies the contents of the file at path without reading it: its size
// and modification time ("" when it cannot be read). A file removed and created again,
// or replaced by another, gets another stamp; a refused database is never written to.
func FileStamp(path string) string {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
}

func refusedPath(home, kind string) string { return filepath.Join(RunDir(home), kind+".refused") }

// MarkRefused records why kind refused to run in home: build refused the file data.
func MarkRefused(home, kind, reason, build, data string) error {
	if err := os.MkdirAll(RunDir(home), 0o700); err != nil {
		return err
	}
	r := Refused{At: time.Now().UTC(), Reason: reason, Build: build, Data: data, DataStamp: FileStamp(data)}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(refusedPath(home, kind), append(raw, '\n'))
}

// ReadRefused reads kind's refusal in home (false when there is none).
func ReadRefused(home, kind string) (Refused, bool) {
	if home == "" {
		return Refused{}, false
	}
	raw, err := os.ReadFile(refusedPath(home, kind))
	if err != nil {
		return Refused{}, false
	}
	var r Refused
	if json.Unmarshal(raw, &r) != nil || r.Reason == "" {
		return Refused{}, false
	}
	return r, true
}

// RefusalStands is kind's refusal in home when it still applies to build (Stands).
func RefusalStands(home, kind, build string) (Refused, bool) {
	r, ok := ReadRefused(home, kind)
	if !ok || !r.Stands(build) {
		return Refused{}, false
	}
	return r, true
}

// ClearRefused removes kind's refusal in home (it runs now).
func ClearRefused(home, kind string) {
	if home != "" {
		_ = os.Remove(refusedPath(home, kind))
	}
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
