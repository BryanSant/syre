package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Putting syre on the user's PATH on Linux and macOS (SYR-3N286), with no admin rights:
//
//  1. Its directory is on PATH already: nothing to do (Linux: ~/.local/bin, where setup
//     copies it, usually is).
//  2. Else ~/.local/bin or ~/bin is on PATH: syre and syred are linked there.
//  3. Else they are linked into ~/.local/bin (macOS; on Linux they are already there),
//     and a marked block in the shell's startup files adds it to PATH: bash's .bashrc
//     and login file, zsh's .zshrc, fish's conf.d/syre.fish.
//
// /usr/local/bin is never touched (shared by every user, usually root's). A link or file
// that isn't ours is never replaced. Uninstall removes our links (only links to our
// binaries) and exactly our blocks, from wherever an earlier setup may have put them.

// The markers around the block setup adds to a shell startup file.
const (
	rcBegin = "# >>> syre >>>"
	rcEnd   = "# <<< syre <<<"
)

// pathPlan is where syre goes on PATH.
type pathPlan struct {
	// linkDir gets links to syre and syred ("": none needed).
	linkDir string
	// addDir is added to PATH by the startup files ("": PATH already has it).
	addDir string
}

// userPATH is the PATH a new terminal has: the login shell's (setup may run under a
// bare `sh`, as with curl | sh), else setup's own.
func (s *Setup) userPATH() string {
	if s.pathCache != nil {
		return *s.pathCache
	}
	p := ""
	if s.LoginPATH != nil {
		p = s.LoginPATH()
	}
	if strings.TrimSpace(p) == "" {
		p = s.PATH
	}
	s.pathCache = &p
	return p
}

// localBin and homeBin are the per-user bin directories setup links into.
func (s *Setup) localBin() string { return filepath.Join(s.Layout.Home, ".local", "bin") }
func (s *Setup) homeBin() string  { return filepath.Join(s.Layout.Home, "bin") }

// planPath decides where syre goes (Linux and macOS, not managed by a package manager).
func (s *Setup) planPath() pathPlan {
	path := s.userPATH()
	goos := s.Layout.GOOS
	bin := filepath.Dir(s.Bin.Syre)
	if onPath(goos, path, bin) {
		return pathPlan{}
	}
	for _, d := range []string{s.localBin(), s.homeBin()} {
		if d != bin && onPath(goos, path, d) {
			return pathPlan{linkDir: d}
		}
	}
	p := pathPlan{addDir: s.localBin()}
	if bin != s.localBin() {
		p.linkDir = s.localBin()
	}
	return p
}

// shellPathSteps puts syre on PATH (see the top of this file).
func (s *Setup) shellPathSteps() []*step {
	plan := s.planPath()
	var steps []*step
	for _, d := range []string{s.localBin(), s.homeBin()} {
		if d == filepath.Dir(s.Bin.Syre) {
			continue // the binaries themselves live there (Linux ~/.local/bin)
		}
		for _, name := range []string{"syre", "syred"} {
			target := filepath.Join(filepath.Dir(s.Bin.Syre), name)
			st := s.binLinkStep(filepath.Join(d, name), target)
			// Another directory an earlier setup may have linked into: uninstall only.
			st.removeOnly = d != plan.linkDir
			steps = append(steps, st)
		}
	}
	wrote := false
	for _, rc := range s.rcFiles() {
		st := s.rcStep(rc, plan.addDir)
		st.removeOnly = plan.addDir == "" || !rc.write
		wrote = wrote || !st.removeOnly
		steps = append(steps, st)
	}
	if plan.addDir != "" && !wrote {
		// A shell setup doesn't know, and no startup file of one it does: say how.
		dir := plan.addDir
		steps = append(steps, &step{part: PartPath, kind: "path", target: dir,
			check: func(context.Context) (State, string) {
				return Warn, fmt.Sprintf("not on your PATH; add it to use syre in a terminal: export PATH=%q:$PATH", dir)
			}})
	}
	if plan.linkDir == "" && plan.addDir == "" {
		steps = append(steps, &step{part: PartPath, kind: "path", target: filepath.Dir(s.Bin.Syre),
			check: func(context.Context) (State, string) { return OK, "" }})
	}
	return steps
}

