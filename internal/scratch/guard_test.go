package scratch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// besideTheTarget: a temporary file written next to the file it atomically replaces, so
// the rename stays on one filesystem; every return path removes it.
const besideTheTarget = "written beside the file it replaces, for an atomic rename"

// direct are the os.MkdirTemp and os.CreateTemp calls in syred's code that make their
// file somewhere other than scratch.Dir, and why: "file:function".
var direct = map[string]string{
	"internal/atomicfile/atomicfile.go:Write":                       besideTheTarget,
	"internal/atomicfile/exe.go:ReplaceExecutable":                  besideTheTarget,
	"internal/install/secret.go:writeRestricted":                    besideTheTarget,
	"internal/blob/disk.go:Put":                                     besideTheTarget,
	"internal/oci/layout.go:Write":                                  besideTheTarget,
	"internal/release/fetch.go:WriteVerified":                       besideTheTarget,
	"internal/worker/blob/downloads.go:get":                         besideTheTarget,
	"internal/worker/chat/session_files.go:PlaceSessionFile":        besideTheTarget,
	"internal/worker/daemon_update.go:isDirWritable":                "checks that directory itself is writable",
	"internal/worker/daemon_login.go:prepareSubscriptionOnboarding": "a sign-in's stage, under the state directory, which sweepLoginStages sweeps at start",
	"internal/gitutil/snapshots.go:setAside":                        "holds a person's files a revert set aside, inside the repository; never swept",
}

// Every temporary file or directory syred makes goes in scratch.Dir (its run's own,
// which the next run sweeps when this one could not remove it), or is one of direct: a
// bare os.MkdirTemp("", …) in the OS temp dir is what leaked syre-* directories there.
func TestSyredMakesTemporaryFilesInScratch(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	const mod = "github.com/BryanSant/syre/"
	out, err := exec.Command("go", "list", "-deps", "-f",
		`{{.ImportPath}}|{{.Dir}}|{{join .GoFiles " "}} {{join .IgnoredGoFiles " "}}`, mod+"cmd/syred").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, rest, _ := strings.Cut(line, "|")
		dir, files, _ := strings.Cut(rest, "|")
		if !strings.HasPrefix(pkg, mod) || pkg == mod+"internal/scratch" {
			continue
		}
		for _, name := range strings.Fields(files) {
			path := filepath.Join(dir, name)
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, fn := range tempCalls(t, path) {
				key := rel + ":" + fn
				seen[key] = true
				if _, ok := direct[key]; !ok {
					t.Errorf("%s makes a temporary file outside scratch.Dir: use scratch.MkdirTemp or scratch.CreateTemp", key)
				}
			}
		}
	}
	for key := range direct {
		if !seen[key] {
			t.Errorf("%s is listed in direct but makes no temporary file: drop it", key)
		}
	}
}

// tempCalls lists the functions of the file at path that call os.MkdirTemp or
// os.CreateTemp.
func tempCalls(t *testing.T, path string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == "os" && (sel.Sel.Name == "MkdirTemp" || sel.Sel.Name == "CreateTemp") {
				out = append(out, fd.Name.Name)
			}
			return true
		})
	}
	return out
}
