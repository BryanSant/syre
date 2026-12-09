package worker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/textutil"
)

// An agent's last known good (LKG) install: before Syre updates an agent's CLI it keeps
// the install that works under <syre state>/agent-lkg/<agent>/, replacing the one kept
// before, so there is exactly one per agent. When the new version fails its health check
// the LKG is put back; when it passes, the LKG is dropped (the new version is the next
// one kept).

// lkgSource is how an install is kept as its LKG.
//
//sumtype:decl
type lkgSource interface{ isLKGSource() }

// lkgFS keeps the files of a native install: every link on the way from the binary on
// PATH to what it runs (claude's versions/<v>, codex's current -> releases/<v>, grok's
// downloads/grok-<v>), the file or directory each one names, the binary itself when no
// link leads anywhere, and the agent's own pointer files (extras: pi's current-version,
// muse's .muse-version and muse-bin-<v>).
type lkgFS struct {
	bin    string
	extras func(resolved, version string) []string
}

// lkgNPMPack keeps an npm install as the package tarball of the running version (npm
// pack, from npm's cache when it holds it), reinstalled into the same prefix.
type lkgNPMPack struct {
	npm, prefix, pkg string
}

// lkgReinstall restores by installing the running version again through the plan's
// exact-version command (pnpm, bun, codex on Windows, whose release links are junctions).
type lkgReinstall struct{}

// lkgNone: the install has no previous version Syre can restore (Homebrew, mise).
type lkgNone struct{ reason string }

func (lkgFS) isLKGSource()        {}
func (lkgNPMPack) isLKGSource()   {}
func (lkgReinstall) isLKGSource() {}
func (lkgNone) isLKGSource()      {}

// lkgEntryKind is what one kept path is.
type lkgEntryKind string

const (
	// lkgEntryFile is a file kept as a copy and restored by atomic replacement.
	lkgEntryFile lkgEntryKind = "file"
	// lkgEntryVersioned is a file whose name carries its version (claude's versions/<v>,
	// grok-<v>, muse-bin-<v>): an updater writes a new one beside it rather than over
	// it, so it is kept as a hard link (a copy across volumes).
	lkgEntryVersioned lkgEntryKind = "versioned"
	// lkgEntryDir is a release directory (codex releases/<v>, pi releases/<v>), kept as a
	// tree of hard links; restored only when the updater removed it.
	lkgEntryDir lkgEntryKind = "dir"
	// lkgEntryLink is a symbolic link, kept as its target and pointed back at it.
	lkgEntryLink lkgEntryKind = "link"
)

type lkgEntry struct {
	Kind lkgEntryKind `json:"kind"`
	Path string       `json:"path"`
	// Target is a link's target, as the link holds it.
	Target string `json:"target,omitempty"`
	// Snap is the kept copy, relative to the LKG's data directory.
	Snap string `json:"snap,omitempty"`
}

// lkgKind is how an LKG is restored.
type lkgKind string

const (
	lkgKindFiles     lkgKind = "files"
	lkgKindNPM       lkgKind = "npm"
	lkgKindReinstall lkgKind = "reinstall"
)

// agentLKG is one agent's kept install. Its lkg.json is what an operator reads to see
// what Syre would put back.
type agentLKG struct {
	Agent   protocol.AgentCLI `json:"agent"`
	Version string            `json:"version"`
	Kind    lkgKind           `json:"kind"`
	Entries []lkgEntry        `json:"entries,omitempty"`
	Tarball string            `json:"tarball,omitempty"`
	NPM     string            `json:"npm,omitempty"`
	Prefix  string            `json:"prefix,omitempty"`

	dir       string
	reinstall *AgentCommand
}

// agentLKGRoot is where LKGs are kept. Replaced in tests.
var agentLKGRoot = func() string {
	if dir := syrehome.StateDir(); dir != "" {
		return filepath.Join(dir, "agent-lkg")
	}
	return ""
}

