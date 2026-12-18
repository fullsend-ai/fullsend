package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

func TestNewIssuesFieldCmds_Flags(t *testing.T) {
	get := newIssuesGetFieldsCmd()
	set := newIssuesSetFieldsCmd()
	assert.Equal(t, "get-fields", get.Name())
	assert.Equal(t, "set-fields", set.Name())
	for _, f := range []string{"tracker", "project", "number", "field", "hidden", "token", "fullsend-dir", "github-project"} {
		assert.NotNil(t, get.Flags().Lookup(f), "get-fields --%s", f)
		assert.NotNil(t, set.Flags().Lookup(f), "set-fields --%s", f)
	}
	for _, f := range []string{"name", "type", "value"} {
		assert.Nil(t, get.Flags().Lookup(f), "get-fields has no --%s", f)
		assert.Nil(t, set.Flags().Lookup(f), "set-fields has no --%s", f)
	}

	found := map[string]bool{}
	for _, sub := range newIssuesCmd().Commands() {
		found[sub.Name()] = true
	}
	assert.True(t, found["get-fields"])
	assert.True(t, found["set-fields"])
	assert.False(t, found["get-field"])
	assert.False(t, found["set-field"])
}

func TestIssuesFieldCmds_RequiredFlags(t *testing.T) {
	for _, tc := range []struct {
		cmd  func() *cobra.Command
		args []string
	}{
		{newIssuesGetFieldsCmd, []string{"--tracker", "jira", "--field", "Reach"}},
		{newIssuesGetFieldsCmd, []string{"--tracker", "jira", "--number", "1"}},
		{newIssuesSetFieldsCmd, []string{"--tracker", "jira", "--field", "Reach:number=1"}},
		{newIssuesSetFieldsCmd, []string{"--tracker", "jira", "--number", "1"}},
	} {
		c := tc.cmd()
		c.SetArgs(tc.args)
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		err := c.Execute()
		require.Error(t, err, tc.args)
		assert.Regexp(t, `required flag|\[(number from-url|field field-file)\] is required`, err.Error())
	}
}

// TestIssuesFieldFlag_KeepsCommasAndRepeats checks --field is repeatable
// and that a comma in a value does not split it.
func TestIssuesFieldFlag_KeepsCommasAndRepeats(t *testing.T) {
	c := newIssuesSetFieldsCmd()
	require.NoError(t, c.ParseFlags([]string{"--field", "Notes:string=a,b", "--field", "Reach:number=1"}))
	got, err := c.Flags().GetStringArray("field")
	require.NoError(t, err)
	assert.Equal(t, []string{"Notes:string=a,b", "Reach:number=1"}, got)
}

