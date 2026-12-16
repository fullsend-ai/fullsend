package behaviourtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/env"
)

// stringConsts parses the non-test Go files in dir and returns the
// string constants they declare.
func stringConsts(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	consts := map[string]string{}
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v, err := strconv.Unquote(lit.Value)
						require.NoError(t, err)
						consts[name.Name] = v
					}
				}
			}
		}
	}
	return consts
}

// acceptedDriverNames reads select.go and returns the names each
// function's switch accepts. Cases are string literals or constants of
// the drivers/env package (env.SCMForgejo).
func acceptedDriverNames(t *testing.T, funcName string) []string {
	t.Helper()
	envConsts := stringConsts(t, filepath.Join("drivers", "env"))
	f, err := parser.ParseFile(token.NewFileSet(), "select.go", nil, 0)
	require.NoError(t, err)

	var names []string
	found := false
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName {
			continue
		}
		found = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			clause, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, expr := range clause.List {
				switch e := expr.(type) {
				case *ast.BasicLit:
					v, err := strconv.Unquote(e.Value)
					require.NoError(t, err)
					names = append(names, v)
				case *ast.SelectorExpr:
					pkg, ok := e.X.(*ast.Ident)
					require.True(t, ok && pkg.Name == "env", "%s: unsupported case expression; extend acceptedDriverNames", funcName)
					v, ok := envConsts[e.Sel.Name]
					require.True(t, ok, "%s: env.%s is not a string constant", funcName, e.Sel.Name)
					names = append(names, v)
				default:
					require.Failf(t, "unsupported case expression", "%s: extend acceptedDriverNames for %T", funcName, expr)
				}
			}
			return true
		})
	}
	require.True(t, found, "select.go has no func %s", funcName)
	require.NotEmpty(t, names, "%s accepts no names", funcName)
	sort.Strings(names)
	return names
}

func platformDriverNames(kind DriverKind) map[string]bool {
	names := map[string]bool{}
	for _, p := range Platforms() {
		for _, d := range p.Drivers {
			if d.Kind == kind {
				names[d.Name] = true
			}
		}
	}
	return names
}

// TestPlatformsCoverDriverSelection fails when newSCMDriver or
// newCIDriver accepts a driver name with no Platforms entry, so a new
// driver cannot be left off the platform compatibility page.
func TestPlatformsCoverDriverSelection(t *testing.T) {
	t.Parallel()

	client := forge.NewFakeClient()
	scmNames := platformDriverNames(DriverKindSCM)
	for _, name := range acceptedDriverNames(t, "newSCMDriver") {
		// The parsed name really is accepted, so the parser read the switch right.
		_, err := newSCMDriver(name, client)
		require.NoError(t, err, "newSCMDriver(%q)", name)
		assert.True(t, scmNames[name], "newSCMDriver accepts %q, but no Platforms() entry has an scm driver with that name; add one in platforms.go", name)
	}
	ciNames := platformDriverNames(DriverKindCI)
	for _, name := range acceptedDriverNames(t, "newCIDriver") {
		_, err := newCIDriver(name, client, "tok", time.Time{})
		require.NoError(t, err, "newCIDriver(%q)", name)
		assert.True(t, ciNames[name], "newCIDriver accepts %q, but no Platforms() entry has a ci driver with that name; add one in platforms.go", name)
	}
}

// TestPlatformsDriverNamesAreSelectable checks the reverse direction:
// every scm and ci driver named in Platforms() is one the suite selects.
func TestPlatformsDriverNamesAreSelectable(t *testing.T) {
	t.Parallel()

	client := forge.NewFakeClient()
	for name := range platformDriverNames(DriverKindSCM) {
		_, err := newSCMDriver(name, client)
		assert.NoError(t, err, "Platforms() names scm driver %q", name)
	}
	for name := range platformDriverNames(DriverKindCI) {
		_, err := newCIDriver(name, client, "tok", time.Time{})
		assert.NoError(t, err, "Platforms() names ci driver %q", name)
	}
}

func TestPlatformsMetadata(t *testing.T) {
	t.Parallel()

	seen := map[Layer]map[string]bool{}
	for _, p := range Platforms() {
		require.Contains(t, []Layer{LayerForge, LayerTracker}, p.Layer, "platform %s", p.Name)
		require.NotEmpty(t, p.ID, "platform %s", p.Name)
		require.NotEmpty(t, p.Name, "platform %s", p.ID)
		if seen[p.Layer] == nil {
			seen[p.Layer] = map[string]bool{}
		}
		assert.False(t, seen[p.Layer][p.ID], "platform ID %q repeats in layer %s", p.ID, p.Layer)
		seen[p.Layer][p.ID] = true

		assert.Contains(t, []DriverState{DriverReal, DriverStub, DriverMock, DriverUnwired, DriverAbsent}, p.State, "platform %s", p.Name)
		if p.State == DriverAbsent {
			assert.Empty(t, p.Drivers, "platform %s has no driver but lists drivers", p.Name)
		} else {
			assert.NotEmpty(t, p.Drivers, "platform %s must list its drivers", p.Name)
		}
		for _, d := range p.Drivers {
			assert.DirExists(t, filepath.Join("..", "..", d.Package), "platform %s driver package", p.Name)
			assert.Contains(t, []DriverState{DriverReal, DriverStub, DriverMock, DriverUnwired}, d.State, "platform %s driver %s", p.Name, d.Package)
		}
	}
	assert.Len(t, seen[LayerForge], 3)
	assert.Len(t, seen[LayerTracker], 3)
}

// TestRealPlatformsPassRunnerValidation checks that a platform marked
// DriverReal names drivers the runner config accepts, so a driver package
// cannot count as runnable while the suite rejects it.
func TestRealPlatformsPassRunnerValidation(t *testing.T) {
	t.Parallel()

	for _, p := range Platforms() {
		if p.State != DriverReal {
			continue
		}
		cfg := env.RunnerConfig{InstallMode: "per-repo", SCM: "github", CI: "githubactions", Environment: "dev"}
		for _, d := range p.Drivers {
			switch d.Kind {
			case DriverKindSCM:
				cfg.SCM = d.Name
			case DriverKindCI:
				cfg.CI = d.Name
			}
		}
		assert.NoError(t, cfg.Validate(), "platform %s is DriverReal", p.Name)
	}
}
