package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

var _ forge.GitHubIssueFieldClient = (*LiveClient)(nil)

// maxIssueFieldResponseBytes caps the GraphQL responses of the issue field
// operations; field definitions with many options fit well within it.
const maxIssueFieldResponseBytes = 4 << 20

// issueFieldPageSize is the page size of the field connections read. Both
// GitHub's issue fields and project fields are capped well below it, so
// one page holds them all; a further page is refused rather than ignored.
const issueFieldPageSize = 100

const issueFieldsQuery = `query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    issue(number: $number) {
      id
      number
      repository { nameWithOwner }
      issueFieldValues(first: 100) {
        pageInfo { hasNextPage }
        nodes {
          __typename
          ... on IssueFieldTextValue { value field { ... on IssueFieldText { id } } }
          ... on IssueFieldNumberValue { value field { ... on IssueFieldNumber { id } } }
          ... on IssueFieldDateValue { value field { ... on IssueFieldDate { id } } }
          ... on IssueFieldSingleSelectValue { name optionId field { ... on IssueFieldSingleSelect { id } } }
        }
      }
    }
    issueFields(first: 100) {
      pageInfo { hasNextPage }
      nodes {
        __typename
        ... on IssueFieldText { id name dataType }
        ... on IssueFieldNumber { id name dataType }
        ... on IssueFieldDate { id name dataType }
        ... on IssueFieldSingleSelect { id name dataType options { id name } }
        ... on IssueFieldMultiSelect { id name dataType }
      }
    }
  }
}`

const projectFieldsQuery = `query($login: String!, $number: Int!) {
  repositoryOwner(login: $login) {
    ... on ProjectV2Owner {
      projectV2(number: $number) {
        id
        fields(first: 100) {
          pageInfo { hasNextPage }
          nodes {
            __typename
            ... on ProjectV2Field { id name dataType }
            ... on ProjectV2SingleSelectField { id name dataType options { id name } }
            ... on ProjectV2IterationField { id name dataType }
            ... on ProjectV2MultiSelectField { id name dataType }
          }
        }
      }
    }
  }
}`

const projectItemsQuery = `query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    issue(number: $number) {
      id
      number
      repository { nameWithOwner }
      projectItems(first: 100, includeArchived: true) {
        pageInfo { hasNextPage }
        nodes {
          id
          project { id }
          fieldValues(first: 100) {
            pageInfo { hasNextPage }
            nodes {
              __typename
              ... on ProjectV2ItemFieldTextValue { text field { ... on ProjectV2FieldCommon { id } } }
              ... on ProjectV2ItemFieldNumberValue { number field { ... on ProjectV2FieldCommon { id } } }
              ... on ProjectV2ItemFieldDateValue { date field { ... on ProjectV2FieldCommon { id } } }
              ... on ProjectV2ItemFieldSingleSelectValue { name optionId field { ... on ProjectV2FieldCommon { id } } }
            }
          }
        }
      }
    }
  }
}`

const issueBodyQuery = `query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    issue(number: $number) { id number body repository { nameWithOwner } }
  }
}`

const setIssueFieldValuesMutation = `mutation($input: SetIssueFieldValueInput!) {
  setIssueFieldValue(input: $input) { issue { id } }
}`

const setProjectItemFieldValueMutation = `mutation($input: UpdateProjectV2ItemFieldValueInput!) {
  updateProjectV2ItemFieldValue(input: $input) { projectV2Item { id } }
}`

const updateIssueBodyMutation = `mutation($input: UpdateIssueInput!) {
  updateIssue(input: $input) { issue { id } }
}`

type gqlPageInfo struct {
	HasNextPage bool `json:"hasNextPage"`
}

type gqlIssueRef struct {
	ID         string `json:"id"`
	Number     int    `json:"number"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}

func (r gqlIssueRef) issue() forge.GitHubIssue {
	return forge.GitHubIssue{IssueID: r.ID, Repository: r.Repository.NameWithOwner, Number: r.Number}
}

// gqlFieldDefinition is a node of a field definition union. A member the
// query has no fragment for decodes with an empty ID and is skipped.
type gqlFieldDefinition struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	DataType string `json:"dataType"`
	Options  []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"options"`
}

type gqlFieldDefinitions struct {
	PageInfo gqlPageInfo          `json:"pageInfo"`
	Nodes    []gqlFieldDefinition `json:"nodes"`
}

