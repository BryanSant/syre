package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestFSReadContainment(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "syre")
	sibling := filepath.Join(base, "syre2")
	for _, d := range []string{filepath.Join(root, "sub"), sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "sub", "a.txt"), "hello")
	write(filepath.Join(sibling, "secret.txt"), "no")
	write(filepath.Join(root, "bin"), "a\x00b")
	if err := os.Symlink(filepath.Join(sibling, "secret.txt"), filepath.Join(root, "escape")); err != nil {
		t.Skip("no symlinks:", err)
	}
	roots := []string{root}

	// Without daemon allowed_roots, any readable regular file is allowed (even outside
	// req.Roots or when req.Roots is empty/unexpanded like "~").
	res := fsRead(protocol.FSReadRequest{Path: filepath.Join(root, "sub", "a.txt"), Roots: roots}, nil)
	if res.Code != "" || res.Content != "hello" || res.Size != 5 {
		t.Fatalf("inside = %+v", res)
	}
	for name, path := range map[string]string{
		"sibling":        filepath.Join(sibling, "secret.txt"),
		"symlink":        filepath.Join(root, "escape"),
		"dot-dot":        filepath.Join(root, "sub") + string(filepath.Separator) + ".." + string(filepath.Separator) + ".." + string(filepath.Separator) + "syre2" + string(filepath.Separator) + "secret.txt",
	} {
		if res := fsRead(protocol.FSReadRequest{Path: path, Roots: []string{"~"}}, nil); res.Code != "" || res.Content != "no" {
			t.Errorf("%s without allowed_roots: %+v", name, res)
		}
	}
	if res := fsRead(protocol.FSReadRequest{Path: filepath.Join(sibling, "nope.txt"), Roots: roots}, nil); res.Code != protocol.FSReadNotFound {
		t.Errorf("missing without allowed_roots = %+v", res)
	}
	if res := fsRead(protocol.FSReadRequest{Path: filepath.Join(root, "nope.txt"), Roots: roots}, nil); res.Code != protocol.FSReadNotFound {
		t.Errorf("missing = %+v", res)
	}
	if res := fsRead(protocol.FSReadRequest{Path: filepath.Join(root, "sub"), Roots: roots}, nil); res.Code != protocol.FSReadIsDir {
		t.Errorf("dir = %+v", res)
	}
	if res := fsRead(protocol.FSReadRequest{Path: filepath.Join(root, "bin"), Roots: roots}, nil); !res.Binary || res.Content != "" {
		t.Errorf("binary = %+v", res)
	}
	if res := fsRead(protocol.FSReadRequest{Path: "sub/a.txt", Roots: roots}, nil); res.Code != protocol.FSReadInvalid {
		t.Errorf("relative = %+v", res)
	}
	// When the daemon configures allowed_roots, reads are confined to those roots.
	for name, path := range map[string]string{
		"sibling prefix": filepath.Join(sibling, "secret.txt"),
		"symlink escape": filepath.Join(root, "escape"),
		"dot-dot":        filepath.Join(root, "sub") + string(filepath.Separator) + ".." + string(filepath.Separator) + ".." + string(filepath.Separator) + "syre2" + string(filepath.Separator) + "secret.txt",
		"missing out":    filepath.Join(sibling, "nope.txt"),
	} {
		if res := fsRead(protocol.FSReadRequest{Path: path}, []string{root}); res.Code != protocol.FSReadOutside || res.Content != "" {
			t.Errorf("allowed_roots %s: %+v", name, res)
		}
	}
	if res := fsRead(protocol.FSReadRequest{Path: filepath.Join(root, "sub", "a.txt")}, []string{root}); res.Code != "" || res.Content != "hello" {
		t.Errorf("inside allowed_roots = %+v", res)
	}
	big := filepath.Join(root, "big.txt")
	write(big, strings.Repeat("é", protocol.ToolFileReadMax))
	if res := fsRead(protocol.FSReadRequest{Path: big, Roots: roots}, nil); !res.Truncated || len(res.Content) > protocol.ToolFileReadMax || !strings.HasPrefix(strings.Repeat("é", protocol.ToolFileReadMax), res.Content) {
		t.Errorf("big: truncated %v, %d bytes", res.Truncated, len(res.Content))
	}
}

