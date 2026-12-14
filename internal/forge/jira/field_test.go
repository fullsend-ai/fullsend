package jira

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func newFieldTestClient(t *testing.T, handler http.HandlerFunc) *LiveClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New("token", WithBaseURL(server.URL))
	require.NoError(t, err)
	return client
}

func TestListFields(t *testing.T) {
	client := newFieldTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/rest/api/3/field", r.URL.Path)
		_, _ = w.Write([]byte(`[
			{"id":"duedate","name":"Due date","custom":false,"schema":{"type":"date","system":"duedate"}},
			{"id":"customfield_1","name":"Reach","custom":true,"schema":{"type":"number","custom":"com.atlassian.jira.plugin.system.customfieldtypes:float"}}
		]`))
	})
	fields, err := client.ListFields(context.Background())
	require.NoError(t, err)
	require.Len(t, fields, 2)
	assert.Equal(t, Field{ID: "duedate", Name: "Due date", Schema: FieldSchema{Type: "date", System: "duedate"}}, fields[0])
	assert.True(t, fields[1].Custom)
	assert.Equal(t, "number", fields[1].Schema.Type)
}

func TestListFields_Error(t *testing.T) {
	client := newFieldTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errorMessages":["no"]}`))
	})
	_, err := client.ListFields(context.Background())
	require.Error(t, err)
	assert.True(t, forge.IsForbidden(err))
	assert.Contains(t, err.Error(), "list fields")
}

func TestGetEditMeta(t *testing.T) {
	client := newFieldTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/rest/api/3/issue/PROJ-7/editmeta", r.URL.Path)
		_, _ = w.Write([]byte(`{"fields":{"customfield_2":{"key":"customfield_2","name":"Confidence","schema":{"type":"option"},
			"allowedValues":[{"id":"10","value":"High"},{"id":"11","value":"Low"}]}}}`))
	})
	meta, err := client.GetEditMeta(context.Background(), "PROJ-7")
	require.NoError(t, err)
	require.Contains(t, meta, "customfield_2")
	assert.Equal(t, []FieldOption{{ID: "10", Value: "High"}, {ID: "11", Value: "Low"}}, meta["customfield_2"].AllowedValues)
}

func TestGetEditMeta_EmptyAndError(t *testing.T) {
	client := newFieldTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/api/3/issue/PROJ-7/editmeta" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	meta, err := client.GetEditMeta(context.Background(), "PROJ-7")
	require.NoError(t, err)
	assert.NotNil(t, meta)
	assert.Empty(t, meta)

	_, err = client.GetEditMeta(context.Background(), "PROJ-8")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
}

func TestGetIssueFieldValues(t *testing.T) {
	client := newFieldTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/rest/api/3/issue/PROJ-7", r.URL.Path)
		assert.Equal(t, "project,customfield_1,customfield_2,customfield_3", r.URL.Query().Get("fields"))
		_, _ = w.Write([]byte(`{"key":"PROJ-7","fields":{"project":{"id":"100","key":"PROJ"},"customfield_1":3.5,"customfield_2":null}}`))
	})
	vals, err := client.GetIssueFieldValues(context.Background(), "PROJ-7", "customfield_1", "customfield_2", "customfield_3")
	require.NoError(t, err)
	assert.Equal(t, "PROJ", vals.Project)
	assert.JSONEq(t, `3.5`, string(vals.Values["customfield_1"]))
	assert.Equal(t, "null", string(vals.Values["customfield_2"]))
	assert.NotContains(t, vals.Values, "customfield_3", "a field the response omitted is absent")
}

func TestGetIssueFieldValues_ProjectIDOnlyAndError(t *testing.T) {
	client := newFieldTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/api/3/issue/PROJ-7" {
			_, _ = w.Write([]byte(`{"fields":{"project":{"id":"100"}}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	vals, err := client.GetIssueFieldValues(context.Background(), "PROJ-7")
	require.NoError(t, err)
	assert.Equal(t, "100", vals.Project)

	_, err = client.GetIssueFieldValues(context.Background(), "PROJ-8")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
	assert.Contains(t, err.Error(), "get fields of issue PROJ-8")
}

func TestUpdateIssueFields(t *testing.T) {
	var body map[string]any
	client := newFieldTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/rest/api/3/issue/PROJ-7", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.WriteHeader(http.StatusNoContent)
	})
	err := client.UpdateIssueFields(context.Background(), "PROJ-7", map[string]any{
		"customfield_1": 4.0,
		"customfield_2": map[string]string{"id": "10"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"fields": map[string]any{
		"customfield_1": 4.0,
		"customfield_2": map[string]any{"id": "10"},
	}}, body, "only the named fields are sent")
}

func TestUpdateIssueFields_Errors(t *testing.T) {
	client := newFieldTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":{"customfield_1":"bad"}}`))
	})
	err := client.UpdateIssueFields(context.Background(), "PROJ-7", map[string]any{"customfield_1": 1.0})
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)

	err = client.UpdateIssueFields(context.Background(), "PROJ-7", map[string]any{"bad": make(chan int)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "marshal field update")
}
