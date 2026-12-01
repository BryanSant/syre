package syrehome

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Moving an older install into the home. Before SYR-EBTWV the hub's and the CLI's files
// and `syred install`'s configs lived in the per-OS config dir (os.UserConfigDir()/syre:
// ~/Library/Application Support/syre, $XDG_CONFIG_HOME/syre, %APPDATA%\syre; on Windows
// syred's in %LOCALAPPDATA%\syre), with the hub's data in its hub/ subdirectory.
//
// The first syre or syred run with the default home moves each file from there into the
// home when the home lacks it, logs each move and leaves README-syre-moved.txt behind.
// It never overwrites, never removes a directory (services may run with an old one as
// their working directory) and leaves the hub's database alone while it looks open.
// Services still started with an old path (syred run --config <old>/syred.yaml) keep
// working through Moved; `syre setup` or `syred install` rewrites them.

// ReadmeName is the note left in an old directory.
const ReadmeName = "README-syre-moved.txt"

// hubSubdir is the old hub data directory inside the config dir; its files land
// directly in the home.
const hubSubdir = "hub"

// LegacyDirs are the directories older versions kept per-user files in, for goos, a
// user home directory and an environment.
func LegacyDirs(goos, userHome string, getenv func(string) string) []string {
	env := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" && isAbs(goos, v) {
			return v
		}
		return def
	}
	switch goos {
	case "darwin":
		return []string{filepath.Join(userHome, "Library", "Application Support", "syre")}
	case "windows":
		return []string{
			filepath.Join(env("APPDATA", filepath.Join(userHome, "AppData", "Roaming")), "syre"),
			filepath.Join(env("LOCALAPPDATA", filepath.Join(userHome, "AppData", "Local")), "syre"),
		}
	default:
		return []string{filepath.Join(env("XDG_CONFIG_HOME", filepath.Join(userHome, ".config")), "syre")}
	}
}

func isAbs(goos, p string) bool {
	if goos == "windows" {
		return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') || strings.HasPrefix(p, `\\`) || filepath.IsAbs(p)
	}
	return filepath.IsAbs(p)
}

// systemLegacyDirs are LegacyDirs for this machine ("" user home: none).
func systemLegacyDirs() []string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return nil
	}
	return LegacyDirs(runtime.GOOS, h, os.Getenv)
}

// Move is one file or directory moved into the home.
type Move struct{ From, To string }

// Kept is an old file left where it was, and why.
type Kept struct{ Path, Reason string }

// Report is what Migrate did.
type Report struct {
	Moved []Move
	Kept  []Kept
}

// MigrateDefault migrates this machine's old directories into the default home, unless
// the home is overridden ($SYRE_HOME, $SYRE_CONFIG_DIR, $SYRE_STATE_DIR or --home). logf
// receives a line per move and per file kept back.
func MigrateDefault(logf func(format string, args ...any)) Report {
	if Overridden() {
		return Report{}
	}
	home, err := Default()
	if err != nil {
		return Report{}
	}
	return Migrate(home, systemLegacyDirs(), logf)
}

// Migrate moves the files of each old directory into home (see the top of this file).
func Migrate(home string, legacy []string, logf func(format string, args ...any)) Report {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var rep Report
	for _, old := range legacy {
		if old == "" || samePath(old, home) {
			continue
		}
		fi, err := os.Stat(old)
		if err != nil || !fi.IsDir() {
			continue
		}
		var dirRep Report
		migrateDir(old, home, &dirRep)
		for _, m := range dirRep.Moved {
			logf("moved %s to %s", m.From, m.To)
		}
		for _, k := range dirRep.Kept {
			logf("left %s where it is: %s", k.Path, k.Reason)
		}
		if len(dirRep.Moved) > 0 {
			rewriteMovedPaths(old, home, dirRep.Moved)
			if err := writeReadme(old, home, dirRep); err != nil {
				logf("could not write %s: %v", filepath.Join(old, ReadmeName), err)
			}
		}
		rep.Moved = append(rep.Moved, dirRep.Moved...)
		rep.Kept = append(rep.Kept, dirRep.Kept...)
	}
	return rep
}

func migrateDir(old, home string, rep *Report) {
	entries, err := os.ReadDir(old)
	if err != nil {
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		name := e.Name()
		src := filepath.Join(old, name)
		switch {
		case name == ReadmeName:
		case name == hubSubdir && e.IsDir():
			migrateHub(src, home, rep)
		case e.IsDir() && isDir(filepath.Join(home, name)):
			// logs/: merge file by file.
			migrateDir(src, filepath.Join(home, name), rep)
		default:
			moveOne(src, filepath.Join(home, name), rep)
		}
	}
}

