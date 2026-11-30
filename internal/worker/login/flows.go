package login

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
)

//go:embed flows/*.json
var builtinFlowsFS embed.FS

// BuiltinFlows parses and compiles every embedded agent login flow shipped in syred.
// Any malformed embedded flow panics immediately so broken definitions are caught by
// unit tests and startup rather than silently falling back at sign-in time.
func BuiltinFlows() []*CompiledFlow {
	entries, err := fs.ReadDir(builtinFlowsFS, "flows")
	if err != nil {
		panic(fmt.Sprintf("login: read embedded flows: %v", err))
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	out := make([]*CompiledFlow, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(builtinFlowsFS, "flows/"+name)
		if err != nil {
			panic(fmt.Sprintf("login: read embedded flow %s: %v", name, err))
		}
		cf, err := ParseFlow(raw)
		if err != nil {
			panic(fmt.Sprintf("login: invalid embedded flow %s: %v", name, err))
		}
		out = append(out, cf)
	}
	return out
}
