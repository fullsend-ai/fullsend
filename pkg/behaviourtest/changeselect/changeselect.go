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
	"strconv"
	"strings"
)

// EnvVar names a file listing the changed paths, one per line, relative to
// the repository root. CI writes it; unset means no change list is known.
const EnvVar = "BEHAVIOUR_CHANGED_FILES"

// RulesFile is the rules file, relative to the suite's directory.
const RulesFile = "selection.txt"

const (
	effectNone = "none"
	effectAll  = "all"

	basicKeyword = "basic"
)

// Rules is a parsed rules file.
type Rules struct {
	// Changes are the change rules, in file order.
	Changes []Rule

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

// Run describes the run a selection is for.
type Run struct {
	// Environment is the run's ENVIRONMENT value.
	Environment string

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
// run. fsys must resolve feature paths the way godog does, by the same
// relative paths.
func (rules Rules) Select(fsys fs.FS, featurePaths, changed []string, run Run) Selection {
	all := func(reason string) Selection {
		return Selection{All: true, Reason: reason}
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
