package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// graphQLCall is a decoded GraphQL request.
type graphQLCall struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// handleGraphQL serves the GraphQL endpoint with respond, recording each
// request.
func handleGraphQL(t *testing.T, mux *http.ServeMux, respond func(call graphQLCall) string) *[]graphQLCall {
	t.Helper()
	var calls []graphQLCall
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-token", r.Header.Get("PRIVATE-TOKEN"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		var call graphQLCall
		require.NoError(t, json.NewDecoder(r.Body).Decode(&call))
		calls = append(calls, call)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, respond(call))
	})
	return &calls
}

const workItemCustomFieldsResponse = `{"data":{"project":{"workItems":{"nodes":[{
  "id":"gid://gitlab/WorkItem/42","iid":"7","namespace":{"fullPath":"grp/proj"},
  "widgets":[
    {"__typename":"WorkItemWidgetAssignees"},
    {"__typename":"WorkItemWidgetCustomFields","customFieldValues":[
      {"customField":{"id":"gid://gitlab/Issuables::CustomField/1","name":"Reach","fieldType":"NUMBER","selectOptions":[]},"numberValue":8.5},
      {"customField":{"id":"gid://gitlab/Issuables::CustomField/2","name":"Notes","fieldType":"TEXT","selectOptions":null},"textValue":null},
      {"customField":{"id":"gid://gitlab/Issuables::CustomField/3","name":"Confidence","fieldType":"SINGLE_SELECT",
        "selectOptions":[{"id":"gid://gitlab/Issuables::CustomFieldSelectOption/10","value":"High"},{"id":"gid://gitlab/Issuables::CustomFieldSelectOption/11","value":"Low"}]},
        "selectedOptions":[{"id":"gid://gitlab/Issuables::CustomFieldSelectOption/10","value":"High"}]}
    ]}
  ]}]}}}}`

func TestGetGitLabWorkItemFields_CustomFields(t *testing.T) {
	client, mux := setupTest(t)
	calls := handleGraphQL(t, mux, func(graphQLCall) string { return workItemCustomFieldsResponse })

	ctx, logged := recordRequests(context.Background())
	item, err := client.GetGitLabWorkItemFields(ctx, "grp/proj", 7, true)
	require.NoError(t, err)

	require.Len(t, *calls, 1)
	call := (*calls)[0]
	assert.Equal(t, map[string]any{"fullPath": "grp/proj", "iid": "7"}, call.Variables)
	assert.Contains(t, call.Query, "... on WorkItemWidgetCustomFields")
	assert.Contains(t, call.Query, "numberValue: value")
	assert.Contains(t, call.Query, "textValue: value")
	assert.NotContains(t, call.Query, "WorkItemWidgetDescription")
	assert.Equal(t, []loggedRequest{{http.MethodPost, "/api/graphql", http.StatusOK}}, logged())

	reach := 8.5
	assert.Equal(t, &forge.GitLabWorkItem{
		ID:              "gid://gitlab/WorkItem/42",
		IID:             7,
		ProjectPath:     "grp/proj",
		HasCustomFields: true,
		CustomFields: []forge.GitLabCustomFieldValue{
			{Field: forge.GitLabCustomField{ID: "gid://gitlab/Issuables::CustomField/1", Name: "Reach", FieldType: "NUMBER"}, Number: &reach},
			{Field: forge.GitLabCustomField{ID: "gid://gitlab/Issuables::CustomField/2", Name: "Notes", FieldType: "TEXT"}},
			{
				Field: forge.GitLabCustomField{
					ID: "gid://gitlab/Issuables::CustomField/3", Name: "Confidence", FieldType: "SINGLE_SELECT",
					SelectOptions: []forge.GitLabCustomFieldOption{
						{ID: "gid://gitlab/Issuables::CustomFieldSelectOption/10", Value: "High"},
						{ID: "gid://gitlab/Issuables::CustomFieldSelectOption/11", Value: "Low"},
					},
				},
				SelectedOptions: []forge.GitLabCustomFieldOption{{ID: "gid://gitlab/Issuables::CustomFieldSelectOption/10", Value: "High"}},
			},
		},
	}, item)
}

