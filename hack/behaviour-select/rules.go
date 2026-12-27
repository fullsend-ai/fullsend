package main

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// rules is a parsed selection.txt.
type rules struct {
	changes []rule
	folders []rule   // from the feature folders' lists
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

// folderFile lists, next to the scenarios of a feature folder, the paths whose
// changes need all of them.
const folderFile = "paths.txt"

// parseFolder adds a folder's list to the rules: one path regexp per line.
func (r *rules) parseFolder(folder, text string) error {
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pattern, err := regexp.Compile(line)
		if err != nil {
			return fmt.Errorf("%s/%s: line %d: %w", folder, folderFile, i+1, err)
		}
		r.folders = append(r.folders, rule{pattern: pattern, paths: []string{folder}, line: i + 1})
	}
	return nil
}

// owners returns the feature folders that list file.
func (r rules) owners(file string) []string {
	var out []string
	for _, ru := range r.folders {
		if ru.pattern.MatchString(file) && !slices.Contains(out, ru.paths[0]) {
			out = append(out, ru.paths[0])
		}
	}
	return out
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