func TestParseFieldFlags(t *testing.T) {
	spec := func(name string, typ tracker.FieldType) tracker.FieldSpec {
		return tracker.FieldSpec{Name: name, Type: typ, Hidden: true}
	}
	for _, tc := range []struct {
		in   string
		want tracker.FieldSpec
	}{
		{"Reach", spec("Reach", "")},
		{"Reach:number", spec("Reach", tracker.FieldNumber)},
		{"RICE Score:number", spec("RICE Score", tracker.FieldNumber)},
		{"Epic: Link", spec("Epic: Link", "")},
		{"Epic: Link:date", spec("Epic: Link", tracker.FieldDate)},
		{"Confidence:string/select", tracker.FieldSpec{Name: "Confidence", Type: tracker.FieldString, Kind: tracker.FieldKindSelect, Hidden: true}},
		{"Odd:number/select", spec("Odd:number/select", "")},
	} {
		got, err := parseGetFieldFlag(tc.in, true)
		require.NoError(t, err, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
	_, err := parseGetFieldFlag(":number", false)
	assert.ErrorContains(t, err, "must not be empty")

	for _, tc := range []struct {
		in    string
		want  tracker.FieldSpec
		value string
	}{
		{"Reach:number=8", spec("Reach", tracker.FieldNumber), "8"},
		{"Notes:string=a=b, c", spec("Notes", tracker.FieldString), "a=b, c"},
		{"Notes:string=", spec("Notes", tracker.FieldString), ""},
		{"Epic: Link:string=x:y", spec("Epic: Link", tracker.FieldString), "x:y"},
		{"Due:date=2026-01-02", spec("Due", tracker.FieldDate), "2026-01-02"},
		{"Confidence:string/select=100% (High)", tracker.FieldSpec{Name: "Confidence", Type: tracker.FieldString, Kind: tracker.FieldKindSelect, Hidden: true}, "100% (High)"},
	} {
		got, err := parseSetFieldFlag(tc.in, true)
		require.NoError(t, err, tc.in)
		assert.Equal(t, tracker.FieldAssignment{Spec: tc.want, Value: tc.value}, got, tc.in)
	}
	for _, tc := range []struct{ in, want string }{
		{"Reach:number", "must be NAME:TYPE=VALUE"},
		{"Reach=8", "the type is missing"},
		{"Reach:=8", "the type is missing"},
		{"Reach:bool=8", `invalid field type "bool"`},
		{":number=8", "must not be empty"},
		{"Reach:number/select=8", `requires type string, not "number"`},
		{"Confidence:string/radio=High", `invalid field kind "radio"`},
		{"Confidence:/select=High", `requires type string, not ""`},
	} {
		_, err := parseSetFieldFlag(tc.in, false)
		require.Error(t, err, tc.in)
		assert.Contains(t, err.Error(), tc.want, tc.in)
		assert.True(t, tracker.IsFieldInvalid(err), tc.in)
	}
}

// newFieldJiraFake returns a Jira client over a fake holding issue 5 in
// projects PROJ and SEC with numeric Reach and select Confidence fields.
func newFieldJiraFake(t *testing.T) (tracker.Client, *tracker.FakeJiraClient) {
	t.Helper()
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Issues = map[string]*jira.Issue{}
	for _, project := range []string{"PROJ", "SEC"} {
		fake.Issues[project+"-5"] = &jira.Issue{Key: project + "-5", Fields: jira.IssueFields{Project: &jira.ProjectRef{Key: project}}}
	}
	fake.FieldState = &tracker.FakeJiraFields{
		Defined: []jira.Field{
			{ID: "customfield_1", Name: "Reach", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_3", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "option"}},
			{ID: "customfield_6", Name: "Off screen", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
		},
		EditMeta: map[string]jira.EditMetaField{
			"customfield_1": {Key: "customfield_1"},
			"customfield_3": {Key: "customfield_3", AllowedValues: []jira.FieldOption{{ID: "10", Value: "High"}}},
		},
	}
	return tc, fake
}

func fieldCfg(tc tracker.Client, out *bytes.Buffer, fields ...string) issuesFieldConfig {
	return issuesFieldConfig{
		trackerName: trackerJira,
		project:     "PROJ",
		number:      5,
		fields:      fields,
		testClient:  tc,
		testWriter:  out,
	}
}

func assertExitCode(t *testing.T, err error, code int) {
	t.Helper()
	require.Error(t, err)
	var ec interface{ ExitCode() int }
	require.ErrorAs(t, err, &ec)
	assert.Equal(t, code, ec.ExitCode())
}

func TestRunIssuesSetAndGetFields_Jira(t *testing.T) {
	tc, fake := newFieldJiraFake(t)
	var out bytes.Buffer
	cfg := fieldCfg(tc, &out, "Confidence:string=High", "Reach:number=8")
	cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")

	for i := range 2 {
		out.Reset()
		require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.Equal(t, map[string]any{"fields": []any{
			map[string]any{
				"name": "Confidence", "type": "string", "hidden": false, "storage": "jira-field",
				"field_id": "customfield_3", "value": "High", "valid": true, "changed": i == 0,
			},
			map[string]any{
				"name": "Reach", "type": "number", "hidden": false, "storage": "jira-field",
				"field_id": "customfield_1", "value": 8.0, "valid": true, "changed": i == 0,
			},
		}}, got)
	}
	assert.Equal(t, 1, fake.FieldState.FieldWrites, "both fields in one update")

	out.Reset()
	get := fieldCfg(tc, &out, "Reach", "Confidence:string")
	require.NoError(t, runIssuesGetFields(context.Background(), &get))
	assert.JSONEq(t, `{"fields":[
		{"name":"Reach","type":"number","hidden":false,"storage":"jira-field","field_id":"customfield_1","value":8,"valid":true},
		{"name":"Confidence","type":"string","hidden":false,"storage":"jira-field","field_id":"customfield_3","value":"High","valid":true}
	]}`, out.String())

	out.Reset()
	hidden := fieldCfg(tc, &out, "rice:number=3.5", "note:string=hello, world")
	hidden.hidden = true
	hidden.testConfigReader = cfg.testConfigReader
	require.NoError(t, runIssuesSetFields(context.Background(), &hidden))
	assert.Equal(t, 2, fake.FieldState.PropertyWrites)
	out.Reset()
	hidden.fields = []string{"rice", "note"}
	require.NoError(t, runIssuesGetFields(context.Background(), &hidden))
	assert.JSONEq(t, `{"fields":[
		{"name":"rice","type":"number","hidden":true,"storage":"jira-entity-property","field_id":"fullsend.field.rice","value":3.5,"valid":true},
		{"name":"note","type":"string","hidden":true,"storage":"jira-entity-property","field_id":"fullsend.field.note","value":"hello, world","valid":true}
	]}`, out.String())
}

func TestRunIssuesField_ExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []string
		code   int
		want   string
	}{
		{"undefined", []string{"Impact:number=1"}, FieldUndefinedExitCode, `set fields on PROJ-5: no Jira field is named "Impact"`},
		{"second undefined", []string{"Reach:number=1", "Impact:number=1"}, FieldUndefinedExitCode, `no Jira field is named "Impact"`},
		{"off screen", []string{"Off screen:number=1"}, FieldUndefinedExitCode, "is not on the edit screen"},
		{"bad option", []string{"Confidence:string=Low"}, FieldInvalidExitCode, `"Low" is not an allowed value`},
		{"wrong type", []string{"Reach:date=2026-01-01"}, FieldInvalidExitCode, "holds a number, not a date"},
		{"bad number", []string{"Reach:number=many"}, FieldInvalidExitCode, "not a finite number"},
		{"bad second value", []string{"Confidence:string=High", "Reach:number=many"}, FieldInvalidExitCode, `--field "Reach:number=many"`},
		{"bad type", []string{"Reach:bool=true"}, FieldInvalidExitCode, `invalid field type "bool"`},
		{"missing value", []string{"Reach:number"}, FieldInvalidExitCode, "must be NAME:TYPE=VALUE"},
		{"missing type", []string{"Reach=1"}, FieldInvalidExitCode, "the type is missing"},
		{"bad name", []string{"a\tb:number=1"}, FieldInvalidExitCode, "control characters"},
		{"duplicate", []string{"Reach:number=1", "Reach:number=2"}, FieldInvalidExitCode, `field "Reach" is named more than once`},
		{"same field twice", []string{"Reach:number=1", "customfield_1:number=2"}, FieldInvalidExitCode, "are the same Jira field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, fake := newFieldJiraFake(t)
			cfg := fieldCfg(client, &bytes.Buffer{}, tc.fields...)
			cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
			err := runIssuesSetFields(context.Background(), &cfg)
			assertNotIssueTargetDenied(t, err)
			assertExitCode(t, err, tc.code)
			assert.Contains(t, err.Error(), tc.want)
			assert.Zero(t, fake.FieldState.FieldWrites, "a failing field blocks the whole write")
		})
	}

	t.Run("mixed hidden and visible is impossible", func(t *testing.T) {
		// --hidden applies to every field, so a call is never mixed.
		client, fake := newFieldJiraFake(t)
		cfg := fieldCfg(client, &bytes.Buffer{}, "rice:number=1", "note:string=x")
		cfg.hidden = true
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
		require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
		assert.Zero(t, fake.FieldState.FieldWrites)
		assert.Equal(t, 2, fake.FieldState.PropertyWrites)
	})
	t.Run("get undefined", func(t *testing.T) {
		client, _ := newFieldJiraFake(t)
		cfg := fieldCfg(client, &bytes.Buffer{}, "Reach", "Impact")
		err := runIssuesGetFields(context.Background(), &cfg)
		assertExitCode(t, err, FieldUndefinedExitCode)
		assert.Contains(t, err.Error(), `get fields on PROJ-5`)
	})
	t.Run("missing issue", func(t *testing.T) {
		client, _ := newFieldJiraFake(t)
		cfg := fieldCfg(client, &bytes.Buffer{}, "Reach")
		cfg.number = 9
		err := runIssuesGetFields(context.Background(), &cfg)
		require.Error(t, err)
		assert.True(t, tracker.IsNotFound(err))
		assert.Contains(t, err.Error(), `get fields on PROJ-9`)
	})
	t.Run("bad number flag", func(t *testing.T) {
		cfg := issuesFieldConfig{number: 0, fields: []string{"Reach"}}
		assert.ErrorContains(t, runIssuesGetFields(context.Background(), &cfg), "--number must be a positive integer")
	})
	t.Run("no fields", func(t *testing.T) {
		for _, run := range []func(context.Context, *issuesFieldConfig) error{runIssuesGetFields, runIssuesSetFields} {
			cfg := issuesFieldConfig{number: 1}
			assertExitCode(t, run(context.Background(), &cfg), FieldInvalidExitCode)
		}
	})
}

// TestRunIssuesSetFields_JiraSelectKind runs set-fields with
// "Confidence:string/select" against Jira field layouts, through the CLI
// and the Jira backend's real validation.
func TestRunIssuesSetFields_JiraSelectKind(t *testing.T) {
	textConfidence := jira.Field{ID: "customfield_3", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "string"}}
	selectConfidence := jira.Field{ID: "customfield_3", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "option"}}
	otherText := jira.Field{ID: "customfield_8", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "string"}}
	otherSelect := jira.Field{ID: "customfield_9", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "option"}}
	// riceFields are the five fields of a prioritize RICE update.
	riceFields := func(confidence string) []string {
		return []string{"Reach:number=100", "Impact:number=2", confidence, "Effort:number=3", "RICE Score:number=66.7"}
	}

	run := func(t *testing.T, layout []jira.Field, fields ...string) (*tracker.FakeJiraClient, *bytes.Buffer, error) {
		t.Helper()
		client, fake := newFieldJiraFake(t)
		defined := []jira.Field{
			{ID: "customfield_1", Name: "Reach", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_20", Name: "Impact", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_21", Name: "Impact", Custom: true, Schema: jira.FieldSchema{Type: "option"}},
			{ID: "customfield_22", Name: "Effort", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_23", Name: "RICE Score", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
		}
		fake.FieldState.Defined = append(defined, layout...)
		for _, f := range fake.FieldState.Defined {
			fake.FieldState.EditMeta[f.ID] = jira.EditMetaField{Key: f.ID, AllowedValues: []jira.FieldOption{{ID: "10", Value: "100% (High)"}}}
		}
		var out bytes.Buffer
		cfg := fieldCfg(client, &out, fields...)
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
		return fake, &out, runIssuesSetFields(context.Background(), &cfg)
	}

	t.Run("a single select accepts an allowed option", func(t *testing.T) {
		fake, out, err := run(t, []jira.Field{selectConfidence}, "Confidence:string/select=100% (High)")
		require.NoError(t, err)
		assert.JSONEq(t, `{"fields":[{"name":"Confidence","type":"string","hidden":false,"storage":"jira-field",
			"field_id":"customfield_3","value":"100% (High)","valid":true,"changed":true}]}`, out.String())
		assert.Equal(t, 1, fake.FieldState.FieldWrites)
	})
	t.Run("text and select sharing the name resolve to the select", func(t *testing.T) {
		fake, out, err := run(t, []jira.Field{otherText, selectConfidence}, "Confidence:string/select=100% (High)")
		require.NoError(t, err)
		assert.Contains(t, out.String(), `"field_id": "customfield_3"`)
		assert.JSONEq(t, `{"id":"10","value":"100% (High)"}`, string(fake.FieldState.Values["PROJ-5"]["customfield_3"]))
		assert.NotContains(t, fake.FieldState.Values["PROJ-5"], "customfield_8")
	})
	t.Run("five-field RICE update with a select Confidence", func(t *testing.T) {
		fake, _, err := run(t, []jira.Field{otherText, selectConfidence}, riceFields("Confidence:string/select=100% (High)")...)
		require.NoError(t, err)
		assert.Equal(t, 1, fake.FieldState.FieldWrites, "all five fields in one update")
		assert.Len(t, fake.FieldState.Values["PROJ-5"], 5)
	})
	t.Run("unconstrained string still writes a text field", func(t *testing.T) {
		fake, _, err := run(t, []jira.Field{textConfidence}, "Confidence:string=100% (High)")
		require.NoError(t, err)
		assert.JSONEq(t, `"100% (High)"`, string(fake.FieldState.Values["PROJ-5"]["customfield_3"]))
	})

	for _, tc := range []struct {
		name   string
		layout []jira.Field
		fields []string
		want   string
	}{
		{"plain-text field", []jira.Field{textConfidence}, []string{"Confidence:string/select=100% (High)"},
			`field "Confidence" (customfield_3) is not a single select (Jira type "string")`},
		{"two single selects", []jira.Field{selectConfidence, otherText, otherSelect}, []string{"Confidence:string/select=100% (High)"},
			"ambiguous (matches customfield_3, customfield_9)"},
		{"explicit ID of a text field", []jira.Field{textConfidence, otherSelect}, []string{"customfield_3:string/select=100% (High)"},
			"is not a single select"},
		{"invalid option", []jira.Field{selectConfidence}, []string{"Confidence:string/select=Huge"},
			`"Huge" is not an allowed value of field "Confidence"`},
		{"five-field RICE update with a text Confidence", []jira.Field{textConfidence}, riceFields("Confidence:string/select=100% (High)"),
			"is not a single select"},
		{"five-field RICE update with ambiguous selects", []jira.Field{selectConfidence, otherSelect}, riceFields("Confidence:string/select=100% (High)"),
			"is ambiguous"},
		{"kind on a number", []jira.Field{selectConfidence}, []string{"Reach:number/select=1"}, `requires type string`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, _, err := run(t, tc.layout, tc.fields...)
			assertNotIssueTargetDenied(t, err)
			assertExitCode(t, err, FieldInvalidExitCode)
			assert.Contains(t, err.Error(), tc.want)
			assert.Zero(t, fake.FieldState.FieldWrites, "a failing field blocks the whole write")
			assert.Empty(t, fake.FieldState.Values["PROJ-5"])
		})
	}

	t.Run("hidden fields cannot require a kind", func(t *testing.T) {
		client, fake := newFieldJiraFake(t)
		cfg := fieldCfg(client, &bytes.Buffer{}, "conf:string/select=High")
		cfg.hidden = true
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
		err := runIssuesSetFields(context.Background(), &cfg)
		assertExitCode(t, err, FieldInvalidExitCode)
		assert.Contains(t, err.Error(), "a hidden field cannot require a field kind")
		assert.Zero(t, fake.FieldState.PropertyWrites)
	})
	t.Run("get-fields checks the kind", func(t *testing.T) {
		client, fake := newFieldJiraFake(t)
		fake.FieldState.Defined = []jira.Field{textConfidence}
		cfg := fieldCfg(client, &bytes.Buffer{}, "Confidence:string/select")
		err := runIssuesGetFields(context.Background(), &cfg)
		assertExitCode(t, err, FieldInvalidExitCode)
		assert.Contains(t, err.Error(), "is not a single select")
	})
}

