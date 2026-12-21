package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

var _ forge.GitLabWorkItemFieldClient = (*LiveClient)(nil)

// graphQLPath is the path of the GitLab GraphQL endpoint under the
// instance URL.
const graphQLPath = "/api/graphql"

// maxGraphQLResponse caps the GraphQL response body that is read.
const maxGraphQLResponse = 16 << 20

// resourceNotAvailable is the message GitLab's GraphQL API returns when the
// object does not exist or the caller may not act on it.
const resourceNotAvailable = "The resource that you are attempting to access does not exist or you don't have permission to perform this action"

// GraphQLError reports the top-level errors of a GitLab GraphQL response.
type GraphQLError struct {
	Messages []string
	// target is the forge sentinel the error matches, if any.
	target error
}

func (e *GraphQLError) Error() string {
	return "gitlab graphql: " + strings.Join(e.Messages, "; ")
}

// Unwrap returns the forge sentinel the error matches (forge.ErrNotFound,
// forge.ErrForbidden, or forge.ErrNotSupported), or nil.
func (e *GraphQLError) Unwrap() error { return e.target }

// notAvailable reports whether GitLab said the resource does not exist or
// the caller may not act on it.
func (e *GraphQLError) notAvailable() bool {
	for _, m := range e.Messages {
		if strings.HasPrefix(m, resourceNotAvailable) {
			return true
		}
	}
	return false
}

// customFieldSchemaNames are the GraphQL types and fields the custom
// fields query references. A GitLab instance whose schema predates custom
// fields does not define them.
var customFieldSchemaNames = []string{
	"WorkItemWidgetCustomFields",
	"WorkItemNumberFieldValue",
	"WorkItemTextFieldValue",
	"WorkItemSelectFieldValue",
	"customFieldValues",
}

// customFieldsUnavailable reports whether GitLab rejected the query during
// schema validation because it does not define the custom field types or
// fields, as an instance without custom field support does. Other errors,
// even ones that mention a custom field name, are not matched.
func (e *GraphQLError) customFieldsUnavailable() bool {
	for _, m := range e.Messages {
		if !strings.Contains(m, "No such type") && !strings.Contains(m, "doesn't exist on type") {
			continue
		}
		for _, name := range customFieldSchemaNames {
			if strings.Contains(m, name) {
				return true
			}
		}
	}
	return false
}

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type graphQLResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// graphQL sends a GraphQL request and decodes its data into out. Top-level
// errors in the response yield a *GraphQLError.
func (c *LiveClient) graphQL(ctx context.Context, query string, variables map[string]any, out any) error {
	resp, err := c.send(ctx, http.MethodPost, c.baseURL+graphQLPath, "", graphQLPath,
		graphQLRequest{Query: query, Variables: variables}, sendOptions{attempts: maxRetries})
	if err != nil {
		return err
	}
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return err
	}
	defer resp.Body.Close()
	var r graphQLResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGraphQLResponse)).Decode(&r); err != nil {
		return fmt.Errorf("gitlab graphql: decode response: %w", err)
	}
	if len(r.Errors) > 0 {
		gqlErr := &GraphQLError{}
		for _, e := range r.Errors {
			gqlErr.Messages = append(gqlErr.Messages, e.Message)
		}
		return gqlErr
	}
	if len(r.Data) == 0 || string(r.Data) == "null" {
		return fmt.Errorf("gitlab graphql: response has no data")
	}
	if err := json.Unmarshal(r.Data, out); err != nil {
		return fmt.Errorf("gitlab graphql: decode data: %w", err)
	}
	return nil
}

// workItemFieldsQuery reads a work item by project path and IID. The
// %s is replaced by the widget fragment to read. The number and text
// values are aliased because their "value" fields have different types.
const workItemFieldsQuery = `query fullsendWorkItemFields($fullPath: ID!, $iid: String!) {
  project(fullPath: $fullPath) {
    workItems(iid: $iid, first: 1) {
      nodes {
        id
        iid
        namespace { fullPath }
        widgets {
          __typename
          %s
        }
      }
    }
  }
}`

const customFieldsFragment = `... on WorkItemWidgetCustomFields {
            customFieldValues {
              customField { id name fieldType selectOptions { id value } }
              ... on WorkItemNumberFieldValue { numberValue: value }
              ... on WorkItemTextFieldValue { textValue: value }
              ... on WorkItemSelectFieldValue { selectedOptions { id value } }
            }
          }`

const descriptionFragment = `... on WorkItemWidgetDescription { description }`

type gqlOption struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type gqlWorkItemFields struct {
	Project *struct {
		WorkItems struct {
			Nodes []struct {
				ID        string `json:"id"`
				IID       string `json:"iid"`
				Namespace *struct {
					FullPath string `json:"fullPath"`
				} `json:"namespace"`
				Widgets []struct {
					Typename          string  `json:"__typename"`
					Description       *string `json:"description"`
					CustomFieldValues []struct {
						CustomField struct {
							ID            string      `json:"id"`
							Name          string      `json:"name"`
							FieldType     string      `json:"fieldType"`
							SelectOptions []gqlOption `json:"selectOptions"`
						} `json:"customField"`
						NumberValue     *float64    `json:"numberValue"`
						TextValue       *string     `json:"textValue"`
						SelectedOptions []gqlOption `json:"selectedOptions"`
					} `json:"customFieldValues"`
				} `json:"widgets"`
			} `json:"nodes"`
		} `json:"workItems"`
	} `json:"project"`
}