// lkgRoots are the directories an install's links and files may be kept from: the
// user's home (where every native agent installs). A link elsewhere (/bin -> usr/bin,
// macOS's /var -> private/var) is followed but never kept. Replaced in tests.
var lkgRoots = func() []string {
	var out []string
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		out = append(out, h)
	}
	return out
}

// snapshotAgent keeps agent's install (at version) as its LKG, replacing the one kept
// before. It returns nil, nil for lkgNone: that install updates without a rollback.
func snapshotAgent(ctx context.Context, src lkgSource, plan AgentUpgradePlan, agent protocol.AgentCLI, version string) (*agentLKG, error) {
	root := agentLKGRoot()
	if root == "" {
		return nil, errors.New("syre's state directory is unknown")
	}
	dir := filepath.Join(root, string(agent))
	tmp := dir + ".new"
	if err := os.RemoveAll(tmp); err != nil {
		return nil, err
	}
	data := filepath.Join(tmp, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		return nil, err
	}
	lkg := &agentLKG{Agent: agent, Version: version, dir: dir}
	fail := func(err error) (*agentLKG, error) {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	switch s := src.(type) {
	case lkgNone:
		_ = os.RemoveAll(tmp)
		return nil, nil
	case lkgFS:
		lkg.Kind = lkgKindFiles
		entries, err := lkgFSEntries(s, version)
		if err != nil {
			return fail(err)
		}
		for i := range entries {
			e := &entries[i]
			if e.Kind == lkgEntryLink {
				continue
			}
			e.Snap = strconv.Itoa(i)
			if err := keepPath(e.Kind, e.Path, filepath.Join(data, e.Snap)); err != nil {
				return fail(fmt.Errorf("keep %s: %w", e.Path, err))
			}
		}
		lkg.Entries = entries
	case lkgNPMPack:
		if version == "" {
			return fail(errors.New("the running version is unknown, so npm can't pack it"))
		}
		lkg.Kind, lkg.NPM, lkg.Prefix = lkgKindNPM, s.npm, s.prefix
		out, err := runAgentUpgradeCmd(ctx, AgentCommand{Binary: s.npm, Args: []string{"pack", s.pkg + "@" + version, "--pack-destination", data}})
		if err != nil {
			return fail(fmt.Errorf("npm pack %s@%s: %w: %s", s.pkg, version, err, textutil.TruncateBytes(strings.TrimSpace(string(out)), 300)))
		}
		tgz, _ := filepath.Glob(filepath.Join(data, "*.tgz"))
		if len(tgz) != 1 {
			return fail(fmt.Errorf("npm pack %s@%s left %d tarballs", s.pkg, version, len(tgz)))
		}
		lkg.Tarball = filepath.Join("data", filepath.Base(tgz[0]))
	case lkgReinstall:
		cmd, ok := plan.Exact(version)
		if version == "" || !ok {
			return fail(errors.New("the running version is unknown or can't be installed again"))
		}
		lkg.Kind, lkg.reinstall = lkgKindReinstall, &cmd
	}
	raw, err := json.Marshal(lkg)
	if err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "lkg.json"), raw, 0o600); err != nil {
		return fail(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp, dir); err != nil {
		return fail(err)
	}
	if lkg.Tarball != "" {
		lkg.Tarball = filepath.Join(dir, lkg.Tarball)
	}
	return lkg, nil
}

// drop removes the LKG (the new version passed its health check).
func (l *agentLKG) drop() {
	if l != nil {
		_ = os.RemoveAll(l.dir)
	}
}

