package syrehome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Errorf("%s still exists", path)
	}
}

// An older install on each OS, under a fake user home, moves into the Syre home without
// overwriting anything the home already has.
func TestMigrateAllLayouts(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			user := t.TempDir()
			env := map[string]string{}
			if goos == "linux" {
				env["XDG_CONFIG_HOME"] = filepath.Join(user, "xdg")
			}
			if goos == "windows" {
				env["APPDATA"] = filepath.Join(user, "AppData", "Roaming")
				env["LOCALAPPDATA"] = filepath.Join(user, "AppData", "Local")
			}
			legacy := LegacyDirs(goos, user, func(k string) string { return env[k] })
			switch goos {
			case "darwin":
				if want := filepath.Join(user, "Library", "Application Support", "syre"); len(legacy) != 1 || legacy[0] != want {
					t.Fatalf("legacy %q, want %q", legacy, want)
				}
			case "linux":
				if want := filepath.Join(user, "xdg", "syre"); len(legacy) != 1 || legacy[0] != want {
					t.Fatalf("legacy %q, want %q", legacy, want)
				}
			case "windows":
				if len(legacy) != 2 || legacy[0] != filepath.Join(env["APPDATA"], "syre") || legacy[1] != filepath.Join(env["LOCALAPPDATA"], "syre") {
					t.Fatalf("legacy %q", legacy)
				}
			}
			cli := legacy[0]
			syredDir := legacy[len(legacy)-1]
			home := filepath.Join(user, ".syre")

			oldHub := filepath.Join(cli, "hub")
			write(t, filepath.Join(cli, "local-hub.yaml"), "url: http://127.0.0.1:8420\ntokens_file: "+filepath.Join(oldHub, "syre-tokens.yaml")+"\n")
			write(t, filepath.Join(cli, "credentials.yaml"), "old credentials")
			write(t, filepath.Join(cli, "logs", "open.log"), "open log")
			write(t, filepath.Join(cli, "logs", "hub.log"), "old hub log")
			write(t, filepath.Join(oldHub, "syre.db"), "db")
			write(t, filepath.Join(oldHub, "syre-tokens.yaml"), "tokens")
			write(t, filepath.Join(oldHub, "syre-secret.key"), "key")
			write(t, filepath.Join(oldHub, "hub.yaml"), "db_path: \""+strings.ReplaceAll(filepath.Join(oldHub, "syre.db"), `\`, `\\`)+"\"\nlisten_addr: \":8420\"\n")
			write(t, filepath.Join(syredDir, "syred.yaml"), "name: box\n")
			write(t, filepath.Join(syredDir, "syred-other.yaml"), "name: other\n")
			if goos == "windows" {
				write(t, filepath.Join(syredDir, "syred.task.xml"), "<Task/>")
			}
			// Already in the home: syred's state, its own log, and newer credentials.
			write(t, filepath.Join(home, "worker-id-box-host"), "id")
			write(t, filepath.Join(home, "logs", "hub.log"), "new hub log")
			write(t, filepath.Join(home, "credentials.yaml"), "new credentials")

			var lines []string
			rep := Migrate(home, legacy, func(f string, a ...any) { lines = append(lines, f) })

			for name, want := range map[string]string{
				"local-hub.yaml":     "",
				"syre.db":            "db",
				"syre-tokens.yaml":   "tokens",
				"syre-secret.key":    "key",
				"syred.yaml":         "name: box\n",
				"syred-other.yaml":   "name: other\n",
				"logs/open.log":      "open log",
				"logs/hub.log":       "new hub log",
				"credentials.yaml":   "new credentials",
				"worker-id-box-host": "id",
			} {
				got := read(t, filepath.Join(home, filepath.FromSlash(name)))
				if want != "" && got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			if goos == "windows" {
				read(t, filepath.Join(home, "syred.task.xml"))
			}
			// Never overwritten: the old copies stay where they were.
			if read(t, filepath.Join(cli, "credentials.yaml")) != "old credentials" || read(t, filepath.Join(cli, "logs", "hub.log")) != "old hub log" {
				t.Error("a file the home already had was not left in place")
			}
			gone(t, filepath.Join(oldHub, "syre.db"))
			gone(t, filepath.Join(syredDir, "syred.yaml"))
			// Old dirs stay (services may run in them), with a note saying where things went.
			if fi, err := os.Stat(oldHub); err != nil || !fi.IsDir() {
				t.Errorf("old hub dir removed: %v", err)
			}
			for _, d := range legacy {
				if note := read(t, filepath.Join(d, ReadmeName)); !strings.Contains(note, home) || !strings.Contains(note, "moved") {
					t.Errorf("README in %s: %q", d, note)
				}
			}
			// The moved configs point at the files' new places.
			if hy := read(t, filepath.Join(home, "hub.yaml")); strings.Contains(hy, oldHub) || !strings.Contains(hy, strings.ReplaceAll(filepath.Join(home, "syre.db"), `\`, `\\`)) {
				t.Errorf("hub.yaml not re-pointed:\n%s", hy)
			}
			if lh := read(t, filepath.Join(home, "local-hub.yaml")); !strings.Contains(lh, filepath.Join(home, "syre-tokens.yaml")) {
				t.Errorf("local-hub.yaml not re-pointed:\n%s", lh)
			}
			if len(rep.Moved) == 0 || len(rep.Kept) != 2 || len(lines) != len(rep.Moved)+len(rep.Kept) {
				t.Errorf("report: moved %d, kept %v, %d log lines", len(rep.Moved), rep.Kept, len(lines))
			}

			// A service registered by an older version still finds its files.
			for old, want := range map[string]string{
				filepath.Join(syredDir, "syred.yaml"):  filepath.Join(home, "syred.yaml"),
				filepath.Join(oldHub, "hub.yaml"):      filepath.Join(home, "hub.yaml"),
				filepath.Join(cli, "logs", "open.log"): filepath.Join(home, "logs", "open.log"),
				filepath.Join(cli, "credentials.yaml"): filepath.Join(cli, "credentials.yaml"), // still there
				filepath.Join(user, "elsewhere.yaml"):  filepath.Join(user, "elsewhere.yaml"),
			} {
				if got := movedIn(old, home, legacy); got != want {
					t.Errorf("movedIn(%s) = %s, want %s", old, got, want)
				}
			}

			// Running again changes nothing.
			again := Migrate(home, legacy, nil)
			if len(again.Moved) != 0 {
				t.Errorf("second run moved %v", again.Moved)
			}
		})
	}
}

// A hub database that looks open is left alone, with the rest of the hub's files.
func TestMigrateLeavesAnOpenHubDatabase(t *testing.T) {
	user := t.TempDir()
	old := filepath.Join(user, "old")
	home := filepath.Join(user, ".syre")
	write(t, filepath.Join(old, "hub", "syre.db"), "db")
	write(t, filepath.Join(old, "hub", "syre.db-shm"), "shm")
	write(t, filepath.Join(old, "hub", "hub.yaml"), "listen_addr: \":8420\"\n")
	write(t, filepath.Join(old, "local-hub.yaml"), "url: x\n")
	rep := Migrate(home, []string{old}, nil)
	if len(rep.Moved) != 1 || len(rep.Kept) != 1 || !strings.Contains(rep.Kept[0].Reason, "open") {
		t.Fatalf("report %+v", rep)
	}
	read(t, filepath.Join(old, "hub", "syre.db"))
	read(t, filepath.Join(old, "hub", "hub.yaml"))
	gone(t, filepath.Join(home, "syre.db"))

	// Nor does it merge into a home with its own hub.
	write(t, filepath.Join(home, "syre.db"), "mine")
	_ = os.Remove(filepath.Join(old, "hub", "syre.db-shm"))
	rep = Migrate(home, []string{old}, nil)
	if len(rep.Moved) != 0 || read(t, filepath.Join(home, "syre.db")) != "mine" {
		t.Fatalf("merged into an existing hub: %+v", rep)
	}
}

// MigrateDefault never runs for an overridden home (development, tests, e2e).
func TestMigrateDefaultSkipsOverriddenHome(t *testing.T) {
	user := clearEnv(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(user, ".config"))
	for _, old := range LegacyDirs("darwin", user, os.Getenv) {
		write(t, filepath.Join(old, "local-hub.yaml"), "url: x\n")
	}
	for _, old := range LegacyDirs("linux", user, os.Getenv) {
		write(t, filepath.Join(old, "local-hub.yaml"), "url: x\n")
	}
	t.Setenv(StateDirEnv, t.TempDir())
	if rep := MigrateDefault(nil); len(rep.Moved) != 0 {
		t.Fatalf("migrated with $%s set: %+v", StateDirEnv, rep)
	}
	t.Setenv(StateDirEnv, "")
	if rep := MigrateDefault(nil); len(rep.Moved) != 1 {
		t.Fatalf("default home not migrated: %+v", rep)
	}
	read(t, filepath.Join(user, ".syre", "local-hub.yaml"))
}