func TestRunIssuesField_Unsupported(t *testing.T) {
	// A Jira client without the Fielder capability is unsupported too.
	cfg := issuesFieldConfig{trackerName: trackerJira, project: "PROJ", number: 5, fields: []string{"Reach"}, testClient: nonFielderClient{}}
	assertExitCode(t, runIssuesGetFields(context.Background(), &cfg), IssueOperationUnsupportedExitCode)
	// So is a GitHub client over a forge without the field API, and a
	// --github-project on a client that is not a forge client.
	cfg = issuesFieldConfig{trackerName: trackerGitHub, project: "acme/widgets", number: 5, fields: []string{"Reach"}, testClient: tracker.NewForgeClient(forge.NewFakeClient())}
	assertExitCode(t, runIssuesGetFields(context.Background(), &cfg), IssueOperationUnsupportedExitCode)
	cfg = issuesFieldConfig{trackerName: trackerGitHub, project: "acme/widgets", number: 5, fields: []string{"Reach"}, githubProject: "acme/3", testClient: nonFielderClient{}}
	assertExitCode(t, runIssuesGetFields(context.Background(), &cfg), IssueOperationUnsupportedExitCode)
	// A GitLab client without the Fielder capability is unsupported too.
	cfg = issuesFieldConfig{trackerName: trackerGitLab, project: "acme/widgets", number: 5, fields: []string{"Reach"}, testClient: nonFielderClient{}}
	assertExitCode(t, runIssuesGetFields(context.Background(), &cfg), IssueOperationUnsupportedExitCode)
}

