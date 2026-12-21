package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// newFieldGitLabFake returns a GitLab field client over a fake holding
// issue 5 in grp/proj (allowed by gitlabConnectionsConfig through the grp
// group) and in evil/proj (not allowed), with numeric Reach and
// single-select Confidence custom fields.
func newFieldGitLabFake(t *testing.T) (tracker.Client, *tracker.FakeGitLabFieldForge) {
	t.Helper()
	setIssueSourceEnv(t, "", "")
	fake := tracker.NewFakeGitLabFieldForge()
	for i, project := range []string{"grp/proj", "evil/proj"} {
		fake.AddWorkItem(project, &forge.GitLabWorkItem{
			ID: fmt.Sprintf("gid://gitlab/WorkItem/%d", i+1), IID: 5, ProjectPath: project, HasCustomFields: true,
			Description: "Body",
			CustomFields: []forge.GitLabCustomFieldValue{
				{Field: forge.GitLabCustomField{ID: "gid://gitlab/Issuables::CustomField/1", Name: "Reach", FieldType: forge.GitLabCustomFieldNumber}},
				{Field: forge.GitLabCustomField{ID: "gid://gitlab/Issuables::CustomField/3", Name: "Confidence", FieldType: forge.GitLabCustomFieldSingleSelect,
					SelectOptions: []forge.GitLabCustomFieldOption{{ID: "gid://gitlab/Issuables::CustomFieldSelectOption/10", Value: "High"}}}},
			},
		})
	}
	return tracker.NewGitLabFieldClient(fake), fake
}

func gitlabFieldCfg(t *testing.T, tc tracker.Client, out *bytes.Buffer, fields ...string) issuesFieldConfig {
	return issuesFieldConfig{
		trackerName:      trackerGitLab,
		project:          "grp/proj",
		number:           5,
		fields:           fields,
		testClient:       tc,
		testWriter:       out,
		testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
	}
}

func TestRunIssuesSetAndGetFields_GitLab(t *testing.T) {
	tc, fake := newFieldGitLabFake(t)
	var out bytes.Buffer
	cfg := gitlabFieldCfg(t, tc, &out, "Confidence:string=High", "Reach:number=8")

	for i := range 2 {
		out.Reset()
		require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.Equal(t, map[string]any{"fields": []any{
			map[string]any{
				"name": "Confidence", "type": "string", "hidden": false, "storage": "gitlab-custom-field",
				"field_id": "gid://gitlab/Issuables::CustomField/3", "value": "High", "valid": true, "changed": i == 0,
			},
			map[string]any{
				"name": "Reach", "type": "number", "hidden": false, "storage": "gitlab-custom-field",
				"field_id": "gid://gitlab/Issuables::CustomField/1", "value": 8.0, "valid": true, "changed": i == 0,
			},
		}}, got)
	}
	assert.Equal(t, 1, fake.CustomFieldWrites, "both fields in one update")

	out.Reset()
	get := gitlabFieldCfg(t, tc, &out, "Reach", "Confidence:string")
	require.NoError(t, runIssuesGetFields(context.Background(), &get))
	assert.JSONEq(t, `{"fields":[
		{"name":"Reach","type":"number","hidden":false,"storage":"gitlab-custom-field","field_id":"gid://gitlab/Issuables::CustomField/1","value":8,"valid":true},
		{"name":"Confidence","type":"string","hidden":false,"storage":"gitlab-custom-field","field_id":"gid://gitlab/Issuables::CustomField/3","value":"High","valid":true}
	]}`, out.String())

	out.Reset()
	hidden := gitlabFieldCfg(t, tc, &out, "rice:number=3.5", "note:string=hello, world")
	hidden.hidden = true
	require.NoError(t, runIssuesSetFields(context.Background(), &hidden))
	assert.Equal(t, 1, fake.DescriptionWrites, "both hidden fields in one description update")
	assert.True(t, strings.HasPrefix(fake.WorkItems["grp/proj#5"].Description, "Body\n\n<!-- fullsend:fields "))
	out.Reset()
	hidden.fields = []string{"rice", "note"}
	require.NoError(t, runIssuesGetFields(context.Background(), &hidden))
	assert.JSONEq(t, `{"fields":[
		{"name":"rice","type":"number","hidden":true,"storage":"gitlab-issue-description","field_id":"rice","value":3.5,"valid":true},
		{"name":"note","type":"string","hidden":true,"storage":"gitlab-issue-description","field_id":"note","value":"hello, world","valid":true}
	]}`, out.String())
}