func (d gqlFieldDefinitions) definitions(what string) ([]forge.GitHubFieldDefinition, error) {
	if d.PageInfo.HasNextPage {
		return nil, fmt.Errorf("%s has more than %d fields, which is not supported", what, issueFieldPageSize)
	}
	var defs []forge.GitHubFieldDefinition
	for _, n := range d.Nodes {
		if n.ID == "" {
			continue
		}
		def := forge.GitHubFieldDefinition{ID: n.ID, Name: n.Name, DataType: n.DataType}
		for _, o := range n.Options {
			def.Options = append(def.Options, forge.GitHubFieldOption{ID: o.ID, Name: o.Name})
		}
		defs = append(defs, def)
	}
	return defs, nil
}

// gqlFieldValue is a node of a native issue field value or project item
// field value union.
type gqlFieldValue struct {
	Typename string          `json:"__typename"`
	Value    json.RawMessage `json:"value"`
	Text     *string         `json:"text"`
	Number   *float64        `json:"number"`
	Date     *string         `json:"date"`
	Name     string          `json:"name"`
	OptionID string          `json:"optionId"`
	Field    struct {
		ID string `json:"id"`
	} `json:"field"`
}

type gqlFieldValues struct {
	PageInfo gqlPageInfo     `json:"pageInfo"`
	Nodes    []gqlFieldValue `json:"nodes"`
}

// values decodes the stored values, keyed by field ID. Values of kinds the
// query does not select (and so carry no field ID) are skipped.
func (v gqlFieldValues) values(what string) (map[string]forge.GitHubFieldValue, error) {
	if v.PageInfo.HasNextPage {
		return nil, fmt.Errorf("%s has more than %d field values, which is not supported", what, issueFieldPageSize)
	}
	out := map[string]forge.GitHubFieldValue{}
	for _, n := range v.Nodes {
		if n.Field.ID == "" {
			continue
		}
		var value forge.GitHubFieldValue
		switch n.Typename {
		case "IssueFieldTextValue", "IssueFieldDateValue":
			var s *string
			if err := json.Unmarshal(n.Value, &s); err != nil {
				return nil, fmt.Errorf("decode %s of field %s: %w", n.Typename, n.Field.ID, err)
			}
			if s == nil {
				continue
			}
			if n.Typename == "IssueFieldTextValue" {
				value.Text = s
			} else {
				value.Date = s
			}
		case "IssueFieldNumberValue":
			var f *float64
			if err := json.Unmarshal(n.Value, &f); err != nil {
				return nil, fmt.Errorf("decode %s of field %s: %w", n.Typename, n.Field.ID, err)
			}
			if f == nil {
				continue
			}
			value.Number = f
		case "IssueFieldSingleSelectValue", "ProjectV2ItemFieldSingleSelectValue":
			if n.OptionID == "" {
				continue
			}
			value.OptionID, value.OptionName = n.OptionID, n.Name
		case "ProjectV2ItemFieldTextValue":
			if n.Text == nil {
				continue
			}
			value.Text = n.Text
		case "ProjectV2ItemFieldNumberValue":
			if n.Number == nil {
				continue
			}
			value.Number = n.Number
		case "ProjectV2ItemFieldDateValue":
			if n.Date == nil {
				continue
			}
			value.Date = n.Date
		default:
			continue
		}
		out[n.Field.ID] = value
	}
	return out, nil
}

// GetGitHubIssueFields implements forge.GitHubIssueFieldClient.
func (c *LiveClient) GetGitHubIssueFields(ctx context.Context, owner, repo string, number int) (*forge.GitHubIssueFields, error) {
	var data struct {
		Repository *struct {
			Issue *struct {
				gqlIssueRef
				IssueFieldValues gqlFieldValues `json:"issueFieldValues"`
			} `json:"issue"`
			IssueFields gqlFieldDefinitions `json:"issueFields"`
		} `json:"repository"`
	}
	op := fmt.Sprintf("read issue fields of %s/%s#%d", owner, repo, number)
	if err := c.issueFieldGraphQL(ctx, op, issueFieldsQuery, map[string]any{"owner": owner, "repo": repo, "number": number}, &data); err != nil {
		return nil, err
	}
	if data.Repository == nil || data.Repository.Issue == nil {
		return nil, fmt.Errorf("%s: %w", op, forge.ErrNotFound)
	}
	defs, err := data.Repository.IssueFields.definitions("repository " + owner + "/" + repo)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	values, err := data.Repository.Issue.IssueFieldValues.values(fmt.Sprintf("issue %s/%s#%d", owner, repo, number))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return &forge.GitHubIssueFields{GitHubIssue: data.Repository.Issue.issue(), Fields: defs, Values: values}, nil
}

