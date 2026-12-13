package compatmatrix

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

const (
	// MakefilePath holds the BEHAVIOUR_CAPABILITIES default that
	// `make behaviour-test` passes to live CI runs.
	MakefilePath = "Makefile"
	// WorkflowsDir holds the CI workflows that set BEHAVIOUR_CAPABILITIES.
	WorkflowsDir = ".github/workflows"
)

var (
	makefileCapabilities = regexp.MustCompile(`^BEHAVIOUR_CAPABILITIES\s*\?=\s*(.*)$`)
	// workflowCapabilities matches a BEHAVIOUR_CAPABILITIES or
	// DEFAULT_CAPABILITIES line in a workflow. DEFAULT_CAPABILITIES is the
	// env key behaviour-github-emulator.yml passes on to
	// BEHAVIOUR_CAPABILITIES.
	workflowCapabilities = regexp.MustCompile(`^\s*(?:BEHAVIOUR_CAPABILITIES|DEFAULT_CAPABILITIES):\s*(.*)$`)
	// defaultCapabilitiesRef is the one workflow expression the parser
	// resolves: it reads the DEFAULT_CAPABILITIES value collected above.
	defaultCapabilitiesRef = "${{ env.DEFAULT_CAPABILITIES }}"
)

// CICapabilities returns the capabilities CI declares: the Makefile's
// BEHAVIOUR_CAPABILITIES default plus every literal BEHAVIOUR_CAPABILITIES
// or DEFAULT_CAPABILITIES value in the workflows. It fails closed on what
// it cannot read: a missing Makefile default, a workflow expression other
// than ${{ env.DEFAULT_CAPABILITIES }}, an empty workflow value (it would
// override the Makefile default), a YAML block scalar and a line continuation.
func CICapabilities(repo fs.FS) ([]string, error) {
	makefile, err := fs.ReadFile(repo, MakefilePath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", MakefilePath, err)
	}
	caps := map[string]bool{}
	matched, err := collect(MakefilePath, makefile, makefileCapabilities, caps, true)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, fmt.Errorf("%s: no `BEHAVIOUR_CAPABILITIES ?=` default", MakefilePath)
	}

	var workflows []string
	for _, pattern := range []string{"*.yml", "*.yaml"} {
		found, err := fs.Glob(repo, path.Join(WorkflowsDir, pattern))
		if err != nil {
			return nil, fmt.Errorf("listing %s: %w", WorkflowsDir, err)
		}
		workflows = append(workflows, found...)
	}
	for _, wf := range workflows {
		data, err := fs.ReadFile(repo, wf)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", wf, err)
		}
		if _, err := collect(wf, data, workflowCapabilities, caps, false); err != nil {
			return nil, err
		}
	}

	out := make([]string, 0, len(caps))
	for c := range caps {
		out = append(out, c)
	}
	slices.Sort(out)
	return out, nil
}

// collect adds the comma-separated capabilities of every line in data
// matching re to caps and reports whether any line matched. allowEmpty
// accepts an empty value, which only the Makefile default may have.
func collect(file string, data []byte, re *regexp.Regexp, caps map[string]bool, allowEmpty bool) (bool, error) {
	matched := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	for line := 1; sc.Scan(); line++ {
		m := re.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		matched = true
		value := m[1]
		if i := strings.Index(value, " #"); i >= 0 {
			value = value[:i]
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch {
		case value == defaultCapabilitiesRef:
			continue
		case value == "" && !allowEmpty,
			strings.Contains(value, "${{"),
			strings.HasPrefix(value, "|"), strings.HasPrefix(value, ">"),
			strings.HasSuffix(value, `\`):
			return false, fmt.Errorf("%s:%d: cannot read capability value %q; use a literal comma-separated list or teach pkg/behaviourtest/compatmatrix to read it", file, line, value)
		}
		for _, c := range strings.Split(value, ",") {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			if !capabilityName.MatchString(c) {
				return false, fmt.Errorf("%s:%d: capability %q is not a name of letters, digits, dots, dashes or underscores", file, line, c)
			}
			caps[c] = true
		}
	}
	return matched, sc.Err()
}
