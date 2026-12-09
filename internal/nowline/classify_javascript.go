package nowline

import "strings"

// jsRules recognises JavaScript and TypeScript runtimes, package managers, test
// runners, bundlers and linters.
var jsRules = []rule{
	{names: []string{"npm", "pnpm", "yarn", "bun"}, fn: classifyNode},
	{names: []string{"node", "deno", "tsx", "ts-node"}, fn: classifyJSRuntime},
	{names: []string{"jest", "vitest", "mocha", "ava", "karma", "tap", "jasmine", "cypress", "wdio"}, fn: runningTests},
	{names: []string{"playwright"}, fn: classifyPlaywright},
	{names: []string{"ng"}, fn: classifyAngular},
	{names: []string{"tsc", "vue-tsc"}, fn: classifyTSC},
	{names: []string{"vite", "next", "nuxt", "astro", "remix", "svelte-kit"}, fn: classifyDevServer},
	{names: []string{"webpack", "esbuild", "rollup", "parcel", "turbo", "nx", "swc"}, fn: classifyBundler},
	{names: []string{"eslint", "biome", "oxlint", "stylelint", "tslint", "standard", "xo"}, fn: classifyJSLint},
	{names: []string{"prettier", "dprint"}, prio: prioLint, line: "formatting"},
}

// runningTests is a test runner's step, scoped to the file or directory it names. The
// test runners of every family share it.
func runningTests(s step) (int, string) {
	return prioTest, "running tests" + testScope(s.rest, s.c)
}

// classifyJSRuntime recognises node, deno, tsx and ts-node steps.
func classifyJSRuntime(s step) (int, string) {
	p, sub, pos := s.p, s.sub, s.pos
	if p == "deno" && sub == "test" {
		return prioTest, "running tests"
	}
	if p == "deno" && (sub == "lint" || sub == "fmt") {
		return prioLint, map[string]string{"lint": "linting", "fmt": "formatting"}[sub]
	}
	if p == "deno" && sub == "run" {
		pos = pos[1:]
	}
	return prioRun, "running " + runTarget(pos, s.c, p)
}

// classifyPlaywright recognises a playwright subcommand.
func classifyPlaywright(s step) (int, string) {
	if s.sub == "test" {
		return prioTest, "running e2e tests"
	}
	if s.sub == "install" {
		return prioInstall, "installing browsers"
	}
	return prioOther, "playwright " + s.sub
}

// classifyAngular recognises an ng subcommand.
func classifyAngular(s step) (int, string) {
	switch s.sub {
	case "test":
		return prioTest, "running tests"
	case "e2e":
		return prioTest, "running e2e tests"
	case "build":
		return prioBuild, "building"
	case "serve":
		return prioRun, "starting the dev server"
	case "lint":
		return prioLint, "linting"
	}
	return prioOther, "ng " + s.sub
}

// classifyTSC tells a type-check (--noEmit) from a build.
func classifyTSC(s step) (int, string) {
	for _, a := range s.rest {
		if a == "--noEmit" || a == "--noemit" {
			return prioLint, "type-checking"
		}
	}
	return prioBuild, "building"
}

// classifyDevServer tells a framework CLI's build from its dev server.
func classifyDevServer(s step) (int, string) {
	if s.sub == "build" {
		return prioBuild, "building"
	}
	return prioRun, "starting the dev server"
}

// classifyBundler tells a bundler or monorepo runner's test task from a build.
func classifyBundler(s step) (int, string) {
	p, sub := s.p, s.sub
	if sub == "test" || (p == "turbo" || p == "nx") && strings.Contains(sub, "test") {
		return prioTest, "running tests"
	}
	return prioBuild, "building"
}

// classifyJSLint tells biome's formatter from linting.
func classifyJSLint(s step) (int, string) {
	if s.p == "biome" && s.sub == "format" {
		return prioLint, "formatting"
	}
	return prioLint, "linting"
}

// classifyNode recognises npm, pnpm, yarn and bun steps by subcommand or script name.
func classifyNode(s step) (int, string) {
	p, pos, c := s.p, s.pos, s.c
	sub := s.sub
	script := sub
	if sub == "run" || sub == "run-script" {
		script = at(pos, 1)
	}
	lowerScript := strings.ToLower(script)
	switch {
	case sub == "test" || sub == "t" || sub == "tst" || strings.HasPrefix(lowerScript, "test") || strings.HasSuffix(lowerScript, ":test"):
		if strings.Contains(lowerScript, "e2e") {
			return prioTest, "running e2e tests"
		}
		return prioTest, "running tests"
	case strings.Contains(lowerScript, "e2e"):
		return prioTest, "running e2e tests"
	case sub == "install" || sub == "i" || sub == "ci" || sub == "add" || sub == "update" || sub == "upgrade" || sub == "up" ||
		(p == "yarn" && sub == "") || (p == "bun" && sub == "") || sub == "rebuild":
		return prioInstall, "installing deps"
	case strings.HasPrefix(lowerScript, "build") || strings.HasSuffix(lowerScript, ":build"):
		return prioBuild, "building"
	case strings.HasPrefix(lowerScript, "lint"):
		return prioLint, "linting"
	case strings.HasPrefix(lowerScript, "typecheck") || strings.HasPrefix(lowerScript, "type-check") || lowerScript == "tsc" || lowerScript == "check":
		return prioLint, "type-checking"
	case strings.HasPrefix(lowerScript, "format") || lowerScript == "fmt" || lowerScript == "prettier":
		return prioLint, "formatting"
	case lowerScript == "start" || lowerScript == "dev" || lowerScript == "serve" || lowerScript == "preview" || lowerScript == "watch":
		return prioRun, "starting the dev server"
	case sub == "exec" || sub == "x":
		if len(pos) > 1 {
			return classify(strip(pos[1:]), c)
		}
	case p == "bun" && (strings.HasSuffix(script, ".ts") || strings.HasSuffix(script, ".js")):
		return prioRun, "running " + ShortPath(script, c)
	case sub == "run" && script != "":
		return prioRun, p + " run " + script
	case script == "":
		return prioOther, p
	}
	if p == "pnpm" || p == "yarn" || p == "bun" {
		// "pnpm lint", "yarn build": scripts without run.
		return prioRun, p + " " + script
	}
	return prioOther, strings.TrimSpace(p + " " + sub)
}
