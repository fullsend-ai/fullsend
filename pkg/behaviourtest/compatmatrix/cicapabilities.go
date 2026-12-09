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
	// DEFAULT_CAPABILITIES is the env key behaviour-github-emulator.yml
	// passes on to BEHAVIOUR_CAPABILITIES.
	workflowCapabilities = regexp.MustCompile(`^\s*(?:BEHAVIOUR_CAPABILITIES|DEFAULT_CAPABILITIES):\s*(.*)$`)
)

// CICapabilities returns the capabilities CI declares: the Makefile's
// BEHAVIOUR_CAPABILITIES default plus every literal BEHAVIOUR_CAPABILITIES
// or DEFAULT_CAPABILITIES value in the workflows. Values that are workflow
// expressions (${{ ... }}) are skipped. It fails when the Makefile has no
// default, so a renamed variable cannot silently mark every gated
// scenario as not run in CI.
func CICapabilities(repo fs.FS) ([]string, error) {
	makefile, err := fs.ReadFile(repo, MakefilePath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", MakefilePath, err)
	}
	caps := map[string]bool{}
	if !collect(makefile, makefileCapabilities, caps) {
		return nil, fmt.Errorf("%s: no `BEHAVIOUR_CAPABILITIES ?=` default", MakefilePath)
	}

	workflows, err := fs.Glob(repo, path.Join(WorkflowsDir, "*.yml"))
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", WorkflowsDir, err)
	}
	for _, wf := range workflows {
		data, err := fs.ReadFile(repo, wf)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", wf, err)
		}
		collect(data, workflowCapabilities, caps)
	}

	out := make([]string, 0, len(caps))
	for c := range caps {
		out = append(out, c)
	}
	slices.Sort(out)
	return out, nil
}

// collect adds the comma-separated capabilities of every line matching re
// to caps and reports whether any line matched.
func collect(data []byte, re *regexp.Regexp, caps map[string]bool) bool {
	matched := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		m := re.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		matched = true
		value := strings.Trim(strings.TrimSpace(m[1]), `"'`)
		if strings.Contains(value, "${{") {
			continue
		}
		for _, c := range strings.Split(value, ",") {
			if c = strings.TrimSpace(c); c != "" {
				caps[c] = true
			}
		}
	}
	return matched
}
