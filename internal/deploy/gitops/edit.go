// Package gitops edits a manifests repo's files to pin a release's images by digest, for
// a gitops environment of the deploy domain (docs/design/gitops.md). Two rules cover
// kustomize and plain Kubernetes manifests, deterministically and with nothing else
// in the file changed:
//
//   - kustomize: in a kustomization file's images: list, the entry with the image's
//     name gets newName (where the cluster pulls it) and digest; a missing entry is
//     added, a newTag dropped (the digest pins it). The file is written back as
//     `kustomize edit set image` writes it.
//   - yaml: one scalar found by a key path (spec.template.spec.containers[name=api].image)
//     becomes <repository>@<digest>, in place: the rest of the file, comments and quoting
//     included, is left byte for byte.
//
// It knows nothing of git, releases or Syre's hub: the deploy domain clones, edits with
// this package, commits and pushes.
package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Kind is an edit rule.
type Kind string

const (
	// KindKustomize sets an images: entry of a kustomization file.
	KindKustomize Kind = "kustomize"
	// KindYAML sets one scalar of a YAML file by its key path.
	KindYAML Kind = "yaml"
)

// Valid reports whether k is an edit rule.
func (k Kind) Valid() bool {
	switch k {
	case KindKustomize, KindYAML:
		return true
	}
	return false
}

// DefaultKustomization is the kustomize rule's file when it names none.
const DefaultKustomization = "kustomization.yaml"

// ErrInvalid: an edit cannot be made as written (the file, the key path or the value is
// not what the rule needs). Retrying does not help; the edit or the manifests change.
var ErrInvalid = errors.New("invalid manifests edit")

// Edit pins one image in one file.
type Edit struct {
	Kind Kind
	// File is the file's path, slash-separated, relative to the edits' directory.
	File string
	// Key is the yaml rule's key path; Name the kustomize rule's images: entry name.
	Key  string
	Name string
	// Repository is where the cluster pulls the image ("ghcr.io/acme/api"); Digest its
	// manifest's digest ("sha256:…").
	Repository string
	Digest     string
}

// Value is what the yaml rule writes: the repository pinned by digest.
func (e Edit) Value() string { return e.Repository + "@" + e.Digest }

// CheckFile says why p cannot be an edit's file ("" when it can): a clean relative path
// inside the repo.
func CheckFile(p string) string {
	if p == "" {
		return "a file is required"
	}
	s := strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && s[1] == ':') {
		return "is absolute; use a path relative to the edits' directory"
	}
	c := path.Clean(s)
	if c != s || c == "." || c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, ".git/") || c == ".git" {
		return "is not a clean path to a file in the repo"
	}
	return ""
}

// segment is one step of a key path: a mapping key, a sequence index, or a sequence item
// selected by one of its mapping's scalar values.
type segment struct {
	key        string
	index      int // -1: none
	selKey     string
	selValue   string
	isIndex    bool
	isSelector bool
}

var (
	keyRe       = regexp.MustCompile(`^[A-Za-z0-9_$-]+$`)
	bracketRe   = regexp.MustCompile(`^\[([0-9]+|[A-Za-z0-9_$-]+=[^\]]+)\]`)
	keyStartRe  = regexp.MustCompile(`^[A-Za-z0-9_$-]+`)
	errKeySyntx = fmt.Errorf("%w: a key path is keys joined by '.', with [n] or [key=value] after a key for a list item (spec.template.spec.containers[name=api].image)", ErrInvalid)
)

// CheckKey checks a key path: keys joined by '.', each followed by any number of [n] (a
// list's item n) or [key=value] (the list item whose key has that value).
func CheckKey(p string) error {
	_, err := parseKey(p)
	return err
}

