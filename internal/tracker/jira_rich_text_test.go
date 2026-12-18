package tracker

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

func TestJiraSetIssueRichTextFields(t *testing.T) {
	const original = `{"type":"doc","version":1,"content":[]}`
	const equivalent = ` {"version":1,"content":[],"type":"doc"} `
	const revised = `{"type":"doc","version":1,"content":[{"type":"paragraph"}]}`
	jc, fake := newFieldFake(t)
	state := fake.FieldState
	state.EditMeta["description"] = jira.EditMetaField{Schema: jira.FieldSchema{Type: "string"}}
	state.EditMeta["customfield_9"] = jira.EditMetaField{Schema: jira.FieldSchema{Type: "string", Custom: "com.atlassian.jira.plugin.system.customfieldtypes:textarea"}}
	docs := map[string]json.RawMessage{"description": json.RawMessage(original), "customfield_9": json.RawMessage(original)}
	start := []string{"GetIssueFieldValues", "GetEditMeta"}
	write := append(append([]string(nil), start...), "UpdateIssueFields")
	set := func(authorize ProjectAuthorizer) error {
		state.Requests = nil
		return jc.SetIssueRichTextFields(t.Context(), "PROJ", 5, docs, authorize)
	}

	require.NoError(t, set(nil))
	assert.Equal(t, write, state.Requests)
	assert.Equal(t, 1, state.FieldWrites)
	assert.JSONEq(t, original, string(state.Values["PROJ-5"]["description"]))
	assert.JSONEq(t, original, string(state.Values["PROJ-5"]["customfield_9"]))
	docs["description"] = json.RawMessage(equivalent)
	require.NoError(t, set(nil))
	assert.Equal(t, start, state.Requests, "equivalent ADF must not attempt another PUT")

	denied := errors.New("project denied")
	fake.Issues["PROJ-5"].Fields.Project.Key = "MOVED"
	require.ErrorIs(t, set(func(project string) error {
		assert.Equal(t, "MOVED", project)
		return denied
	}), denied)
	assert.Equal(t, []string{"GetIssueFieldValues"}, state.Requests)

	field := state.EditMeta["customfield_9"]
	delete(state.EditMeta, "customfield_9")
	require.ErrorIs(t, set(nil), ErrFieldUndefined, "even matching documents must be editable")
	assert.Equal(t, start, state.Requests)
	state.EditMeta["customfield_9"] = field

	docs["customfield_9"] = json.RawMessage(revised)
	state.UpdateError = &jira.APIError{StatusCode: http.StatusBadRequest}
	err := set(nil)
	require.ErrorIs(t, err, ErrFieldInvalid)
	require.ErrorIs(t, err, state.UpdateError)
	assert.ErrorContains(t, err, `field(s) "customfield_9"`)
	assert.NotContains(t, err.Error(), `"description"`, "the matching field was not submitted")
	assert.Equal(t, write, state.Requests)
	assert.JSONEq(t, original, string(state.Values["PROJ-5"]["customfield_9"]))
	state.UpdateError = nil
	require.NoError(t, set(nil))
	assert.Equal(t, write, state.Requests)
	assert.Equal(t, 2, state.FieldWrites)
	assert.JSONEq(t, revised, string(state.Values["PROJ-5"]["customfield_9"]))
}

func TestJiraRichTextValidation(t *testing.T) {
	const valid = `{"type":"doc","version":1,"content":[]}`
	for _, tc := range []struct {
		name, id, doc string
	}{
		{name: "not field ID", id: "summary", doc: valid},
		{name: "invalid ADF", id: "description", doc: `{"type":"doc","version":1,"content":null}`},
		{name: "not textarea", id: "customfield_4", doc: valid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jc, fake := newFieldFake(t)
			require.ErrorIs(t, jc.SetIssueRichTextFields(t.Context(), "PROJ", 5,
				map[string]json.RawMessage{tc.id: json.RawMessage(tc.doc)}, nil), ErrFieldInvalid)
			assert.NotContains(t, fake.FieldState.Requests, "UpdateIssueFields")
		})
	}
}

func TestEqualJiraADF(t *testing.T) {
	assert.False(t, equalJiraADF(json.RawMessage(`{"content":[1,2]}`), json.RawMessage(`{"content":[2,1]}`)))
	assert.False(t, equalJiraADF(json.RawMessage(`{"size":9007199254740992}`), json.RawMessage(`{"size":9007199254740993}`)))
}