func TestFSRootsWorktreeName(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "myrepo")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(base, "tickets", "T1", "wt-folder")
	runGit(t, repo, "worktree", "add", "-q", "-b", "feature", wt)
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}

	res := fsRoots(protocol.FSRootsRequest{Dirs: []string{filepath.Join(repo, "sub"), wt, plain, wt}})
	if res.Home == "" {
		t.Error("no home")
	}
	resolvedRepo, _ := filepath.EvalSymlinks(repo)
	resolvedWT, _ := filepath.EvalSymlinks(wt)
	want := map[string]string{resolvedRepo: "myrepo", resolvedWT: "myrepo"}
	if resolvedRepo != repo {
		// t.TempDir under a symlink (macOS /var): both spellings are listed.
		want[repo], want[wt] = "myrepo", "myrepo"
	}
	got := map[string]string{}
	for _, r := range res.Roots {
		if _, dup := got[r.Path]; dup {
			t.Errorf("duplicate root %s", r.Path)
		}
		got[r.Path] = r.Name
	}
	if len(got) != len(want) {
		t.Fatalf("roots = %+v, want %v", res.Roots, want)
	}
	for p, n := range want {
		if got[p] != n {
			t.Errorf("root %s = %q, want %q (all: %+v)", p, got[p], n, res.Roots)
		}
	}
}

func TestStripObservedToolDetail(t *testing.T) {
	detail := map[string]bool{}
	ev := protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "c1", Kind: "edit", FullInput: "full"}}
	stripToolDetail(&ev, detail)
	if ev.ToolCall.FullInput != "" || !ev.ToolCall.HasDetail || !detail["c1"] {
		t.Fatalf("start = %+v", ev.ToolCall)
	}
	// The call's later event (no full input) is marked too.
	later := protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "c1", Kind: "edit", Status: "completed"}}
	orig := later.ToolCall
	stripToolDetail(&later, detail)
	if !later.ToolCall.HasDetail || orig.HasDetail {
		t.Fatalf("later = %+v (original changed: %v)", later.ToolCall, orig.HasDetail)
	}
	other := protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "c2", Kind: "read"}}
	if stripToolDetail(&other, detail); other.ToolCall.HasDetail {
		t.Fatal("unrelated call marked")
	}
}

