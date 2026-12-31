package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/ui"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/jiramock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddJiraRunLabel(t *testing.T) {
	for _, tc := range []struct {
		name, source, label                                 string
		existing, fail, missingIdentity, missingCredentials bool
		noRequests, nilTracking                             bool
		want                                                string
		writes                                              int
	}{
		{name: "nil tracking", source: "jira", nilTracking: true, noRequests: true, want: "not configured"},
		{name: "configured", source: "jira", label: "ai-coding-agent", want: "Jira run label applied", writes: 1},
		{name: "retry", source: "jira", label: "ai-coding-agent", existing: true, want: "Jira run label applied"},
		{name: "disabled", source: "jira", noRequests: true, want: "not configured"},
		{name: "other tracker", source: "github", noRequests: true, label: "ai-coding-agent"},
		{name: "write failure", source: "jira", label: "ai-coding-agent", fail: true, want: "Failed to add Jira run label", writes: 1},
		{name: "missing identity", source: "jira", label: "ai-coding-agent", missingIdentity: true, want: "missing work-item identity"},
		{name: "missing credentials", source: "jira", label: "ai-coding-agent", missingCredentials: true, want: "Jira run label skipped"},
		{name: "invalid setting", source: "jira", noRequests: true, label: "bad label", want: "run_label must not contain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests, writes := 0, 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Path == "/_edge/tenant_info" {
					fmt.Fprint(w, `{"cloudId":"`+testCloudID+`"}`)
					return
				}
				assert.Equal(t, "/ex/jira/"+testCloudID+"/rest/api/3/issue/PROJ-7", r.URL.Path)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				if r.Method == http.MethodGet {
					labels := []string{"existing"}
					if tc.existing {
						labels = append(labels, tc.label)
					}
					data, _ := json.Marshal(labels)
					fmt.Fprintf(w, `{"fields":{"labels":%s}}`, data)
					return
				}
				assert.Equal(t, http.MethodPut, r.Method)
				writes++
				if tc.fail {
					w.WriteHeader(403)
					return
				}
				w.WriteHeader(204)
			}))
			defer server.Close()
			old := jiraScopedTestOptions
			jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(server.Client())}
			defer func() { jiraScopedTestOptions = old }()
			for _, key := range []string{jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
				t.Setenv(key, "")
			}
			if !tc.missingCredentials {
				t.Setenv(jira.TokenEnvVar, "test-token")
			}
			tracking := jiraTracking(server.URL, server.URL)
			tracking.conn.JiraAgentStartLabel = tc.label
			if tc.nilTracking {
				tracking = jiraConn{}
			}
			opts := statusOpts{trackerSource: tc.source, trackerProject: "PROJ", statusNum: 7}
			if tc.missingIdentity {
				opts.statusNum = 0
			}
			var out bytes.Buffer
			addJiraRunLabel(context.Background(), tracking, opts, ui.New(&out))
			require.Contains(t, out.String(), tc.want)
			require.Equal(t, tc.writes, writes)
			if tc.noRequests {
				require.Zero(t, requests)
			}
		})
	}
}

