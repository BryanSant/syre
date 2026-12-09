package nowline

import "strings"

// buildRules recognises build systems and task runners.
var buildRules = []rule{
	{names: []string{"make", "gmake", "just", "task", "mage", "ninja", "rake", "invoke", "mise"}, fn: classifyTaskRunner},
	{names: []string{"cmake"}, fn: classifyCMake},
	{names: []string{"ctest"}, prio: prioTest, line: "running tests"},
	{names: []string{"meson"}, fn: classifyMeson},
	{names: []string{"bazel", "bazelisk", "buck", "buck2", "pants"}, fn: classifyBazel},
}

// classifyTaskRunner recognises a make-like step by its target; mise also installs
// tools and runs tasks through "mise run".
func classifyTaskRunner(s step) (int, string) {
	p, pos, sub := s.p, s.pos, s.sub
	if p == "mise" && sub == "run" {
		pos = pos[1:]
		sub = at(pos, 0)
	}
	if p == "mise" && (sub == "install" || sub == "use") {
		return prioInstall, "installing tools"
	}
	return classifyTarget(p, sub)
}

// classifyCMake tells a cmake build from configuring one.
func classifyCMake(s step) (int, string) {
	for _, a := range s.rest {
		if a == "--build" {
			return prioBuild, "building"
		}
	}
	return prioBuild, "configuring the build"
}

// classifyMeson tells meson's test runs from builds.
func classifyMeson(s step) (int, string) {
	if s.sub == "test" {
		return prioTest, "running tests"
	}
	return prioBuild, "building"
}

// classifyBazel recognises a bazel-like build tool's test, run or build.
func classifyBazel(s step) (int, string) {
	if s.sub == "test" {
		return prioTest, "running tests"
	}
	if s.sub == "run" {
		return prioRun, "running " + runTarget(s.pos[1:], s.c, "a target")
	}
	return prioBuild, "building"
}

// classifyTarget handles make-like tools by their target.
func classifyTarget(p, target string) (int, string) {
	lt := strings.ToLower(target)
	switch {
	case lt == "" || lt == "all" || lt == "build" || strings.HasPrefix(lt, "build-") || lt == "release" || lt == "dist" || lt == "compile":
		return prioBuild, "building"
	case strings.HasPrefix(lt, "test") || lt == "check" || lt == "spec" || lt == "e2e" || strings.HasSuffix(lt, "-test") || strings.HasSuffix(lt, "_test"):
		if strings.Contains(lt, "e2e") {
			return prioTest, "running e2e tests"
		}
		return prioTest, "running tests"
	case lt == "install" || lt == "deps" || lt == "setup" || lt == "bootstrap" || lt == "vendor":
		return prioInstall, "installing deps"
	case lt == "lint" || lt == "vet" || strings.HasPrefix(lt, "lint"):
		return prioLint, "linting"
	case lt == "fmt" || lt == "format":
		return prioLint, "formatting"
	case lt == "clean":
		return prioFS, "cleaning the build"
	case lt == "run" || lt == "dev" || lt == "serve" || lt == "start":
		return prioRun, "running the program"
	}
	return prioBuild, p + " " + target
}