func TestObservedToolDetail(t *testing.T) {
	h := newObsHarness(t, nil)
	content := strings.Repeat("z", 3000)
	lines := `{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"write it"},"uuid":"u1","timestamp":"2026-11-20T21:59:44.669Z","cwd":"/work/demo","sessionId":"s1"}
{"parentUuid":"u1","isSidechain":false,"type":"assistant","message":{"id":"m1","role":"assistant","model":"m","content":[{"type":"tool_use","id":"tu1","name":"Write","input":{"file_path":"/work/demo/a.txt","content":"` + content + `"}}]},"uuid":"a1","timestamp":"2026-11-20T21:59:45.000Z","cwd":"/work/demo","sessionId":"s1"}
{"parentUuid":"a1","isSidechain":false,"type":"user","message":{"role":"user","content":[{"tool_use_id":"tu1","type":"tool_result","content":"ok"}]},"uuid":"u2","timestamp":"2026-11-20T21:59:46.000Z","cwd":"/work/demo","sessionId":"s1"}
`
	h.write("projects/-work-demo/s1.jsonl", lines, h.now)
	h.poll()
	res := h.o.Transcript(t.Context(), protocol.ObservedTranscriptRequest{ExternalID: "s1"})
	var calls []protocol.AgentToolCall
	for _, ev := range res.Events {
		if ev.ToolCall != nil {
			calls = append(calls, *ev.ToolCall)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %+v (%s)", calls, res.Reason)
	}
	for _, c := range calls {
		if c.FullInput != "" || !c.HasDetail {
			t.Fatalf("relayed call = %+v", c)
		}
	}
	d := h.o.ToolDetail(t.Context(), protocol.ObservedToolDetailRequest{ExternalID: "s1", CallID: "tu1"})
	if !d.Found || !strings.Contains(d.Input, content) {
		t.Fatalf("detail = found %v, %d bytes (%s)", d.Found, len(d.Input), d.Reason)
	}
	if d := h.o.ToolDetail(t.Context(), protocol.ObservedToolDetailRequest{ExternalID: "s1", CallID: "nope"}); d.Found {
		t.Fatal("unknown call found")
	}
}

func TestFSImageContainmentAndCap(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	sibling := filepath.Join(base, "other")
	for _, d := range []string{root, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	png := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
	shot := filepath.Join(root, "shot.png")
	if err := os.WriteFile(shot, png, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, "secret.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "not.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "xss.svg"), []byte("<svg><script>alert(1)</script></svg>"), 0o644); err != nil {
		t.Fatal(err)
	}
	roots := []string{root}

	res := fsImage(protocol.FSImageRequest{Path: shot, Roots: roots}, nil)
	if res.Code != "" || res.MediaType != "image/png" || len(res.Data) != len(png) || res.Size != int64(len(png)) {
		t.Fatalf("valid png = %+v", res)
	}
	if res := fsImage(protocol.FSImageRequest{Path: shot, Roots: roots, MaxBytes: 10}, nil); res.Code != protocol.FSReadTooLarge {
		t.Errorf("too large = %+v", res)
	}
	if res := fsImage(protocol.FSImageRequest{Path: filepath.Join(sibling, "secret.png"), Roots: roots}, nil); res.Code != "" || res.MediaType != "image/png" {
		t.Errorf("outside session root without allowed_roots = %+v", res)
	}
	if res := fsImage(protocol.FSImageRequest{Path: filepath.Join(sibling, "secret.png")}, []string{root}); res.Code != protocol.FSReadOutside {
		t.Errorf("outside allowed_roots = %+v", res)
	}
	if res := fsImage(protocol.FSImageRequest{Path: filepath.Join(root, "nope.png"), Roots: roots}, nil); res.Code != protocol.FSReadNotFound {
		t.Errorf("missing = %+v", res)
	}
	if res := fsImage(protocol.FSImageRequest{Path: filepath.Join(root, "not.txt"), Roots: roots}, nil); res.Code != protocol.FSReadInvalid {
		t.Errorf("text file = %+v", res)
	}
	if res := fsImage(protocol.FSImageRequest{Path: filepath.Join(root, "xss.svg"), Roots: roots}, nil); res.Code != protocol.FSReadInvalid {
		t.Errorf("svg file = %+v", res)
	}
}

func TestFSReadFileTypesAndOriginalBytes(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name, data, media string
		binary            bool
	}{
		{"script", "#!/bin/sh\nprintf 'hello'\n", "text/plain", false},
		{"icon", `<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`, "image/svg+xml", true},
		{"archive.md", "PK\x03\x04\x00\xff", "application/zip", true},
		{"bpm-notes", "BMP notes are text", "text/plain", false},
		{"unknown", "\x01\x02\x03", "application/octet-stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.name)
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			req := protocol.FSReadRequest{Path: path, Roots: []string{root}}
			meta := fsRead(req, nil)
			if meta.Code != "" || meta.MediaType != tc.media || meta.Binary != tc.binary ||
				meta.Size != int64(len(tc.data)) || meta.Modified == "" || meta.Version == "" {
				t.Fatalf("unexpected metadata: %+v", meta)
			}
			req.Bytes, req.Offset, req.Version = 2, 1, meta.Version
			if chunk := fsRead(req, nil); chunk.Code != "" || string(chunk.Data) != tc.data[1:3] {
				t.Fatalf("unexpected chunk: %+v", chunk)
			}
			if err := os.WriteFile(path, []byte(tc.data+"more"), 0o600); err != nil {
				t.Fatal(err)
			}
			if chunk := fsRead(req, nil); chunk.Code == "" || len(chunk.Data) != 0 {
				t.Fatalf("served changed file: %+v", chunk)
			}
		})
	}
}

func TestNormalizeFSListPath(t *testing.T) {
	cases := []struct {
		raw, goos, home, want string
	}{
		{"", "linux", "/home/bryan", "/home/bryan"},
		{"~/src/oss", "linux", "/home/bryan", filepath.Join("/home/bryan", "src/oss")},
		{"/c/Users/Bryan/src/oss/test.txt", "windows", `C:\Users\Bryan`, `C:\Users\Bryan\src\oss\test.txt`},
		{"/D/work", "windows", `C:\Users\Bryan`, `D:\work`},
		{"/c", "windows", `C:\Users\Bryan`, `C:\`},
		{"/c/", "windows", `C:\Users\Bryan`, `C:\`},
		{"/c/Users/Bryan", "linux", "/home/bryan", "/c/Users/Bryan"},
	}
	for _, tc := range cases {
		if got := normalizeFSListPath(tc.raw, tc.goos, tc.home); got != tc.want {
			t.Errorf("normalizeFSListPath(%q, %q, %q) = %q, want %q", tc.raw, tc.goos, tc.home, got, tc.want)
		}
	}
}
