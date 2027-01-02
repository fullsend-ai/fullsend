package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// hunk is one changed range: lines oldFirst..oldFirst+oldCount-1 became
// newFirst..newFirst+newCount-1. With oldCount 0 the new lines were inserted
// after oldFirst (git diff -U0).
type hunk struct{ oldFirst, oldCount, newFirst, newCount int }

var hunkHeader = regexp.MustCompile(`(?m)^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

func parseHunks(diff string) []hunk {
	count := func(s string) int {
		if s == "" {
			return 1
		}
		n, _ := strconv.Atoi(s)
		return n
	}
	var out []hunk
	for _, m := range hunkHeader.FindAllStringSubmatch(diff, -1) {
		oldFirst, _ := strconv.Atoi(m[1])
		newFirst, _ := strconv.Atoi(m[3])
		out = append(out, hunk{oldFirst, count(m[2]), newFirst, count(m[4])})
	}
	return out
}

// oldLines returns where a line of the new side was on the old side: itself,
// moved by the hunks above it, or the whole range its hunk replaced.
func oldLines(hunks []hunk, line int) (first, last int) {
	shift := 0
	for _, h := range hunks {
		end := h.newFirst + h.newCount // the first line after the hunk
		if h.newCount == 0 {
			end++
		}
		if line >= end {
			shift = h.oldFirst + h.oldCount - end
			if h.oldCount == 0 {
				shift++
			}
			continue
		}
		if line >= h.newFirst && h.newCount > 0 {
			if h.oldCount == 0 { // inserted: the lines around it
				return h.oldFirst, h.oldFirst + 1
			}
			return h.oldFirst, h.oldFirst + h.oldCount - 1
		}
		break
	}
	return line + shift, line + shift
}

// function is one top-level function's extent, without its doc comment.
type function struct {
	name        string
	first, last int
	plain       bool // no method and not init: nothing runs it unless other code calls it
}

// source is what a Go file's lines are.
type source struct {
	functions []function
	quiet     map[int]bool      // blank, comment and import lines
	imports   map[string]string // import path to the name the file uses, "" when the path cannot tell
}

var majorVersion = regexp.MustCompile(`/v\d+$`)

func parseSource(text string) (source, error) {
	src := source{quiet: map[int]bool{}, imports: map[string]string{}}
	if text == "" { // the side of a diff where the file does not exist
		return src, nil
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return src, err
	}
	at := func(p token.Pos) int { return fset.PositionFor(p, false).Line }
	lines := strings.Split(text, "\n")
	code := []byte(text) // without its comments
	for _, group := range file.Comments {
		for _, c := range group.List {
			if strings.HasPrefix(c.Text, "//go:") || strings.HasPrefix(c.Text, "// +build") {
				continue
			}
			for i := fset.Position(c.Pos()).Offset; i < fset.Position(c.End()).Offset; i++ {
				if code[i] != '\n' {
					code[i] = ' '
				}
			}
		}
	}
	for i, line := range strings.Split(string(code), "\n") {
		if strings.TrimSpace(line) == "" {
			src.quiet[i+1] = true
		}
	}
	for _, spec := range file.Imports {
		from, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return src, err
		}
		name := ""
		if spec.Name != nil {
			name = spec.Name.Name
		} else if first, _, _ := strings.Cut(from, "/"); !strings.Contains(first, ".") { // the standard library
			name = path.Base(majorVersion.ReplaceAllString(from, ""))
		}
		src.imports[from] = name
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			f := function{name: d.Name.Name, first: at(d.Pos()), last: at(d.End()), plain: d.Recv == nil && d.Name.Name != "init"}
			if d.Recv != nil {
				f.name = receiver(d.Recv.List[0].Type) + "." + f.name
			}
			src.functions = append(src.functions, f)
		case *ast.GenDecl:
			// What an import brings in only matters where it is used, except
			// for a blank import. goFile looks for one that replaced another.
			for l := at(d.Pos()); d.Tok == token.IMPORT && l <= at(d.End()); l++ {
				if !strings.Contains(lines[l-1], `_ "`) {
					src.quiet[l] = true
				}
			}
		}
	}
	return src, nil
}

func receiver(t ast.Expr) string {
	switch t := t.(type) {
	case *ast.StarExpr:
		return receiver(t.X)
	case *ast.IndexExpr:
		return receiver(t.X)
	case *ast.IndexListExpr:
		return receiver(t.X)
	case *ast.Ident:
		return t.Name
	}
	return ""
}