type nonFielderClient struct{ tracker.Client }

func TestRunIssuesSetFields_Denied(t *testing.T) {
	client, fake := newFieldJiraFake(t)
	cfg := fieldCfg(client, &bytes.Buffer{}, "Reach:number=1", "Confidence:string=High")
	cfg.project = "SEC"
	cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
	err := runIssuesSetFields(context.Background(), &cfg)
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
	assert.Empty(t, fake.FieldState.Requests, "denied before any request")

	// A historical key of an issue now in SEC is refused on the read the
	// change resolves from, before any write.
	for _, hidden := range []bool{false, true} {
		client, fake := newFieldJiraFake(t)
		fake.Issues["PROJ-5"] = fake.Issues["SEC-5"]
		cfg := fieldCfg(client, &bytes.Buffer{}, "Reach:number=1", "Confidence:string=High")
		cfg.hidden = hidden
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
		err := runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
		assert.Zero(t, fake.FieldState.FieldWrites+fake.FieldState.PropertyWrites)

		fake.Issues["PROJ-5"].Fields.Project = nil
		err = runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "did not report its project")
	}
}

func TestIssueFieldFailure_Forbidden(t *testing.T) {
	err := issueFieldFailure("set", "PROJ-5", trackerJira,
		fmt.Errorf("update: jira api: 403: %w", forge.ErrForbidden))
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `Jira refused to set fields on PROJ-5`)

	err = issueFieldFailure("get", "PROJ-5", trackerJira, fmt.Errorf("x: %w", tracker.ErrNotSupported))
	assertExitCode(t, err, IssueOperationUnsupportedExitCode)
}