func parseKey(p string) ([]segment, error) {
	var out []segment
	rest := strings.TrimSpace(p)
	if rest == "" {
		return nil, errKeySyntx
	}
	for rest != "" {
		k := keyStartRe.FindString(rest)
		if k == "" || !keyRe.MatchString(k) {
			return nil, errKeySyntx
		}
		out = append(out, segment{key: k, index: -1})
		rest = rest[len(k):]
		for strings.HasPrefix(rest, "[") {
			m := bracketRe.FindStringSubmatch(rest)
			if m == nil {
				return nil, errKeySyntx
			}
			if n, err := strconv.Atoi(m[1]); err == nil {
				out = append(out, segment{index: n, isIndex: true})
			} else {
				sk, sv, _ := strings.Cut(m[1], "=")
				out = append(out, segment{index: -1, selKey: sk, selValue: sv, isSelector: true})
			}
			rest = rest[len(m[0]):]
		}
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, ".") || len(rest) == 1 {
			return nil, errKeySyntx
		}
		rest = rest[1:]
	}
	return out, nil
}

// Apply makes every edit in the directory dir (each File relative to it) and returns the
// files it changed (an edit whose value is there already changes nothing).
func Apply(dir string, edits []Edit) ([]string, error) {
	var changed []string
	seen := map[string]bool{}
	for _, e := range edits {
		if why := CheckFile(e.File); why != "" {
			return changed, fmt.Errorf("%w: file %q %s", ErrInvalid, e.File, why)
		}
		p := filepath.Join(dir, filepath.FromSlash(e.File))
		data, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			return changed, fmt.Errorf("%w: %s is not in the manifests repo", ErrInvalid, e.File)
		}
		if err != nil {
			return changed, err
		}
		var out []byte
		switch e.Kind {
		case KindKustomize:
			out, err = SetKustomizeImage(data, e.Name, e.Repository, e.Digest)
		case KindYAML:
			out, err = SetYAML(data, e.Key, e.Value())
		default:
			err = fmt.Errorf("%w: rule %q is not %s or %s", ErrInvalid, e.Kind, KindKustomize, KindYAML)
		}
		if err != nil {
			return changed, fmt.Errorf("%s: %w", e.File, err)
		}
		if bytes.Equal(out, data) {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			return changed, err
		}
		if err := os.WriteFile(p, out, fi.Mode().Perm()); err != nil {
			return changed, err
		}
		if !seen[e.File] {
			seen[e.File] = true
			changed = append(changed, e.File)
		}
	}
	return changed, nil
}

// documents splits a YAML stream into its documents' nodes.
func documents(data []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []*yaml.Node
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: does not parse as YAML: %w", ErrInvalid, err)
		}
		docs = append(docs, &n)
	}
	return docs, nil
}

// find walks a document to the node the key path names (nil: it is not there).
func find(n *yaml.Node, segs []segment) *yaml.Node {
	if n.Kind == yaml.DocumentNode {
		if len(n.Content) == 0 {
			return nil
		}
		n = n.Content[0]
	}
	for _, s := range segs {
		switch {
		case s.isIndex:
			if n.Kind != yaml.SequenceNode || s.index >= len(n.Content) {
				return nil
			}
			n = n.Content[s.index]
		case s.isSelector:
			if n.Kind != yaml.SequenceNode {
				return nil
			}
			var hit *yaml.Node
			for _, item := range n.Content {
				if v := mapValue(item, s.selKey); v != nil && v.Kind == yaml.ScalarNode && v.Value == s.selValue {
					hit = item
					break
				}
			}
			if hit == nil {
				return nil
			}
			n = hit
		default:
			n = mapValue(n, s.key)
			if n == nil {
				return nil
			}
		}
	}
	return n
}

