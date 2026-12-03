package worker

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"

	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// The file viewer's worker side (SYR-AGZBX, SYR-4BX4X): which git repos a session works
// in, so the browser can show paths from the repo root, and a file's current content,
// only inside the session's folders.

// fsRootsTimeout bounds the git calls of one fs.roots request.
const fsRootsTimeout = 10 * time.Second

// fsRoots reports the worker user's home and the git repos of req.Dirs: each toplevel
// named after its main repo (a linked worktree is named after the repo it belongs to).
// A folder reached through a symlink is listed under both spellings.
func fsRoots(req protocol.FSRootsRequest) protocol.FSRootsResult {
	res := protocol.FSRootsResult{Roots: []protocol.FSRoot{}}
	res.Home, _ = os.UserHomeDir()
	ctx, cancel := context.WithTimeout(context.Background(), fsRootsTimeout)
	defer cancel()
	seen := map[string]bool{}
	add := func(path, name string) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		res.Roots = append(res.Roots, protocol.FSRoot{Path: path, Name: name})
	}
	for _, dir := range req.Dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		top, name, ok := repoRoot(ctx, dir)
		if !ok {
			continue
		}
		add(top, name)
		if alias := unresolvedTop(dir, top); alias != "" {
			add(alias, name)
		}
	}
	return res
}

// repoRoot is dir's git toplevel and the name of its main repo.
func repoRoot(ctx context.Context, dir string) (top, name string, ok bool) {
	cmd := executil.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel", "--git-common-dir")
	var out bytes.Buffer
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return "", "", false
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 1 || strings.TrimSpace(lines[0]) == "" {
		return "", "", false
	}
	top = filepath.Clean(filepath.FromSlash(strings.TrimSpace(lines[0])))
	name = filepath.Base(top)
	if len(lines) >= 2 {
		common := filepath.FromSlash(strings.TrimSpace(lines[1]))
		if !filepath.IsAbs(common) {
			common = filepath.Join(dir, common)
		}
		common = filepath.Clean(common)
		if filepath.Base(common) == ".git" {
			name = filepath.Base(filepath.Dir(common))
		} else if b := strings.TrimSuffix(filepath.Base(common), ".git"); b != "" {
			name = b // a bare repo's worktree
		}
	}
	return top, name, true
}