// binLinkStep links link to target (one of our binaries).
func (s *Setup) binLinkStep(link, target string) *step {
	return &step{
		part: PartPath, kind: "link", target: link,
		check: func(context.Context) (State, string) {
			got, err := os.Readlink(link)
			switch {
			case err == nil && got == target:
				return OK, ""
			case err == nil && s.ourBinary(got):
				return Outdated, "points at an older syre: " + got
			case errors.Is(err, os.ErrNotExist):
				if _, lerr := os.Lstat(link); errors.Is(lerr, os.ErrNotExist) {
					return Missing, "so a terminal finds " + filepath.Base(link)
				}
			}
			return Warn, "exists and isn't Syre's link; left alone"
		},
		apply: func(context.Context) error {
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				return err
			}
			if got, err := os.Readlink(link); err == nil && s.ourBinary(got) {
				_ = os.Remove(link)
			}
			return os.Symlink(target, link)
		},
		remove: func(context.Context) error {
			got, err := os.Readlink(link)
			if err != nil || !s.ourBinary(got) {
				return nil //nolint:nilerr // not ours
			}
			return os.Remove(link)
		},
	}
}

// ourBinary reports whether p is a syre or syred setup installed: in BinDir or beside
// the running syre's install.
func (s *Setup) ourBinary(p string) bool {
	base := filepath.Base(p)
	if base != "syre" && base != "syred" {
		return false
	}
	dir := filepath.Dir(p)
	return dir == filepath.Dir(s.Bin.Syre) || dir == s.Layout.BinDir
}

// rcFile is a shell startup file setup may write.
type rcFile struct {
	path string
	fish bool // fish: a file of our own in conf.d, not a block
	// write: setup adds the block (an existing file, or the login shell's); else it is
	// only looked at by uninstall.
	write bool
}

// rcFiles are the startup files of bash, zsh and fish: existing ones, plus the login
// shell's own, created when missing.
func (s *Setup) rcFiles() []rcFile {
	home := s.Layout.Home
	shell := filepath.Base(s.Shell)
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	var out []rcFile

	// bash: .bashrc for new terminals; the login file for login shells (macOS Terminal
	// starts bash as one, and it never reads .bashrc).
	bashrc := filepath.Join(home, ".bashrc")
	out = append(out, rcFile{path: bashrc, write: exists(bashrc) || (shell == "bash" && s.Layout.GOOS != "darwin")})
	login := ""
	for _, n := range []string{".bash_profile", ".bash_login", ".profile"} {
		if p := filepath.Join(home, n); exists(p) {
			login = p
			break
		}
	}
	if login == "" && shell == "bash" && s.Layout.GOOS == "darwin" {
		login = filepath.Join(home, ".bash_profile")
	}
	for _, n := range []string{".bash_profile", ".bash_login", ".profile"} {
		p := filepath.Join(home, n)
		out = append(out, rcFile{path: p, write: p == login})
	}

	zdot := s.ZDOTDIR
	if zdot == "" {
		zdot = home
	}
	zshrc := filepath.Join(zdot, ".zshrc")
	out = append(out, rcFile{path: zshrc, write: exists(zshrc) || shell == "zsh"})

	cfg := s.Layout.ConfigHome
	if cfg == "" {
		cfg = filepath.Join(home, ".config")
	}
	fishDir := filepath.Join(cfg, "fish")
	out = append(out, rcFile{path: filepath.Join(fishDir, "conf.d", "syre.fish"), fish: true, write: exists(fishDir) || shell == "fish"})
	return out
}

// pathExpr is dir as the shell should see it: $HOME/... when under the home directory.
func (s *Setup) pathExpr(dir string) string {
	if rel, err := filepath.Rel(s.Layout.Home, dir); err == nil && !strings.HasPrefix(rel, "..") {
		return "$HOME/" + filepath.ToSlash(rel)
	}
	return dir
}

// rcBlock is the marked block for a POSIX shell startup file.
func (s *Setup) rcBlock(dir string) string {
	d := s.pathExpr(dir)
	return rcBegin + "\n" +
		"# Added by `syre setup` so a terminal finds syre; `syre uninstall` removes this block.\n" +
		fmt.Sprintf("case \":$PATH:\" in *\":%s:\"*) ;; *) export PATH=\"%s:$PATH\" ;; esac\n", d, d) +
		rcEnd + "\n"
}

