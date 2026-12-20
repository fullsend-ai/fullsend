package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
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

	_, err = parseWorkflowRef("acme/widgets/.github/workflows/poll.yml@refs/tags/v1")
	require.ErrorContains(t, err, "must be the github.workflow_ref of a branch run")

	for _, bad := range []string{
		"",
		"acme/widgets/.github/workflows/poll.yml",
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

	client := &recordingWorkflowClient{}
	newClient := func() (jiradispatch.WorkflowDispatcher, error) { return client, nil }

	_, err = newGitHubRecordDispatcher(ref, env(nil), newClient)
	assert.ErrorContains(t, err, forge.SecretDispatch)

	noToken := func() (jiradispatch.WorkflowDispatcher, error) { return nil, errGitHubTokenMissing }
	_, err = newGitHubRecordDispatcher(ref, env(map[string]string{forge.SecretDispatch: "s3cret"}), noToken)
	assert.ErrorIs(t, err, errGitHubTokenMissing)

	before := time.Now()
	d, err := newGitHubRecordDispatcher(ref, env(map[string]string{forge.SecretDispatch: "s3cret"}), newClient)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme", "widgets", "fullsend-jira-poll.yml", "main", "s3cret"}, []string{d.Owner, d.Repo, d.Workflow, d.Ref, d.Secret})
	assert.Equal(t, client, d.Client)
	assert.WithinDuration(t, before.Add(githubDispatchWindow), d.Deadline, time.Minute)
}

// TestNewDispatchClient pins where --dispatch-workflow sends: the runner's
// GitHub instance, and never api.github.com in place of an instance the CLI
// cannot use, such as an emulator over plain HTTP.
func TestNewDispatchClient(t *testing.T) {
	clearPollEnv(t)
	t.Setenv("GH_TOKEN", "gh-token")
	for name, tc := range map[string]struct{ server, api, base string }{
		"no server named":            {base: "https://api.github.com"},
		"github.com":                 {server: "https://github.com", base: "https://api.github.com"},
		"enterprise server":          {server: "https://ghe.example.com", api: "https://ghe.example.com/api/v3", base: "https://ghe.example.com/api/v3"},
		"emulator over plain HTTP":   {server: "http://127.0.0.1:3000", api: "http://127.0.0.1:3000/api/v3"},
		"enterprise server, no API":  {server: "https://ghe.example.com"},
		"API of another server":      {server: "https://ghe.example.com", api: "https://api.github.com"},
		"unparseable server address": {server: "https://%zz"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GITHUB_SERVER_URL", tc.server)
			t.Setenv("GITHUB_API_URL", tc.api)
			client, err := newDispatchClient()
			if tc.base == "" {
				assert.ErrorContains(t, err, "not sent to api.github.com instead")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.base, client.(*gh.LiveClient).BaseURL())
		})
	}
}

// recordingWorkflowClient is a GitHub client that records each
// workflow_dispatch call, with whether the issue's lastCheck had been
// written when it came (checkpointed), and answers with err.
type recordingWorkflowClient struct {
	calls        []map[string]string
	targets      []string
	checkpointed func() bool
	atCall       []bool
	err          error
}