// mapValue is the value of key in mapping n (nil: none).
func mapValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// plainSafe is a value written as a plain scalar.
var plainSafe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@:+-]*$`)

// SetYAML sets the one-line scalar the key path names to value, in every document of the
// file where the path is (at least one must have it), in place: only the scalar's own
// characters change (a quoted scalar keeps its quotes).
func SetYAML(data []byte, key, value string) ([]byte, error) {
	segs, err := parseKey(key)
	if err != nil {
		return nil, err
	}
	if !plainSafe.MatchString(value) || strings.Contains(value, ": ") {
		return nil, fmt.Errorf("%w: %q cannot be written as a YAML scalar here", ErrInvalid, value)
	}
	docs, err := documents(data)
	if err != nil {
		return nil, err
	}
	var targets []*yaml.Node
	for _, d := range docs {
		if n := find(d, segs); n != nil {
			if n.Kind != yaml.ScalarNode || n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
				return nil, fmt.Errorf("%w: %s is not a one-line scalar", ErrInvalid, key)
			}
			targets = append(targets, n)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: no document has %s", ErrInvalid, key)
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	// Last first, so earlier offsets hold.
	for i := len(targets) - 1; i >= 0; i-- {
		n := targets[i]
		if n.Value == value {
			continue
		}
		if n.Line < 1 || n.Line > len(lines) {
			return nil, fmt.Errorf("%w: %s: the scalar's position is unknown", ErrInvalid, key)
		}
		line := lines[n.Line-1]
		start := byteOffset(line, n.Column-1)
		end, quote, err := scalarEnd(line, start)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, key, err)
		}
		repl := value
		if quote != 0 {
			repl = string(quote) + value + string(quote)
		}
		var b bytes.Buffer
		b.Write(line[:start])
		b.WriteString(repl)
		b.Write(line[end:])
		lines[n.Line-1] = b.Bytes()
	}
	return bytes.Join(lines, nil), nil
}

// byteOffset is the byte offset of rune column col in line.
func byteOffset(line []byte, col int) int {
	off := 0
	for i := 0; i < col && off < len(line); i++ {
		_, size := utf8.DecodeRune(line[off:])
		off += size
	}
	return off
}

// scalarEnd is where the scalar starting at start in line ends, and its quote (0: plain).
func scalarEnd(line []byte, start int) (int, byte, error) {
	if start >= len(line) {
		return 0, 0, errors.New("the scalar is not where the parser put it")
	}
	switch q := line[start]; q {
	case '"', '\'':
		for i := start + 1; i < len(line); i++ {
			switch {
			case q == '"' && line[i] == '\\':
				i++
			case q == '\'' && line[i] == '\'' && i+1 < len(line) && line[i+1] == '\'':
				i++
			case line[i] == q:
				return i + 1, q, nil
			}
		}
		return 0, 0, errors.New("the quoted scalar does not end on its line")
	}
	end := len(line)
	if i := bytes.Index(line[start:], []byte(" #")); i >= 0 {
		end = start + i
	}
	for end > start && (line[end-1] == '\n' || line[end-1] == '\r' || line[end-1] == ' ' || line[end-1] == '\t') {
		end--
	}
	return end, 0, nil
}

// SetKustomizeImage sets the images: entry named name of a kustomization file to
// newName (when it differs from name) and digest, dropping its newTag; a missing entry
// (or images: list) is added. The file is written back only when that changed it.
func SetKustomizeImage(data []byte, name, newName, digest string) ([]byte, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("%w: the kustomize rule names the image (its name in the manifests)", ErrInvalid)
	}
	docs, err := documents(data)
	if err != nil {
		return nil, err
	}
	if len(docs) != 1 || len(docs[0].Content) == 0 || docs[0].Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: is not a kustomization file (one mapping)", ErrInvalid)
	}
	root := docs[0].Content[0]
	images := mapValue(root, "images")
	if images == nil {
		images = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "images"}, images)
	}
	if images.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%w: images is not a list", ErrInvalid)
	}
	var entry *yaml.Node
	for _, it := range images.Content {
		if v := mapValue(it, "name"); v != nil && v.Value == name {
			entry = it
			break
		}
	}
	changed := false
	if entry == nil {
		entry = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setKey(entry, "name", name)
		images.Content = append(images.Content, entry)
		changed = true
	}
	if newName != "" && newName != name {
		changed = setKey(entry, "newName", newName) || changed
	} else {
		changed = dropKey(entry, "newName") || changed
	}
	changed = dropKey(entry, "newTag") || changed
	changed = setKey(entry, "digest", digest) || changed
	if !changed {
		return data, nil
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(docs[0]); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// setKey sets a mapping's scalar key; false when it had that value already.
func setKey(m *yaml.Node, key, value string) bool {
	if v := mapValue(m, key); v != nil {
		if v.Kind == yaml.ScalarNode && v.Value == value {
			return false
		}
		*v = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
		return true
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
	return true
}

// dropKey removes a mapping's key; false when it had none.
func dropKey(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return true
		}
	}
	return false
}
