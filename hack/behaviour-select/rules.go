package main

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// rules is a parsed selection.txt.
type rules struct {
	changes []rule
	basics  []string // names of the scenarios added whenever the recording answers for a file
}

// rule says what a change to a matching file needs: every scenario (all),
// the feature paths, or nothing when neither is set.
type rule struct {
	pattern *regexp.Regexp
	all     bool
	paths   []string // may use pattern's capture groups
	line    int
}

func parseRules(r io.Reader) (rules, error) {
	var out rules
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) == 1 {
			return rules{}, fmt.Errorf("line %d: want <path regexp> <effect>", n)
		}
		if fields[0] == "basic" {
			out.basics = append(out.basics, strings.Join(fields[1:], " "))
			continue
		}
		pattern, err := regexp.Compile(fields[0])
		if err != nil {
			return rules{}, fmt.Errorf("line %d: %w", n, err)
		}
		ru := rule{pattern: pattern, line: n}
		switch effect := fields[1:]; {
		case len(effect) == 1 && effect[0] == "none":
		case len(effect) == 1 && effect[0] == "all":
			ru.all = true
		default:
			for _, p := range effect {
				if p == "none" || p == "all" {
					return rules{}, fmt.Errorf("line %d: %q cannot be combined with feature paths", n, p)
				}
			}
			ru.paths = effect
		}
		out.changes = append(out.changes, ru)
	}
	return out, scanner.Err()
}

// match returns the first rule that matches file, with its feature paths
// filled in.
func (r rules) match(file string) (rule, bool) {
	for _, ru := range r.changes {
		at := ru.pattern.FindStringSubmatchIndex(file)
		if at == nil {
			continue
		}
		var paths []string
		for _, p := range ru.paths {
			paths = append(paths, string(ru.pattern.ExpandString(nil, p, file, at)))
		}
		ru.paths = paths
		return ru, true
	}
	return rule{}, false
}