// fishFile is conf.d/syre.fish.
func (s *Setup) fishFile(dir string) string {
	d := s.pathExpr(dir)
	return "# Added by `syre setup` so a terminal finds syre; `syre uninstall` removes this file.\n" +
		fmt.Sprintf("if not contains -- \"%s\" $PATH\n    set -gx PATH \"%s\" $PATH\nend\n", d, d)
}

// rcStep keeps rc's block (or fish file) adding dir to PATH.
func (s *Setup) rcStep(rc rcFile, dir string) *step {
	want := func() string {
		if rc.fish {
			return s.fishFile(dir)
		}
		return s.rcBlock(dir)
	}
	return &step{
		part: PartPath, kind: "shell", target: rc.path,
		check: func(context.Context) (State, string) {
			b, err := os.ReadFile(rc.path)
			if err != nil {
				if rc.fish || !errors.Is(err, os.ErrNotExist) {
					return Missing, "adds " + s.pathExpr(dir) + " to PATH"
				}
				return Missing, "adds " + s.pathExpr(dir) + " to PATH (new file)"
			}
			if rc.fish {
				if !bytes.Contains(b, []byte("`syre setup`")) {
					return Warn, "exists and isn't Syre's; left alone"
				}
				if string(b) == want() {
					return OK, ""
				}
				return Outdated, "update"
			}
			cur, ok := extractBlock(string(b))
			if !ok {
				return Missing, "adds " + s.pathExpr(dir) + " to PATH"
			}
			if cur == want() {
				return OK, ""
			}
			return Outdated, "update"
		},
		apply: func(context.Context) error {
			if err := os.MkdirAll(filepath.Dir(rc.path), 0o755); err != nil {
				return err
			}
			if rc.fish {
				if b, err := os.ReadFile(rc.path); err == nil && !bytes.Contains(b, []byte("`syre setup`")) {
					return nil // someone else's file
				}
				return os.WriteFile(rc.path, []byte(want()), 0o644)
			}
			b, err := os.ReadFile(rc.path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			mode := os.FileMode(0o644)
			if fi, err := os.Stat(rc.path); err == nil {
				mode = fi.Mode().Perm()
			}
			s.pathEdited = true
			return os.WriteFile(rc.path, []byte(withBlock(string(b), want())), mode)
		},
		remove: func(context.Context) error {
			b, err := os.ReadFile(rc.path)
			if err != nil {
				return nil //nolint:nilerr // no rc file: nothing to remove
			}
			if rc.fish {
				if bytes.Contains(b, []byte("`syre setup`")) {
					return os.Remove(rc.path)
				}
				return nil
			}
			out, found := withoutBlock(string(b))
			if !found {
				return nil
			}
			if strings.TrimSpace(out) == "" {
				return os.Remove(rc.path) // setup created it; nothing else is in it
			}
			fi, err := os.Stat(rc.path)
			if err != nil {
				return err
			}
			return os.WriteFile(rc.path, []byte(out), fi.Mode().Perm())
		},
	}
}

// extractBlock returns the marked block in content (markers and trailing newline
// included).
func extractBlock(content string) (string, bool) {
	i := strings.Index(content, rcBegin)
	if i < 0 {
		return "", false
	}
	j := strings.Index(content[i:], rcEnd)
	if j < 0 {
		return "", false
	}
	end := i + j + len(rcEnd)
	if end < len(content) && content[end] == '\n' {
		end++
	}
	return content[i:end], true
}

// withBlock puts block into content: in place of an earlier one, else at the end,
// separated from what is there by a blank line.
func withBlock(content, block string) string {
	if cur, ok := extractBlock(content); ok {
		return strings.Replace(content, cur, block, 1)
	}
	if content == "" {
		return block
	}
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + "\n" + block
}

// withoutBlock removes the marked block, and the blank line withBlock put before it,
// leaving the rest byte for byte.
func withoutBlock(content string) (string, bool) {
	cur, ok := extractBlock(content)
	if !ok {
		return content, false
	}
	i := strings.Index(content, cur)
	before, after := content[:i], content[i+len(cur):]
	if after == "" && strings.HasSuffix(before, "\n\n") {
		before = before[:len(before)-1]
	}
	return before + after, true
}
