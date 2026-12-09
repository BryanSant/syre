package nowline

import "strings"

// pythonRules recognises the Python interpreter, test runners, package and environment
// managers, formatters, linters and type checkers.
var pythonRules = []rule{
	{names: []string{"python", "python3", "py"}, fn: classifyPython},
	{names: []string{"pytest", "py.test", "unittest", "nosetests", "nose2", "tox", "nox", "ward", "behave"}, fn: runningTests},
	{names: []string{"pip", "pip3", "pipx"}, fn: classifyPip},
	{names: []string{"uv", "poetry", "pdm", "pipenv", "hatch", "rye", "conda", "mamba", "micromamba"}, fn: classifyPyProject},
	{names: []string{"ruff"}, fn: classifyRuff},
	{names: []string{"black", "isort", "autopep8", "yapf"}, prio: prioLint, line: "formatting"},
	{names: []string{"flake8", "pylint", "pyflakes", "bandit", "pycodestyle"}, prio: prioLint, line: "linting"},
	{names: []string{"mypy", "pyright", "pytype", "basedpyright"}, prio: prioLint, line: "type-checking"},
}

// classifyPython names the script or inline code a python step runs.
func classifyPython(s step) (int, string) {
	if len(s.pos) == 0 || at(s.rest, 0) == "-c" {
		return prioRun, "running python"
	}
	return prioRun, "running " + runTarget(s.pos, s.c, "python")
}

// classifyPip recognises a pip install.
func classifyPip(s step) (int, string) {
	if s.sub == "install" || s.sub == "download" || s.sub == "sync" {
		return prioInstall, "installing deps"
	}
	return prioOther, s.p + " " + s.sub
}

// classifyPyProject recognises a Python project or environment manager's subcommand.
func classifyPyProject(s step) (int, string) {
	switch s.sub {
	case "sync", "install", "add", "lock", "update", "upgrade", "i", "create", "env":
		return prioInstall, "installing deps"
	case "pip":
		if at(s.pos, 1) == "install" || at(s.pos, 1) == "sync" {
			return prioInstall, "installing deps"
		}
	case "build":
		return prioBuild, "building"
	case "test":
		return prioTest, "running tests"
	}
	return prioOther, strings.TrimSpace(s.p + " " + s.sub)
}

// classifyRuff tells ruff's formatter from its linter.
func classifyRuff(s step) (int, string) {
	if s.sub == "format" {
		return prioLint, "formatting"
	}
	return prioLint, "linting"
}
