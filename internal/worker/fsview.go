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
// in, so the browser can show paths from the repo root, and a file's current content
// (governed by OS permissions and, when configured, the daemon's allowed_roots).

// fsRootsTimeout bounds the git calls of one fs.roots request.
const fsRootsTimeout = 10 * time.Second

// fsRoots reports the worker user's home and the git repos of req.Dirs: each toplevel
// named after its main repo (a linked git worktree is named after the repo it belongs to).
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
			name = b // a bare repo's checkout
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

// fsRefusal is why a viewer open was refused: an FSRead* code and a message.
type fsRefusal struct{ code, msg string }

func fsRefuse(err error) *fsRefusal {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &fsRefusal{protocol.FSReadNotFound, "file not found"}
	case errors.Is(err, fs.ErrPermission):
		return &fsRefusal{protocol.FSReadOutside, "permission denied"}
	default:
		return &fsRefusal{protocol.FSReadInvalid, err.Error()}
	}
}

// openViewable opens the regular file at path (absolute) for the file viewer and chat
// thumbnails. Access is governed by the OS user's permissions and, when the daemon
// configures allowed_roots, confined to those folders: the open itself goes through an
// os.Root, so a path component replaced by a symlink after the check can't escape. It
// returns the open file, its resolved path and its stat (always a regular file).
func openViewable(path string, allowed []string) (*os.File, string, fs.FileInfo, *fsRefusal) {
	if !filepath.IsAbs(path) {
		return nil, "", nil, &fsRefusal{protocol.FSReadInvalid, "the path must be absolute"}
	}
	path = filepath.Clean(path)
	outside := &fsRefusal{protocol.FSReadOutside, "outside the folders this machine allows"}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && len(allowed) > 0 && !inside(path, resolveRoots(allowed)) && !inside(path, allowed) {
			return nil, "", nil, outside
		}
		return nil, "", nil, fsRefuse(err)
	}
	stat, open := os.Stat, os.Open
	name := resolved
	if len(allowed) > 0 {
		allowedRoot := containingRoot(resolved, resolveRoots(allowed))
		if allowedRoot == "" {
			return nil, "", nil, outside
		}
		root, err := os.OpenRoot(allowedRoot)
		if err != nil {
			return nil, "", nil, fsRefuse(err)
		}
		defer root.Close()
		if name, err = filepath.Rel(allowedRoot, resolved); err != nil {
			return nil, "", nil, &fsRefusal{protocol.FSReadInvalid, err.Error()}
		}
		stat, open = root.Stat, root.Open
	}
	// Stat before opening: opening a FIFO or a device could block or have effects.
	info, err := stat(name)
	if err != nil {
		return nil, "", nil, fsRefuse(err)
	}
	if info.IsDir() {
		return nil, "", nil, &fsRefusal{protocol.FSReadIsDir, "that is a folder, not a file"}
	}
	if !info.Mode().IsRegular() {
		return nil, "", nil, &fsRefusal{protocol.FSReadInvalid, "that is not a regular file"}
	}
	fh, err := open(name)
	if err != nil {
		return nil, "", nil, fsRefuse(err)
	}
	st, err := fh.Stat()
	if err != nil {
		_ = fh.Close()
		return nil, "", nil, &fsRefusal{protocol.FSReadInvalid, err.Error()}
	}
	if !st.Mode().IsRegular() {
		_ = fh.Close()
		return nil, "", nil, &fsRefusal{protocol.FSReadInvalid, "that is not a regular file"}
	}
	return fh, resolved, st, nil
}

// fsRead reads a file for the viewer (openViewable says what it may open).
func fsRead(req protocol.FSReadRequest, allowed []string) protocol.FSReadResult {
	res := protocol.FSReadResult{Path: req.Path}
	fail := func(code, msg string) protocol.FSReadResult {
		res.Code, res.Error = code, msg
		return res
	}
	fh, resolved, st, refused := openViewable(req.Path, allowed)
	if refused != nil {
		return fail(refused.code, refused.msg)
	}
	defer fh.Close()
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

// fsImage reads a bounded image file (openViewable says what it may open) for chat
// thumbnails (SYR-5FQ0H). Only raster image types are served.
func fsImage(req protocol.FSImageRequest, allowed []string) protocol.FSImageResult {
	res := protocol.FSImageResult{Path: req.Path}
	fail := func(code, msg string) protocol.FSImageResult {
		res.Code, res.Error = code, msg
		return res
	}
	fh, resolved, st, refused := openViewable(strings.TrimSpace(req.Path), allowed)
	if refused != nil {
		return fail(refused.code, refused.msg)
	}
	defer fh.Close()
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