func convertOptions(in []gqlOption) []forge.GitLabCustomFieldOption {
	if len(in) == 0 {
		return nil
	}
	out := make([]forge.GitLabCustomFieldOption, len(in))
	for i, o := range in {
		out[i] = forge.GitLabCustomFieldOption{ID: o.ID, Value: o.Value}
	}
	return out
}

// GetGitLabWorkItemFields implements forge.GitLabWorkItemFieldClient.
func (c *LiveClient) GetGitLabWorkItemFields(ctx context.Context, projectPath string, iid int, customFields bool) (*forge.GitLabWorkItem, error) {
	fragment := descriptionFragment
	if customFields {
		fragment = customFieldsFragment
	}
	var data gqlWorkItemFields
	err := c.graphQL(ctx, fmt.Sprintf(workItemFieldsQuery, fragment), map[string]any{
		"fullPath": projectPath,
		"iid":      strconv.Itoa(iid),
	}, &data)
	var gqlErr *GraphQLError
	if errors.As(err, &gqlErr) {
		switch {
		case gqlErr.notAvailable():
			gqlErr.target = forge.ErrNotFound
		case customFields && gqlErr.customFieldsUnavailable():
			gqlErr.target = forge.ErrNotSupported
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read work item %s#%d: %w", projectPath, iid, err)
	}
	if data.Project == nil {
		return nil, fmt.Errorf("gitlab project %q: %w", projectPath, forge.ErrNotFound)
	}
	if len(data.Project.WorkItems.Nodes) == 0 {
		return nil, fmt.Errorf("gitlab work item %s#%d: %w", projectPath, iid, forge.ErrNotFound)
	}
	node := data.Project.WorkItems.Nodes[0]
	item := &forge.GitLabWorkItem{ID: node.ID}
	if item.IID, err = strconv.Atoi(node.IID); err != nil {
		return nil, fmt.Errorf("gitlab work item %s#%d: invalid iid %q", projectPath, iid, node.IID)
	}
	if node.Namespace != nil {
		item.ProjectPath = node.Namespace.FullPath
	}
	for _, w := range node.Widgets {
		switch w.Typename {
		case "WorkItemWidgetDescription":
			if w.Description != nil {
				item.Description = *w.Description
			}
		case "WorkItemWidgetCustomFields":
			item.HasCustomFields = true
			for _, v := range w.CustomFieldValues {
				item.CustomFields = append(item.CustomFields, forge.GitLabCustomFieldValue{
					Field: forge.GitLabCustomField{
						ID:            v.CustomField.ID,
						Name:          v.CustomField.Name,
						FieldType:     v.CustomField.FieldType,
						SelectOptions: convertOptions(v.CustomField.SelectOptions),
					},
					Number:          v.NumberValue,
					Text:            v.TextValue,
					SelectedOptions: convertOptions(v.SelectedOptions),
				})
			}
		}
	}
	return item, nil
}

const workItemUpdateMutation = `mutation fullsendWorkItemUpdate($input: WorkItemUpdateInput!) {
  workItemUpdate(input: $input) { errors }
}`

type gqlCustomFieldInput struct {
	CustomFieldID     string   `json:"customFieldId"`
	NumberValue       *float64 `json:"numberValue,omitempty"`
	TextValue         *string  `json:"textValue,omitempty"`
	SelectedOptionIDs []string `json:"selectedOptionIds,omitempty"`
}

// updateWorkItem sends a workItemUpdate mutation with input. Errors in the
// mutation payload yield a *forge.GitLabMutationError. GitLab refusing the
// work item, which was just read, means the caller may not update it, so
// that refusal matches forge.ErrForbidden.
func (c *LiveClient) updateWorkItem(ctx context.Context, input map[string]any) error {
	var data struct {
		WorkItemUpdate *struct {
			Errors []string `json:"errors"`
		} `json:"workItemUpdate"`
	}
	err := c.graphQL(ctx, workItemUpdateMutation, map[string]any{"input": input}, &data)
	var gqlErr *GraphQLError
	if errors.As(err, &gqlErr) && gqlErr.notAvailable() {
		gqlErr.target = forge.ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("update work item %s: %w", input["id"], err)
	}
	if data.WorkItemUpdate == nil {
		return fmt.Errorf("update work item %s: gitlab graphql: workItemUpdate returned no payload", input["id"])
	}
	if len(data.WorkItemUpdate.Errors) > 0 {
		return fmt.Errorf("update work item %s: %w", input["id"],
			&forge.GitLabMutationError{Mutation: "workItemUpdate", Messages: data.WorkItemUpdate.Errors})
	}
	return nil
}

// SetGitLabWorkItemCustomFields implements forge.GitLabWorkItemFieldClient.
func (c *LiveClient) SetGitLabWorkItemCustomFields(ctx context.Context, workItemID string, values []forge.GitLabCustomFieldInput) error {
	if len(values) == 0 {
		return nil
	}
	inputs := make([]gqlCustomFieldInput, len(values))
	for i, v := range values {
		inputs[i] = gqlCustomFieldInput{
			CustomFieldID:     v.FieldID,
			NumberValue:       v.Number,
			TextValue:         v.Text,
			SelectedOptionIDs: v.SelectedOptionIDs,
		}
	}
	return c.updateWorkItem(ctx, map[string]any{"id": workItemID, "customFieldsWidget": inputs})
}

// SetGitLabWorkItemDescription implements forge.GitLabWorkItemFieldClient.
func (c *LiveClient) SetGitLabWorkItemDescription(ctx context.Context, workItemID, description string) error {
	return c.updateWorkItem(ctx, map[string]any{
		"id":                workItemID,
		"descriptionWidget": map[string]string{"description": description},
	})
}