func (c *recordingWorkflowClient) DispatchWorkflow(_ context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error {
	c.calls = append(c.calls, inputs)
	c.targets = append(c.targets, owner+"/"+repo+"/"+workflowFile+"@"+ref)
	if c.checkpointed != nil {
		c.atCall = append(c.atCall, c.checkpointed())
	}
	return c.err
}

// TestRunJiraPoll_DispatchWorkflow runs the command's own composition
// (runJiraPoll) against the jiramock Jira server and the production CEL
// matcher: with --dispatch-workflow the matched record goes, signed, to the
// caller workflow before the issue's lastCheck is written, a dispatch GitHub
// rejects leaves the lastCheck unwritten, and a record holding the Jira
// token is not sent. With polling disabled nothing is built or sent, and no
// secret is needed.
func TestRunJiraPoll_DispatchWorkflow(t *testing.T) {
	const lastCheckKey = "fullsend.poll.acme.widgets.lastCheck"
	const jiraToken = "jira-token-for-the-screen"
	for name, tc := range map[string]struct {
		holdsToken  bool
		dispatchErr error
		disabled    bool
	}{
		"sent":                 {},
		"rejected":             {dispatchErr: errors.New("workflow not found")},
		"holds the Jira token": {holdsToken: true},
		"polling disabled":     {disabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			clearPollEnv(t)
			if !tc.disabled {
				t.Setenv(forge.SecretDispatch, "s3cret")
			}
			t.Setenv("FULLSEND_JIRA_TOKEN", jiraToken)
			l := newJiraLifecycle(t, jirapoll.TargetForgeGitHub)
			setJiraPollTracker(t, l.configDir, !tc.disabled)
			if tc.holdsToken {
				// The issue's labels are in every record it starts.
				l.label(lifecycleDeveloper, "Dev One", jiraToken)
			}
			l.label(lifecycleDeveloper, "Dev One", "ready-for-triage")

			checkpointed := func() bool {
				raw, err := l.client.GetEntityProperty(context.Background(), lifecycleIssueKey, lastCheckKey)
				return err == nil && len(raw) > 0
			}
			client := &recordingWorkflowClient{err: tc.dispatchErr, checkpointed: checkpointed}
			var built bool
			clients := jiraPollClients{
				jira: func(jiraPollSettings) (jirapoll.JiraClient, error) { return l.client, nil },
				dispatch: func() (jiradispatch.WorkflowDispatcher, error) {
					built = true
					return client, nil
				},
			}
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			err := runJiraPoll(cmd, "", "", "", "acme/widgets", "", l.configDir, testWorkflowRef, clients)

			if tc.disabled {
				require.NoError(t, err)
				assert.False(t, built, "no GitHub client is built while polling is disabled")
				assert.Empty(t, client.calls)
				return
			}
			if tc.holdsToken {
				require.ErrorContains(t, err, "FULLSEND_JIRA_TOKEN")
				assert.NotContains(t, err.Error(), jiraToken)
				assert.Empty(t, client.calls, "a record holding the Jira token is not sent")
				assert.False(t, checkpointed(), "a held issue keeps its lastCheck")
				return
			}
			require.Len(t, client.calls, 1)
			assert.Equal(t, []string{"acme/widgets/fullsend-jira-poll.yml@main"}, client.targets)
			assert.Equal(t, []bool{false}, client.atCall, "the record is sent before lastCheck is written")
			record, verr := jiradispatch.VerifyRecord("s3cret", "acme/widgets", client.calls[0][jiradispatch.RecordInput], client.calls[0][jiradispatch.SignatureInput], time.Now())
			require.NoError(t, verr)
			assert.Equal(t, "triage", record.Agent)
			if tc.dispatchErr != nil {
				assert.ErrorIs(t, err, tc.dispatchErr)
				assert.False(t, checkpointed(), "a rejected record leaves lastCheck unwritten")
				return
			}
			require.NoError(t, err)
			assert.True(t, checkpointed(), "lastCheck is written once the record is sent")
		})
	}
}

func TestRunJiraPoll_OversizedLabelRequestRecovers(t *testing.T) {
	const lastCheckKey = "fullsend.poll.acme.widgets.lastCheck"
	clearPollEnv(t)
	t.Setenv(forge.SecretDispatch, "s3cret")
	t.Setenv("FULLSEND_JIRA_TOKEN", "jira-token-for-the-screen")
	l := newJiraLifecycle(t, jirapoll.TargetForgeGitHub)
	setJiraPollTracker(t, l.configDir, true)
	labels := []string{"bug"}
	for i := range 270 {
		labels = append(labels, fmt.Sprintf("pad-%03d-%s", i, strings.Repeat("x", 240)))
	}
	l.state.SetIssueLabels(lifecycleIssueKey, labels)
	l.label(lifecycleDeveloper, "Dev One", "ready-for-triage")

	client := &recordingWorkflowClient{}
	clients := jiraPollClients{
		jira:     func(jiraPollSettings) (jirapoll.JiraClient, error) { return l.client, nil },
		dispatch: func() (jiradispatch.WorkflowDispatcher, error) { return client, nil },
	}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	require.NoError(t, l.client.SetEntityProperty(cmd.Context(), lifecycleIssueKey, lastCheckKey, l.base.Format(time.RFC3339Nano)))
	poll := func() error {
		return runJiraPoll(cmd, "", "", "", "acme/widgets", "", l.configDir, testWorkflowRef, clients)
	}

	err := poll()
	require.ErrorIs(t, err, dispatch.ErrTransportBudget)
	assert.ErrorContains(t, err, lifecycleIssueKey)
	assert.ErrorContains(t, err, "bytes")
	assert.NotContains(t, err.Error(), labels[1], "the error contains no label data")
	assert.Empty(t, client.calls)
	checkpoint, err := l.client.GetEntityProperty(cmd.Context(), lifecycleIssueKey, lastCheckKey)
	require.NoError(t, err)
	var held time.Time
	require.NoError(t, json.Unmarshal(checkpoint, &held))
	require.True(t, held.Equal(l.base), "the oversized request must stay eligible")

	// Only the current labels shrink. The original trigger addition is still
	// the only changelog entry, so it must be discovered again to dispatch.
	l.state.SetIssueLabels(lifecycleIssueKey, []string{"bug", "ready-for-triage"})
	require.NoError(t, poll())
	require.Len(t, client.calls, 1)
	record, err := jiradispatch.VerifyRecord("s3cret", "acme/widgets", client.calls[0][jiradispatch.RecordInput], client.calls[0][jiradispatch.SignatureInput], time.Now())
	require.NoError(t, err)
	assert.Equal(t, "triage", record.Agent)
	assert.Equal(t, "changelog", record.EventType)
	assert.NotContains(t, string(record.EventPayload), labels[1])
	checkpoint, err = l.client.GetEntityProperty(cmd.Context(), lifecycleIssueKey, lastCheckKey)
	require.NoError(t, err)
	var advanced time.Time
	require.NoError(t, json.Unmarshal(checkpoint, &advanced))
	assert.True(t, advanced.After(held), "the recovered request advances lastCheck")
	require.NoError(t, poll())
	assert.Len(t, client.calls, 1, "the committed request is not sent again")
}

