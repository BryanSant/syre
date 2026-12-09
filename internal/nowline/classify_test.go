package nowline

import "testing"

// TestClassify pins the priority and line of at least one step per classifier rule, so
// moving a program between family tables cannot change what it reports.
func TestClassify(t *testing.T) {
	c := Context{Dir: "/home/dev/proj", Home: "/home/dev"}
	cases := []struct {
		cmd  string
		prio int
		want string
	}{
		{"go test ./internal/x", prioTest, "running tests in internal/x"},
		{"go mod download", prioInstall, "installing deps"},
		{"go mod why", prioOther, "go mod why"},
		{"go", prioOther, "go"},
		{"go fmt ./...", prioLint, "formatting"},
		{"goimports -w .", prioLint, "formatting"},
		{"revive ./...", prioLint, "linting (revive)"},
		{"npm run lint", prioLint, "linting"},
		{"node", prioRun, "running node"},
		{"deno run main.ts", prioRun, "running main.ts"},
		{"deno fmt", prioLint, "formatting"},
		{"tsx a.ts", prioRun, "running a.ts"},
		{"mocha test/a.js", prioTest, "running tests in test/a.js"},
		{"playwright install", prioInstall, "installing browsers"},
		{"playwright codegen", prioOther, "playwright codegen"},
		{"ng e2e", prioTest, "running e2e tests"},
		{"ng serve", prioRun, "starting the dev server"},
		{"ng generate", prioOther, "ng generate"},
		{"vue-tsc --noEmit", prioLint, "type-checking"},
		{"next dev", prioRun, "starting the dev server"},
		{"nx run-many -t test", prioBuild, "building"},
		{"esbuild app.ts", prioBuild, "building"},
		{"biome format .", prioLint, "formatting"},
		{"oxlint", prioLint, "linting"},
		{"dprint fmt", prioLint, "formatting"},
		{"py script.py", prioRun, "running script.py"},
		{"nose2 tests/", prioTest, "running tests in tests"},
		{"pipx run x", prioOther, "running x"},
		{"pip list", prioOther, "pip list"},
		{"conda create -n x", prioInstall, "installing deps"},
		{"hatch build", prioBuild, "building"},
		{"rye test", prioTest, "running tests"},
		{"pdm run x", prioOther, "running x"},
		{"isort .", prioLint, "formatting"},
		{"pylint pkg", prioLint, "linting"},
		{"pyright", prioLint, "type-checking"},
		{"cargo bench", prioTest, "running benchmarks"},
		{"cargo doc", prioOther, "cargo doc"},
		{"rustc main.rs", prioBuild, "building"},
		{"zig test a.zig", prioTest, "running tests"},
		{"clang-format -i a.c", prioLint, "formatting"},
		{"mise run test", prioTest, "running tests"},
		{"mise install", prioInstall, "installing tools"},
		{"ninja", prioBuild, "building"},
		{"meson test", prioTest, "running tests"},
		{"meson setup b", prioBuild, "building"},
		{"bazel run //cmd:x", prioRun, "running //cmd:x"},
		{"buck2 build //x", prioBuild, "building"},
		{"lein uberjar", prioBuild, "building"},
		{"gradle bootRun", prioRun, "running the program"},
		{"sbt scalafmt", prioLint, "formatting"},
		{"mvn dependency:resolve", prioInstall, "installing deps"},
		{"kotlin", prioBuild, "building"},
		{"dotnet watch", prioRun, "running the program"},
		{"dotnet format", prioLint, "formatting"},
		{"dotnet new", prioOther, "dotnet new"},
		{"msbuild", prioBuild, "building"},
		{"swift run", prioRun, "running the program"},
		{"swift package resolve", prioInstall, "resolving packages"},
		{"swift repl", prioOther, "swift repl"},
		{"xcodebuild build", prioBuild, "building"},
		{"shellcheck a.sh", prioLint, "linting"},
		{"shfmt -w .", prioLint, "formatting"},
		{"mix compile", prioBuild, "building"},
		{"mix format", prioLint, "formatting"},
		{"mix phx.server", prioOther, "mix phx.server"},
		{"bats test/", prioTest, "running tests in test"},
		{"bundle exec rake", prioBuild, "building"},
		{"bundle", prioInstall, "installing deps"},
		{"gem install rails", prioInstall, "installing deps"},
		{"dart analyze", prioLint, "analyzing"},
		{"dart format .", prioLint, "formatting"},
		{"flutter run", prioRun, "running the program"},
		{"cabal build", prioBuild, "building"},
		{"opam init", prioOther, "opam init"},
		{"apt-get update", prioInstall, "installing deps"},
		{"pacman -Syu", prioInstall, "installing deps"},
		{"winget list", prioOther, "winget list"},
		{"git", prioGit, "git"},
		{"git merge main", prioGitPush, "git merge"},
		{"glab mr list", prioGH, "glab mr list"},
		{"hub", prioGH, "hub"},
		{"ag foo", prioSearch, "searching for foo"},
		{"locate x.conf", prioSearch, "finding files in x.conf"},
		{"gci -Filter *.cs", prioSearch, "finding files in *.cs"},
		{"less a.txt", prioRead, "reading a.txt"},
		{"awk '{print}' a.txt", prioRead, "reading a.txt"},
		{"sed -i", prioRead, "editing files"},
		{"perl -i", prioRead, "editing files"},
		{"perl -pi -e s/a/b/ x.pl", prioRead, "reading x.pl"},
		{"wc", prioRead, "counting lines"},
		{"dir", prioRead, "listing files"},
		{"cmp a b", prioRead, "comparing files"},
		{"yq", prioOther, "running yq"},
		{"touch a.txt", prioFS, "creating a.txt"},
		{"md out", prioFS, "creating out"},
		{"rmdir x", prioFS, "removing x"},
		{"ren a b", prioFS, "moving a"},
		{"robocopy a b", prioFS, "copying a"},
		{"chown u f", prioFS, "changing permissions"},
		{"ln -s a b", prioFS, "linking a"},
		{"tar xzf a.tgz", prioFS, "unpacking archives"},
		{"irm https://x.io", prioRun, "fetching x.io"},
		{"podman build .", prioBuild, "building an image"},
		{"docker pull alpine", prioInstall, "pulling images"},
		{"docker ps", prioOther, "docker ps"},
		{"nerdctl compose build", prioBuild, "building images"},
		{"docker compose logs", prioRun, "docker compose"},
		{"kubectl apply -f x.yaml", prioRun, "kubectl apply"},
		{"terraform", prioRun, "terraform"},
		{"start-sleep 1", prioEcho, "waiting"},
		{"taskkill /f", prioFS, "stopping processes"},
		{"lsof -i", prioRead, "checking processes"},
		{"printf x", prioEcho, "printing"},
		{"which go", prioRead, "looking up go"},
		{"open index.html", prioRun, "opening index.html"},
	}
	for _, tc := range cases {
		t.Run(tc.cmd, func(t *testing.T) {
			prio, got := classify(strip(tokenize(tc.cmd)), c)
			if prio != tc.prio || got != tc.want {
				t.Errorf("classify(%q) = %d %q, want %d %q", tc.cmd, prio, got, tc.prio, tc.want)
			}
		})
	}
}

// TestBuildClassifiersRejectsDuplicates checks that a program listed in two rules fails
// loudly instead of silently taking whichever table loads last.
func TestBuildClassifiersRejectsDuplicates(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("buildClassifiers accepted a program listed twice")
		}
	}()
	buildClassifiers([][]rule{
		{{names: []string{"x"}, prio: prioRun, line: "a"}},
		{{names: []string{"x"}, prio: prioRun, line: "b"}},
	})
}
