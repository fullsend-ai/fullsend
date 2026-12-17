package scaffold

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	pollTemplatePath       = ".gitlab/ci/fullsend-poll.yml"
	dispatcherTemplatePath = ".gitlab/ci/fullsend-dispatcher.yml"
)

// controlJobVariables decodes the variables: block of the single job in a
// rendered control job template.
func controlJobVariables(t *testing.T, content string) map[string]string {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(content))
	var root map[string]any
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		root = doc
	}
	require.NotNil(t, root)
	for _, v := range root {
		job, ok := v.(map[string]any)
		if !ok || job["script"] == nil {
			continue
		}
		vars := map[string]string{}
		for k, val := range job["variables"].(map[string]any) {
			s, ok := val.(string)
			require.True(t, ok, "variable %s must decode as a string, got %T", k, val)
			vars[k] = s
		}
		return vars
	}
	t.Fatal("no job found")
	return nil
}

func TestRenderControlRunnerVariables_NoVariablesRemovesPlaceholder(t *testing.T) {
	for _, path := range gitlabControlJobTemplates {
		raw, err := GitLabPerRepoFile(path)
		require.NoError(t, err)
		require.Contains(t, string(raw), "# "+ControlRunnerVariablesPlaceholder, path)

		got, err := RenderControlRunnerVariables(path, string(raw), nil)
		require.NoError(t, err)
		assert.NotContains(t, got, ControlRunnerVariablesPlaceholder, path)
		// Only the placeholder line is removed, so the output matches the
		// template rendered before control_runner_variables existed.
		want := strings.Replace(string(raw), "    # "+ControlRunnerVariablesPlaceholder+"\n", "", 1)
		assert.Equal(t, want, got, path)
	}
}

func TestRenderControlRunnerVariables_MergesIntoExistingVariablesBlock(t *testing.T) {
	vars := map[string]string{
		"KUBERNETES_MEMORY_LIMIT": "1Gi",
		"KUBERNETES_CPU_REQUEST":  "0.5",
	}
	for _, path := range gitlabControlJobTemplates {
		raw, err := GitLabPerRepoFile(path)
		require.NoError(t, err)

		got, err := RenderControlRunnerVariables(path, string(raw), vars)
		require.NoError(t, err)
		assert.NotContains(t, got, ControlRunnerVariablesPlaceholder, path)
		assert.Contains(t, got, "    GIT_DEPTH: \"1\"\n    \"KUBERNETES_CPU_REQUEST\": \"0.5\"\n    \"KUBERNETES_MEMORY_LIMIT\": \"1Gi\"\n  before_script:",
			"%s: variables render sorted, quoted and inside the job's variables: block", path)
		assert.Equal(t, 1, strings.Count(got, "\n  variables:\n"), "%s must keep a single job variables: block", path)

		jobVars := controlJobVariables(t, got)
		assert.Equal(t, "0.5", jobVars["KUBERNETES_CPU_REQUEST"], path)
		assert.Equal(t, "1Gi", jobVars["KUBERNETES_MEMORY_LIMIT"], path)
		assert.Equal(t, "gitlab", jobVars["FULLSEND_FORGE"], "%s keeps the template's own variables", path)
		assert.Equal(t, "1", jobVars["GIT_DEPTH"], path)
	}
}

func TestRenderControlRunnerVariables_QuotesValues(t *testing.T) {
	raw, err := GitLabPerRepoFile(pollTemplatePath)
	require.NoError(t, err)
	got, err := RenderControlRunnerVariables(pollTemplatePath, string(raw), map[string]string{
		"QUOTED": `a "b" $c`,
		"EMPTY":  "",
	})
	require.NoError(t, err)
	jobVars := controlJobVariables(t, got)
	assert.Equal(t, `a "b" $c`, jobVars["QUOTED"])
	v, ok := jobVars["EMPTY"]
	assert.True(t, ok)
	assert.Empty(t, v)
}

func TestRenderControlRunnerVariables_QuotesNames(t *testing.T) {
	// Valid GitLab variable names that an unquoted YAML 1.1 key would read as
	// null, booleans or numbers.
	names := []string{"NULL", "TRUE", "False", "ON", "off", "YES", "no", "Y", "N", "123", "0123", "1_000", "0x1F"}
	vars := map[string]string{}
	for _, name := range names {
		require.NoError(t, ValidateControlRunnerVariables(map[string]string{name: "v"}), name)
		vars[name] = "value-" + name
	}
	for _, path := range gitlabControlJobTemplates {
		raw, err := GitLabPerRepoFile(path)
		require.NoError(t, err)
		got, err := RenderControlRunnerVariables(path, string(raw), vars)
		require.NoError(t, err)
		jobVars := controlJobVariables(t, got)
		for _, name := range names {
			assert.Equal(t, "value-"+name, jobVars[name], "%s: %s keeps its exact name", path, name)
		}
		assert.Contains(t, got, "    \"NULL\": \"value-NULL\"\n", path)
		assert.Contains(t, got, "    \"123\": \"value-123\"\n", path)
	}
}

