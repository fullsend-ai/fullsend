// Package changeselect works out which of a behaviour run's feature paths
// a change can affect, from the changed file paths and the suite's rules
// file (selection.txt).
//
// A change rule is a line
//
//	<path regexp> [@environment,...] <effect>
//
// where the effect is "none" (a change to a matching file cannot affect the
// suite), "all" (it can affect every scenario), or one or more feature
// paths, which may use the regexp's capture groups ($1). The first rule
// that matches a file, in an environment the rule applies to, decides for
// that file.
//
// Selection fails open: a file no rule matches, an empty change list, or a
// rule naming a feature path that does not exist selects everything.
//
// A baseline line says what an environment runs in place of every scenario
// when a change selects everything:
//
//	always [@environment,...] <list file>
//	rotate [@environment,...] <parts> <list file>
//
// "always" takes every feature path in the list file, and "rotate" one part
// in <parts> of them, chosen by the run's rotation seed. A list file is any
// text file; its feature paths are the fields that start with "features/".
//
// Most changes touch files no rule can answer for. When the run has Picks,
// the scenarios chosen by comparing the change with the scenario texts,
// those run in place of every scenario, together with the scenarios of the
//
//	basic <feature path>...
//
// lines, which run for every such change.
package changeselect

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// EnvVar names a file listing the changed paths, one per line, relative to
// the repository root. CI writes it; unset means no change list is known.
const EnvVar = "BEHAVIOUR_CHANGED_FILES"

// SeedEnvVar names the run's rotation seed, a whole number that differs
// from run to run, such as the CI run number.
const SeedEnvVar = "BEHAVIOUR_ROTATION_SEED"

// RulesFile is the rules file, relative to the suite's directory.
const RulesFile = "selection.txt"

const (
	effectNone = "none"
	effectAll  = "all"

	baselineAlways = "always"
	baselineRotate = "rotate"

	basicKeyword = "basic"

	featurePrefix = "features/"
)

// Rules is a parsed rules file.
type Rules struct {
	// Changes are the change rules, in file order.
	Changes []Rule

	// Baselines say what runs in place of every scenario.
	Baselines []Baseline

	// Basics are the scenarios that run whenever a run's picks are used.
	Basics []string
}

// Rule is one change rule.
type Rule struct {
	// Pattern matches changed paths, relative to the repository root.
	Pattern *regexp.Regexp

	// Environments limits the rule to these ENVIRONMENT values; empty
	// means every environment.
	Environments []string

	// All is true when a matching change can affect every scenario.
	All bool

	// Paths are the feature paths a matching change can affect, relative
	// to the suite's directory; they may use Pattern's capture groups.
	// Empty with All false means the change affects nothing.
	Paths []string

	// Line is the rule's line in the rules file.
	Line int
}

// Baseline is one baseline line.
type Baseline struct {
	// Environments limits the line to these ENVIRONMENT values; empty
	// means every environment.
	Environments []string

	// Parts is 1 for "always", or the number of parts a "rotate" list is
	// cut into.
	Parts int

	// List is the list file, relative to the suite's directory.
	List string

	// Line is the baseline's line in the rules file.
	Line int
}

// Run describes the run a selection is for.
type Run struct {
	// Environment is the run's ENVIRONMENT value.
	Environment string

	// RotationSeed picks the part a "rotate" baseline runs; nil when the
	// run has none.
	RotationSeed *int

	// Picks are the scenarios picked for the change; empty when the run
	// has none.
	Picks []string
}

// Selection is what a change can affect in one run.
type Selection struct {
	// All is true when the change can affect every scenario of the run.
	All bool

	// Reason says what decided All; it is empty otherwise.
	Reason string

	// Picked is true when the run's picks and the basics stand in for
	// every scenario; they are then part of Paths.
	Picked bool

	// Paths are the run's feature paths the change can affect when All
	// is false. Empty means the change affects none of them.
	Paths []string

	// HasBaseline is true when All is true and the run's environment has
	// a baseline to run in place of every scenario: Always and Rotation.
	HasBaseline bool

	// Always are the run's feature paths the baseline always runs.
	Always []string

	// Rotation are the run's feature paths in this run's rotating part.
	Rotation []string

	// BaselineNote says why a baseline that applies to the environment
	// could not be worked out; HasBaseline is then false.
	BaselineNote string
}