// TestRunIssuesSetFields_LegacyAndCanonicalEndpointsOverHTTP drives the
// real Jira client through a legacy tracker.jira block and its
// connections.jira replacement: both route every field request through
// the same gateway endpoint and write the same update, and several fields
// share one read and one update.
func TestRunIssuesSetFields_LegacyAndCanonicalEndpointsOverHTTP(t *testing.T) {
	configs := map[string]string{
		"legacy": "tracker:\n  jira:\n    base_url: %[1]s/site\n    api_url: %[1]s/gw\n    project: PROJ\n    allowed_targets:\n      projects: [PROJ]\n",
		"canonical": "connections:\n  jira:\n    kind: jira\n    base_url: %[1]s/site\n    api_url: %[1]s/gw\n    allowed_targets:\n      projects: [PROJ]\n" +
			"entity_sources:\n  jira:\n    projects: [PROJ]\n    query: 'statusCategory != Done'\n",
	}
	results := map[string][]string{}
	for name, conf := range configs {
		t.Run(name, func(t *testing.T) {
			var requests []string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/site/_edge/tenant_info" {
					_, _ = w.Write([]byte(`{"cloudId":"` + testCloudID + `"}`))
					return
				}
				prefix := "/gw/ex/jira/" + testCloudID + "/rest/api/3"
				if !strings.HasPrefix(r.URL.Path, prefix) {
					t.Errorf("request outside the gateway: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				path := strings.TrimPrefix(r.URL.Path, prefix)
				switch {
				case r.Method == http.MethodGet && path == "/field":
					requests = append(requests, "GET /field")
					_, _ = w.Write([]byte(`[{"id":"customfield_1","name":"Reach","custom":true,"schema":{"type":"number"}},` +
						`{"id":"customfield_2","name":"Notes","custom":true,"schema":{"type":"string"}}]`))
				case r.Method == http.MethodGet && path == "/issue/PROJ-5":
					requests = append(requests, "GET /issue/PROJ-5?fields="+r.URL.Query().Get("fields"))
					_, _ = w.Write([]byte(`{"fields":{"project":{"id":"1","key":"PROJ"},"customfield_1":null,"customfield_2":null}}`))
				case r.Method == http.MethodGet && path == "/issue/PROJ-5/editmeta":
					requests = append(requests, "GET /issue/PROJ-5/editmeta")
					_, _ = w.Write([]byte(`{"fields":{"customfield_1":{"key":"customfield_1","schema":{"type":"number"}},"customfield_2":{"key":"customfield_2","schema":{"type":"string"}}}}`))
				case r.Method == http.MethodPut && path == "/issue/PROJ-5":
					var body bytes.Buffer
					_, _ = body.ReadFrom(r.Body)
					requests = append(requests, "PUT /issue/PROJ-5 "+body.String())
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			old := jiraScopedTestOptions
			jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(srv.Client())}
			defer func() { jiraScopedTestOptions = old }()
			for _, key := range []string{jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
				t.Setenv(key, "")
			}
			t.Setenv(jira.TokenEnvVar, "test-token")

			var out bytes.Buffer
			cfg := issuesFieldConfig{
				number:           5,
				fields:           []string{"Reach:number=8", "Notes:string=ready"},
				testWriter:       &out,
				testConfigReader: parseTestConfig(t, fmt.Sprintf(conf, srv.URL)),
			}
			require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
			assert.Equal(t, 2, strings.Count(out.String(), `"changed": true`))
			results[name] = requests
		})
	}
	require.Len(t, results, 2)
	assert.Equal(t, results["legacy"], results["canonical"])
	assert.Equal(t, []string{
		"GET /field",
		"GET /issue/PROJ-5?fields=project,customfield_1,customfield_2",
		"GET /issue/PROJ-5/editmeta",
		`PUT /issue/PROJ-5 {"fields":{"customfield_1":8,"customfield_2":"ready"}}`,
	}, results["legacy"])
}

func TestRunIssuesSetFields_HiddenPartialApplication(t *testing.T) {
	client, fake := newFieldJiraFake(t)
	fake.FieldState.PropertyError = fmt.Errorf("put: %w", &jira.APIError{StatusCode: http.StatusBadRequest, Message: "bad value"})
	fake.FieldState.PropertyErrorAfter = 1
	var out bytes.Buffer
	cfg := fieldCfg(client, &out, "first:string=a", "second:string=b")
	cfg.hidden = true
	cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
	err := runIssuesSetFields(context.Background(), &cfg)
	assertExitCode(t, err, FieldInvalidExitCode)
	assert.Contains(t, err.Error(), "partially applied")
	assert.Contains(t, err.Error(), `"first"`)
	assert.Contains(t, err.Error(), `field "second" failed`)
	assert.Equal(t, 1, fake.FieldState.PropertyWrites)
}

// newFieldGitHubFake returns a GitHub tracker client over a fake holding
// acme/widgets#5 and other/tools#5, each an item of project acme/3, with
// numeric RICE Reach and select RICE Confidence as both native issue
// fields and project fields.
func newFieldGitHubFake(t *testing.T) (*tracker.ForgeClient, *tracker.FakeGitHubFieldForge) {
	t.Helper()
	t.Setenv("GITHUB_REPOSITORY", "")
	fake := tracker.NewFakeGitHubFieldForge()
	defs := func(prefix string) []forge.GitHubFieldDefinition {
		return []forge.GitHubFieldDefinition{
			{ID: prefix + "_reach", Name: "RICE Reach", DataType: forge.GitHubFieldNumber},
			{ID: prefix + "_conf", Name: "RICE Confidence", DataType: forge.GitHubFieldSingleSelect,
				Options: []forge.GitHubFieldOption{{ID: "o_high", Name: "High"}, {ID: "o_low", Name: "Low"}}},
		}
	}
	fake.IssueFields = defs("IF")
	fake.Projects["acme/3"] = &tracker.FakeGitHubProject{ID: "PVT_3", Fields: defs("PF")}
	fake.Projects["outside/1"] = &tracker.FakeGitHubProject{ID: "PVT_out", Fields: defs("OF")}
	for i, repo := range []string{"acme/widgets", "other/tools"} {
		fake.Issues[repo+"#5"] = &tracker.FakeGitHubFieldIssue{
			ID:   fmt.Sprintf("I_%d", i),
			Body: "Body text.",
			Items: map[string]*tracker.FakeGitHubProjectItem{
				"PVT_3":   {ID: fmt.Sprintf("PVTI_%d", i)},
				"PVT_out": {ID: fmt.Sprintf("PVTI_out_%d", i)},
			},
		}
	}
	return tracker.NewForgeClient(fake), fake
}

func githubFieldCfg(t *testing.T, tc tracker.Client, out *bytes.Buffer, fields ...string) issuesFieldConfig {
	return issuesFieldConfig{
		trackerName:      trackerGitHub,
		project:          "acme/widgets",
		number:           5,
		fields:           fields,
		testClient:       tc,
		testWriter:       out,
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
}

func TestRunIssuesSetAndGetFields_GitHub(t *testing.T) {
	for _, mode := range []struct {
		name    string
		project string
		hidden  bool
		storage string
	}{
		{"native", "", false, tracker.StorageGitHubIssueField},
		{"project", "acme/3", false, tracker.StorageGitHubProjectField},
		{"hidden", "", true, tracker.StorageGitHubIssueBody},
	} {
		t.Run(mode.name, func(t *testing.T) {
			tc, fake := newFieldGitHubFake(t)
			var out bytes.Buffer
			cfg := githubFieldCfg(t, tc, &out, "RICE Reach:number=120", "RICE Confidence:string=High")
			cfg.githubProject = mode.project
			cfg.hidden = mode.hidden
			require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
			var got issueFieldsOutput
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			require.Len(t, got.Fields, 2)
			for _, f := range got.Fields {
				assert.Equal(t, mode.storage, f.Storage)
				assert.Equal(t, mode.hidden, f.Hidden)
				require.NotNil(t, f.Changed)
				assert.True(t, *f.Changed)
			}
			assert.Equal(t, 120.0, got.Fields[0].Value)
			assert.Equal(t, "High", got.Fields[1].Value)
			assert.NotZero(t, fake.Writes)

			out.Reset()
			cfg = githubFieldCfg(t, tc, &out, "RICE Reach", "RICE Confidence")
			cfg.githubProject = mode.project
			cfg.hidden = mode.hidden
			require.NoError(t, runIssuesGetFields(context.Background(), &cfg))
			got = issueFieldsOutput{}
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			assert.Equal(t, 120.0, got.Fields[0].Value)
			assert.Equal(t, "High", got.Fields[1].Value)
			assert.Nil(t, got.Fields[0].Changed)
		})
	}
}

func TestRunIssuesField_GitHubErrors(t *testing.T) {
	t.Run("undefined", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1", "Impact:number=1")
		err := runIssuesSetFields(context.Background(), &cfg)
		assertExitCode(t, err, FieldUndefinedExitCode)
		assert.Contains(t, err.Error(), `set fields on acme/widgets#5: no field of the GitHub issue fields of repository acme/widgets is named "Impact"`)
		assert.Zero(t, fake.Writes)
	})
	t.Run("bad option", func(t *testing.T) {
		tc, _ := newFieldGitHubFake(t)
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Confidence:string=Huge")
		cfg.githubProject = "acme/3"
		assertExitCode(t, runIssuesSetFields(context.Background(), &cfg), FieldInvalidExitCode)
	})
	t.Run("forbidden", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		fake.ReadError = fmt.Errorf("read: %w", forge.ErrForbidden)
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach")
		err := runIssuesGetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "GitHub refused to get fields on acme/widgets#5")
	})
	t.Run("bad project", func(t *testing.T) {
		for _, project := range []string{"", "widgets", "a/b/c"} {
			tc, _ := newFieldGitHubFake(t)
			cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach")
			cfg.project = project
			assert.ErrorContains(t, runIssuesGetFields(context.Background(), &cfg), "--project", project)
		}
	})
	t.Run("bad github project", func(t *testing.T) {
		for _, value := range []string{"acme", "acme/x", "acme/0", "/3", "acme/3/4", " acme/3"} {
			tc, _ := newFieldGitHubFake(t)
			cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach")
			cfg.githubProject = value
			assert.ErrorContains(t, runIssuesGetFields(context.Background(), &cfg), "must be OWNER/NUMBER", value)
		}
		ref, err := parseGitHubProjectFlag("acme/12")
		require.NoError(t, err)
		assert.Equal(t, forge.GitHubProjectRef{Owner: "acme", Number: 12}, ref)
	})
	t.Run("github project on jira", func(t *testing.T) {
		tc, _ := newFieldJiraFake(t)
		cfg := fieldCfg(tc, &bytes.Buffer{}, "Reach")
		cfg.githubProject = "acme/3"
		assert.ErrorContains(t, runIssuesGetFields(context.Background(), &cfg), "--github-project is only supported with --tracker github")
	})
	t.Run("not on project", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		fake.Issues["acme/widgets#5"].Items = nil
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.githubProject = "acme/3"
		err := runIssuesSetFields(context.Background(), &cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not an item of GitHub project acme/3")
		assert.Zero(t, fake.Writes)
	})
}