// GetGitHubProjectItemFields implements forge.GitHubIssueFieldClient. The
// project and the issue's project items are read with two requests, so a
// missing project is not mistaken for a missing issue.
func (c *LiveClient) GetGitHubProjectItemFields(ctx context.Context, owner, repo string, number int, project forge.GitHubProjectRef) (*forge.GitHubIssueFields, error) {
	var proj struct {
		RepositoryOwner *struct {
			ProjectV2 *struct {
				ID     string              `json:"id"`
				Fields gqlFieldDefinitions `json:"fields"`
			} `json:"projectV2"`
		} `json:"repositoryOwner"`
	}
	projectName := fmt.Sprintf("project %s/%d", project.Owner, project.Number)
	op := "read " + projectName
	if err := c.issueFieldGraphQL(ctx, op, projectFieldsQuery, map[string]any{"login": project.Owner, "number": project.Number}, &proj); err != nil {
		return nil, err
	}
	if proj.RepositoryOwner == nil || proj.RepositoryOwner.ProjectV2 == nil {
		return nil, fmt.Errorf("%s: %w", op, forge.ErrNotFound)
	}
	defs, err := proj.RepositoryOwner.ProjectV2.Fields.definitions(projectName)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	projectID := proj.RepositoryOwner.ProjectV2.ID

	var data struct {
		Repository *struct {
			Issue *struct {
				gqlIssueRef
				ProjectItems struct {
					PageInfo gqlPageInfo `json:"pageInfo"`
					Nodes    []struct {
						ID      string `json:"id"`
						Project struct {
							ID string `json:"id"`
						} `json:"project"`
						FieldValues gqlFieldValues `json:"fieldValues"`
					} `json:"nodes"`
				} `json:"projectItems"`
			} `json:"issue"`
		} `json:"repository"`
	}
	op = fmt.Sprintf("read project items of %s/%s#%d", owner, repo, number)
	if err := c.issueFieldGraphQL(ctx, op, projectItemsQuery, map[string]any{"owner": owner, "repo": repo, "number": number}, &data); err != nil {
		return nil, err
	}
	if data.Repository == nil || data.Repository.Issue == nil {
		return nil, fmt.Errorf("%s: %w", op, forge.ErrNotFound)
	}
	issue := data.Repository.Issue
	result := &forge.GitHubIssueFields{GitHubIssue: issue.issue(), ProjectID: projectID, Fields: defs, Values: map[string]forge.GitHubFieldValue{}}
	for _, item := range issue.ProjectItems.Nodes {
		if item.Project.ID != projectID {
			continue
		}
		values, err := item.FieldValues.values("project item " + item.ID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		result.ItemID, result.Values = item.ID, values
		return result, nil
	}
	if issue.ProjectItems.PageInfo.HasNextPage {
		return nil, fmt.Errorf("%s: the issue is in more than %d projects, which is not supported", op, issueFieldPageSize)
	}
	return result, nil
}

// SetGitHubIssueFieldValues implements forge.GitHubIssueFieldClient with
// one setIssueFieldValue mutation, which creates or updates the values
// named and leaves every other field of the issue unchanged.
func (c *LiveClient) SetGitHubIssueFieldValues(ctx context.Context, issueID string, values []forge.GitHubFieldUpdate) error {
	fields := make([]map[string]any, len(values))
	for i, v := range values {
		f := map[string]any{"fieldId": v.FieldID}
		switch {
		case v.Text != nil:
			f["textValue"] = *v.Text
		case v.Number != nil:
			f["numberValue"] = *v.Number
		case v.Date != nil:
			f["dateValue"] = *v.Date
		case v.OptionID != "":
			f["singleSelectOptionId"] = v.OptionID
		default:
			return fmt.Errorf("set issue field values: field %s has no value", v.FieldID)
		}
		fields[i] = f
	}
	input := map[string]any{"issueId": issueID, "issueFields": fields}
	var out json.RawMessage
	return c.issueFieldGraphQL(ctx, "set issue field values", setIssueFieldValuesMutation, map[string]any{"input": input}, &out)
}

// SetGitHubProjectItemFieldValue implements forge.GitHubIssueFieldClient
// with one updateProjectV2ItemFieldValue mutation.
func (c *LiveClient) SetGitHubProjectItemFieldValue(ctx context.Context, projectID, itemID string, value forge.GitHubFieldUpdate) error {
	v := map[string]any{}
	switch {
	case value.Text != nil:
		v["text"] = *value.Text
	case value.Number != nil:
		v["number"] = *value.Number
	case value.Date != nil:
		v["date"] = *value.Date
	case value.OptionID != "":
		v["singleSelectOptionId"] = value.OptionID
	default:
		return fmt.Errorf("set project item field value: field %s has no value", value.FieldID)
	}
	input := map[string]any{"projectId": projectID, "itemId": itemID, "fieldId": value.FieldID, "value": v}
	var out json.RawMessage
	return c.issueFieldGraphQL(ctx, "set project item field value", setProjectItemFieldValueMutation, map[string]any{"input": input}, &out)
}

// GetGitHubIssueBody implements forge.GitHubIssueFieldClient.
func (c *LiveClient) GetGitHubIssueBody(ctx context.Context, owner, repo string, number int) (*forge.GitHubIssueBody, error) {
	var data struct {
		Repository *struct {
			Issue *struct {
				gqlIssueRef
				Body string `json:"body"`
			} `json:"issue"`
		} `json:"repository"`
	}
	op := fmt.Sprintf("read body of %s/%s#%d", owner, repo, number)
	if err := c.issueFieldGraphQL(ctx, op, issueBodyQuery, map[string]any{"owner": owner, "repo": repo, "number": number}, &data); err != nil {
		return nil, err
	}
	if data.Repository == nil || data.Repository.Issue == nil {
		return nil, fmt.Errorf("%s: %w", op, forge.ErrNotFound)
	}
	return &forge.GitHubIssueBody{GitHubIssue: data.Repository.Issue.issue(), Body: data.Repository.Issue.Body}, nil
}

// UpdateGitHubIssueBody implements forge.GitHubIssueFieldClient with one
// updateIssue mutation that changes only the body.
func (c *LiveClient) UpdateGitHubIssueBody(ctx context.Context, issueID, body string) error {
	input := map[string]any{"id": issueID, "body": body}
	var out json.RawMessage
	return c.issueFieldGraphQL(ctx, "update issue body", updateIssueBodyMutation, map[string]any{"input": input}, &out)
}

// issueFieldGraphQL runs one GraphQL request of the issue field operations
// and decodes its data into out. A non-rate-limit HTTP 403 and a FORBIDDEN
// or INSUFFICIENT_SCOPES error satisfy forge.ErrForbidden; a NOT_FOUND
// error satisfies forge.ErrNotFound; an exhausted RATE_LIMITED is reported
// as a 429 *APIError. op names the operation in errors.
func (c *LiveClient) issueFieldGraphQL(ctx context.Context, op, query string, variables map[string]any, out any) error {
	resp, err := c.do(ctx, http.MethodPost, c.graphqlEndpoint(), map[string]any{"query": query, "variables": variables})
	if err != nil {
		return fmt.Errorf("%s: %w", op, wrapForbidden(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIssueFieldResponseBytes))
	if err != nil {
		return fmt.Errorf("%s: read graphql response: %w", op, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %w", op, wrapForbidden(&APIError{StatusCode: resp.StatusCode, Message: "graphql request failed"}))
	}
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []graphQLError  `json:"errors"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("%s: decode graphql response: %w", op, err)
	}
	if len(envelope.Errors) > 0 {
		return fmt.Errorf("%s: %w", op, classifyIssueFieldErrors(envelope.Errors))
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return fmt.Errorf("%s: %w", op, errors.New("graphql response has no data"))
	}
	return json.Unmarshal(envelope.Data, out)
}

// classifyIssueFieldErrors maps a GraphQL errors array onto forge
// sentinels: NOT_FOUND, then FORBIDDEN or INSUFFICIENT_SCOPES, then
// RATE_LIMITED, then the first error as is.
func classifyIssueFieldErrors(errs []graphQLError) error {
	if e := firstGraphQLError(errs, "NOT_FOUND"); e != nil {
		return fmt.Errorf("%w: %w", forge.ErrNotFound, e)
	}
	for _, typ := range []string{"FORBIDDEN", "INSUFFICIENT_SCOPES"} {
		if e := firstGraphQLError(errs, typ); e != nil {
			return fmt.Errorf("%w: %w", forge.ErrForbidden, e)
		}
	}
	if e := firstGraphQLError(errs, "RATE_LIMITED"); e != nil {
		return &APIError{StatusCode: http.StatusTooManyRequests, Message: e.Message}
	}
	return &errs[0]
}