func TestRunIssuesField_GitLabExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []string
		setup  func(*tracker.FakeGitLabFieldForge)
		code   int
		want   string
	}{
		{name: "undefined", fields: []string{"Impact:number=1"}, code: FieldUndefinedExitCode,
			want: `set fields on grp/proj#5: no GitLab custom field named "Impact"`},
		{name: "bad option", fields: []string{"Confidence:string=Low"}, code: FieldInvalidExitCode, want: `"Low" is not an allowed value`},
		{name: "wrong type", fields: []string{"Reach:date=2026-01-01"}, code: FieldInvalidExitCode, want: "holds a number, not a date"},
		{name: "rejected", fields: []string{"Reach:number=1"}, code: FieldInvalidExitCode, want: "GitLab rejected the value",
			setup: func(f *tracker.FakeGitLabFieldForge) {
				f.UpdateError = &forge.GitLabMutationError{Mutation: "workItemUpdate", Messages: []string{"bad"}}
			}},
		{name: "no custom fields", fields: []string{"Reach:number=1"}, code: IssueOperationUnsupportedExitCode,
			want:  "GitLab does not offer custom fields for issue grp/proj#5",
			setup: func(f *tracker.FakeGitLabFieldForge) { f.WorkItems["grp/proj#5"].HasCustomFields = false }},
		{name: "forbidden", fields: []string{"Reach:number=1"}, code: IssueTargetDeniedExitCode, want: "GitLab refused to set fields on grp/proj#5",
			setup: func(f *tracker.FakeGitLabFieldForge) { f.UpdateError = fmt.Errorf("update: %w", forge.ErrForbidden) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, fake := newFieldGitLabFake(t)
			if tc.setup != nil {
				tc.setup(fake)
			}
			cfg := gitlabFieldCfg(t, client, &bytes.Buffer{}, tc.fields...)
			err := runIssuesSetFields(context.Background(), &cfg)
			assertExitCode(t, err, tc.code)
			assert.Contains(t, err.Error(), tc.want)
			assert.Zero(t, fake.Writes())
		})
	}

	t.Run("project required", func(t *testing.T) {
		client, fake := newFieldGitLabFake(t)
		cfg := gitlabFieldCfg(t, client, &bytes.Buffer{}, "Reach")
		cfg.project = ""
		assert.ErrorContains(t, runIssuesGetFields(context.Background(), &cfg), "--project must not be empty for --tracker gitlab")
		cfg.project = "proj"
		assert.ErrorContains(t, runIssuesGetFields(context.Background(), &cfg), "must be a full project path")
		assert.Empty(t, fake.Requests)
	})
	t.Run("missing issue", func(t *testing.T) {
		client, _ := newFieldGitLabFake(t)
		cfg := gitlabFieldCfg(t, client, &bytes.Buffer{}, "Reach")
		cfg.number = 9
		err := runIssuesGetFields(context.Background(), &cfg)
		require.Error(t, err)
		assert.True(t, tracker.IsNotFound(err))
		assert.Contains(t, err.Error(), "get fields on grp/proj#9")
	})
	t.Run("bad connection config", func(t *testing.T) {
		client, _ := newFieldGitLabFake(t)
		cfg := gitlabFieldCfg(t, client, &bytes.Buffer{}, "Reach")
		cfg.testConfigReader = parseTestConfig(t, "connections:\n  gitlab:\n    kind: github\n")
		assert.Error(t, runIssuesGetFields(context.Background(), &cfg))
	})
}

func TestRunIssuesSetFields_GitLabDenied(t *testing.T) {
	// A project allowed_targets does not admit is denied before any request.
	client, fake := newFieldGitLabFake(t)
	cfg := gitlabFieldCfg(t, client, &bytes.Buffer{}, "Reach:number=1")
	cfg.project = "evil/proj"
	err := runIssuesSetFields(context.Background(), &cfg)
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `GitLab project "evil/proj" is not allowed`)
	assert.Empty(t, fake.Requests, "denied before any request")

	// get-fields needs no allowed target.
	cfg.fields = []string{"Reach"}
	require.NoError(t, runIssuesGetFields(context.Background(), &cfg))

	// An allowed path that GitLab reports under a denied project (after a
	// rename or transfer) is refused on the read the change resolves from.
	for _, hidden := range []bool{false, true} {
		client, fake := newFieldGitLabFake(t)
		fake.WorkItems["grp/proj#5"].ProjectPath = "evil/moved"
		cfg := gitlabFieldCfg(t, client, &bytes.Buffer{}, "Reach:number=1")
		cfg.hidden = hidden
		err := runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), `GitLab project "evil/moved" is not allowed`)
		assert.Zero(t, fake.Writes())

		fake.WorkItems["grp/proj#5"].ProjectPath = "solo/proj"
		require.NoError(t, runIssuesSetFields(context.Background(), &cfg), "a reported project in allowed_targets.repos is allowed")

		fake.WorkItems["grp/proj#5"].ProjectPath = ""
		err = runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "GitLab issue grp/proj#5 did not report its project")
	}
}

