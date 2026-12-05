package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readText(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeText(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func gone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s still there", p)
		}
	}
}

// macOS, neither ~/.local/bin nor ~/bin on PATH, zsh: syre and syred are linked into
// ~/.local/bin and .zshrc adds it to PATH; again changes nothing; uninstall takes both
// away and leaves the user's own lines byte for byte (SYR-3N286).
func TestShellPathMacLinksAndAddsABlock(t *testing.T) {
	f := newFixture(t, "darwin")
	home := f.s.Layout.Home
	f.s.Shell = "/bin/zsh"
	zshrc := filepath.Join(home, ".zshrc")
	mine := "export EDITOR=vim\nalias ll='ls -l'" // no trailing newline
	writeText(t, zshrc, mine)
	bashrc := filepath.Join(home, ".bashrc")
	writeText(t, bashrc, "# bash things\n")

	out := f.run(t)
	for _, n := range []string{"syre", "syred"} {
		link := filepath.Join(home, ".local", "bin", n)
		got, err := os.Readlink(link)
		if err != nil || got != filepath.Join(f.s.Layout.BinDir, n) {
			t.Fatalf("%s -> %q (%v)", link, got, err)
		}
	}
	block := "# >>> syre >>>\n# Added by `syre setup` so a terminal finds syre; `syre uninstall` removes this block.\n" +
		"case \":$PATH:\" in *\":$HOME/.local/bin:\"*) ;; *) export PATH=\"$HOME/.local/bin:$PATH\" ;; esac\n# <<< syre <<<\n"
	if got := readText(t, zshrc); got != mine+"\n\n"+block {
		t.Fatalf(".zshrc:\n%s", got)
	}
	if got := readText(t, bashrc); got != "# bash things\n\n"+block {
		t.Fatalf(".bashrc:\n%s", got)
	}
	// No login file existed and the shell isn't bash: none is created; no fish.
	gone(t, filepath.Join(home, ".bash_profile"), filepath.Join(home, ".profile"), filepath.Join(home, ".config", "fish"))
	contains(t, out, "export PATH=\"$HOME/.local/bin:$PATH\"")
	if strings.Contains(out, "/usr/local/bin") {
		t.Errorf("mentions /usr/local/bin:\n%s", out)
	}

	f.out.Reset()
	f.s.pathEdited = false
	if again := f.run(t); strings.Contains(again, "  create ") || strings.Contains(again, "  update   path") || f.s.pathEdited {
		t.Errorf("second run changed PATH things:\n%s", again)
	}
	if strings.Count(readText(t, zshrc), "# >>> syre >>>") != 1 {
		t.Fatal("the block was added twice")
	}

	uninstall(t, f)
	if got := readText(t, zshrc); got != mine+"\n" {
		// The newline withBlock added after the user's last line stays: harmless.
		t.Fatalf(".zshrc after uninstall: %q", got)
	}
	if got := readText(t, bashrc); got != "# bash things\n" {
		t.Fatalf(".bashrc after uninstall: %q", got)
	}
	gone(t, filepath.Join(home, ".local", "bin", "syre"), filepath.Join(home, ".local", "bin", "syred"))
}

// A .zshrc setup had to create, it deletes again; fish gets a file of its own.
func TestShellPathCreatedFilesGoAway(t *testing.T) {
	f := newFixture(t, "darwin")
	home := f.s.Layout.Home
	f.s.Shell = "/opt/homebrew/bin/fish"
	f.s.ZDOTDIR = filepath.Join(home, ".zsh")
	writeText(t, filepath.Join(home, ".zsh", ".zshrc"), "setopt autocd\n")
	f.run(t)
	fish := filepath.Join(home, ".config", "fish", "conf.d", "syre.fish")
	if got := readText(t, fish); !strings.Contains(got, `set -gx PATH "$HOME/.local/bin" $PATH`) {
		t.Fatalf("syre.fish:\n%s", got)
	}
	if !strings.Contains(readText(t, filepath.Join(home, ".zsh", ".zshrc")), "# >>> syre >>>") {
		t.Fatal("ZDOTDIR's .zshrc has no block")
	}
	gone(t, filepath.Join(home, ".zshrc")) // ZDOTDIR is where zsh looks

	uninstall(t, f)
	gone(t, fish)
	if got := readText(t, filepath.Join(home, ".zsh", ".zshrc")); got != "setopt autocd\n" {
		t.Fatalf("ZDOTDIR .zshrc after uninstall: %q", got)
	}

	// bash on macOS with no startup files: .bash_profile (login shells) is created, and
	// deleted again since nothing else is in it.
	g := newFixture(t, "darwin")
	g.s.Shell = "/bin/bash"
	g.run(t)
	prof := filepath.Join(g.s.Layout.Home, ".bash_profile")
	if !strings.Contains(readText(t, prof), "# >>> syre >>>") {
		t.Fatal("no .bash_profile block")
	}
	gone(t, filepath.Join(g.s.Layout.Home, ".bashrc"))
	uninstall(t, g)
	gone(t, prof)
}