// restore puts the LKG back: files first, then the links that name them, each by an
// atomic rename, so the agent runs the old version or the new one, never half of each.
func (l *agentLKG) restore(ctx context.Context) error {
	switch l.Kind {
	case lkgKindFiles:
		data := filepath.Join(l.dir, "data")
		for _, e := range l.Entries {
			if e.Kind == lkgEntryLink {
				continue
			}
			if err := restorePath(e.Kind, filepath.Join(data, e.Snap), e.Path); err != nil {
				return fmt.Errorf("restore %s: %w", e.Path, err)
			}
		}
		for _, e := range l.Entries {
			if e.Kind != lkgEntryLink {
				continue
			}
			if err := restoreLink(e.Path, e.Target); err != nil {
				return fmt.Errorf("restore link %s: %w", e.Path, err)
			}
		}
		return nil
	case lkgKindNPM:
		args := []string{"install", "-g"}
		if l.Prefix != "" {
			args = append(args, "--prefix", l.Prefix)
		}
		out, err := runAgentUpgradeCmd(ctx, AgentCommand{Binary: l.NPM, Args: append(args, l.Tarball)})
		if err != nil {
			return fmt.Errorf("npm install %s: %w: %s", filepath.Base(l.Tarball), err, textutil.TruncateBytes(strings.TrimSpace(string(out)), 300))
		}
		return nil
	case lkgKindReinstall:
		if l.reinstall == nil {
			return errors.New("no command reinstalls " + l.Version)
		}
		out, err := runAgentUpgradeCmd(ctx, *l.reinstall)
		if err != nil {
			return fmt.Errorf("reinstall %s: %w: %s", l.Version, err, textutil.TruncateBytes(strings.TrimSpace(string(out)), 300))
		}
		return nil
	}
	return fmt.Errorf("unknown LKG kind %q", l.Kind)
}

// lkgFSEntries lists what keeps a native install: its links, then the files and
// directories they name (or the binary), then the agent's extras.
func lkgFSEntries(s lkgFS, version string) ([]lkgEntry, error) {
	// Paths compare in one spelling: a link's path keeps its target as written, a
	// resolved path has every link and 8.3 short name (a Windows runner's RUNNER~1)
	// expanded. The leaf stays as is: it may be the link itself.
	canon := func(p string) string {
		if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			return filepath.Join(dir, filepath.Base(p))
		}
		return filepath.Clean(p)
	}
	var roots []string
	for _, r := range lkgRoots() {
		if real, err := filepath.EvalSymlinks(r); err == nil {
			r = real
		}
		roots = append(roots, r)
	}
	within := func(p string) bool {
		p = canon(p)
		for _, r := range roots {
			if rel, err := filepath.Rel(r, p); err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
				return true
			}
		}
		return false
	}
	links, err := walkLinks(s.bin)
	if err != nil {
		return nil, err
	}
	var entries []lkgEntry
	var units []string
	for _, ln := range links {
		if !within(ln.Path) {
			continue
		}
		entries = append(entries, lkgEntry{Kind: lkgEntryLink, Path: ln.Path, Target: ln.Target})
		if t, err := filepath.EvalSymlinks(ln.Path); err == nil {
			units = append(units, t)
		}
	}
	resolved, err := filepath.EvalSymlinks(s.bin)
	if err != nil {
		return nil, err
	}
	if len(units) == 0 {
		units = append(units, resolved)
	}
	if s.extras != nil {
		units = append(units, s.extras(resolved, version)...)
	}
	// Keep each path once, and nothing inside a directory already kept.
	var kept []string
	for _, u := range units {
		u = filepath.Clean(u)
		if !within(u) || slices.Contains(kept, u) {
			continue
		}
		kept = append(kept, u)
	}
	var dirs []string
	for _, u := range kept {
		if fi, err := os.Stat(u); err == nil && fi.IsDir() {
			dirs = append(dirs, u)
		}
	}
	for _, u := range kept {
		fi, err := os.Stat(u)
		if err != nil {
			continue
		}
		inside := false
		for _, d := range dirs {
			if rel, err := filepath.Rel(d, u); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
				inside = true
			}
		}
		if inside {
			continue
		}
		switch {
		case fi.IsDir():
			entries = append(entries, lkgEntry{Kind: lkgEntryDir, Path: u})
		case version != "" && strings.Contains(filepath.Base(u), strings.TrimPrefix(version, "v")):
			entries = append(entries, lkgEntry{Kind: lkgEntryVersioned, Path: u})
		default:
			entries = append(entries, lkgEntry{Kind: lkgEntryFile, Path: u})
		}
	}
	return entries, nil
}