func TestRunIssuesSetFields_GitHubDenied(t *testing.T) {
	t.Run("repository not allowed", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.project = "stranger/repo"
		err := runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), `GitHub repository "stranger/repo" is not allowed`)
		assert.Empty(t, fake.Requests, "denied before any request")
	})
	t.Run("project owner not allowed", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.githubProject = "outside/1"
		err := runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), `GitHub project outside/1 is not allowed for issues in "acme/widgets"`)
		assert.Contains(t, err.Error(), "connections.github.allowed_targets.orgs")
		assert.Empty(t, fake.Requests, "denied before any request")
	})
	t.Run("project owner listed in orgs", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.project = "other/tools"
		cfg.githubProject = "acme/3"
		require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
		assert.Equal(t, 1, fake.Writes)
	})
	t.Run("project owner owns the repository", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.testConfigReader = parseTestConfig(t, "connections:\n  github:\n    kind: github\n    allowed_targets:\n      repos: [other/tools]\n")
		cfg.project = "other/tools"
		cfg.githubProject = "Other/3"
		fake.Projects["Other/3"] = fake.Projects["acme/3"]
		require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
		assert.Equal(t, 1, fake.Writes)
	})
	// An issue that now lives in a repository that is not allowed, after
	// a transfer or rename, is refused on the read the change resolves
	// from, before any write; so is one that reports no repository.
	for _, mode := range []struct {
		name    string
		project string
		hidden  bool
	}{{"native", "", false}, {"project", "acme/3", false}, {"hidden", "", true}} {
		t.Run("moved "+mode.name, func(t *testing.T) {
			tc, fake := newFieldGitHubFake(t)
			fake.Issues["acme/widgets#5"].Repository = "stranger/repo"
			cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
			cfg.githubProject = mode.project
			cfg.hidden = mode.hidden
			err := runIssuesSetFields(context.Background(), &cfg)
			assertIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), `GitHub repository "stranger/repo" is not allowed`)
			assert.Zero(t, fake.Writes)
		})
	}
	t.Run("moved to the project owner's org is allowed", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		fake.Issues["acme/widgets#5"].Repository = "acme/elsewhere"
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.githubProject = "acme/3"
		require.NoError(t, runIssuesSetFields(context.Background(), &cfg))
	})
	t.Run("moved away from the project owner", func(t *testing.T) {
		tc, fake := newFieldGitHubFake(t)
		fake.Issues["acme/widgets#5"].Repository = "other/tools"
		cfg := githubFieldCfg(t, tc, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.testConfigReader = parseTestConfig(t, "connections:\n  github:\n    kind: github\n    allowed_targets:\n      repos: [acme/widgets, other/tools]\n")
		cfg.githubProject = "acme/3"
		err := runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), `GitHub project acme/3 is not allowed for issues in "other/tools"`)
		assert.Zero(t, fake.Writes)
	})
	t.Run("no repository reported", func(t *testing.T) {
		cfg := githubFieldCfg(t, nil, &bytes.Buffer{}, "RICE Reach:number=1")
		cfg.testClient = noRepoFielder{}
		err := runIssuesSetFields(context.Background(), &cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "GitHub issue acme/widgets#5 did not report its repository")
	})
}

// noRepoFielder calls authorize with no repository, as a tracker that
// reports none would.
type noRepoFielder struct{ tracker.Client }

func (noRepoFielder) GetIssueFields(context.Context, string, int, []tracker.FieldSpec) ([]*tracker.FieldValue, error) {
	return nil, nil
}

func (noRepoFielder) SetIssueFields(_ context.Context, _ string, _ int, _ []tracker.FieldAssignment, authorize tracker.ProjectAuthorizer) ([]*tracker.FieldValue, error) {
	return nil, authorize("")
}

func TestIssuesFielder_GitHubBuildsForgeClient(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "tok")
	t.Setenv("GH_TOKEN", "")
	cfg := issuesFieldConfig{}
	fielder, err := issuesFielder(&cfg, issueFieldTarget{trackerName: trackerGitHub, githubProject: &forge.GitHubProjectRef{Owner: "acme", Number: 3}})
	require.NoError(t, err)
	_, ok := fielder.(*tracker.ForgeClient)
	assert.True(t, ok)
}