// TestRunIssuesSetFields_GitLabLegacyAndCanonicalOverHTTP drives the real
// GitLab client through a legacy tracker.gitlab block and its
// connections.gitlab replacement: both admit the project through the same
// allowed_targets, send the same GraphQL requests, and write several
// fields with one read and one update.
func TestRunIssuesSetFields_GitLabLegacyAndCanonicalOverHTTP(t *testing.T) {
	configs := map[string]string{"legacy": gitlabLegacyConfig, "canonical": gitlabConnectionsConfig}
	results := map[string][]string{}
	for name, conf := range configs {
		t.Run(name, func(t *testing.T) {
			var requests []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/graphql" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				assert.Equal(t, "gl-token", r.Header.Get("PRIVATE-TOKEN"))
				body, _ := io.ReadAll(r.Body)
				var call struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				require.NoError(t, json.Unmarshal(body, &call))
				switch {
				case strings.HasPrefix(call.Query, "query"):
					requests = append(requests, fmt.Sprintf("query %v", call.Variables))
					_, _ = w.Write([]byte(`{"data":{"project":{"workItems":{"nodes":[{"id":"gid://gitlab/WorkItem/42","iid":"5","namespace":{"fullPath":"grp/sub/proj"},
					  "widgets":[{"__typename":"WorkItemWidgetCustomFields","customFieldValues":[
					    {"customField":{"id":"gid://gitlab/Issuables::CustomField/1","name":"Reach","fieldType":"NUMBER"},"numberValue":null},
					    {"customField":{"id":"gid://gitlab/Issuables::CustomField/2","name":"Notes","fieldType":"TEXT"},"textValue":"old"},
					    {"customField":{"id":"gid://gitlab/Issuables::CustomField/4","name":"Other","fieldType":"NUMBER"},"numberValue":99}
					  ]}]}]}}}}`))
				default:
					input, _ := json.Marshal(call.Variables["input"])
					requests = append(requests, "mutation "+string(input))
					_, _ = w.Write([]byte(`{"data":{"workItemUpdate":{"errors":[]}}}`))
				}
			}))
			defer srv.Close()
			setIssueSourceEnv(t, "", "")
			t.Setenv("FULLSEND_GITLAB_URL", srv.URL)
			t.Setenv("GITLAB_TOKEN", "gl-token")

			var out bytes.Buffer
			cfg := issuesFieldConfig{
				trackerName:      trackerGitLab,
				project:          "grp/sub/proj",
				number:           5,
				fields:           []string{"Reach:number=8", "Notes:string=ready"},
				testWriter:       &out,
				testConfigReader: parseTestConfig(t, conf),
			}
			require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
			assert.Equal(t, 2, strings.Count(out.String(), `"changed": true`))

			// A denied project is refused before any request.
			cfg.project = "evil/proj"
			assertIssueTargetDenied(t, runIssuesSetFields(context.Background(), &cfg))
			results[name] = requests
		})
	}
	require.Len(t, results, 2)
	assert.Equal(t, results["legacy"], results["canonical"])
	assert.Equal(t, []string{
		"query map[fullPath:grp/sub/proj iid:5]",
		`mutation {"customFieldsWidget":[{"customFieldId":"gid://gitlab/Issuables::CustomField/1","numberValue":8},` +
			`{"customFieldId":"gid://gitlab/Issuables::CustomField/2","textValue":"ready"}],"id":"gid://gitlab/WorkItem/42"}`,
	}, results["legacy"])
}

// TestRunIssuesField_GitLabSchemaWithoutCustomFieldsOverHTTP drives the
// real GitLab client against an instance whose GraphQL schema rejects the
// custom field types: reading and writing visible fields exit with the
// unsupported-capability code, while an unrelated GraphQL error does not.
func TestRunIssuesField_GitLabSchemaWithoutCustomFieldsOverHTTP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		code    int
	}{
		{name: "unknown type", code: IssueOperationUnsupportedExitCode,
			message: "No such type WorkItemWidgetCustomFields, so it can't be a fragment condition"},
		{name: "unrelated error", code: 1, message: "Internal server error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				body, _ := json.Marshal(map[string]any{"errors": []map[string]string{{"message": tc.message}}})
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			setIssueSourceEnv(t, "", "")
			t.Setenv("FULLSEND_GITLAB_URL", srv.URL)
			t.Setenv("GITLAB_TOKEN", "gl-token")

			cfg := issuesFieldConfig{
				trackerName:      trackerGitLab,
				project:          "grp/proj",
				number:           5,
				fields:           []string{"Reach:number=8"},
				testWriter:       &bytes.Buffer{},
				testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
			}
			err := runIssuesSetFields(context.Background(), &cfg)
			if tc.code == 1 {
				require.Error(t, err)
				var ec interface{ ExitCode() int }
				assert.False(t, errors.As(err, &ec), "plain operational error")
			} else {
				assertExitCode(t, err, tc.code)
			}
			assert.Contains(t, err.Error(), tc.message)

			cfg.fields = []string{"Reach"}
			err = runIssuesGetFields(context.Background(), &cfg)
			if tc.code != 1 {
				assertExitCode(t, err, tc.code)
			} else {
				require.Error(t, err)
			}
			assert.Equal(t, 2, calls)
		})
	}
}

func TestNewGitLabFieldTrackerClient(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	t.Setenv("GITLAB_TOKEN", "")
	_, err := newGitLabFieldTrackerClient("", "")
	require.Error(t, err)

	tc, err := newGitLabFieldTrackerClient("explicit", "https://gitlab.example.com")
	require.NoError(t, err)
	_, ok := tc.(tracker.Fielder)
	assert.True(t, ok)

	_, err = newGitLabFieldTrackerClient("explicit", "http://gitlab.example.com")
	assert.ErrorContains(t, err, "insecure scheme")
}