// ParseRules reads a rules file. Blank lines and lines starting with "#"
// are skipped.
func ParseRules(r io.Reader) (Rules, error) {
	var rules Rules
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		rest := fields[1:]
		var environments []string
		if len(rest) > 0 && strings.HasPrefix(rest[0], "@") {
			environments = strings.Split(strings.TrimPrefix(rest[0], "@"), ",")
			rest = rest[1:]
		}
		if fields[0] == baselineAlways || fields[0] == baselineRotate {
			baseline, err := parseBaseline(fields[0], rest)
			if err != nil {
				return Rules{}, fmt.Errorf("line %d: %w", n, err)
			}
			baseline.Environments, baseline.Line = environments, n
			rules.Baselines = append(rules.Baselines, baseline)
			continue
		}
		if fields[0] == basicKeyword {
			if len(rest) == 0 || environments != nil {
				return Rules{}, fmt.Errorf("line %d: want %s <feature path>...", n, basicKeyword)
			}
			rules.Basics = append(rules.Basics, rest...)
			continue
		}
		pattern, err := regexp.Compile(fields[0])
		if err != nil {
			return Rules{}, fmt.Errorf("line %d: %w", n, err)
		}
		rule := Rule{Pattern: pattern, Environments: environments, Line: n}
		switch {
		case len(rest) == 0:
			return Rules{}, fmt.Errorf("line %d: want <path regexp> [@environment,...] <effect>", n)
		case len(rest) == 1 && rest[0] == effectNone:
		case len(rest) == 1 && rest[0] == effectAll:
			rule.All = true
		default:
			for _, p := range rest {
				if p == effectNone || p == effectAll {
					return Rules{}, fmt.Errorf("line %d: %q cannot be combined with feature paths", n, p)
				}
			}
			rule.Paths = rest
		}
		rules.Changes = append(rules.Changes, rule)
	}
	if err := scanner.Err(); err != nil {
		return Rules{}, err
	}
	return rules, nil
}

// parseBaseline reads the fields after a baseline keyword and its
// environments.
func parseBaseline(keyword string, rest []string) (Baseline, error) {
	if keyword == baselineAlways {
		if len(rest) != 1 {
			return Baseline{}, fmt.Errorf("want %s [@environment,...] <list file>", baselineAlways)
		}
		return Baseline{Parts: 1, List: rest[0]}, nil
	}
	if len(rest) != 2 {
		return Baseline{}, fmt.Errorf("want %s [@environment,...] <parts> <list file>", baselineRotate)
	}
	parts, err := strconv.Atoi(rest[0])
	if err != nil || parts < 2 {
		return Baseline{}, fmt.Errorf("%s needs a whole number of parts of 2 or more, got %q", baselineRotate, rest[0])
	}
	return Baseline{Parts: parts, List: rest[1]}, nil
}

// ReadChanged reads a change list: one path per line, blank lines skipped.
func ReadChanged(listPath string) ([]string, error) {
	data, err := os.ReadFile(listPath)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			changed = append(changed, line)
		}
	}
	return changed, nil
}

// Select returns which of featurePaths the changed files can affect in
// run. fsys must resolve feature paths and list files the way godog
// resolves feature paths, by the same relative paths.
func (rules Rules) Select(fsys fs.FS, featurePaths, changed []string, run Run) Selection {
	all := func(reason string) Selection {
		sel := Selection{All: true, Reason: reason}
		rules.baseline(fsys, featurePaths, run, &sel)
		return sel
	}
	if len(changed) == 0 {
		return all("the change list is empty")
	}
	var wanted []string
	unmatched := ""
	for _, file := range changed {
		rule, ok := rules.match(file, run.Environment)
		if !ok {
			if unmatched == "" {
				unmatched = file
			}
			continue
		}
		if rule.All {
			return all(fmt.Sprintf("%s matches the rule on line %d", file, rule.Line))
		}
		for _, tmpl := range rule.Paths {
			p := expand(rule.Pattern, file, tmpl)
			if _, err := fs.Stat(fsys, p); err != nil {
				return all(fmt.Sprintf("%s selects %s (rule on line %d), which cannot be read", file, p, rule.Line))
			}
			wanted = append(wanted, p)
		}
	}
	if unmatched == "" {
		return Selection{Paths: intersect(featurePaths, wanted)}
	}
	if len(run.Picks) == 0 {
		return all("no rule matches " + unmatched)
	}
	picked := append(append([]string(nil), run.Picks...), rules.Basics...)
	for _, p := range picked {
		if err := checkScenario(fsys, p); err != nil {
			return all(fmt.Sprintf("no rule matches %s, and a pick cannot be used: %v", unmatched, err))
		}
	}
	return Selection{Paths: intersect(featurePaths, append(wanted, picked...)), Picked: true}
}

// match returns the first change rule that matches file in environment.
func (rules Rules) match(file, environment string) (Rule, bool) {
	for _, rule := range rules.Changes {
		if !applies(rule.Environments, environment) {
			continue
		}
		if rule.Pattern.MatchString(file) {
			return rule, true
		}
	}
	return Rule{}, false
}