// migrateHub moves the old hub data dir's files (database, tokens, secret key,
// hub.yaml) into the home together, or not at all.
func migrateHub(oldHub, home string, rep *Report) {
	entries, err := os.ReadDir(oldHub)
	if err != nil || len(entries) == 0 {
		return
	}
	for _, sfx := range []string{"-wal", "-shm"} {
		if exists(filepath.Join(oldHub, "syre.db"+sfx)) {
			rep.Kept = append(rep.Kept, Kept{oldHub, "the hub's database there looks open (syre.db" + sfx +
				"); stop that hub, then run syre again to move it"})
			return
		}
	}
	if exists(filepath.Join(oldHub, "syre.db")) && exists(filepath.Join(home, "syre.db")) {
		rep.Kept = append(rep.Kept, Kept{oldHub, filepath.Join(home, "syre.db") + " already exists; move or merge the old hub's files by hand"})
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		if e.Name() == ReadmeName {
			continue
		}
		moveOne(filepath.Join(oldHub, e.Name()), filepath.Join(home, e.Name()), rep)
	}
}

// moveOne moves src to dst unless dst exists.
func moveOne(src, dst string, rep *Report) {
	if _, err := os.Lstat(dst); err == nil {
		rep.Kept = append(rep.Kept, Kept{src, dst + " already exists"})
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		rep.Kept = append(rep.Kept, Kept{src, err.Error()})
		return
	}
	if err := moveNoReplace(src, dst); err != nil {
		reason := err.Error()
		if errors.Is(err, fs.ErrExist) {
			reason = dst + " already exists"
		}
		rep.Kept = append(rep.Kept, Kept{src, reason})
		return
	}
	rep.Moved = append(rep.Moved, Move{src, dst})
}

// moveNoReplace renames src to dst without replacing an existing dst: a hard link
// (which fails if dst exists) and an unlink for files, a checked rename otherwise, and
// a copy across file systems.
func moveNoReplace(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fi.Mode().IsRegular() {
		if err := os.Link(src, dst); err == nil {
			return os.Remove(src)
		} else if errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if _, err := os.Lstat(dst); err == nil {
		return fs.ErrExist
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !fi.Mode().IsRegular() {
		return err
	}
	if err := copyFile(src, dst, fi.Mode().Perm()); err != nil {
		return err
	}
	return os.Remove(src)
}

func copyFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// rewriteMovedPaths points the moved hub.yaml and local-hub.yaml at the files' new
// places: db_path, tokens_file and secret_key_file named the old hub dir.
func rewriteMovedPaths(old, home string, moved []Move) {
	for _, m := range moved {
		switch filepath.Base(m.To) {
		case "hub.toml", "hub.yaml", "local-hub.json", "local-hub.yaml":
		default:
			continue
		}
		raw, err := os.ReadFile(m.To)
		if err != nil {
			continue
		}
		s := string(raw)
		for _, from := range []string{filepath.Join(old, hubSubdir), old} {
			for _, esc := range []func(string) string{
				func(p string) string { return p },
				func(p string) string { return strings.ReplaceAll(p, `\`, `\\`) },
			} {
				s = strings.ReplaceAll(s, esc(from), esc(home))
			}
		}
		if s != string(raw) {
			fi, err := os.Stat(m.To)
			perm := fs.FileMode(0o600)
			if err == nil {
				perm = fi.Mode().Perm()
			}
			tmp := m.To + ".tmp"
			if os.WriteFile(tmp, []byte(s), perm) == nil {
				if os.Rename(tmp, m.To) != nil {
					_ = os.Remove(tmp)
				}
			}
		}
	}
}

// writeReadme leaves (or extends) the note saying where things went.
func writeReadme(old, home string, rep Report) error {
	path := filepath.Join(old, ReadmeName)
	var b strings.Builder
	if !exists(path) {
		fmt.Fprintf(&b, "Syre now keeps everything per-user in %s.\n\n"+
			"The files that were here were moved there; nothing in this directory is used any\n"+
			"more except as a pointer for services installed by an older syre (run `syre setup`\n"+
			"or `syred install` again to update them). This directory can be removed once you no\n"+
			"longer need it.\n", home)
	}
	fmt.Fprintf(&b, "\n%s\n", time.Now().Format(time.RFC3339))
	for _, m := range rep.Moved {
		fmt.Fprintf(&b, "  moved %s -> %s\n", m.From, m.To)
	}
	for _, k := range rep.Kept {
		fmt.Fprintf(&b, "  left  %s (%s)\n", k.Path, k.Reason)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// Moved maps a path in an old directory that is gone (moved into the home) to its new
// place, so a service registered by an older syre with, say, `--config <old>/syred.yaml`
// still finds its file. Any other path is returned unchanged.
func Moved(p string) string {
	home, err := Default()
	if err != nil {
		return p
	}
	return movedIn(p, home, systemLegacyDirs())
}

func movedIn(p, home string, legacy []string) string {
	if p == "" || exists(p) {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	for _, old := range legacy {
		rel, err := filepath.Rel(old, abs)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if !exists(filepath.Join(old, ReadmeName)) {
			continue // not migrated: the path is simply missing
		}
		if first, rest, ok := strings.Cut(rel, string(filepath.Separator)); ok && first == hubSubdir {
			rel = rest
		}
		return filepath.Join(home, rel)
	}
	return p
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}