// unresolvedTop is top spelled from dir's unresolved path when dir goes through a
// symlink (macOS /var -> /private/var), else "".
func unresolvedTop(dir, top string) string {
	dir = filepath.Clean(dir)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || resolved == dir {
		return ""
	}
	resolvedTop, err := filepath.EvalSymlinks(top)
	if err != nil {
		resolvedTop = top
	}
	rel, err := filepath.Rel(resolvedTop, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	alias := dir
	if rel != "." {
		for range strings.Split(rel, string(filepath.Separator)) {
			alias = filepath.Dir(alias)
		}
	}
	if alias == top {
		return ""
	}
	if r, err := filepath.EvalSymlinks(alias); err != nil || r != resolvedTop {
		return ""
	}
	return alias
}

// fsRead reads a file for the viewer. The path and the roots are resolved through their
// symlinks and the file must lie inside a root (segment-wise), and inside allowed when
// the daemon restricts its folders.
func fsRead(req protocol.FSReadRequest, allowed []string) protocol.FSReadResult {
	res := protocol.FSReadResult{Path: req.Path}
	fail := func(code, msg string) protocol.FSReadResult {
		res.Code, res.Error = code, msg
		return res
	}
	path := req.Path
	if !filepath.IsAbs(path) {
		return fail(protocol.FSReadInvalid, "the path must be absolute")
	}
	path = filepath.Clean(path)
	roots := resolveRoots(req.Roots)
	if len(roots) == 0 {
		return fail(protocol.FSReadOutside, "outside the session's folder")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Say "missing" only for a path that would be inside.
			if inside(path, roots) || inside(path, req.Roots) {
				return fail(protocol.FSReadNotFound, "file not found")
			}
			return fail(protocol.FSReadOutside, "outside the session's folder")
		}
		return fail(protocol.FSReadInvalid, err.Error())
	}
	openRoot := containingRoot(resolved, roots)
	if openRoot == "" {
		return fail(protocol.FSReadOutside, "outside the session's folder")
	}
	if len(allowed) > 0 {
		allowedRoot := containingRoot(resolved, resolveRoots(allowed))
		if allowedRoot == "" {
			return fail(protocol.FSReadOutside, "outside the folders this machine allows")
		}
		if inside(allowedRoot, []string{openRoot}) {
			openRoot = allowedRoot
		}
	}
	// Root confines the actual open even if a path component is replaced by a
	// symlink after the initial authorization check.
	root, err := os.OpenRoot(openRoot)
	if err != nil {
		return fail(protocol.FSReadInvalid, err.Error())
	}
	defer root.Close()
	rel, err := filepath.Rel(openRoot, resolved)
	if err != nil {
		return fail(protocol.FSReadInvalid, err.Error())
	}
	info, err := root.Stat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(protocol.FSReadNotFound, "file not found")
		}
		return fail(protocol.FSReadInvalid, err.Error())
	}
	if info.IsDir() {
		return fail(protocol.FSReadIsDir, "that is a folder, not a file")
	}
	if !info.Mode().IsRegular() {
		return fail(protocol.FSReadInvalid, "that is not a regular file")
	}
	fh, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(protocol.FSReadNotFound, "file not found")
		}
		return fail(protocol.FSReadInvalid, err.Error())
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return fail(protocol.FSReadInvalid, err.Error())
	}
	if !st.Mode().IsRegular() {
		return fail(protocol.FSReadInvalid, "that is not a regular file")
	}
	res.Size = st.Size()
	res.Modified = st.ModTime().UTC().Format(time.RFC3339Nano)
	res.Version = fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
	if req.Bytes != 0 {
		if req.Bytes < 0 || req.Bytes > protocol.FileReadChunkMax || req.Offset < 0 || req.Offset > st.Size() ||
			req.Version != res.Version {
			return fail(protocol.FSReadInvalid, "invalid range or file changed")
		}
		b := make([]byte, min(req.Bytes, st.Size()-req.Offset))
		if len(b) > 0 {
			if _, err := fh.ReadAt(b, req.Offset); err != nil {
				return fail(protocol.FSReadInvalid, "file changed during transfer")
			}
		}
		after, err := fh.Stat()
		if err != nil || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) {
			return fail(protocol.FSReadInvalid, "file changed during transfer")
		}
		res.Data = b
		return res
	}
	b, err := io.ReadAll(io.LimitReader(fh, protocol.ToolFileReadMax+1))
	if err != nil {
		return fail(protocol.FSReadInvalid, err.Error())
	}
	if len(b) > protocol.ToolFileReadMax {
		cut := protocol.ToolFileReadMax
		for cut > 0 && b[cut]&0xC0 == 0x80 { // on a rune boundary
			cut--
		}
		b, res.Truncated = b[:cut], true
	}
	res.MediaType = fileMediaType(b, resolved)
	res.Binary = !strings.HasPrefix(res.MediaType, "text/")
	if !res.Binary {
		res.Content = chat.Redact(string(b))
	}
	return res
}

// fileMediaType checks known signatures before classifying valid text.
func fileMediaType(b []byte, path string) string {
	if mt := detectImageMIME(b, path); mt != "" {
		if mt != "image/bmp" || (len(b) >= 26 && bytes.Equal(b[6:10], []byte{0, 0, 0, 0})) {
			return mt
		}
	}
	if isSVG(b) {
		return "image/svg+xml"
	}
	switch {
	case bytes.HasPrefix(b, []byte("\x7fELF")), bytes.HasPrefix(b, []byte("MZ")) && bytes.IndexByte(b, 0) >= 0:
		return "application/x-executable"
	case bytes.HasPrefix(b, []byte("7z\xbc\xaf\x27\x1c")):
		return "application/x-7z-compressed"
	case bytes.HasPrefix(b, []byte("Rar!\x1a\x07")):
		return "application/vnd.rar"
	case len(b) >= 262 && string(b[257:262]) == "ustar":
		return "application/x-tar"
	}
	mt := http.DetectContentType(b)
	if strings.HasPrefix(mt, "text/") || mt == "application/octet-stream" || mt == "image/bmp" {
		if isText(b) {
			return "text/plain"
		}
		return "application/octet-stream"
	}
	return mt
}

func isText(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c < 0x20 && !(c >= '\t' && c <= '\r') && c != 0x1b {
			return false
		}
	}
	return true
}