type lkgLink struct{ Path, Target string }

// walkLinks resolves p one path component at a time and returns every symbolic link on
// the way (a link in a directory component too, like codex's current), with its target
// as the link holds it.
func walkLinks(p string) ([]lkgLink, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	var out []lkgLink
	for range 64 {
		vol := filepath.VolumeName(abs)
		parts := strings.Split(strings.Trim(abs[len(vol):], string(filepath.Separator)), string(filepath.Separator))
		cur := vol + string(filepath.Separator)
		next := ""
		for i, part := range parts {
			at := filepath.Join(cur, part)
			fi, err := os.Lstat(at)
			if err != nil {
				return nil, err
			}
			if fi.Mode()&fs.ModeSymlink != 0 {
				target, err := os.Readlink(at)
				if err != nil {
					return nil, err
				}
				if !slices.ContainsFunc(out, func(l lkgLink) bool { return l.Path == at }) {
					out = append(out, lkgLink{Path: at, Target: target})
				}
				t := target
				if !filepath.IsAbs(t) {
					t = filepath.Join(filepath.Dir(at), t)
				}
				next = filepath.Join(append([]string{t}, parts[i+1:]...)...)
				break
			}
			cur = at
		}
		if next == "" {
			return out, nil
		}
		abs = filepath.Clean(next)
	}
	return nil, fmt.Errorf("%s: too many links", p)
}

// keepPath keeps src at dst: a copy for a file, a hard link (or copy) for a versioned
// file, a tree of hard links for a directory.
func keepPath(kind lkgEntryKind, src, dst string) error {
	switch kind {
	case lkgEntryFile:
		return copyFile(src, dst)
	case lkgEntryVersioned:
		return linkOrCopy(src, dst)
	case lkgEntryDir:
		return linkTree(src, dst)
	case lkgEntryLink:
		return nil
	}
	return fmt.Errorf("unknown entry kind %q", kind)
}

// restorePath puts the kept snap back at dst. A file is replaced by a rename over it; a
// versioned file only when dst is no longer the kept one; a directory only when gone.
func restorePath(kind lkgEntryKind, snap, dst string) error {
	tmp := dst + ".syre-restore"
	_ = os.RemoveAll(tmp)
	switch kind {
	case lkgEntryFile:
		if err := copyFile(snap, tmp); err != nil {
			return err
		}
	case lkgEntryVersioned:
		if a, err := os.Stat(dst); err == nil {
			if b, err := os.Stat(snap); err == nil && os.SameFile(a, b) {
				return nil
			}
		}
		if err := linkOrCopy(snap, tmp); err != nil {
			return err
		}
	case lkgEntryDir:
		if _, err := os.Stat(dst); err == nil {
			return nil
		}
		if err := linkTree(snap, tmp); err != nil {
			return err
		}
	case lkgEntryLink:
		return nil
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	return nil
}

// restoreLink points the link at path back at target, by a new link renamed over it.
func restoreLink(path, target string) error {
	if cur, err := os.Readlink(path); err == nil && cur == target {
		return nil
	}
	tmp := path + ".syre-restore"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func linkOrCopy(src, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	return copyFile(src, dst)
}

// copyFile copies src to dst with src's mode, synced before it returns.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// linkTree recreates the tree at src under dst: directories made, files hard-linked (or
// copied), links copied as links.
func linkTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			t, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(t, to)
		case d.IsDir():
			fi, err := d.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(to, fi.Mode().Perm()|0o700)
		default:
			return linkOrCopy(p, to)
		}
	})
}
