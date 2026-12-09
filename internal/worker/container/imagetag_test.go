package container

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildInputs(t *testing.T) {
	cf := "FROM python:3.13\n" +
		"COPY requirements.txt /app/\n" +
		"copy --chown=app ./src \\\n  ./lib /app/\n" +
		"COPY --from=builder /out/bin /usr/bin/\n" +
		`ADD ["conf/app.toml", "/etc/app/"]` + "\n" +
		"ADD https://example.com/x.tgz /tmp/\n" +
		"RUN pip install -r /app/requirements.txt\n"
	got := buildInputs([]byte(cf))
	want := []string{"requirements.txt", "./src", "./lib", "conf/app.toml"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The image is rebuilt when a file the Containerfile copies changes, and only then.
func TestImageTagFollowsTheBuildInputs(t *testing.T) {
	ctx := context.Background()
	for _, inGit := range []bool{true, false} {
		dir := t.TempDir()
		write := func(name, body string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cf := []byte("FROM python:3.13\nCOPY requirements.txt /app/\n")
		write("Containerfile", string(cf))
		write("requirements.txt", "flask==3.0\n")
		write("README.md", "hello\n")
		if inGit {
			if _, err := exec.LookPath("git"); err != nil {
				t.Skip("git is not installed")
			}
			for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init"}} {
				if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
		}
		tag := func() string {
			t.Helper()
			tag, err := imageTag(ctx, "Containerfile", cf, dir)
			if err != nil {
				t.Fatal(err)
			}
			return tag
		}
		first := tag()
		write("README.md", "changed\n")
		if got := tag(); got != first {
			t.Errorf("git=%v: a file the build does not copy changed the tag", inGit)
		}
		write("requirements.txt", "flask==3.1\n")
		if got := tag(); got == first {
			t.Errorf("git=%v: a changed requirements.txt kept the tag", inGit)
		}
	}
}
