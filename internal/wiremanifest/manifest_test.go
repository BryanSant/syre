package wiremanifest

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite web/src/core/models/wire-manifest.json")

const (
	modulePath   = "github.com/BryanSant/syre"
	internalRoot = "../../internal"
	manifestPath = "../../web/src/core/models/wire-manifest.json"
)

// wirePackages are the packages (relative to internal/) whose JSON types the hub
// sends the web, and so the packages the TypeScript models mirror.
var wirePackages = []string{
	"agentprofile",
	"agentupdate",
	"alert",
	"alert/alerthttp",
	"audit",
	"capacity",
	"controller",
	"decision",
	"deploy",
	"deploy/deployhttp",
	"epic",
	"epic/epichttp",
	"fleetapi",
	"fleetupdate",
	"forge",
	"githost",
	"githost/githostapi",
	"githost/githosthttp",
	"hubchat",
	"incident",
	"incident/incidenthttp",
	"machineauth",
	"maintenance",
	"maintenance/maintenancehttp",
	"observed",
	"observed/observedhttp",
	"pipeline",
	"pipeline/pipelinehttp",
	"placement",
	"policy",
	"protocol",
	"provenance",
	"provenance/provenancehttp",
	"question",
	"question/questionhttp",
	"registry",
	"registry/registryapi",
	"registry/registryhttp",
	"release",
	"review",
	"review/reviewhttp",
	"runbook",
	"runbook/runbookhttp",
	"sessionmove",
	"snapshot",
	"snapshot/snapshothttp",
	"stall",
	"store",
	"subscription",
	"tracker",
	"transfer/broker",
}

// Manifest is the checked-in description of the Go wire types.
type Manifest struct {
	// Structs maps "pkg.Name" to the struct's JSON fields.
	Structs map[string]map[string]Field `json:"structs"`
	// Enums maps "pkg.Name" to the sorted const members of a string type.
	Enums map[string][]string `json:"enums"`
}

// Field is one JSON member of a struct.
type Field struct {
	// Type is the Go type, package-qualified by the path relative to internal/
	// for module types ("protocol.TaskStatus", "[]store.Issue") and by the
	// import path otherwise ("time.Time").
	Type string `json:"type"`
	// Optional is set when the field is tagged omitempty or omitzero.
	Optional bool `json:"optional,omitempty"`
}

func TestWireManifest(t *testing.T) {
	got, err := build()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if *update {
		if err := os.WriteFile(manifestPath, data, 0o644); err != nil { //nolint:gosec // a checked-in source file, world-readable like the rest of the tree
			t.Fatal(err)
		}
		return
	}
	have, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, data) {
		t.Fatalf("%s is stale; run: go test ./internal/wiremanifest -update", manifestPath)
	}
}

// TestManifestReadsTypes pins the parser on a known enum and a known struct so
// an empty or truncated manifest cannot pass.
func TestManifestReadsTypes(t *testing.T) {
	m, err := build()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"autopilot_paused", "fleet_paused", "held", "no_eligible_machine", "wait_for_reset"}
	if got := m.Enums["controller.QueueWaitReason"]; !reflect.DeepEqual(got, want) {
		t.Errorf("controller.QueueWaitReason = %v, want %v", got, want)
	}
	item := m.Structs["controller.QueueItem"]
	if f, ok := item["wait_reason"]; !ok || f.Type != "controller.QueueWaitReason" || !f.Optional {
		t.Errorf("controller.QueueItem.wait_reason = %+v (present %v)", f, ok)
	}
}

// typeDecl is a type declaration with the imports of the file it is in.
type typeDecl struct {
	pkg     *pkgInfo
	spec    *ast.TypeSpec
	imports map[string]string // local name -> import path
}

type pkgInfo struct {
	rel    string
	types  map[string]*typeDecl
	consts map[string][]string // type name -> members
}

type collector struct {
	pkgs map[string]*pkgInfo // by rel path
}