// baseline fills sel's baseline from the baseline lines that apply to the
// run's environment. A list file that cannot be read, or a rotation
// without a seed, leaves no baseline and says why: a partial baseline
// must not stand in for every scenario.
func (rules Rules) baseline(fsys fs.FS, featurePaths []string, run Run, sel *Selection) {
	var always, rotation []string
	found := false
	for _, b := range rules.Baselines {
		if !applies(b.Environments, run.Environment) {
			continue
		}
		found = true
		listed, err := readList(fsys, b.List)
		if err != nil {
			sel.BaselineNote = fmt.Sprintf("baseline on line %d: %v", b.Line, err)
			return
		}
		if b.Parts == 1 {
			always = append(always, listed...)
			continue
		}
		if run.RotationSeed == nil {
			sel.BaselineNote = fmt.Sprintf("baseline on line %d rotates and the run has no rotation seed", b.Line)
			return
		}
		rotation = append(rotation, rotate(listed, b.Parts, *run.RotationSeed)...)
	}
	if !found {
		return
	}
	sel.HasBaseline = true
	sel.Always = intersect(featurePaths, always)
	sel.Rotation = intersect(featurePaths, rotation)
}

// readList returns the feature paths in a list file: the fields that start
// with "features/", up to a "#" that starts a comment.
func readList(fsys fs.FS, listFile string) ([]string, error) {
	data, err := fs.ReadFile(fsys, listFile)
	if err != nil {
		return nil, err
	}
	var listed []string
	for _, line := range strings.Split(string(data), "\n") {
		for _, field := range strings.Fields(line) {
			if strings.HasPrefix(field, "#") {
				break
			}
			if strings.HasPrefix(field, featurePrefix) {
				listed = append(listed, field)
			}
		}
	}
	return listed, nil
}

// rotate returns the part of listed that seed picks out of parts equal
// parts. Any parts consecutive seeds pick every entry exactly once.
func rotate(listed []string, parts, seed int) []string {
	sorted := append([]string(nil), listed...)
	sort.Strings(sorted)
	pick := ((seed % parts) + parts) % parts
	var out []string
	for i, p := range sorted {
		if i%parts == pick {
			out = append(out, p)
		}
	}
	return out
}

// expand fills tmpl's capture-group references from pattern's match of file.
func expand(pattern *regexp.Regexp, file, tmpl string) string {
	return string(pattern.ExpandString(nil, tmpl, file, pattern.FindStringSubmatchIndex(file)))
}

// intersect returns the part of run, the run's feature paths, that lies in
// wanted. Either side may be a directory, a file, or a "file:line" entry;
// the narrower of an overlapping pair is kept.
func intersect(run, wanted []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, runPath := range run {
		runFile, runLine := cutLine(runPath)
		runFile = path.Clean(runFile)
		for _, w := range wanted {
			wantFile, wantLine := cutLine(w)
			wantFile = path.Clean(wantFile)
			switch {
			case runLine != "" && wantLine != "":
				if runFile == wantFile && runLine == wantLine {
					add(runPath)
				}
			case runLine != "":
				if under(runFile, wantFile) {
					add(runPath)
				}
			case under(wantFile, runFile):
				add(w)
			case wantLine == "" && under(runFile, wantFile):
				add(runPath)
			}
		}
	}
	return dropCovered(out)
}

// dropCovered removes the paths that lie in another one, such as a scenario
// of a file that is also selected whole: godog would run it twice.
func dropCovered(paths []string) []string {
	var out []string
	for _, p := range paths {
		file, _ := cutLine(p)
		covered := false
		for _, other := range paths {
			_, line := cutLine(other)
			covered = covered || other != p && line == "" && under(file, path.Clean(other))
		}
		if !covered {
			out = append(out, p)
		}
	}
	return out
}

// cutLine splits a godog "path:line" entry; line is "" for a bare path.
func cutLine(featurePath string) (file, line string) {
	i := strings.LastIndex(featurePath, ":")
	if i < 0 {
		return featurePath, ""
	}
	if _, err := strconv.Atoi(featurePath[i+1:]); err != nil {
		return featurePath, ""
	}
	return featurePath[:i], featurePath[i+1:]
}

// under reports whether p is root or inside the directory root.
func under(p, root string) bool {
	return root == "." || p == root || strings.HasPrefix(p, root+"/")
}

// applies reports whether a line limited to environments applies in
// environment.
func applies(environments []string, environment string) bool {
	if len(environments) == 0 {
		return true
	}
	for _, e := range environments {
		if e == environment {
			return true
		}
	}
	return false
}
