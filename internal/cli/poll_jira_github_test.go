package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/jiradispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
)

const testWorkflowRef = "acme/widgets/.github/workflows/fullsend-jira-poll.yml@refs/heads/main"

func TestParseWorkflowRef(t *testing.T) {
	got, err := parseWorkflowRef(testWorkflowRef)
	require.NoError(t, err)
	assert.Equal(t, workflowRef{owner: "acme", repo: "widgets", file: "fullsend-jira-poll.yml", branch: "main"}, got)

	got, err = parseWorkflowRef("acme/widgets/.github/workflows/poll.yml@refs/heads/release/v1@x")
	require.NoError(t, err)
	assert.Equal(t, "release/v1@x", got.branch, "a branch keeps its slashes and @")

	for _, bad := range []string{
		"",
		"acme/widgets/.github/workflows/poll.yml",
		"acme/widgets/.github/workflows/poll.yml@refs/tags/v1",
		"acme/widgets/.github/workflows/poll.yml@refs/pull/1/merge",
		"acme/widgets/.github/workflows/poll.yml@refs/heads/",
		"acme/widgets/.github/workflows/@refs/heads/main",
		"acme/widgets/.github/workflows/sub/poll.yml@refs/heads/main",
		"acme/widgets/workflows/poll.yml@refs/heads/main",
		"acme/.github/workflows/poll.yml@refs/heads/main",
		"/widgets/.github/workflows/poll.yml@refs/heads/main",
		"acme//.github/workflows/poll.yml@refs/heads/main",
	} {
		_, err := parseWorkflowRef(bad)
		assert.Error(t, err, "%q", bad)
	}
}

func TestValidateJiraPollArgs_DispatchWorkflow(t *testing.T) {
	settings := jiraPollSettings{}
	out := filepath.Join(t.TempDir(), "dispatches.json")

	args, err := validateJiraPollArgs(settings, "acme/widgets", "", "/fs", testWorkflowRef)
	require.NoError(t, err)
	assert.Equal(t, "fullsend-jira-poll.yml", args.workflow.file)
	assert.Empty(t, args.outputPath)

	_, err = validateJiraPollArgs(settings, "acme/widgets", out, "/fs", testWorkflowRef)
	assert.ErrorContains(t, err, "cannot be used together")

	_, err = validateJiraPollArgs(settings, "acme/widgets", "", "/fs", "acme/widgets")
	assert.ErrorContains(t, err, "github.workflow_ref")

	_, err = validateJiraPollArgs(settings, "acme/widgets", "", "/fs", "")
	assert.ErrorContains(t, err, "--output is required")
}

func TestNewGitHubRecordDispatcher(t *testing.T) {
	ref, err := parseWorkflowRef(testWorkflowRef)
	require.NoError(t, err)
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}

	_, err = newGitHubRecordDispatcher(ref, env(nil))
	assert.ErrorContains(t, err, forge.SecretDispatch)

	clearPollEnv(t)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	orig := ghAuthTokenFn
	t.Cleanup(func() { ghAuthTokenFn = orig })
	ghAuthTokenFn = func() ([]byte, error) { return nil, errors.New("not logged in") }
	_, err = newGitHubRecordDispatcher(ref, env(map[string]string{forge.SecretDispatch: "s3cret"}))
	assert.ErrorContains(t, err, "GitHub token")

	t.Setenv("GH_TOKEN", "gh-token")
	before := time.Now()
	d, err := newGitHubRecordDispatcher(ref, env(map[string]string{forge.SecretDispatch: "s3cret"}))
	require.NoError(t, err)
	assert.Equal(t, []string{"acme", "widgets", "fullsend-jira-poll.yml", "main", "s3cret"}, []string{d.Owner, d.Repo, d.Workflow, d.Ref, d.Secret})
	assert.NotNil(t, d.Client)
	assert.WithinDuration(t, before.Add(githubDispatchWindow), d.Deadline, time.Minute)
}

