package pathutil

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEqual(t *testing.T) {
	if !Equal("/a/b/../c/", "/a/c") {
		t.Error("cleaned paths differ")
	}
	if Equal("", "") || Equal("/a", "") {
		t.Error("an empty path equals something")
	}
	if Equal("/a/c", "/a/d") {
		t.Error("different paths are equal")
	}
	folds := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if got := Equal("/Repo/Src", "/repo/src"); got != folds {
		t.Errorf("Equal across case = %v on %s, want %v", got, runtime.GOOS, folds)
	}
	if runtime.GOOS == "windows" && !Equal(`C:\Users\Me\repo`, "c:/users/me/repo") {
		t.Error("Windows paths differing in case and separator are not equal")
	}
}

func TestSameDirThroughSymlinks(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if !SameDir(link, real) || !SameDir(real+string(filepath.Separator), real) {
		t.Error("a symlink and its target are not the same dir")
	}
	if SameDir(real, t.TempDir()) || SameDir(real, "") {
		t.Error("different dirs are the same")
	}
	if !SameDir(filepath.Join(real, "missing"), filepath.Join(real, "x", "..", "missing")) {
		t.Error("a missing path is not compared lexically")
	}
}
