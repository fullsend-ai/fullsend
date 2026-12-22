// Package changeselect works out which of a behaviour run's feature paths
// a change can affect, from the changed file paths and an ordered list of
// rules (the suite's selection.txt).
//
// Each rule line is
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
)

// Rule is one line of the rules file.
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

// Selection is what a change can affect in one run.
type Selection struct {
	// All is true when the change can affect every scenario of the run.
	All bool

	// Reason says what decided All; it is empty otherwise.
	Reason string

	// Paths are the run's feature paths the change can affect when All
	// is false. Empty means the change affects none of them.
	Paths []string
}

// ParseRules reads a rules file. Blank lines and lines starting with "#"
// are skipped.
func ParseRules(r io.Reader) ([]Rule, error) {
	var rules []Rule
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		pattern, err := regexp.Compile(fields[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		rule := Rule{Pattern: pattern, Line: n}
		effect := fields[1:]
		if len(effect) > 0 && strings.HasPrefix(effect[0], "@") {
			rule.Environments = strings.Split(strings.TrimPrefix(effect[0], "@"), ",")
			effect = effect[1:]
		}
		switch {
		case len(effect) == 0:
			return nil, fmt.Errorf("line %d: want <path regexp> [@environment,...] <effect>", n)
		case len(effect) == 1 && effect[0] == effectNone:
		case len(effect) == 1 && effect[0] == effectAll:
			rule.All = true
		default:
			for _, p := range effect {
				if p == effectNone || p == effectAll {
					return nil, fmt.Errorf("line %d: %q cannot be combined with feature paths", n, p)
				}
			}
			rule.Paths = effect
		}
		rules = append(rules, rule)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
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
// environment. fsys must resolve feature paths the way godog does, by the
// same relative paths.
func Select(fsys fs.FS, featurePaths, changed []string, rules []Rule, environment string) Selection {
	all := func(reason string) Selection { return Selection{All: true, Reason: reason} }
	if len(changed) == 0 {
		return all("the change list is empty")
	}
	var wanted []string
	for _, file := range changed {
		rule, ok := match(rules, file, environment)
		if !ok {
			return all("no rule matches " + file)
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
	return Selection{Paths: intersect(featurePaths, wanted)}
}

// match returns the first rule that matches file in environment.
func match(rules []Rule, file, environment string) (Rule, bool) {
	for _, rule := range rules {
		if len(rule.Environments) > 0 && !contains(rule.Environments, environment) {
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
// wanted. A run path inside a wanted path is kept as it is, with its line;
// a wanted path inside a run directory narrows that directory to it.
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
		file, hasLine := cutLine(runPath)
		file = path.Clean(file)
		for _, w := range wanted {
			switch {
			case under(file, w):
				add(runPath)
			case !hasLine && under(w, file):
				add(w)
			}
		}
	}
	return out
}

// cutLine splits a godog "path:line" entry; hasLine is false for a bare path.
func cutLine(featurePath string) (file string, hasLine bool) {
	i := strings.LastIndex(featurePath, ":")
	if i < 0 {
		return featurePath, false
	}
	if _, err := strconv.Atoi(featurePath[i+1:]); err != nil {
		return featurePath, false
	}
	return featurePath[:i], true
}

// under reports whether p is root or inside the directory root.
func under(p, root string) bool {
	root = path.Clean(root)
	return root == "." || p == root || strings.HasPrefix(p, root+"/")
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
