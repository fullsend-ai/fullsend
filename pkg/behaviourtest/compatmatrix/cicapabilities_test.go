package compatmatrix

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCICapabilities(t *testing.T) {
	t.Parallel()

	repo := fstest.MapFS{
		"Makefile":                     {Data: []byte("# BEHAVIOUR_CAPABILITIES=a make behaviour-test\nBEHAVIOUR_CAPABILITIES ?= b,a\n")},
		".github/workflows/one.yml":    {Data: []byte("env:\n  DEFAULT_CAPABILITIES: c, d\njobs:\n  x:\n    env:\n      BEHAVIOUR_CAPABILITIES: ${{ env.DEFAULT_CAPABILITIES }}\n")},
		".github/workflows/two.yml":    {Data: []byte("      BEHAVIOUR_CAPABILITIES: \"e\" # why\n")},
		".github/workflows/three.yaml": {Data: []byte("      BEHAVIOUR_CAPABILITIES: f\n")},
	}
	caps, err := CICapabilities(repo)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c", "d", "e", "f"}, caps)
}

func TestCICapabilities_Errors(t *testing.T) {
	t.Parallel()

	_, err := CICapabilities(fstest.MapFS{})
	require.ErrorContains(t, err, "reading Makefile")

	_, err = CICapabilities(fstest.MapFS{"Makefile": {Data: []byte("all:\n")}})
	require.ErrorContains(t, err, "no `BEHAVIOUR_CAPABILITIES ?=` default")
}

func TestBuild_CapabilityOutsideCI(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"f/pipeline/a.feature": {Data: []byte("Feature: a\n  @requires:capability:x\n  Scenario: in CI\n    Given x\n  @requires:capability:x @requires:capability:y\n  Scenario: not in CI\n    Given x\n")},
	}
	m, err := Build(fsys, "f", fixturePlatforms(), []string{"x"})
	require.NoError(t, err)
	require.Len(t, m.Scenarios, 2)
	assert.Equal(t, []Status{StatusTested, StatusNotRunInCI, StatusNoDriver}, m.Scenarios[0].Statuses)
	assert.Equal(t, []Status{StatusNotRunInCI, StatusNotRunInCI, StatusNoDriver}, m.Scenarios[1].Statuses)

	page := string(Render(m))
	assert.Contains(t, page, "Today they are: `x`.")

	m, err = Build(fsys, "f", fixturePlatforms(), nil)
	require.NoError(t, err)
	assert.Contains(t, string(Render(m)), "Today they are: none.")
}

func TestBuild_MockServesOnlyItsScenarios(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"f/jira/a.feature": {Data: []byte("Feature: a\n  Scenario: GitHub issue flow\n    Given x\n  @only:jira\n  Scenario: Jira flow\n    Given x\n")},
	}
	m, err := Build(fsys, "f", fixturePlatforms(), nil)
	require.NoError(t, err)
	require.Len(t, m.Scenarios, 2)
	// GitHub Issues, GitLab Issues (absent in the fixture), Jira (mock).
	assert.Equal(t, []Status{StatusTested, StatusNoDriver, StatusNoDriver}, m.Scenarios[0].Statuses)
	assert.Equal(t, []Status{StatusNotApplicable, StatusNotApplicable, StatusTested}, m.Scenarios[1].Statuses)
}

func TestCICapabilities_UnreadableValues(t *testing.T) {
	t.Parallel()

	for name, line := range map[string]string{
		"other expression": "BEHAVIOUR_CAPABILITIES: ${{ inputs.caps }}",
		"empty":            `BEHAVIOUR_CAPABILITIES: ""`,
		"block scalar":     "BEHAVIOUR_CAPABILITIES: >-",
		"continuation":     `DEFAULT_CAPABILITIES: a,\`,
		"markup":           "BEHAVIOUR_CAPABILITIES: a`<b>",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := fstest.MapFS{
				"Makefile":                {Data: []byte("BEHAVIOUR_CAPABILITIES ?= a\n")},
				".github/workflows/w.yml": {Data: []byte("env:\n  " + line + "\n")},
			}
			_, err := CICapabilities(repo)
			require.ErrorContains(t, err, ".github/workflows/w.yml:2: ")
		})
	}
}
