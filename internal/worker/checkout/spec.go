// Package checkout prepares a checkout Syre made before an agent starts in it
// (docs/design/checkouts.md). A repo says how in .syre/checkout.toml:
//
//	prepare = ".syre/prepare.sh"              # a script in the repo, run once in the new checkout
//	linked = [".env", "config/local.toml"]    # ignored files shared with the machine's checkout
//
// The file and the script are read from the checkout's base commit (git show), never
// from its working tree: an agent's edits change nothing about how its own checkout, or
// the next one, is prepared. Each linked path is linked (a symlink; on Windows without
// symlinks, a hardlink) to the machine's checkout's copy of it when the machine has one,
// else to a file under <workdir root>/.syre/linked/<repo> that all checkouts of the repo
// share. The prepare script runs after the links are made, with a 30 s timeout. A failure
// fails the provisioning: the agent never starts in a half-prepared checkout.
package checkout

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Path is where a repo carries its checkout prep, relative to the repo root.
const Path = ".syre/checkout.toml"

// Limits of the file.
const (
	// MaxSize bounds the file and the prepare script.
	MaxSize = 64 << 10
	// MaxLinked bounds the linked paths.
	MaxLinked = 64
)

// Spec is a parsed, valid .syre/checkout.toml.
type Spec struct {
	// Prepare is the repo path (clean, '/'-separated) of the script run in a new
	// checkout ("" for none).
	Prepare string
	// Linked are the repo paths (clean, '/'-separated) linked into a new checkout.
	Linked []string
}

type file struct {
	Prepare string   `toml:"prepare"`
	Linked  []string `toml:"linked"`
}

// Parse decodes and validates the file. Unknown keys are refused (a misspelt key cannot
// silently drop a step). The error lists every problem found.
func Parse(data []byte) (Spec, error) {
	if len(data) > MaxSize {
		return Spec{}, fmt.Errorf("%s is %d bytes; at most %d", Path, len(data), MaxSize)
	}
	var f file
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return Spec{}, decodeError(err)
	}
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	var s Spec
	if p := strings.TrimSpace(f.Prepare); p != "" {
		switch {
		case strings.ContainsAny(p, "\n\r;&|$`<>"):
			bad("prepare %q is the path of a script in the repo, not a command line", p)
		default:
			if msg := repoPath(p); msg != "" {
				bad("prepare %q %s", p, msg)
			}
			s.Prepare = cleanPath(p)
		}
	}
	if len(f.Linked) > MaxLinked {
		bad("linked has %d paths; at most %d", len(f.Linked), MaxLinked)
	}
	for _, raw := range f.Linked {
		p := strings.TrimSpace(raw)
		switch {
		case p == "":
			bad("linked has an empty path")
			continue
		case strings.ContainsAny(p, "*?[\n\r"):
			bad("linked %q: name a file, not a pattern", p)
			continue
		}
		if msg := repoPath(p); msg != "" {
			bad("linked %q %s", p, msg)
			continue
		}
		c := cleanPath(p)
		if slices.Contains(s.Linked, c) {
			bad("linked %q is listed twice", p)
			continue
		}
		s.Linked = append(s.Linked, c)
	}
	if len(errs) > 0 {
		return Spec{}, errors.Join(errs...)
	}
	return s, nil
}

func decodeError(err error) error {
	var strict *toml.StrictMissingError
	if errors.As(err, &strict) {
		var errs []error
		for _, e := range strict.Errors {
			row, _ := e.Position()
			errs = append(errs, fmt.Errorf("%s line %d: unknown key %s (the keys are prepare and linked)", Path, row, strings.Join(e.Key(), ".")))
		}
		return errors.Join(errs...)
	}
	var de *toml.DecodeError
	if errors.As(err, &de) {
		row, col := de.Position()
		return fmt.Errorf("%s line %d, column %d: %s", Path, row, col, strings.TrimPrefix(de.Error(), "toml: "))
	}
	return fmt.Errorf("%s: %w", Path, err)
}

// repoPath says why p is not a path inside the repo ("" when it is).
func repoPath(p string) string {
	s := strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && s[1] == ':') {
		return "is absolute; use a path relative to the repo root"
	}
	if slices.Contains(strings.Split(s, "/"), "..") {
		return "goes up with ..; use a path inside the repo"
	}
	c := path.Clean(s)
	if c == "." {
		return "is the repo itself; name a file in it"
	}
	if c == ".git" || strings.HasPrefix(c, ".git/") {
		return "is inside .git"
	}
	return ""
}

func cleanPath(p string) string {
	return path.Clean(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
}