func TestRemoveJiraRequestLabel(t *testing.T) {
	labelEvent := func(system, kind, action, name string) map[string]any {
		return map[string]any{
			"source":     map[string]any{"system": system},
			"transition": map[string]any{"kind": kind, "label": map[string]any{"name": name, "action": action}},
		}
	}
	added := labelEvent("jira", "label_changed", "added", "ready-to-code")
	// ADR 0172: a label that a bot adds, such as triage's hand-off to code,
	// comes off as the run starts like a person's.
	botAdded := labelEvent("jira", "label_changed", "added", "ready-to-code")
	botAdded["actor"] = map[string]any{"kind": "bot"}
	comment := map[string]any{"source": map[string]any{"system": "jira"}, "transition": map[string]any{"kind": "comment_added"}}
	for _, tc := range []struct {
		name, runLabel, want, agent         string
		event                               map[string]any
		onIssue, fail                       bool
		missingIdentity, missingCredentials bool
		missingProject, nilTracking         bool
		noRequests                          bool
		writes                              int
	}{
		{name: "label request", event: added, onIssue: true, want: `✓ Jira request label "ready-to-code" removed`, writes: 1},
		{name: "label a bot added", event: botAdded, onIssue: true, want: `✓ Jira request label "ready-to-code" removed`, writes: 1},
		{name: "run label stays", event: added, onIssue: true, runLabel: "fs-code-agent", want: `✓ Jira request label "ready-to-code" removed`, writes: 1},
		{name: "already gone", event: added, want: `✓ Jira request label "ready-to-code" removed`},
		{name: "write failure", event: added, onIssue: true, fail: true, want: `! Failed to remove Jira request label "ready-to-code"`, writes: 1},
		{name: "nil tracking", event: added, nilTracking: true, noRequests: true, want: `! Jira request label "ready-to-code" left on the issue: Jira requires connections.jira`},
		{name: "same name as run label", event: added, runLabel: "ready-to-code", noRequests: true, want: `! Jira request label "ready-to-code" left on the issue: it is also the run label`},
		{name: "missing identity", event: added, missingIdentity: true, noRequests: true, want: `! Jira request label "ready-to-code" left on the issue: missing work-item identity`},
		{name: "missing project", event: added, missingProject: true, noRequests: true, want: `! Jira request label "ready-to-code" left on the issue: missing work-item identity`},
		{name: "missing credentials", event: added, missingCredentials: true, noRequests: true, want: `! Jira request label "ready-to-code" left on the issue: jira: FULLSEND_JIRA_TOKEN is required`},
		{name: "label removed", event: labelEvent("jira", "label_changed", "removed", "ready-to-code"), noRequests: true},
		{name: "empty label name", event: labelEvent("jira", "label_changed", "added", ""), noRequests: true},
		{name: "comment", event: comment, noRequests: true},
		{name: "label on another transition", event: labelEvent("jira", "comment_added", "added", "ready-to-code"), noRequests: true},
		{name: "github label", event: labelEvent("github", "label_changed", "added", "ready-to-code"), noRequests: true},
		{name: "no event", noRequests: true},
		{name: "repo-finder keeps the code request", agent: "repo-finder", event: added, onIssue: true, noRequests: true,
			want: `Jira request label "ready-to-code" stays on the issue: repo-finder chooses where code runs`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests, writes := 0, 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Path == "/_edge/tenant_info" {
					_, _ = fmt.Fprint(w, `{"cloudId":"`+testCloudID+`"}`)
					return
				}
				assert.Equal(t, "/ex/jira/"+testCloudID+"/rest/api/3/issue/PROJ-7", r.URL.Path)
				if r.Method == http.MethodGet {
					labels := []string{"existing"}
					if tc.runLabel != "" {
						labels = append(labels, tc.runLabel)
					}
					if tc.onIssue {
						labels = append(labels, "ready-to-code")
					}
					data, _ := json.Marshal(labels)
					_, _ = fmt.Fprintf(w, `{"fields":{"labels":%s}}`, data)
					return
				}
				assert.Equal(t, http.MethodPut, r.Method)
				writes++
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				// Only the request label comes off; the run label and the rest stay.
				assert.Equal(t, map[string]any{"update": map[string]any{"labels": []any{map[string]any{"remove": "ready-to-code"}}}}, body)
				if tc.fail {
					w.WriteHeader(403)
					return
				}
				w.WriteHeader(204)
			}))
			defer server.Close()
			old := jiraScopedTestOptions
			jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(server.Client())}
			defer func() { jiraScopedTestOptions = old }()
			for _, key := range []string{jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
				t.Setenv(key, "")
			}
			if !tc.missingCredentials {
				t.Setenv(jira.TokenEnvVar, "test-token")
			}
			tracking := jiraTracking(server.URL, server.URL)
			tracking.conn.JiraAgentStartLabel = tc.runLabel
			if tc.nilTracking {
				tracking = jiraConn{}
			}
			opts := statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7}
			if tc.missingIdentity {
				opts.statusNum = 0
			}
			if tc.missingProject {
				opts.trackerProject = ""
			}
			var out bytes.Buffer
			removeJiraRequestLabel(context.Background(), tracking, tc.agent, opts, tc.event, ui.New(&out))
			if tc.want == "" {
				require.Empty(t, out.String())
			} else {
				require.Contains(t, out.String(), tc.want)
			}
			require.Equal(t, tc.writes, writes)
			if tc.noRequests {
				require.Zero(t, requests)
			}
		})
	}
}

