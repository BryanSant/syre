package nowline

import "strings"

// jvmRules recognises JVM, .NET, Apple and other language toolchains, their linters,
// formatters and test runners.
var jvmRules = []rule{
	{names: []string{"mvn", "mvnw", "gradle", "gradlew", "sbt", "lein", "ant", "kotlin"}, fn: classifyJVM},
	{names: []string{"dotnet"}, fn: classifyDotnet},
	{names: []string{"msbuild"}, prio: prioBuild, line: "building"},
	{names: []string{"swift"}, fn: classifySwift},
	{names: []string{"xcodebuild"}, fn: classifyXcodebuild},
	{names: []string{"swiftlint", "ktlint", "detekt", "rubocop", "shellcheck", "hadolint", "markdownlint", "yamllint", "actionlint", "cppcheck", "clang-tidy", "credo", "phpstan", "psalm"}, prio: prioLint, line: "linting"},
	{names: []string{"swiftformat", "shfmt", "terraform-fmt"}, prio: prioLint, line: "formatting"},
	{names: []string{"mix"}, fn: classifyMix},
	{names: []string{"rspec", "minitest", "cucumber", "phpunit", "pest", "codecept", "busted", "prove", "bats", "elm-test", "dart-test"}, fn: runningTests},
}

// classifyJVM recognises a JVM build tool step by the tasks it names.
func classifyJVM(s step) (int, string) {
	p, pos := s.p, s.pos
	var tasks []string
	for _, a := range pos {
		tasks = append(tasks, strings.ToLower(a))
	}
	has := func(names ...string) bool {
		for _, t := range tasks {
			for _, n := range names {
				if t == n || strings.HasSuffix(t, ":"+n) {
					return true
				}
			}
		}
		return false
	}
	switch {
	case has("test", "check", "verify", "integrationtest", "connectedcheck", "testdebugunittest"):
		return prioTest, "running tests"
	case has("build", "package", "compile", "assemble", "install", "jar", "bootjar", "assembledebug", "assemblerelease", "uberjar", "compilejava"):
		return prioBuild, "building"
	case has("dependencies", "dependency:resolve", "dependency:go-offline", "deps", "resolve"):
		return prioInstall, "installing deps"
	case has("run", "bootrun"):
		return prioRun, "running the program"
	case has("spotlessapply", "ktlintformat", "fmt", "scalafmt"):
		return prioLint, "formatting"
	}
	if len(pos) == 0 {
		return prioBuild, "building"
	}
	return prioBuild, p + " " + pos[0]
}

// classifyDotnet recognises a dotnet subcommand.
func classifyDotnet(s step) (int, string) {
	switch s.sub {
	case "test":
		return prioTest, "running tests"
	case "build", "publish", "pack", "msbuild":
		return prioBuild, "building"
	case "restore", "add", "tool":
		return prioInstall, "installing deps"
	case "run", "watch":
		return prioRun, "running the program"
	case "format":
		return prioLint, "formatting"
	}
	return prioOther, "dotnet " + s.sub
}

// classifySwift recognises a swift subcommand.
func classifySwift(s step) (int, string) {
	switch s.sub {
	case "test":
		return prioTest, "running tests"
	case "build":
		return prioBuild, "building"
	case "run":
		return prioRun, "running the program"
	case "package":
		return prioInstall, "resolving packages"
	}
	return prioOther, "swift " + s.sub
}

// classifyXcodebuild tells an xcodebuild test action from a build.
func classifyXcodebuild(s step) (int, string) {
	for _, a := range s.rest {
		if a == "test" || a == "test-without-building" {
			return prioTest, "running tests"
		}
	}
	return prioBuild, "building"
}

// classifyMix recognises a mix task.
func classifyMix(s step) (int, string) {
	switch s.sub {
	case "test":
		return prioTest, "running tests"
	case "deps.get", "deps.update":
		return prioInstall, "installing deps"
	case "compile":
		return prioBuild, "building"
	case "format":
		return prioLint, "formatting"
	}
	return prioOther, "mix " + s.sub
}