func build() (*Manifest, error) {
	c := &collector{pkgs: map[string]*pkgInfo{}}
	for _, rel := range wirePackages {
		if err := c.load(rel); err != nil {
			return nil, err
		}
	}
	m := &Manifest{Structs: map[string]map[string]Field{}, Enums: map[string][]string{}}
	for _, rel := range wirePackages {
		p := c.pkgs[rel]
		for name, d := range p.types {
			key := rel + "." + name
			switch tt := d.spec.Type.(type) {
			case *ast.StructType:
				if d.spec.TypeParams != nil {
					continue
				}
				fields := map[string]Field{}
				if err := c.fields(d, tt, fields, 0); err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
				if len(fields) > 0 && hasJSONTag(tt) {
					m.Structs[key] = fields
				}
			case *ast.Ident:
				if d.spec.Assign == 0 && tt.Name == "string" && len(p.consts[name]) > 0 {
					members := append([]string(nil), p.consts[name]...)
					sort.Strings(members)
					m.Enums[key] = dedupe(members)
				}
			}
		}
	}
	return m, nil
}

func dedupe(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// hasJSONTag reports whether any field (or embedded field) carries a json tag,
// which is what marks a struct as a JSON type rather than plain Go state.
func hasJSONTag(st *ast.StructType) bool {
	for _, f := range st.Fields.List {
		if f.Tag != nil {
			if _, ok := jsonTag(f.Tag.Value); ok {
				return true
			}
		}
	}
	return false
}

func (c *collector) load(rel string) error {
	if _, ok := c.pkgs[rel]; ok {
		return nil
	}
	p := &pkgInfo{rel: rel, types: map[string]*typeDecl{}, consts: map[string][]string{}}
	c.pkgs[rel] = p
	dir := filepath.Join(internalRoot, filepath.FromSlash(rel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		imports := map[string]string{}
		for _, im := range f.Imports {
			path, _ := strconv.Unquote(im.Path.Value)
			local := path[strings.LastIndex(path, "/")+1:]
			if im.Name != nil {
				local = im.Name.Name
			}
			imports[local] = path
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			switch gd.Tok { //nolint:exhaustive // only type and const declarations carry wire shapes
			case token.TYPE:
				for _, s := range gd.Specs {
					ts := s.(*ast.TypeSpec)
					if _, dup := p.types[ts.Name.Name]; !dup { // first of per-OS variants wins
						p.types[ts.Name.Name] = &typeDecl{pkg: p, spec: ts, imports: imports}
					}
				}
			case token.CONST:
				collectConsts(gd, p)
			}
		}
	}
	return nil
}

// collectConsts records string constants declared with a named type, either as
// `X T = "v"` or `X = T("v")`.
func collectConsts(gd *ast.GenDecl, p *pkgInfo) {
	for _, s := range gd.Specs {
		vs := s.(*ast.ValueSpec)
		for _, v := range vs.Values {
			typ := ""
			if id, ok := vs.Type.(*ast.Ident); ok {
				typ = id.Name
			}
			if call, ok := v.(*ast.CallExpr); ok && len(call.Args) == 1 {
				if id, ok := call.Fun.(*ast.Ident); ok && typ == "" {
					typ = id.Name
					v = call.Args[0]
				}
			}
			lit, ok := v.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || typ == "" {
				continue
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				continue
			}
			p.consts[typ] = append(p.consts[typ], val)
		}
	}
}

// jsonTag returns the json tag of a raw struct tag literal.
func jsonTag(raw string) (string, bool) {
	tag, err := strconv.Unquote(raw)
	if err != nil {
		return "", false
	}
	return reflect.StructTag(tag).Lookup("json")
}

func (c *collector) fields(d *typeDecl, st *ast.StructType, out map[string]Field, depth int) error {
	if depth > 8 {
		return fmt.Errorf("embedding too deep")
	}
	for _, f := range st.Fields.List {
		tag, hasTag := "", false
		if f.Tag != nil {
			tag, hasTag = jsonTag(f.Tag.Value)
		}
		if tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		name := parts[0]
		optional, inline := false, false
		for _, opt := range parts[1:] {
			switch opt {
			case "omitempty", "omitzero":
				optional = true
			case "inline":
				inline = true
			}
		}
		if len(f.Names) == 0 { // embedded
			if name == "" || inline {
				target, err := c.resolveStruct(d, f.Type)
				if err != nil {
					return err
				}
				if target == nil {
					continue // an embedded non-struct (an interface, a mutex)
				}
				if err := c.fields(target.decl, target.st, out, depth+1); err != nil {
					return err
				}
				continue
			}
			out[name] = Field{Type: c.render(d, f.Type), Optional: optional}
			continue
		}
		for _, n := range f.Names {
			if !n.IsExported() {
				continue
			}
			fieldName := name
			if fieldName == "" {
				fieldName = n.Name
			}
			if _, dup := out[fieldName]; dup && !hasTag {
				continue // an outer field shadows an embedded one
			}
			out[fieldName] = Field{Type: c.render(d, f.Type), Optional: optional}
		}
	}
	return nil
}

type structRef struct {
	decl *typeDecl
	st   *ast.StructType
}

// resolveStruct finds the struct declaration an embedded field names, or nil
// when it is not a struct declared in the module.
func (c *collector) resolveStruct(d *typeDecl, e ast.Expr) (*structRef, error) {
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	var p *pkgInfo
	var name string
	switch x := e.(type) {
	case *ast.Ident:
		p, name = d.pkg, x.Name
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		if !ok {
			return nil, nil
		}
		rel, ok := internalRel(d.imports[id.Name])
		if !ok {
			return nil, nil
		}
		if err := c.load(rel); err != nil {
			return nil, err
		}
		p, name = c.pkgs[rel], x.Sel.Name
	default:
		return nil, nil
	}
	td, ok := p.types[name]
	if !ok {
		return nil, nil
	}
	if td.spec.Assign != 0 { // an alias: follow it
		return c.resolveStruct(td, td.spec.Type)
	}
	st, ok := td.spec.Type.(*ast.StructType)
	if !ok {
		return nil, nil
	}
	return &structRef{decl: td, st: st}, nil
}

func internalRel(importPath string) (string, bool) {
	return strings.CutPrefix(importPath, modulePath+"/internal/")
}

// render prints a field's Go type, qualifying named types by package.
func (c *collector) render(d *typeDecl, e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		if td, ok := d.pkg.types[x.Name]; ok {
			if td.spec.Assign != 0 {
				return c.render(td, td.spec.Type)
			}
			return d.pkg.rel + "." + x.Name
		}
		return x.Name
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		if !ok {
			return "?"
		}
		path := d.imports[id.Name]
		if rel, ok := internalRel(path); ok {
			if err := c.load(rel); err == nil {
				if td, ok := c.pkgs[rel].types[x.Sel.Name]; ok && td.spec.Assign != 0 {
					return c.render(td, td.spec.Type)
				}
			}
			return rel + "." + x.Sel.Name
		}
		if path == "" {
			path = id.Name
		}
		return path + "." + x.Sel.Name
	case *ast.StarExpr:
		return "*" + c.render(d, x.X)
	case *ast.ArrayType:
		if x.Len != nil {
			return "[N]" + c.render(d, x.Elt)
		}
		return "[]" + c.render(d, x.Elt)
	case *ast.MapType:
		return "map[" + c.render(d, x.Key) + "]" + c.render(d, x.Value)
	case *ast.InterfaceType:
		return "any"
	case *ast.StructType:
		return "struct"
	case *ast.IndexExpr:
		return c.render(d, x.X) + "[" + c.render(d, x.Index) + "]"
	case *ast.FuncType, *ast.ChanType:
		return "func"
	default:
		return "?"
	}
}
