package scaffold

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ControlRunnerVariablesPlaceholder marks the line inside the GitLab control
// jobs' variables: block where gitlab.control_runner_variables are rendered
// (#9726). The placeholder sits in a YAML comment, so the raw template stays
// valid YAML, and the whole line is removed when no variables are set.
const ControlRunnerVariablesPlaceholder = "__CONTROL_RUNNER_VARIABLES__"

// controlRunnerVariablesLine matches the placeholder line and captures its
// indentation, which the rendered variables reuse.
var controlRunnerVariablesLine = regexp.MustCompile(`(?m)^([ \t]*)# ` + ControlRunnerVariablesPlaceholder + `[ \t]*\r?\n`)

// gitlabControlJobTemplates are the GitLab templates whose jobs run on the
// control runners and receive gitlab.control_runner_variables.
var gitlabControlJobTemplates = []string{
	".gitlab/ci/fullsend-poll.yml",
	".gitlab/ci/fullsend-dispatcher.yml",
}

// gitlabVariableName matches the variable keys GitLab accepts: letters,
// digits and underscores, at most 255 characters.
var gitlabVariableName = regexp.MustCompile(`^[A-Za-z0-9_]{1,255}$`)

// IsGitLabControlJobTemplate reports whether path is a GitLab template whose
// jobs receive gitlab.control_runner_variables.
func IsGitLabControlJobTemplate(path string) bool {
	return slices.Contains(gitlabControlJobTemplates, path)
}

// ValidateControlRunnerVariables checks gitlab.control_runner_variables
// against the embedded control job templates: every name must be a valid
// GitLab variable key, and none may be a variable a control job template
// already sets, since merging it into the job's variables: block would
// produce a duplicate key.
func ValidateControlRunnerVariables(vars map[string]string) error {
	for _, name := range sortedVariableNames(vars) {
		if !gitlabVariableName.MatchString(name) {
			return fmt.Errorf("gitlab.control_runner_variables: %q is not a valid GitLab CI/CD variable name; use only letters, digits and underscores", name)
		}
	}
	if len(vars) == 0 {
		return nil
	}
	for _, path := range gitlabControlJobTemplates {
		content, err := GitLabPerRepoFile(path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		if err := checkControlVariableCollisions(path, content, vars); err != nil {
			return err
		}
	}
	return nil
}

// RenderControlRunnerVariables renders vars, sorted by name and with every
// name and value quoted as strings, at the ControlRunnerVariablesPlaceholder line of
// a GitLab template, so they merge into the job's existing variables: block.
// With no vars, the placeholder line is removed and the output matches a
// template that never had one.
//
// For a control job template (see IsGitLabControlJobTemplate), it is an
// error when vars are set but the template has no placeholder (a template
// from a release before control_runner_variables) or already sets one of the
// names. Other templates are returned with any placeholder line removed.
func RenderControlRunnerVariables(path, content string, vars map[string]string) (string, error) {
	if len(vars) == 0 || !IsGitLabControlJobTemplate(path) {
		return controlRunnerVariablesLine.ReplaceAllString(content, ""), nil
	}
	locs := controlRunnerVariablesLine.FindAllStringSubmatchIndex(content, -1)
	if len(locs) == 0 {
		return "", fmt.Errorf("%s has no %s placeholder, so gitlab.control_runner_variables cannot be rendered into it: "+
			"the template predates control_runner_variables. Set fullsend_ref to a release that supports it, or unset gitlab.control_runner_variables",
			path, ControlRunnerVariablesPlaceholder)
	}
	if err := checkControlVariableCollisions(path, []byte(content), vars); err != nil {
		return "", err
	}
	names := sortedVariableNames(vars)
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		b.WriteString(content[last:loc[0]])
		indent := content[loc[2]:loc[3]]
		for _, name := range names {
			fmt.Fprintf(&b, "%s%s: %s\n", indent, strconv.Quote(name), strconv.Quote(vars[name]))
		}
		last = loc[1]
	}
	b.WriteString(content[last:])
	return b.String(), nil
}

// checkControlVariableCollisions returns an error naming the first variable
// in vars that a job in the template at path already sets.
func checkControlVariableCollisions(path string, content []byte, vars map[string]string) error {
	defined, err := templateJobVariableNames(content)
	if err != nil {
		return fmt.Errorf("reading the variables %s sets: %w", path, err)
	}
	for _, name := range sortedVariableNames(vars) {
		if defined[name] {
			return fmt.Errorf("gitlab.control_runner_variables.%s would override the %s variable that %s already sets; remove %s from gitlab.control_runner_variables",
				name, name, path, name)
		}
	}
	return nil
}

// templateJobVariableNames returns the names of the variables set by the jobs
// (top-level mappings with a script key) in the last YAML document of a
// GitLab template, in the job's variables: block or in a rule's variables.
func templateJobVariableNames(content []byte) (map[string]bool, error) {
	dec := yaml.NewDecoder(bytes.NewReader(content))
	var root *yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
			root = doc.Content[0]
		}
	}
	names := map[string]bool{}
	if root == nil || root.Kind != yaml.MappingNode {
		return names, nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		job := root.Content[i+1]
		if job.Kind != yaml.MappingNode || mappingValue(job, "script") == nil {
			continue
		}
		addMappingKeys(names, mappingValue(job, "variables"))
		if rules := mappingValue(job, "rules"); rules != nil && rules.Kind == yaml.SequenceNode {
			for _, rule := range rules.Content {
				if rule.Kind == yaml.MappingNode {
					addMappingKeys(names, mappingValue(rule, "variables"))
				}
			}
		}
	}
	return names, nil
}

// mappingValue returns the value of key in mapping node n, or nil.
func mappingValue(n *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// addMappingKeys adds the keys of mapping node n, if it is one, to names.
func addMappingKeys(names map[string]bool, n *yaml.Node) {
	if n == nil || n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		names[n.Content[i].Value] = true
	}
}

func sortedVariableNames(vars map[string]string) []string {
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