func (s source) at(line int) (function, bool) {
	for _, f := range s.functions {
		if line >= f.first && line <= f.last {
			return f, true
		}
	}
	return function{}, false
}

func (s source) has(name string) bool {
	return slices.ContainsFunc(s.functions, func(f function) bool { return f.name == name })
}

// use is code a change touches and the recorded scenarios that run it.
type use struct {
	what  string
	by    []int
	unrun bool // no recorded scenario ran it; by is a guess
}

// goFile returns what a change to one Go file touches. known is false when
// the recording cannot say who runs that code.
//
// recorded, before and after are the file at the recording's commit, at the
// change's base and with the change, empty where it does not exist. since are
// the hunks between the first two, and change those between the last two.
func (rec recording) goFile(file, recorded, before, after string, since, change []hunk) (uses []use, known bool, err error) {
	var pkg []int
	for other, blocks := range rec.Files {
		if path.Dir(other) == path.Dir(file) {
			known = true
			for _, b := range blocks {
				pkg = append(pkg, b[2:]...)
			}
		}
	}
	if !known {
		return nil, false, nil
	}
	then, err := parseSource(recorded)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", file, err)
	}
	old, err := parseSource(before)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", file, err)
	}
	cur, err := parseSource(after)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", file, err)
	}
	blocks := rec.Files[file]

	// Who ran any block that overlaps these lines of the recorded file.
	run := func(first, last int) (by []int, found bool) {
		for _, b := range blocks {
			if b[0] <= last && b[1] >= first {
				by, found = append(by, b[2:]...), true
			}
		}
		return by, found
	}
	missing, outside := false, false
	for from, was := range old.imports {
		if name, ok := cur.imports[from]; ok && name == was {
			continue
		}
		for to, name := range cur.imports {
			if then, ok := old.imports[to]; ok && then == name {
				continue
			}
			// One import for another. Unless their names are known to differ,
			// the same calls may now reach other code.
			if was == "" || name == "" || was == name {
				outside = true
			}
		}
	}
	for from := range cur.imports {
		dir, own := strings.CutPrefix(from, modulePrefix)
		if _, had := old.imports[from]; had || !own {
			continue
		}
		// A package new to the recorded programs can change them by itself,
		// when it is initialized.
		linked := false
		for f := range rec.Files {
			linked = linked || path.Dir(f) == dir
		}
		missing = missing || !linked
	}
	inFunction := func(f function, line int) {
		i := slices.IndexFunc(then.functions, func(g function) bool { return g.name == f.name })
		if i < 0 { // newer than the recording
			missing = true
			return
		}
		by, found := run(oldLines(since, line))
		if len(by) == 0 {
			// Its signature or a brace, or a branch no recorded scenario
			// took, though real GitHub may take it: whoever runs the function.
			by, found = run(then.functions[i].first, then.functions[i].last)
		}
		unrun := len(by) == 0
		if unrun {
			// No recorded scenario ran it, but on real GitHub one may get
			// there from the code around it: whoever runs the file.
			by, _ = run(1, math.MaxInt)
		}
		missing = missing || !found
		uses = append(uses, use{f.name + " in " + file, by, unrun})
	}
	for _, h := range change {
		touched := false
		for l := h.oldFirst; l < h.oldFirst+h.oldCount; l++ {
			if old.quiet[l] {
				continue
			}
			if f, ok := old.at(l); ok {
				inFunction(f, l)
				touched = true
			} else {
				outside = true
			}
		}
		for l := h.newFirst; l < h.newFirst+h.newCount; l++ {
			if cur.quiet[l] {
				continue
			}
			f, ok := cur.at(l)
			switch {
			case !ok:
				outside = true
			case !old.has(f.name):
				// A new plain function runs only where changed code calls it.
				outside = outside || !f.plain
			case !touched: // only new lines: whoever runs the code around them
				around := []int{h.oldFirst, h.oldFirst + 1}
				if h.oldCount > 0 {
					around = []int{h.oldFirst - 1, h.oldFirst + h.oldCount}
				}
				for _, l := range around {
					if f, ok := old.at(l); ok {
						inFunction(f, l)
						touched = true
					}
				}
				outside, touched = outside || !touched, true
			}
		}
	}
	if missing {
		return nil, false, nil
	}
	if outside { // a type, variable or constant: whoever runs the package
		uses = append(uses, use{"a declaration in " + file, pkg, false})
	}
	for i := range uses {
		slices.Sort(uses[i].by)
		uses[i].by = slices.Compact(uses[i].by)
	}
	return uses, true, nil
}
