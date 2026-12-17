package cli

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// reposInstallSchemaActionEnum returns the action enum of
// docs/cli/repos-install.schema.json.
func reposInstallSchemaActionEnum(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(reposInstallSchemaPath(t))
	require.NoError(t, err)
	var schema struct {
		Defs struct {
			Action struct {
				Properties struct {
					Action struct {
						Enum []string `json:"enum"`
					} `json:"action"`
				} `json:"properties"`
			} `json:"action"`
		} `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	require.ElementsMatch(t, schema.Defs.Action.Properties.Action.Enum, installJSONActions)
	enum := make(map[string]bool)
	for _, v := range schema.Defs.Action.Properties.Action.Enum {
		enum[v] = true
		require.True(t, validInstallAction(v), "report rejects published action %q", v)
	}
	require.NotEmpty(t, enum)
	return enum
}

// TestReposInstallJSONSchema_ActionValuesCoverProducers keeps the published
// action enum stable: every value internal/repos assigns to a
// ComponentAction's Action must be in the schema. It reads the source, so a
// new value fails here until the schema (and its version) is updated.
func TestReposInstallJSONSchema_ActionValuesCoverProducers(t *testing.T) {
	enum := reposInstallSchemaActionEnum(t)
	dir := filepath.Join(lintJSONRepoRoot(t), "internal", "repos")
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)

	fset := token.NewFileSet()
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoError(t, err)
		files = append(files, f)
	}

	consts := make(map[string]string)
	returns := make(map[string][]string)
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.CONST {
					continue
				}
				for _, spec := range d.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							if v, ok := stringLit(vs.Values[i]); ok {
								consts[name.Name] = v
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv != nil || d.Body == nil {
					continue
				}
				ast.Inspect(d.Body, func(n ast.Node) bool {
					if _, ok := n.(*ast.FuncLit); ok {
						return false
					}
					if r, ok := n.(*ast.ReturnStmt); ok && len(r.Results) == 1 {
						if v, ok := stringLit(r.Results[0]); ok {
							returns[d.Name.Name] = append(returns[d.Name.Name], v)
						}
					}
					return true
				})
			}
		}
	}

	found := make(map[string]bool)
	var problems []string
	check := func(pos token.Pos, values []string, ok bool) {
		if !ok {
			problems = append(problems, fset.Position(pos).String()+": Action value cannot be resolved; use a literal or constant")
			return
		}
		for _, v := range values {
			found[v] = true
			if !enum[v] {
				problems = append(problems, fset.Position(pos).String()+": action "+strconv.Quote(v)+" is not in docs/cli/repos-install.schema.json")
			}
		}
	}

	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			locals := make(map[string][]string)
			componentVars := make(map[string]bool)
			assign := func(lhs, rhs ast.Expr) {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					return
				}
				if v, ok := stringLit(rhs); ok {
					locals[id.Name] = append(locals[id.Name], v)
					return
				}
				if c, ok := consts[identName(rhs)]; ok {
					locals[id.Name] = append(locals[id.Name], c)
					return
				}
				if call, ok := rhs.(*ast.CallExpr); ok {
					if r, ok := returns[identName(call.Fun)]; ok {
						locals[id.Name] = append(locals[id.Name], r...)
					}
					return
				}
				if isComponentActionLit(rhs) {
					componentVars[id.Name] = true
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == len(a.Rhs) {
					for i := range a.Lhs {
						assign(a.Lhs[i], a.Rhs[i])
					}
				}
				return true
			})
			resolve := func(e ast.Expr) ([]string, bool) {
				if v, ok := stringLit(e); ok {
					return []string{v}, true
				}
				name := identName(e)
				if c, ok := consts[name]; ok {
					return []string{c}, true
				}
				if v, ok := locals[name]; ok && len(v) > 0 {
					return v, true
				}
				return nil, false
			}
			var visit func(n ast.Node, elided bool)
			visit = func(n ast.Node, elided bool) {
				ast.Inspect(n, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CompositeLit:
						if isComponentActionType(x.Type) || (x.Type == nil && elided) {
							for _, el := range x.Elts {
								if kv, ok := el.(*ast.KeyValueExpr); ok && identName(kv.Key) == "Action" {
									vals, ok := resolve(kv.Value)
									check(kv.Value.Pos(), vals, ok)
								}
							}
						}
						if at, ok := x.Type.(*ast.ArrayType); ok && isComponentActionType(at.Elt) {
							for _, el := range x.Elts {
								visit(el, true)
							}
							return false
						}
					case *ast.AssignStmt:
						for i, lhs := range x.Lhs {
							sel, ok := lhs.(*ast.SelectorExpr)
							if !ok || sel.Sel.Name != "Action" || !componentVars[identName(sel.X)] || i >= len(x.Rhs) {
								continue
							}
							vals, ok := resolve(x.Rhs[i])
							check(x.Rhs[i].Pos(), vals, ok)
						}
					}
					return true
				})
			}
			visit(fn.Body, false)
		}
	}

	sort.Strings(problems)
	require.Empty(t, problems)
	// Guard the scan itself: it must see every published value, so a
	// resolver regression that drops a producer shape cannot keep the
	// check green.
	published := make([]string, 0, len(enum))
	for v := range enum {
		published = append(published, v)
	}
	sort.Strings(published)
	for _, v := range published {
		require.True(t, found[v], "scan did not find action %q; the source scan is broken or the value is no longer produced", v)
	}
	for _, v := range []string{"upgrade", "delete", "remove", "orphan"} {
		require.True(t, enum[v], "action %q must stay published", v)
	}
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(lit.Value)
	return v, err == nil
}

func identName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

func isComponentActionType(e ast.Expr) bool {
	return e != nil && identName(e) == "ComponentAction"
}

func isComponentActionLit(e ast.Expr) bool {
	if u, ok := e.(*ast.UnaryExpr); ok {
		e = u.X
	}
	cl, ok := e.(*ast.CompositeLit)
	return ok && isComponentActionType(cl.Type)
}
