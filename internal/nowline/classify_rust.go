package nowline

// rustRules recognises cargo and the native compilers (Rust, C, C++, Zig and other
// languages compiled by one command), and their formatters.
var rustRules = []rule{
	{names: []string{"cargo"}, fn: classifyCargo},
	{names: []string{"rustc", "gcc", "g++", "clang", "clang++", "cc", "c++", "javac", "kotlinc", "swiftc", "zig", "nim", "ghc", "csc", "scalac"}, fn: classifyCompiler},
	{names: []string{"rustfmt", "clang-format"}, prio: prioLint, line: "formatting"},
}

// classifyCargo recognises a cargo subcommand.
func classifyCargo(s step) (int, string) {
	switch s.sub {
	case "test", "t", "nextest":
		return prioTest, "running tests"
	case "build", "b", "check", "c":
		return prioBuild, "building"
	case "run", "r":
		return prioRun, "running the program"
	case "add", "fetch", "install", "update":
		return prioInstall, "installing deps"
	case "clippy":
		return prioLint, "linting (clippy)"
	case "fmt":
		return prioLint, "formatting"
	case "bench":
		return prioTest, "running benchmarks"
	}
	return prioOther, "cargo " + s.sub
}

// classifyCompiler is a compiler step: a build, except zig's test runs.
func classifyCompiler(s step) (int, string) {
	p, sub := s.p, s.sub
	if p == "zig" && sub == "test" || p == "zig" && sub == "build" && at(s.pos, 1) == "test" {
		return prioTest, "running tests"
	}
	return prioBuild, "building"
}
