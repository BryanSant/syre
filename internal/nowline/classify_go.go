package nowline

import "strings"

// goRules recognises the Go toolchain and its linters.
var goRules = []rule{
	{names: []string{"go"}, fn: classifyGo},
	{names: []string{"gofmt", "goimports", "gofumpt"}, prio: prioLint, line: "formatting"},
	{names: []string{"staticcheck", "golangci-lint", "revive", "govulncheck"}, fn: lintingWith},
}

// classifyGo recognises a go subcommand.
func classifyGo(s step) (int, string) {
	switch s.sub {
	case "test":
		return prioTest, "running tests" + testScope(s.rest[1:], s.c)
	case "build", "install":
		return prioBuild, "building"
	case "vet":
		return prioLint, "running go vet"
	case "mod":
		switch at(s.pos, 1) {
		case "tidy":
			return prioInstall, "tidying go modules"
		case "download", "vendor":
			return prioInstall, "installing deps"
		}
		return prioOther, "go mod " + at(s.pos, 1)
	case "get":
		return prioInstall, "installing deps"
	case "run":
		return prioRun, "running " + runTarget(s.pos[1:], s.c, "go program")
	case "generate":
		return prioBuild, "generating code"
	case "fmt":
		return prioLint, "formatting"
	}
	return prioOther, strings.TrimSpace("go " + s.sub)
}

// lintingWith names the linter a step runs.
func lintingWith(s step) (int, string) {
	return prioLint, "linting (" + s.p + ")"
}
