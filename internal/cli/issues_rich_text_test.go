package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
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
		{name: "off screen", field: "customfield_99=" + input, code: FieldUndefinedExitCode},
		{name: "not rich text", field: "customfield_1=" + input, code: FieldInvalidExitCode},
		{name: "invalid field ID", field: "summary=" + input, code: FieldInvalidExitCode},
		{name: "invalid document", field: "customfield_9=" + invalid, code: FieldInvalidExitCode},
		{name: "duplicate", field: "description=" + input, code: FieldInvalidExitCode},
		{name: "missing file", field: "customfield_9=" + input + ".missing", code: FieldInvalidExitCode},
		{name: "oversize file", field: "customfield_9=" + large, code: FieldInvalidExitCode},
		{name: "wrong site", field: "customfield_9=" + input, url: "https://other.atlassian.net/browse/PROJ-5", code: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, fake := newFieldJiraFake(t)
			fake.FieldState.EditMeta["description"] = jira.EditMetaField{Schema: jira.FieldSchema{Type: "string", System: "description"}}
			fake.FieldState.EditMeta["customfield_9"] = jira.EditMetaField{Schema: jira.FieldSchema{Type: "string", Custom: "com.atlassian.jira.plugin.system.customfieldtypes:textarea"}}
			fake.FieldState.Values = map[string]map[string]json.RawMessage{"PROJ-5": {"description": json.RawMessage(`{"original":true}`)}}
			if tc.name == "rejected edit" {
				fake.FieldState.UpdateError = errors.New("rejected by Jira")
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