// TestJiraPollGitHubOptions pins that the dispatch path screens records
// for all four Jira credentials, and the file path screens nothing: there
// the failed run would stop the step that sends the dispatch file.
func TestJiraPollGitHubOptions(t *testing.T) {
	env := map[string]string{
		"FULLSEND_JIRA_TOKEN":         "tok",
		"FULLSEND_JIRA_EMAIL":         "bot@example.com",
		"FULLSEND_JIRA_CLIENT_ID":     "cid",
		"FULLSEND_JIRA_CLIENT_SECRET": "csecret",
	}
	getenv := func(k string) string { return env[k] }
	d := jiradispatch.GitHubDispatcher{Owner: "acme"}

	opts := jiraPollGitHubOptions(jiraPollArgs{targetRepo: "acme/widgets"}, &celMatcher{}, d, getenv)
	assert.Equal(t, d, opts.Dispatcher)
	assert.Equal(t, env, opts.Credentials)
	assert.Equal(t, "acme/widgets", opts.TargetRepo)

	opts = jiraPollGitHubOptions(jiraPollArgs{targetRepo: "acme/widgets", outputPath: "out.json"}, &celMatcher{}, nil, getenv)
	assert.Nil(t, opts.Dispatcher)
	assert.Nil(t, opts.Credentials)
	assert.Equal(t, "out.json", opts.OutputPath)
}

func TestRunJiraRecord(t *testing.T) {
	record := jirapoll.DispatchRecord{Agent: "triage", SourceRepo: "acme/widgets", EventType: "comment", EventPayload: json.RawMessage(`{"a":1}`), StatusRepo: "acme/widgets", StatusNumber: "PROJ-1"}
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	env := map[string]string{
		forge.SecretDispatch:   "s3cret",
		"GITHUB_REPOSITORY":    "acme/widgets",
		jiraRecordEnv:          string(raw),
		jiraRecordSignatureEnv: jiradispatch.SignRecord("s3cret", "acme/widgets", raw),
	}
	getenv := func(k string) string { return env[k] }

	out := filepath.Join(t.TempDir(), "dispatches.json")
	require.NoError(t, runJiraRecord(out, getenv))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	var got []jirapoll.DispatchRecord
	require.NoError(t, json.Unmarshal(data, &got))
	require.Len(t, got, 1)
	assert.Equal(t, record.StatusNumber, got[0].StatusNumber)
	assert.JSONEq(t, string(record.EventPayload), string(got[0].EventPayload))

	assert.ErrorContains(t, runJiraRecord("", getenv), "--output is required")

	for name, change := range map[string][2]string{
		"other repository": {"GITHUB_REPOSITORY", "acme/other"},
		"bad signature":    {jiraRecordSignatureEnv, "00"},
		"no secret":        {forge.SecretDispatch, ""},
		"no repository":    {"GITHUB_REPOSITORY", ""},
	} {
		t.Run(name, func(t *testing.T) {
			changed := map[string]string{}
			for k, v := range env {
				changed[k] = v
			}
			changed[change[0]] = change[1]
			out := filepath.Join(t.TempDir(), "dispatches.json")
			require.Error(t, runJiraRecord(out, func(k string) string { return changed[k] }))
			_, err := os.Stat(out)
			assert.True(t, os.IsNotExist(err), "no dispatch file for a rejected record")
		})
	}
}

func TestPollCmd_DispatchWorkflowPreflight(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		wantErr string
	}{
		{name: "GitLab target", args: []string{"--target-forge", "gitlab"}, wantErr: "--dispatch-workflow works only with"},
		{name: "with --output", args: []string{"--output", "out.json"}, wantErr: "cannot be used together"},
		{name: "missing dispatch secret", wantErr: "FULLSEND_DISPATCH_SECRET is required"},
		{
			name:    "missing Jira credentials",
			env:     map[string]string{forge.SecretDispatch: "s3cret", "GH_TOKEN": "gh-token"},
			wantErr: "create Jira client",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearPollEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			cmd := newPollCmd()
			cmd.SetArgs(append([]string{
				"--input-driver", "jira-poll",
				"--target-repo", "acme/widgets",
				"--dispatch-workflow", testWorkflowRef,
				"--fullsend-dir", writeJiraPollConfig(t, enabledJiraPollConfig),
			}, tt.args...))
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestPollCmd_JiraRecord(t *testing.T) {
	clearPollEnv(t)
	raw := []byte(`{"agent":"triage","event_type":"comment","event_payload":{}}`)
	t.Setenv(forge.SecretDispatch, "s3cret")
	t.Setenv("GITHUB_REPOSITORY", "acme/widgets")
	t.Setenv(jiraRecordEnv, string(raw))
	t.Setenv(jiraRecordSignatureEnv, jiradispatch.SignRecord("s3cret", "acme/widgets", raw))
	out := filepath.Join(t.TempDir(), "dispatches.json")

	cmd := newPollCmd()
	cmd.SetArgs([]string{"--input-driver", "jira-record", "--output", out, "--fullsend-dir", t.TempDir()})
	require.NoError(t, cmd.ExecuteContext(context.Background()))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"agent": "triage"`)
}