func TestRenderControlRunnerVariables_RejectsTemplateVariable(t *testing.T) {
	for _, name := range []string{"FULLSEND_FORGE", "GIT_DEPTH"} {
		for _, path := range gitlabControlJobTemplates {
			raw, err := GitLabPerRepoFile(path)
			require.NoError(t, err)
			_, err = RenderControlRunnerVariables(path, string(raw), map[string]string{name: "x"})
			require.Error(t, err, "%s %s", path, name)
			assert.Contains(t, err.Error(), "gitlab.control_runner_variables."+name+" would override the "+name+" variable that "+path+" already sets")
		}
	}
}

func TestRenderControlRunnerVariables_TemplateWithoutPlaceholder(t *testing.T) {
	// A template from a release before control_runner_variables.
	legacy := "---\njob:\n  variables:\n    FULLSEND_FORGE: \"gitlab\"\n  script:\n    - true\n"

	got, err := RenderControlRunnerVariables(pollTemplatePath, legacy, nil)
	require.NoError(t, err)
	assert.Equal(t, legacy, got, "no variables leaves a legacy template unchanged")

	_, err = RenderControlRunnerVariables(pollTemplatePath, legacy, map[string]string{"KUBERNETES_CPU_REQUEST": "1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no "+ControlRunnerVariablesPlaceholder+" placeholder")
	assert.Contains(t, err.Error(), "unset gitlab.control_runner_variables")
}

func TestRenderControlRunnerVariables_NonControlTemplateUnchanged(t *testing.T) {
	raw, err := GitLabPerRepoFile(".gitlab/ci/fullsend-agent.yml")
	require.NoError(t, err)
	got, err := RenderControlRunnerVariables(".gitlab/ci/fullsend-agent.yml", string(raw), map[string]string{"KUBERNETES_CPU_REQUEST": "1"})
	require.NoError(t, err)
	assert.Equal(t, string(raw), got, "the agent job does not receive control runner variables")
}

func TestRenderControlRunnerVariables_InvalidTemplate(t *testing.T) {
	_, err := RenderControlRunnerVariables(pollTemplatePath, "job: [\n    # "+ControlRunnerVariablesPlaceholder+"\n", map[string]string{"A": "1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading the variables "+pollTemplatePath+" sets")
}

func TestValidateControlRunnerVariables(t *testing.T) {
	require.NoError(t, ValidateControlRunnerVariables(nil))
	require.NoError(t, ValidateControlRunnerVariables(map[string]string{
		"KUBERNETES_CPU_REQUEST":    "0.5",
		"KUBERNETES_MEMORY_LIMIT":   "1Gi",
		"kubernetes_lower_and_123":  "x",
		"KUBERNETES_HELPER_CPU_REQ": "",
	}))

	tests := []struct {
		name string
		vars map[string]string
		want string
	}{
		{"hyphen", map[string]string{"BAD-NAME": "1"}, `"BAD-NAME" is not a valid GitLab CI/CD variable name`},
		{"empty", map[string]string{"": "1"}, `"" is not a valid GitLab CI/CD variable name`},
		{"too long", map[string]string{strings.Repeat("A", 256): "1"}, "is not a valid GitLab CI/CD variable name"},
		{"job variable", map[string]string{"FULLSEND_FORGE": "github"}, "gitlab.control_runner_variables.FULLSEND_FORGE would override the FULLSEND_FORGE variable that " + pollTemplatePath + " already sets"},
		{"rule variable", map[string]string{"FULLSEND_POLL_MODE": "x"}, "would override the FULLSEND_POLL_MODE variable"},
		{"git depth", map[string]string{"GIT_DEPTH": "10"}, "would override the GIT_DEPTH variable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateControlRunnerVariables(tt.vars)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestCollectGitLabPerRepoInstallFiles_ControlRunnerVariables(t *testing.T) {
	vars := map[string]string{"KUBERNETES_CPU_REQUEST": "0.5", "KUBERNETES_MEMORY_LIMIT": "1Gi"}
	withVars, err := CollectGitLabPerRepoInstallFiles(nil, []string{"control"}, vars, "", "")
	require.NoError(t, err)
	without, err := CollectGitLabPerRepoInstallFiles(nil, []string{"control"}, nil, "", "")
	require.NoError(t, err)
	require.Len(t, withVars, len(without))

	seen := 0
	for i, f := range withVars {
		s := string(f.Content)
		assert.NotContains(t, s, ControlRunnerVariablesPlaceholder, f.Path)
		assert.NotContains(t, string(without[i].Content), ControlRunnerVariablesPlaceholder, f.Path)
		if !IsGitLabControlJobTemplate(f.Path) {
			assert.Equal(t, string(without[i].Content), s, "%s must not change", f.Path)
			continue
		}
		seen++
		jobVars := controlJobVariables(t, s)
		assert.Equal(t, "0.5", jobVars["KUBERNETES_CPU_REQUEST"], f.Path)
		assert.Equal(t, "1Gi", jobVars["KUBERNETES_MEMORY_LIMIT"], f.Path)
		assert.NotContains(t, controlJobVariables(t, string(without[i].Content)), "KUBERNETES_CPU_REQUEST", f.Path)
	}
	assert.Equal(t, 2, seen, "poll and dispatcher templates both receive the variables")

	_, err = CollectGitLabPerRepoInstallFiles(nil, nil, map[string]string{"FULLSEND_FORGE": "x"}, "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "would override the FULLSEND_FORGE variable")
}