// TestRunAgent_RemovesJiraRequestLabel runs a Jira run that a label add
// started, until the fake openshell stops it at the sandbox check. By then
// the run label, if one is set, is on and the label that asked for the run
// is off, both in the edits sent and on the jiramock issue.
func TestRunAgent_RemovesJiraRequestLabel(t *testing.T) {
	remove := `{"update":{"labels":[{"remove":"ready-to-code"}]}}`
	for _, tc := range []struct {
		name, runLabel string
		want, labels   []string
	}{
		{name: "run label", runLabel: "fs-code-agent", want: []string{`{"update":{"labels":[{"add":"fs-code-agent"}]}}`, remove}, labels: []string{"bug", "fs-code-agent"}},
		{name: "no run label", want: []string{remove}, labels: []string{"bug"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFakeOpenshell(t)
			unsetWorkItemEnv(t)
			t.Setenv("GITHUB_EVENT_PATH", "")
			for _, key := range []string{jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar} {
				t.Setenv(key, "")
			}
			t.Setenv(jira.TokenEnvVar, "test-token")
			mock, state := jiramock.NewServer()
			defer mock.Close()
			state.AddIssue("PROJ-1", []string{"bug", "ready-to-code"})
			jiraAPI := http.StripPrefix("/ex/jira/"+testCloudID, mock.Config.Handler)
			var updates []string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/_edge/tenant_info" {
					_, _ = fmt.Fprint(w, `{"cloudId":"`+testCloudID+`"}`)
					return
				}
				assert.Equal(t, "/ex/jira/"+testCloudID+"/rest/api/3/issue/PROJ-1", r.URL.Path)
				if r.Method != http.MethodGet {
					body, _ := io.ReadAll(r.Body)
					updates = append(updates, string(body))
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				jiraAPI.ServeHTTP(w, r)
			}))
			defer server.Close()
			useJiraScopedTestClient(t, server)
			dir := writeCodeHarnessFixture(t)
			config := "agents:\n  - harness/code.yaml\ntracker:\n  jira:\n    base_url: " + server.URL + "\n    api_url: " + server.URL + "\n    project: PROJ\n"
			if tc.runLabel != "" {
				config += "    run_label: " + tc.runLabel + "\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(config), 0o644))
			writeDispatchPayload(t, dir, `{"_normalized_event":{"repo":"org/repo","entity":{"kind":"work_item","id":10042,"key":"PROJ-1","url":"https://example.atlassian.net/browse/PROJ-1"},"transition":{"kind":"label_changed","label":{"name":"ready-to-code","action":"added"}},"actor":{"id":"u1","kind":"human","role":"write","is_entity_author":false},"state":{"labels":["ready-to-code"]},"source":{"system":"jira","raw_type":"changelog","raw_action":"updated"}}}`)

			require.ErrorContains(t, runCodeAgentForWorkItemTest(t, dir), "openshell")
			require.Equal(t, tc.want, updates)
			require.Equal(t, tc.labels, state.Labels("PROJ-1"))
		})
	}
}

func TestInvalidJiraRunLabelDoesNotBlockDiscovery(t *testing.T) {
	cfg := jiraTracking(testJiraSite, "")
	cfg.conn.JiraAgentStartLabel = "not a label"
	discovered := false
	env, err := resolveJiraRunEnv(context.Background(), "jira", cfg, false, func(context.Context, jira.ScopedConfig) (string, error) {
		discovered = true
		return "https://api.atlassian.com/ex/jira/" + testCloudID, nil
	})
	require.NoError(t, err)
	require.True(t, discovered)
	require.NotEmpty(t, env[envJiraAPIURL])
}