func TestGetGitLabWorkItemFields_Description(t *testing.T) {
	client, mux := setupTest(t)
	calls := handleGraphQL(t, mux, func(graphQLCall) string {
		return `{"data":{"project":{"workItems":{"nodes":[{"id":"gid://gitlab/WorkItem/42","iid":"7","namespace":{"fullPath":"grp/proj"},
		  "widgets":[{"__typename":"WorkItemWidgetDescription","description":"Hello"}]}]}}}}`
	})
	item, err := client.GetGitLabWorkItemFields(context.Background(), "grp/proj", 7, false)
	require.NoError(t, err)
	assert.Equal(t, "Hello", item.Description)
	assert.False(t, item.HasCustomFields)
	assert.Contains(t, (*calls)[0].Query, "... on WorkItemWidgetDescription { description }")
	assert.NotContains(t, (*calls)[0].Query, "WorkItemWidgetCustomFields")
}

func TestGetGitLabWorkItemFields_WithoutCustomFieldsWidget(t *testing.T) {
	client, mux := setupTest(t)
	handleGraphQL(t, mux, func(graphQLCall) string {
		return `{"data":{"project":{"workItems":{"nodes":[{"id":"gid://gitlab/WorkItem/42","iid":"7","namespace":null,
		  "widgets":[{"__typename":"WorkItemWidgetLabels"}]}]}}}}`
	})
	item, err := client.GetGitLabWorkItemFields(context.Background(), "grp/proj", 7, true)
	require.NoError(t, err)
	assert.False(t, item.HasCustomFields)
	assert.Empty(t, item.ProjectPath)
}

func TestGetGitLabWorkItemFields_Errors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		notFound bool
		denied   bool
		// unsupported is whether the error means the instance lacks custom fields.
		unsupported bool
		want        string
	}{
		{name: "custom field type unknown", unsupported: true, want: "No such type WorkItemWidgetCustomFields",
			body: `{"errors":[{"message":"No such type WorkItemWidgetCustomFields, so it can't be a fragment condition"}]}`},
		{name: "custom field values unknown", unsupported: true, want: "customFieldValues",
			body: `{"errors":[{"message":"Field 'customFieldValues' doesn't exist on type 'WorkItemWidgetCustomFields'"}]}`},
		{name: "unrelated field unknown", want: "Field 'other' doesn't exist on type 'WorkItem'",
			body: `{"errors":[{"message":"Field 'other' doesn't exist on type 'WorkItem'"}]}`},
		{name: "custom field mentioned in other error", want: "WorkItemWidgetCustomFields is slow",
			body: `{"errors":[{"message":"WorkItemWidgetCustomFields is slow"}]}`},
		{name: "no project", body: `{"data":{"project":null}}`, notFound: true, want: `gitlab project "grp/proj"`},
		{name: "no work item", body: `{"data":{"project":{"workItems":{"nodes":[]}}}}`, notFound: true, want: "gitlab work item grp/proj#7"},
		{name: "not available", body: `{"data":null,"errors":[{"message":"` + resourceNotAvailable + `"}]}`, notFound: true},
		{name: "other graphql error", body: `{"errors":[{"message":"Field 'x' doesn't exist"},{"message":"second"}]}`, want: "Field 'x' doesn't exist; second"},
		{name: "no data", body: `{"data":null}`, want: "response has no data"},
		{name: "bad json", body: `{`, want: "decode response"},
		{name: "bad data", body: `{"data":{"project":"x"}}`, want: "decode data"},
		{name: "bad iid", body: `{"data":{"project":{"workItems":{"nodes":[{"id":"x","iid":"seven","widgets":[]}]}}}}`, want: `invalid iid "seven"`},
		{name: "http 403", status: http.StatusForbidden, body: `{"message":"403 Forbidden"}`, denied: true},
		{name: "http 401", status: http.StatusUnauthorized, body: `{"message":"401 Unauthorized"}`, want: "401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, mux := setupTest(t)
			handlerCalled := false
			mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
				handlerCalled = true
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				fmt.Fprint(w, tc.body)
			})
			_, err := client.GetGitLabWorkItemFields(context.Background(), "grp/proj", 7, true)
			assert.True(t, handlerCalled, "handler was not called — URL path mismatch")
			require.Error(t, err)
			assert.Equal(t, tc.notFound, forge.IsNotFound(err), err.Error())
			assert.Equal(t, tc.denied, forge.IsForbidden(err), err.Error())
			assert.Equal(t, tc.unsupported, forge.IsNotSupported(err), err.Error())
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestSetGitLabWorkItemCustomFields(t *testing.T) {
	client, mux := setupTest(t)
	calls := handleGraphQL(t, mux, func(graphQLCall) string { return `{"data":{"workItemUpdate":{"errors":[]}}}` })

	n, s := 3.0, "ready"
	err := client.SetGitLabWorkItemCustomFields(context.Background(), "gid://gitlab/WorkItem/42", []forge.GitLabCustomFieldInput{
		{FieldID: "gid://gitlab/Issuables::CustomField/1", Number: &n},
		{FieldID: "gid://gitlab/Issuables::CustomField/2", Text: &s},
		{FieldID: "gid://gitlab/Issuables::CustomField/3", SelectedOptionIDs: []string{"gid://gitlab/Issuables::CustomFieldSelectOption/10"}},
	})
	require.NoError(t, err)
	require.Len(t, *calls, 1)
	assert.Contains(t, (*calls)[0].Query, "workItemUpdate(input: $input)")
	input, err := json.Marshal((*calls)[0].Variables["input"])
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"gid://gitlab/WorkItem/42","customFieldsWidget":[
		{"customFieldId":"gid://gitlab/Issuables::CustomField/1","numberValue":3},
		{"customFieldId":"gid://gitlab/Issuables::CustomField/2","textValue":"ready"},
		{"customFieldId":"gid://gitlab/Issuables::CustomField/3","selectedOptionIds":["gid://gitlab/Issuables::CustomFieldSelectOption/10"]}
	]}`, string(input))

	// Nothing to write sends no request.
	require.NoError(t, client.SetGitLabWorkItemCustomFields(context.Background(), "gid://gitlab/WorkItem/42", nil))
	assert.Len(t, *calls, 1)
}

func TestSetGitLabWorkItemDescription(t *testing.T) {
	client, mux := setupTest(t)
	calls := handleGraphQL(t, mux, func(graphQLCall) string { return `{"data":{"workItemUpdate":{"errors":[]}}}` })
	require.NoError(t, client.SetGitLabWorkItemDescription(context.Background(), "gid://gitlab/WorkItem/42", "body <!-- x -->"))
	input, err := json.Marshal((*calls)[0].Variables["input"])
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"gid://gitlab/WorkItem/42","descriptionWidget":{"description":"body <!-- x -->"}}`, string(input))
}