// setJiraPollTracker adds to the config in dir the tracker.jira settings
// runJiraPoll reads, with polling enabled or not.
func setJiraPollTracker(t *testing.T, dir string, enabled bool) {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var cfg map[string]any
	require.NoError(t, yaml.Unmarshal(data, &cfg))
	cfg["tracker"] = map[string]any{"jira": map[string]any{
		"base_url": lifecycleJiraBaseURL,
		"project":  "PROJ",
		"poll":     map[string]any{"enabled": enabled},
	}}
	data, err = yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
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
		jiraRecordSignatureEnv: jiradispatch.SignRecord("s3cret", "acme/widgets", time.Now().Add(time.Hour), raw),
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
		"expired":          {jiraRecordSignatureEnv, jiradispatch.SignRecord("s3cret", "acme/widgets", time.Now().Add(-time.Second), raw)},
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
		{
			// The command's own client factory refuses before any send.
			name:    "emulator over plain HTTP",
			env:     map[string]string{forge.SecretDispatch: "s3cret", "GH_TOKEN": "gh-token", "GITHUB_SERVER_URL": "http://127.0.0.1:3000"},
			wantErr: "not sent to api.github.com instead",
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
	t.Setenv(jiraRecordSignatureEnv, jiradispatch.SignRecord("s3cret", "acme/widgets", time.Now().Add(time.Hour), raw))
	out := filepath.Join(t.TempDir(), "dispatches.json")

	cmd := newPollCmd()
	cmd.SetArgs([]string{"--input-driver", "jira-record", "--output", out, "--fullsend-dir", t.TempDir()})
	require.NoError(t, cmd.ExecuteContext(context.Background()))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"agent": "triage"`)
}

// The record's run calls the CLI the way the Check record step of the
// reusable poll workflow does: with that step's env names and arguments.
func TestPollCmd_JiraRecordWorkflowStep(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-poll-jira.yml"))
	require.NoError(t, err)
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `yaml:"name"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &wf))
	var env map[string]string
	var args []string
	for _, step := range wf.Jobs["poll"].Steps {
		if step.Name != "Check record" {
			continue
		}
		env = step.Env
		for _, line := range strings.Split(strings.ReplaceAll(step.Run, "\\\n", " "), "\n") {
			if f := strings.Fields(line); len(f) > 1 && f[0] == "fullsend" && f[1] == "poll" {
				args = f[2:]
			}
		}
	}
	require.NotEmpty(t, args, "the Check record step runs fullsend poll")

	clearPollEnv(t)
	raw := `{"agent":"triage","event_type":"changelog","event_payload":{}}`
	values := map[string]string{
		"${{ inputs.record }}":                    raw,
		"${{ inputs.signature }}":                 jiradispatch.SignRecord("s3cret", "acme/widgets", time.Now().Add(jiradispatch.RecordValidity), []byte(raw)),
		"${{ secrets.FULLSEND_DISPATCH_SECRET }}": "s3cret",
	}
	for name, expr := range env {
		value, ok := values[expr]
		require.True(t, ok, "%s takes %s, which this test does not set", name, expr)
		t.Setenv(name, value)
	}
	t.Setenv("GITHUB_REPOSITORY", "acme/widgets")
	outputFlag := slices.Index(args, "--output")
	require.GreaterOrEqual(t, outputFlag, 0, "the workflow must pass --output")
	require.Greater(t, len(args), outputFlag+1, "the workflow must name the output file")
	require.Equal(t, "dispatches.json", args[outputFlag+1])
	output := filepath.Join(t.TempDir(), args[outputFlag+1])
	args[outputFlag+1] = output

	cmd := newPollCmd()
	cmd.SetArgs(args)
	require.NoError(t, cmd.ExecuteContext(context.Background()))
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"agent": "triage"`)
}
