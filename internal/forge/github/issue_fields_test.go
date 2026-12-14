package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// fieldGraphQLServer answers each GraphQL request with the next of
// responses and records the requests.
type fieldGraphQLServer struct {
	mu       sync.Mutex
	requests []map[string]any
}

func newFieldGraphQLServer(t *testing.T, responses ...string) (*LiveClient, *fieldGraphQLServer) {
	t.Helper()
	rec := &fieldGraphQLServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		rec.mu.Lock()
		n := len(rec.requests)
		rec.requests = append(rec.requests, req)
		rec.mu.Unlock()
		if !assert.Less(t, n, len(responses), "unexpected request") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		status := http.StatusOK
		body := responses[n]
		if rest, ok := strings.CutPrefix(body, "403:"); ok {
			status, body = http.StatusForbidden, rest
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New("tok").WithBaseURL(srv.URL), rec
}

func (s *fieldGraphQLServer) request(i int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[i]
}

func (s *fieldGraphQLServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

const issueFieldsResponse = `{"data":{"repository":{
  "issue":{"id":"I_1","number":5,"repository":{"nameWithOwner":"acme/widgets"},
    "issueFieldValues":{"pageInfo":{"hasNextPage":false},"nodes":[
      {"__typename":"IssueFieldTextValue","value":"hello","field":{"id":"F_text"}},
      {"__typename":"IssueFieldNumberValue","value":3.5,"field":{"id":"F_num"}},
      {"__typename":"IssueFieldDateValue","value":"2026-01-02","field":{"id":"F_date"}},
      {"__typename":"IssueFieldSingleSelectValue","name":"High","optionId":"O_high","field":{"id":"F_sel"}},
      {"__typename":"IssueFieldMultiSelectValue"},
      {"__typename":"IssueFieldNumberValue","value":null,"field":{"id":"F_null"}}
    ]}},
  "issueFields":{"pageInfo":{"hasNextPage":false},"nodes":[
    {"__typename":"IssueFieldText","id":"F_text","name":"Notes","dataType":"TEXT"},
    {"__typename":"IssueFieldSingleSelect","id":"F_sel","name":"Priority","dataType":"SINGLE_SELECT","options":[{"id":"O_high","name":"High"}]},
    {"__typename":"IssueFieldSomethingNew"}
  ]}}}}`

func TestGetGitHubIssueFields(t *testing.T) {
	c, rec := newFieldGraphQLServer(t, issueFieldsResponse)
	got, err := c.GetGitHubIssueFields(context.Background(), "acme", "widgets", 5)
	require.NoError(t, err)
	assert.Equal(t, forge.GitHubIssue{IssueID: "I_1", Repository: "acme/widgets", Number: 5}, got.GitHubIssue)
	assert.Equal(t, []forge.GitHubFieldDefinition{
		{ID: "F_text", Name: "Notes", DataType: "TEXT"},
		{ID: "F_sel", Name: "Priority", DataType: "SINGLE_SELECT", Options: []forge.GitHubFieldOption{{ID: "O_high", Name: "High"}}},
	}, got.Fields, "union members without a fragment are skipped")
	require.Len(t, got.Values, 4, "unselected kinds and null values are skipped")
	assert.Equal(t, "hello", *got.Values["F_text"].Text)
	assert.Equal(t, 3.5, *got.Values["F_num"].Number)
	assert.Equal(t, "2026-01-02", *got.Values["F_date"].Date)
	assert.Equal(t, forge.GitHubFieldValue{OptionID: "O_high", OptionName: "High"}, got.Values["F_sel"])
	assert.Empty(t, got.ProjectID)
	vars := rec.request(0)["variables"].(map[string]any)
	assert.Equal(t, map[string]any{"owner": "acme", "repo": "widgets", "number": float64(5)}, vars)
}

func TestGetGitHubProjectItemFields(t *testing.T) {
	project := `{"data":{"repositoryOwner":{"projectV2":{"id":"PVT_3","fields":{"pageInfo":{"hasNextPage":false},"nodes":[
	  {"__typename":"ProjectV2Field","id":"PF_num","name":"RICE Score","dataType":"NUMBER"},
	  {"__typename":"ProjectV2SingleSelectField","id":"PF_sel","name":"Status","dataType":"SINGLE_SELECT","options":[{"id":"o1","name":"Todo"}]},
	  {"__typename":"ProjectV2IterationField","id":"PF_it","name":"Sprint","dataType":"ITERATION"}
	]}}}}}`
	items := `{"data":{"repository":{"issue":{"id":"I_1","number":5,"repository":{"nameWithOwner":"acme/widgets"},
	  "projectItems":{"pageInfo":{"hasNextPage":false},"nodes":[
	    {"id":"PVTI_other","project":{"id":"PVT_9"},"fieldValues":{"pageInfo":{"hasNextPage":false},"nodes":[]}},
	    {"id":"PVTI_5","project":{"id":"PVT_3"},"fieldValues":{"pageInfo":{"hasNextPage":false},"nodes":[
	      {"__typename":"ProjectV2ItemFieldNumberValue","number":12.5,"field":{"id":"PF_num"}},
	      {"__typename":"ProjectV2ItemFieldSingleSelectValue","name":"Todo","optionId":"o1","field":{"id":"PF_sel"}},
	      {"__typename":"ProjectV2ItemFieldTextValue","text":"Title","field":{"id":"PF_title"}},
	      {"__typename":"ProjectV2ItemFieldDateValue","date":"2026-03-04","field":{"id":"PF_date"}},
	      {"__typename":"ProjectV2ItemFieldTextValue","text":null,"field":{"id":"PF_nulltext"}},
	      {"__typename":"ProjectV2ItemFieldNumberValue","number":null,"field":{"id":"PF_nullnum"}},
	      {"__typename":"ProjectV2ItemFieldDateValue","date":null,"field":{"id":"PF_nulldate"}},
	      {"__typename":"ProjectV2ItemFieldSingleSelectValue","name":"","optionId":"","field":{"id":"PF_nullsel"}},
	      {"__typename":"ProjectV2ItemFieldUserValue","field":{"id":"PF_users"}}
	    ]}}
	  ]}}}}}`
	c, rec := newFieldGraphQLServer(t, project, items)
	got, err := c.GetGitHubProjectItemFields(context.Background(), "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
	require.NoError(t, err)
	assert.Equal(t, "PVT_3", got.ProjectID)
	assert.Equal(t, "PVTI_5", got.ItemID)
	assert.Len(t, got.Fields, 3)
	require.Len(t, got.Values, 4)
	assert.Equal(t, 12.5, *got.Values["PF_num"].Number)
	assert.Equal(t, "o1", got.Values["PF_sel"].OptionID)
	assert.Equal(t, "Title", *got.Values["PF_title"].Text)
	assert.Equal(t, "2026-03-04", *got.Values["PF_date"].Date)
	assert.Equal(t, map[string]any{"login": "acme", "number": float64(3)}, rec.request(0)["variables"])

	// An issue that is not an item of the project has no item ID.
	notOnProject := `{"data":{"repository":{"issue":{"id":"I_1","number":5,"repository":{"nameWithOwner":"acme/widgets"},
	  "projectItems":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`
	c, _ = newFieldGraphQLServer(t, project, notOnProject)
	got, err = c.GetGitHubProjectItemFields(context.Background(), "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
	require.NoError(t, err)
	assert.Empty(t, got.ItemID)
	assert.Empty(t, got.Values)

	// More project items than one page, none matching, is refused.
	manyItems := strings.Replace(notOnProject, `"hasNextPage":false`, `"hasNextPage":true`, 1)
	c, _ = newFieldGraphQLServer(t, project, manyItems)
	_, err = c.GetGitHubProjectItemFields(context.Background(), "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than 100 projects")

	// A missing project is not found and the issue is not read.
	missing := `{"data":{"repositoryOwner":{"projectV2":null}},"errors":[{"type":"NOT_FOUND","message":"Could not resolve to a ProjectV2 with the number 3."}]}`
	c, rec = newFieldGraphQLServer(t, missing)
	_, err = c.GetGitHubProjectItemFields(context.Background(), "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
	assert.True(t, forge.IsNotFound(err))
	assert.Contains(t, err.Error(), "read project acme/3")
	assert.Equal(t, 1, rec.count())

	// An owner that is not a project owner resolves to no project.
	c, _ = newFieldGraphQLServer(t, `{"data":{"repositoryOwner":null}}`)
	_, err = c.GetGitHubProjectItemFields(context.Background(), "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "ghost", Number: 3})
	assert.True(t, forge.IsNotFound(err))

	// A missing issue after the project read is not found.
	c, _ = newFieldGraphQLServer(t, project, `{"data":{"repository":{"issue":null}}}`)
	_, err = c.GetGitHubProjectItemFields(context.Background(), "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
	assert.True(t, forge.IsNotFound(err))
}

func TestGitHubIssueFieldReads_Failures(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		response string
		check    func(error) bool
		message  string
	}{
		"missing issue": {`{"data":{"repository":{"issue":null}},"errors":[{"type":"NOT_FOUND","message":"Could not resolve to an Issue"}]}`, forge.IsNotFound, "Could not resolve"},
		"null issue":    {`{"data":{"repository":{"issue":null,"issueFields":{"nodes":[]}}}}`, forge.IsNotFound, "read issue fields"},
		"null repo":     {`{"data":{"repository":null}}`, forge.IsNotFound, "read issue fields"},
		"forbidden":     {`{"data":null,"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]}`, forge.IsForbidden, "not accessible"},
		"scopes":        {`{"errors":[{"type":"INSUFFICIENT_SCOPES","message":"needs read:project"}]}`, forge.IsForbidden, "read:project"},
		"http 403":      {`403:{"message":"Forbidden"}`, forge.IsForbidden, "403"},
		"rate limited":  {`{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`, IsRateLimitError, "rate limit"},
		"other":         {`{"errors":[{"type":"SOMETHING","message":"odd"}]}`, func(err error) bool { return !forge.IsNotFound(err) && !forge.IsForbidden(err) }, "odd"},
		"no data":       {`{"data":null}`, func(err error) bool { return err != nil }, "no data"},
		"bad json":      {`{`, func(err error) bool { return err != nil }, "decode graphql response"},
		"too many fields": {strings.Replace(issueFieldsResponse, `"issueFields":{"pageInfo":{"hasNextPage":false}`, `"issueFields":{"pageInfo":{"hasNextPage":true}`, 1),
			func(err error) bool { return err != nil }, "more than 100 fields"},
		"too many values": {strings.Replace(issueFieldsResponse, `"issueFieldValues":{"pageInfo":{"hasNextPage":false}`, `"issueFieldValues":{"pageInfo":{"hasNextPage":true}`, 1),
			func(err error) bool { return err != nil }, "more than 100 field values"},
		"bad value": {strings.Replace(issueFieldsResponse, `"value":3.5`, `"value":"x"`, 1),
			func(err error) bool { return err != nil }, "decode IssueFieldNumberValue"},
		"bad text value": {strings.Replace(issueFieldsResponse, `"value":"hello"`, `"value":1`, 1),
			func(err error) bool { return err != nil }, "decode IssueFieldTextValue"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newFieldGraphQLServer(t, tc.response)
			_, err := c.GetGitHubIssueFields(ctx, "acme", "widgets", 5)
			require.Error(t, err)
			assert.True(t, tc.check(err), "%v", err)
			assert.Contains(t, err.Error(), tc.message)
		})
	}

	t.Run("too many project fields", func(t *testing.T) {
		c, _ := newFieldGraphQLServer(t, `{"data":{"repositoryOwner":{"projectV2":{"id":"P","fields":{"pageInfo":{"hasNextPage":true},"nodes":[]}}}}}`)
		_, err := c.GetGitHubProjectItemFields(ctx, "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "project acme/3 has more than 100 fields")
	})

	t.Run("too many item values", func(t *testing.T) {
		c, _ := newFieldGraphQLServer(t,
			`{"data":{"repositoryOwner":{"projectV2":{"id":"P","fields":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`,
			`{"data":{"repository":{"issue":{"id":"I","number":5,"repository":{"nameWithOwner":"acme/widgets"},"projectItems":{"pageInfo":{"hasNextPage":false},"nodes":[
			  {"id":"PVTI","project":{"id":"P"},"fieldValues":{"pageInfo":{"hasNextPage":true},"nodes":[]}}]}}}}}`)
		_, err := c.GetGitHubProjectItemFields(ctx, "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "more than 100 field values")
	})

	t.Run("project items read fails", func(t *testing.T) {
		c, _ := newFieldGraphQLServer(t,
			`{"data":{"repositoryOwner":{"projectV2":{"id":"P","fields":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`,
			`{"errors":[{"type":"FORBIDDEN","message":"no"}]}`)
		_, err := c.GetGitHubProjectItemFields(ctx, "acme", "widgets", 5, forge.GitHubProjectRef{Owner: "acme", Number: 3})
		assert.True(t, forge.IsForbidden(err))
	})

	t.Run("body read fails", func(t *testing.T) {
		c, _ := newFieldGraphQLServer(t, `{"errors":[{"type":"FORBIDDEN","message":"no"}]}`, `{"data":{"repository":{"issue":null}}}`)
		_, err := c.GetGitHubIssueBody(ctx, "acme", "widgets", 5)
		assert.True(t, forge.IsForbidden(err))
		_, err = c.GetGitHubIssueBody(ctx, "acme", "widgets", 5)
		assert.True(t, forge.IsNotFound(err))
	})
}

func TestSetGitHubIssueFieldValues(t *testing.T) {
	c, rec := newFieldGraphQLServer(t, `{"data":{"setIssueFieldValue":{"issue":{"id":"I_1"}}}}`)
	text, num, date := "hi", 2.5, "2026-01-02"
	err := c.SetGitHubIssueFieldValues(context.Background(), "I_1", []forge.GitHubFieldUpdate{
		{FieldID: "F_text", Text: &text}, {FieldID: "F_num", Number: &num}, {FieldID: "F_date", Date: &date}, {FieldID: "F_sel", OptionID: "O_1"},
	})
	require.NoError(t, err)
	req := rec.request(0)
	assert.Contains(t, req["query"], "setIssueFieldValue(input: $input)")
	assert.Equal(t, map[string]any{"input": map[string]any{"issueId": "I_1", "issueFields": []any{
		map[string]any{"fieldId": "F_text", "textValue": "hi"},
		map[string]any{"fieldId": "F_num", "numberValue": 2.5},
		map[string]any{"fieldId": "F_date", "dateValue": "2026-01-02"},
		map[string]any{"fieldId": "F_sel", "singleSelectOptionId": "O_1"},
	}}}, req["variables"])

	err = c.SetGitHubIssueFieldValues(context.Background(), "I_1", []forge.GitHubFieldUpdate{{FieldID: "F_empty"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no value")
	assert.Equal(t, 1, rec.count(), "an update without a value sends no request")
}

func TestSetGitHubProjectItemFieldValue(t *testing.T) {
	ok := `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"PVTI"}}}}`
	c, rec := newFieldGraphQLServer(t, ok, ok, ok, ok, `{"errors":[{"type":"FORBIDDEN","message":"no"}]}`)
	text, num, date := "hi", 2.5, "2026-01-02"
	for i, update := range []forge.GitHubFieldUpdate{
		{FieldID: "F", Text: &text}, {FieldID: "F", Number: &num}, {FieldID: "F", Date: &date}, {FieldID: "F", OptionID: "o1"},
	} {
		require.NoError(t, c.SetGitHubProjectItemFieldValue(context.Background(), "PVT", "PVTI", update))
		input := rec.request(i)["variables"].(map[string]any)["input"].(map[string]any)
		assert.Equal(t, "PVT", input["projectId"])
		assert.Equal(t, "PVTI", input["itemId"])
		assert.Equal(t, "F", input["fieldId"])
		assert.Len(t, input["value"], 1)
	}
	assert.Equal(t, map[string]any{"singleSelectOptionId": "o1"}, rec.request(3)["variables"].(map[string]any)["input"].(map[string]any)["value"])
	err := c.SetGitHubProjectItemFieldValue(context.Background(), "PVT", "PVTI", forge.GitHubFieldUpdate{FieldID: "F", Number: &num})
	assert.True(t, forge.IsForbidden(err))
	err = c.SetGitHubProjectItemFieldValue(context.Background(), "PVT", "PVTI", forge.GitHubFieldUpdate{FieldID: "F"})
	assert.Contains(t, err.Error(), "has no value")
}

func TestGitHubIssueBody(t *testing.T) {
	c, rec := newFieldGraphQLServer(t,
		`{"data":{"repository":{"issue":{"id":"I_1","number":7,"body":"text","repository":{"nameWithOwner":"acme/renamed"}}}}}`,
		`{"data":{"updateIssue":{"issue":{"id":"I_1"}}}}`)
	got, err := c.GetGitHubIssueBody(context.Background(), "acme", "widgets", 5)
	require.NoError(t, err)
	assert.Equal(t, &forge.GitHubIssueBody{GitHubIssue: forge.GitHubIssue{IssueID: "I_1", Repository: "acme/renamed", Number: 7}, Body: "text"}, got)
	require.NoError(t, c.UpdateGitHubIssueBody(context.Background(), "I_1", "new"))
	assert.Equal(t, map[string]any{"input": map[string]any{"id": "I_1", "body": "new"}}, rec.request(1)["variables"])
	assert.Contains(t, rec.request(1)["query"], "updateIssue(input: $input)")
}
