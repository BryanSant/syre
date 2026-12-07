package provenance

import (
	"slices"
	"testing"
)

func TestParsePatch(t *testing.T) {
	patch := `diff --git a/a.go b/a.go
index 1111111..2222222 100644
--- a/a.go
+++ b/a.go
@@ -4 +4 @@ func A() int {
-	return 1
+	return 10
@@ -9,0 +10,3 @@ func B() {
+++ not a header
+
+--- nor this
diff --git a/old.go b/new.go
similarity index 90%
rename from old.go
rename to new.go
index 3333333..4444444 100644
--- a/old.go
+++ b/new.go
@@ -1,2 +1 @@
-x
-y
+z
\ No newline at end of file
diff --git a/gone.go b/gone.go
deleted file mode 100644
index 5555555..0000000
--- a/gone.go
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/img.png b/img.png
new file mode 100644
index 0000000..6666666
Binary files /dev/null and b/img.png differ
diff --git "a/sp ace\tx.go" "b/sp ace\tx.go"
new file mode 100644
index 0000000..7777777
--- /dev/null
+++ "b/sp ace\tx.go"
@@ -0,0 +1 @@
+hello
`
	files := ParsePatch(patch)
	if len(files) != 5 {
		t.Fatalf("files %+v", files)
	}
	a := files[0]
	if a.Path != "a.go" || len(a.Hunks) != 2 || a.Hunks[0].NewStart != 4 || a.Hunks[0].NewCount != 1 || a.Hunks[0].OldCount != 1 ||
		!slices.Equal(a.Hunks[0].Added, []string{"\treturn 10"}) {
		t.Fatalf("a.go %+v", a)
	}
	if h := a.Hunks[1]; h.OldStart != 9 || h.OldCount != 0 || h.NewStart != 10 || h.NewCount != 3 ||
		!slices.Equal(h.Added, []string{"++ not a header", "", "--- nor this"}) {
		t.Fatalf("a.go's second hunk %+v", h)
	}
	if r := files[1]; r.Path != "new.go" || r.OldPath != "old.go" || len(r.Hunks) != 1 || !slices.Equal(r.Hunks[0].Added, []string{"z"}) {
		t.Fatalf("rename %+v", r)
	}
	if g := files[2]; g.Path != "gone.go" || len(g.Hunks) != 1 || g.Hunks[0].NewCount != 0 || len(g.Hunks[0].Added) != 0 {
		t.Fatalf("deletion %+v", g)
	}
	if b := files[3]; !b.Binary || len(b.Hunks) != 0 {
		t.Fatalf("binary %+v", b)
	}
	if q := files[4]; q.Path != "sp ace\tx.go" || !slices.Equal(q.Hunks[0].Added, []string{"hello"}) {
		t.Fatalf("quoted %+v", q)
	}
}

func TestNormalizeAndFingerprint(t *testing.T) {
	if got := Normalize("  \treturn   x +\t1  "); got != "return x + 1" {
		t.Fatalf("normalize %q", got)
	}
	if Fingerprint("\treturn x + 1") != Fingerprint("return  x + 1   ") || Fingerprint("return x + 1") == Fingerprint("return x + 2") {
		t.Fatal("fingerprints must ignore whitespace and see text")
	}
	if fp := Fingerprint("return 1"); len(fp) != 16 {
		t.Fatalf("fingerprint %q", fp)
	}
	for _, trivial := range []string{"", "   ", "}", "});", "*/", "{", "\t)"} {
		if Fingerprint(trivial) != "" || !Trivial(Normalize(trivial)) {
			t.Errorf("%q should be trivial", trivial)
		}
	}
	if Trivial("x") || Trivial("0") {
		t.Error("letters and digits are not trivial")
	}
	if HunkHash([]string{"a  b", "c"}) != HunkHash([]string{" a b", "c "}) || HunkHash([]string{"a", "b"}) == HunkHash([]string{"ab"}) {
		t.Error("hunk hashes see normalized lines, one per line")
	}
}

func hunkOf(id int64, lines, before, after []string) Hunk {
	return Hunk{ID: id, Lines: Fingerprints(lines), Before: Fingerprints(before), After: Fingerprints(after)}
}

func TestMatchWindow(t *testing.T) {
	body := []string{"func Rotate() error {", "\ttoken := next()", "\treturn save(token)", "}"}
	newer := hunkOf(2, []string{"\treturn save(token)"}, []string{"func Other() error {", "\tx := y()"}, []string{"}"})
	older := hunkOf(1, body, []string{"package auth", ""}, []string{""})

	// The line with its own neighbours: the newer hunk holds the line but its window
	// disagrees (0 of 2), so the older one, whose window agrees, is named.
	w := Window{Line: "return save(token)", Before: []string{"func Rotate() error {", "    token := next()"}, After: []string{"}"}}
	m, ok := MatchWindow(w, []Hunk{newer, older})
	if !ok || m.Hunk.ID != 1 || m.Offset != 2 || m.Context != 2 || m.Of != 2 {
		t.Fatalf("match %+v %v", m, ok)
	}

	// Without a window the newest hunk that holds the line wins.
	m, ok = MatchWindow(Window{Line: "return save(token)"}, []Hunk{newer, older})
	if !ok || m.Hunk.ID != 2 || m.Of != 0 {
		t.Fatalf("match without a window %+v %v", m, ok)
	}

	// A line no hunk holds.
	if _, ok := MatchWindow(Window{Line: "return nil"}, []Hunk{newer, older}); ok {
		t.Fatal("matched a line no hunk holds")
	}

	// A trivial line needs two agreeing neighbours.
	brace := Window{Line: "}", Before: []string{"token := next()", "return save(token)"}}
	if m, ok := MatchWindow(brace, []Hunk{older}); !ok || m.Offset != 3 || m.Context != 2 {
		t.Fatalf("brace %+v %v", m, ok)
	}
	if _, ok := MatchWindow(Window{Line: "}", Before: []string{"return save(token)"}}, []Hunk{older}); ok {
		t.Fatal("a brace with one agreeing neighbour matched")
	}
}

func TestSnip(t *testing.T) {
	if got := Snip("  Rotate\n refresh\ttokens  ", 100); got != "Rotate refresh tokens" {
		t.Fatalf("snip %q", got)
	}
	if got := Snip("abcdef", 4); got != "abc…" {
		t.Fatalf("snip cut %q", got)
	}
}
