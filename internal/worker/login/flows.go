package login

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"sync"

	"github.com/BryanSant/syre/internal/protocol"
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

// builtinFlowKinds maps each agent with a built-in flow to its candidate kinds.
var builtinFlowKinds = sync.OnceValue(func() map[string][]protocol.LoginFlowKind {
	out := map[string][]protocol.LoginFlowKind{}
	for _, f := range BuiltinFlows() {
		if !slices.Contains(out[f.Agent], f.Kind) {
			out[f.Agent] = append(out[f.Agent], f.Kind)
		}
	}
	return out
})

// FlowKinds returns the kinds of sign-in agent's built-in flows can walk the user
// through, each once, in the order of the embedded flow files. An agent may have
// several flows, picked at sign-in time by what its CLI shows (grok: device_link or
// browser_link), so this is the set the browser lays out room for before the login
// starts. An agent with no built-in flow gets an empty, non-nil list.
func FlowKinds(agent string) []protocol.LoginFlowKind {
	kinds := builtinFlowKinds()[agent]
	if kinds == nil {
		return []protocol.LoginFlowKind{}
	}
	return slices.Clone(kinds)
}
