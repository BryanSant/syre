package nowline

// The program-name table classify consults. Each family (Go, JavaScript, Python, Rust,
// build systems, JVM/.NET/Apple, package managers, git, search/read, files,
// network/containers) lives in its own classify_<family>.go file as a list of rules.

// step is one command step as a family classifier sees it.
type step struct {
	t    []string // the whole step; t[0] is the command word
	p    string   // the program name (prog of t[0])
	rest []string // the arguments after the command word
	pos  []string // the positional (non-flag) arguments of rest
	sub  string   // the first positional argument, or ""
	c    Context
}

// classifyFn recognises a step of a known program: its priority and line.
type classifyFn func(s step) (int, string)

// rule maps program names to a classifier. A rule with a nil fn is a fixed row: every
// step of those programs gets prio and line.
type rule struct {
	names []string
	prio  int
	line  string
	fn    classifyFn
}

// families lists every family's rules. A program name appears in exactly one rule.
var families = [][]rule{
	goRules,
	jsRules,
	pythonRules,
	rustRules,
	buildRules,
	jvmRules,
	packageRules,
	gitRules,
	readRules,
	fileRules,
	netRules,
}

// classifiers maps a program name to its classifier. It is filled in init, not in its
// declaration, because classifyNode recurses into classify, which reads it.
var classifiers map[string]classifyFn

func init() {
	classifiers = buildClassifiers(families)
}

// buildClassifiers flattens family rules into a program-name map, turning fixed rows
// into classifiers. It panics on a name listed twice, which would make the winner
// depend on table order.
func buildClassifiers(fams [][]rule) map[string]classifyFn {
	out := map[string]classifyFn{}
	for _, rules := range fams {
		for _, r := range rules {
			fn := r.fn
			if fn == nil {
				prio, line := r.prio, r.line
				fn = func(step) (int, string) { return prio, line }
			}
			for _, n := range r.names {
				if _, dup := out[n]; dup {
					panic("nowline: program " + n + " is classified twice")
				}
				out[n] = fn
			}
		}
	}
	return out
}