func containingRoot(path string, roots []string) string {
	for _, root := range roots {
		if gitutil.PathContains(root, path) {
			return root
		}
	}
	return ""
}

func isSVG(b []byte) bool {
	d := xml.NewDecoder(bytes.NewReader(b[:min(len(b), 16<<10)]))
	for {
		t, err := d.Token()
		if err != nil {
			return false
		}
		if root, ok := t.(xml.StartElement); ok {
			return root.Name.Local == "svg" && (root.Name.Space == "" || root.Name.Space == "http://www.w3.org/2000/svg")
		}
	}
}

// fsImage reads a bounded image file inside req.Roots (and allowed, when set) for chat
// thumbnails (SYR-5FQ0H). Only raster image types are served.
func fsImage(req protocol.FSImageRequest, allowed []string) protocol.FSImageResult {
	res := protocol.FSImageResult{Path: req.Path}
	fail := func(code, msg string) protocol.FSImageResult {
		res.Code, res.Error = code, msg
		return res
	}
	path := strings.TrimSpace(req.Path)
	if path == "" || !filepath.IsAbs(path) {
		return fail(protocol.FSReadInvalid, "the path must be absolute")
	}
	path = filepath.Clean(path)
	roots := resolveRoots(req.Roots)
	if len(roots) == 0 {
		return fail(protocol.FSReadOutside, "outside the session's folder")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if inside(path, roots) || inside(path, req.Roots) {
				return fail(protocol.FSReadNotFound, "file not found")
			}
			return fail(protocol.FSReadOutside, "outside the session's folder")
		}
		return fail(protocol.FSReadInvalid, err.Error())
	}
	if !inside(resolved, roots) {
		return fail(protocol.FSReadOutside, "outside the session's folder")
	}
	if len(allowed) > 0 && !inside(resolved, resolveRoots(allowed)) {
		return fail(protocol.FSReadOutside, "outside the folders this machine allows")
	}
	fh, err := os.Open(resolved)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(protocol.FSReadNotFound, "file not found")
		}
		return fail(protocol.FSReadInvalid, err.Error())
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return fail(protocol.FSReadInvalid, err.Error())
	}
	if st.IsDir() {
		return fail(protocol.FSReadIsDir, "that is a folder, not a file")
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 || maxBytes > protocol.ChatImageMax {
		maxBytes = protocol.ChatImageMax
	}
	res.Size = st.Size()
	if st.Size() > maxBytes {
		return fail(protocol.FSReadTooLarge, "image exceeds size limit")
	}
	b, err := io.ReadAll(io.LimitReader(fh, maxBytes+1))
	if err != nil {
		return fail(protocol.FSReadInvalid, err.Error())
	}
	if int64(len(b)) > maxBytes {
		res.Size = int64(len(b))
		return fail(protocol.FSReadTooLarge, "image exceeds size limit")
	}
	mt := detectImageMIME(b, resolved)
	if mt == "" {
		return fail(protocol.FSReadInvalid, "not a supported image file")
	}
	res.MediaType = mt
	res.Data = b
	res.Size = int64(len(b))
	return res
}

// detectImageMIME returns the MIME type of an allowed raster image, or "".
func detectImageMIME(b []byte, path string) string {
	if len(b) >= 12 && string(b[4:8]) == "ftyp" {
		brand := string(b[8:12])
		if brand == "avif" || brand == "avis" {
			return "image/avif"
		}
	}
	mt := http.DetectContentType(b)
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/x-icon", "image/vnd.microsoft.icon":
		return mt
	}
	// Some ICO files aren't sniffed by net/http when truncated or non-standard.
	if strings.EqualFold(filepath.Ext(path), ".ico") && len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 1 && b[3] == 0 {
		return "image/x-icon"
	}
	return ""
}

// resolveRoots is the roots that exist, resolved through their symlinks.
func resolveRoots(roots []string) []string {
	var out []string
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		if res, err := filepath.EvalSymlinks(r); err == nil {
			out = append(out, res)
		}
	}
	return out
}

// inside reports whether path is one of roots or below one (segment-wise; case-
// insensitive for Windows drive paths).
func inside(path string, roots []string) bool {
	for _, r := range roots {
		if strings.TrimSpace(r) != "" && gitutil.PathContains(r, path) {
			return true
		}
	}
	return false
}
