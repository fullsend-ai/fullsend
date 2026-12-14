package scaffold

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// A comment of 50,000 three-byte characters is about 150 KB, more than the
// 128 KiB Linux allows in one environment variable, and still under GitHub's
// comment limit. The route steps must find its command without the comment
// ever being an environment variable, so that "Build event payload" gets to
// refuse it with a reply instead of the job failing with none (#10345).
func longMultibyteCommand(t *testing.T, command string) string {
	t.Helper()
	body := command + " " + strings.Repeat("好", 50000)
	require.Greater(t, len(body), 128*1024, "test comment must be over 128 KiB")
	return body
}

func TestDetermineStage_LongMultibyteCommandIsRouted(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	env := map[string]string{
		"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created",
		"COMMENT_BODY":       longMultibyteCommand(t, "/fs-review"),
		"COMMENT_USER_LOGIN": "triager", "COMMENT_USER_TYPE": "User",
		"ISSUE_IS_PR": "true", "GITHUB_REPOSITORY": "acme/widgets",
	}
	got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": permissionGHStub})
	assert.Equal(t, "review", got.outputs["stage"])
}

func TestCELRouteOptIn_LongMultibyteCommandIsRouted(t *testing.T) {
	requireYQ(t)
	files := map[string]string{".fullsend/config.yaml": "agents:\n  - name: prioritize\n    trigger: \"true\"\n"}
	env := optInEnv("issue_comment", "false", "")
	env["COMMENT_BODY"] = longMultibyteCommand(t, "/fs-prioritize")
	got := runRouteStep(t, "Detect CEL route opt-in", env, files)
	assert.Equal(t, "prioritize", got.outputs["agent"])
	assert.Equal(t, "true", got.outputs["opt_in"])
}

// The command is the first word of the first line, read from the event file
// as it was from the environment variable before.
func TestDetermineStage_CommandParsingFromEventFile(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	cases := []struct {
		name, body, want string
	}{
		{"plain", "/fs-review", "review"},
		{"trailing punctuation", "/fs-review.", "review"},
		{"leading spaces", "   /fs-review now", "review"},
		{"windows line ending", "/fs-review\r\nplease", "review"},
		{"command on a later line", "please\n/fs-review", ""},
		{"blank first line", "\n/fs-review", ""},
		{"empty comment", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created",
				"COMMENT_BODY":       tc.body,
				"COMMENT_USER_LOGIN": "triager", "COMMENT_USER_TYPE": "User",
				"ISSUE_IS_PR": "true", "GITHUB_REPOSITORY": "acme/widgets",
			}
			got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": permissionGHStub})
			assert.Equal(t, tc.want, got.outputs["stage"])
		})
	}
}

// An event without a comment, or with a body that is not text, has no
// command and must not fail the step.
func TestDetermineStage_EventWithoutCommentText(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	for name, event := range map[string]string{
		"no comment": `{"issue":{"number":1}}`,
		"null body":  `{"comment":{"body":null}}`,
		"non-string": `{"comment":{"body":42}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "event.json")
			require.NoError(t, os.WriteFile(path, []byte(event), 0o644))
			env := map[string]string{
				"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created",
				"COMMENT_USER_LOGIN": "triager", "COMMENT_USER_TYPE": "User",
				"ISSUE_IS_PR": "true", "GITHUB_REPOSITORY": "acme/widgets",
				"GITHUB_EVENT_PATH": path,
			}
			got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": permissionGHStub})
			assert.Empty(t, got.outputs["stage"])
		})
	}
}

// No step of the dispatch workflow may bind the raw comment text of the
// triggering event to an environment variable: a step whose environment
// holds a variable over 128 KiB cannot start.
func TestReusableDispatch_NoStepBindsRawCommentBody(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	var wf struct {
		Env  map[string]string `yaml:"env"`
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []struct {
				Name string            `yaml:"name"`
				Env  map[string]string `yaml:"env"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &wf))
	// The comment body by name, or the whole comment or event as JSON.
	raw := regexp.MustCompile(`github\.event\.comment(\.body|\[|\s*\))|toJSON\(\s*github\.event\s*\)`)
	check := func(env map[string]string, where string) {
		for k, v := range env {
			assert.NotRegexp(t, raw, v, "%s env %s", where, k)
		}
	}
	check(wf.Env, "workflow")
	require.NotEmpty(t, wf.Jobs)
	for jobName, job := range wf.Jobs {
		check(job.Env, "job "+jobName)
		for _, step := range job.Steps {
			check(step.Env, "job "+jobName+" step "+step.Name)
			check(step.With, "job "+jobName+" step "+step.Name+" with")
		}
	}
}