func TestUpdateWorkItem_Errors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		denied   bool
		mutation bool
		want     string
	}{
		{name: "payload errors", body: `{"data":{"workItemUpdate":{"errors":["Number value is not a number","second"]}}}`, mutation: true,
			want: "workItemUpdate failed: Number value is not a number; second"},
		{name: "not available", body: `{"data":{"workItemUpdate":null},"errors":[{"message":"` + resourceNotAvailable + `"}]}`, denied: true},
		{name: "no payload", body: `{"data":{"workItemUpdate":null}}`, want: "returned no payload"},
		{name: "other error", body: `{"errors":[{"message":"boom"}]}`, want: "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, mux := setupTest(t)
			calls := handleGraphQL(t, mux, func(graphQLCall) string { return tc.body })
			err := client.SetGitLabWorkItemDescription(context.Background(), "gid://gitlab/WorkItem/42", "x")
			require.Len(t, *calls, 1)
			require.Error(t, err)
			assert.Equal(t, tc.denied, forge.IsForbidden(err))
			assert.False(t, forge.IsNotFound(err))
			var mutErr *forge.GitLabMutationError
			assert.Equal(t, tc.mutation, errors.As(err, &mutErr))
			assert.Contains(t, err.Error(), tc.want)
			assert.True(t, strings.HasPrefix(err.Error(), "update work item gid://gitlab/WorkItem/42: "), err.Error())
		})
	}
}

func TestGitLabMutationError_NoMessages(t *testing.T) {
	assert.Equal(t, "gitlab graphql: workItemUpdate failed", (&forge.GitLabMutationError{Mutation: "workItemUpdate"}).Error())
}