// A bin directory on the login shell's PATH gets the links, and no startup file is
// touched; the login shell's PATH counts, not setup's own.
func TestShellPathUsesADirectoryOnPath(t *testing.T) {
	f := newFixture(t, "darwin")
	home := f.s.Layout.Home
	f.s.Shell = "/bin/zsh"
	f.s.PATH = "/usr/bin" // curl | sh
	// PATH lists are split with the host's separator (setup reads the host's PATH).
	f.s.LoginPATH = func() string { return "/usr/bin" + string(os.PathListSeparator) + filepath.Join(home, "bin") }
	f.run(t)
	if got, _ := os.Readlink(filepath.Join(home, "bin", "syre")); got != filepath.Join(f.s.Layout.BinDir, "syre") {
		t.Fatalf("~/bin/syre -> %q", got)
	}
	gone(t, filepath.Join(home, ".zshrc"), filepath.Join(home, ".local", "bin", "syre"))

	// Later ~/.local/bin is on PATH too: the next run links there, and uninstall still
	// finds the ~/bin link the first run made.
	f.s.pathCache = nil
	f.s.LoginPATH = func() string { return filepath.Join(home, ".local", "bin") + string(os.PathListSeparator) + "/usr/bin" }
	f.run(t)
	if _, err := os.Readlink(filepath.Join(home, ".local", "bin", "syre")); err != nil {
		t.Fatal("no ~/.local/bin link")
	}
	uninstall(t, f)
	gone(t, filepath.Join(home, "bin", "syre"), filepath.Join(home, ".local", "bin", "syre"))
}

// Linux copies syre into ~/.local/bin: on PATH, nothing else happens; off PATH, the
// startup file adds it and nothing is linked.
func TestShellPathLinux(t *testing.T) {
	f := newFixture(t, "linux")
	home := f.s.Layout.Home
	f.s.Shell = "/bin/bash"
	f.s.PATH = filepath.Join(home, ".local", "bin") + string(os.PathListSeparator) + "/usr/bin"
	f.run(t)
	gone(t, filepath.Join(home, ".bashrc"), filepath.Join(home, "bin", "syre"))

	g := newFixture(t, "linux")
	g.s.Shell = "/bin/bash"
	g.run(t)
	rc := readText(t, filepath.Join(g.s.Layout.Home, ".bashrc"))
	if !strings.Contains(rc, `export PATH="$HOME/.local/bin:$PATH"`) {
		t.Fatalf(".bashrc:\n%s", rc)
	}
	if fi, err := os.Lstat(filepath.Join(g.s.Layout.Home, ".local", "bin", "syre")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("Linux ~/.local/bin/syre must be the copied binary, not a link: %v", err)
	}
	uninstall(t, g)
	gone(t, filepath.Join(g.s.Layout.Home, ".bashrc"))
}

// Someone else's syre (a real file, or a link to another one) is never replaced or removed.
func TestShellPathLeavesOthersAlone(t *testing.T) {
	f := newFixture(t, "darwin")
	home := f.s.Layout.Home
	f.s.Shell = "/bin/zsh"
	theirs := filepath.Join(home, ".local", "bin", "syre")
	writeText(t, theirs, "#!/bin/sh\necho mine\n")
	other := filepath.Join(home, ".local", "bin", "syred")
	otherTarget := filepath.FromSlash("/opt/other/syred") // as Readlink reports it
	_ = os.Symlink(otherTarget, other)
	out := f.run(t)
	contains(t, out, "isn't Syre's link; left alone")
	if readText(t, theirs) != "#!/bin/sh\necho mine\n" {
		t.Fatal("replaced the user's syre")
	}
	if got, _ := os.Readlink(other); got != otherTarget {
		t.Fatal("replaced someone else's link")
	}
	uninstall(t, f)
	if readText(t, theirs) != "#!/bin/sh\necho mine\n" {
		t.Fatal("uninstall removed the user's syre")
	}
	if got, _ := os.Readlink(other); got != otherTarget {
		t.Fatal("uninstall removed someone else's link")
	}
}

func TestBlockEditsAreSurgical(t *testing.T) {
	block := "# >>> syre >>>\nX\n# <<< syre <<<\n"
	for _, before := range []string{"", "a\n", "a", "a\n\n", "# >>> syre >>>\nOLD\n# <<< syre <<<\nb\n"} {
		with := withBlock(before, block)
		if strings.Count(with, "# >>> syre >>>") != 1 || !strings.Contains(with, block) {
			t.Fatalf("withBlock(%q) = %q", before, with)
		}
		out, ok := withoutBlock(with)
		if !ok {
			t.Fatalf("no block in %q", with)
		}
		if strings.Contains(before, "OLD") {
			if out != "b\n" {
				t.Errorf("replace then remove: %q", out)
			}
			continue
		}
		want := before
		if before == "a" {
			want = "a\n"
		}
		if out != want {
			t.Errorf("round trip of %q: %q", before, out)
		}
	}
}
