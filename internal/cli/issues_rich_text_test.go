package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

func TestIssueRichTextFields(t *testing.T) {
	const doc = `{"version":1,"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Criteria"}]}]}`
	input := filepath.Join(t.TempDir(), "doc.json")
	require.NoError(t, os.WriteFile(input, []byte(doc), 0600))
	invalid := filepath.Join(t.TempDir(), "invalid.json")
	require.NoError(t, os.WriteFile(invalid, []byte(`{"type":"doc","version":1}`), 0600))
	large := filepath.Join(t.TempDir(), "large.json")
	require.NoError(t, os.WriteFile(large, bytes.Repeat([]byte("x"), 1<<20+1), 0600))
	for _, tc := range []struct {
		name, field, url string
		code             int
	}{
		{name: "same edit", field: "customfield_9=" + input},
		{name: "rejected edit", field: "customfield_9=" + input, code: 1},
		{name: "Jira validation rejection", field: "customfield_9=" + input, code: FieldInvalidExitCode},
		{name: "moved project", field: "customfield_9=" + input, code: 12},
		{name: "Jira client without rich text", field: "customfield_9=" + input, code: IssueOperationUnsupportedExitCode},
		{name: "off screen", field: "customfield_99=" + input, code: FieldUndefinedExitCode},
		{name: "not rich text", field: "customfield_1=" + input, code: FieldInvalidExitCode},
		{name: "invalid field ID", field: "summary=" + input, code: FieldInvalidExitCode},
		{name: "invalid document", field: "customfield_9=" + invalid, code: FieldInvalidExitCode},
		{name: "duplicate", field: "description=" + input, code: FieldInvalidExitCode},
		{name: "missing file", field: "customfield_9=" + input + ".missing", code: FieldInvalidExitCode},
		{name: "directory input", field: "customfield_9=" + filepath.Dir(input), code: FieldInvalidExitCode},
		{name: "oversize file", field: "customfield_9=" + large, code: FieldInvalidExitCode},
		{name: "wrong site", field: "customfield_9=" + input, url: "https://other.atlassian.net/browse/PROJ-5", code: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, fake := newFieldJiraFake(t)
			fake.FieldState.EditMeta["description"] = jira.EditMetaField{Schema: jira.FieldSchema{Type: "string", System: "description"}}
			fake.FieldState.EditMeta["customfield_9"] = jira.EditMetaField{Schema: jira.FieldSchema{Type: "string", Custom: "com.atlassian.jira.plugin.system.customfieldtypes:textarea"}}
			fake.FieldState.Values = map[string]map[string]json.RawMessage{"PROJ-5": {"description": json.RawMessage(`{"original":true}`)}}
			switch tc.name {
			case "rejected edit":
				fake.FieldState.UpdateError = errors.New("rejected by Jira")
			case "Jira validation rejection":
				fake.FieldState.UpdateError = &jira.APIError{StatusCode: http.StatusBadRequest}
			case "moved project":
				fake.Issues["PROJ-5"] = fake.Issues["SEC-5"]
			case "Jira client without rich text":
				client = typedFieldsOnlyClient{Client: client, Fielder: client.(tracker.Fielder)}
			}
			var out bytes.Buffer
			cfg := fieldCfg(client, &out)
			cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
			cfg.fieldFiles = []string{tc.field, "description=" + input}
			cfg.fromURL = tc.url
			err := runIssuesSetFields(context.Background(), &cfg)
			if tc.code != 0 {
				if tc.code == 1 {
					require.ErrorContains(t, err, "rejected by Jira")
				} else {
					assertExitCode(t, err, tc.code)
				}
				switch tc.name {
				case "Jira validation rejection":
					require.ErrorIs(t, err, fake.FieldState.UpdateError)
					assert.ErrorContains(t, err, `"customfield_9", "description"`)
				case "moved project":
					assert.Equal(t, []string{"GetIssueFieldValues"}, fake.FieldState.Requests)
				case "Jira client without rich text":
					assert.ErrorContains(t, err, "--field-file requires a Jira client with rich-text field support")
					assert.Empty(t, fake.FieldState.Requests)
				}
				assert.Empty(t, out.String())
				assert.Zero(t, fake.FieldState.FieldWrites)
				assert.JSONEq(t, `{"original":true}`, string(fake.FieldState.Values["PROJ-5"]["description"]))
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, `{"updated":true}`, out.String())
			assert.Equal(t, 1, fake.FieldState.FieldWrites)
			for _, id := range []string{"customfield_9", "description"} {
				assert.JSONEq(t, doc, string(fake.FieldState.Values["PROJ-5"][id]))
			}
		})
	}
}

type typedFieldsOnlyClient struct {
	tracker.Client
	tracker.Fielder
}

func TestIssueSetFieldsInputFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "neither flag", want: "at least one of the flags in the group [field field-file] is required"},
		{name: "field only", args: []string{"--field", "malformed"}, want: "malformed"},
		{name: "file only", args: []string{"--field-file", "malformed"}, want: "must supply a distinct FIELD_ID=PATH"},
		{name: "mixed", args: []string{"--field", "Score:number=1", "--field-file", "description=description.json"}, want: "cannot be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newIssuesSetFieldsCmd()
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(append([]string{"--number", "5"}, tc.args...))
			err := cmd.ExecuteContext(t.Context())
			require.ErrorContains(t, err, tc.want)
			if len(tc.args) == 0 {
				var coded interface{ ExitCode() int }
				assert.False(t, errors.As(err, &coded), "missing both flags must produce a generic usage error")
			} else {
				assertExitCode(t, err, FieldInvalidExitCode)
			}
		})
	}
}
