package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// InheritedRepoSecretExists checks the repository's view of organization
// secrets. GitHub applies visibility rules, including selected repositories,
// and returns metadata only. Workflows can use the first 100 names in
// alphabetical order, regardless of the order returned by the API.
func (c *LiveClient) InheritedRepoSecretExists(ctx context.Context, owner, repo, name string) (bool, error) {
	const maxPages = 100
	const workflowLimit = 100
	var names []string
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/repos/%s/%s/actions/organization-secrets?per_page=100&page=%d", owner, repo, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			var apiErr *APIError
			if page == 1 && errors.As(err, &apiErr) &&
				(apiErr.StatusCode == http.StatusUnprocessableEntity || apiErr.StatusCode == http.StatusNotFound) {
				personal, ownerErr := c.isPersonalRepo(ctx, owner, repo)
				if ownerErr != nil {
					err = errors.Join(err, fmt.Errorf("verify repository owner: %w", ownerErr))
				} else if personal {
					return false, nil
				}
			}
			return false, fmt.Errorf("list shared organization secrets page %d: %w", page, secretReadError(err))
		}
		var body struct {
			TotalCount *int `json:"total_count"`
			Secrets    []struct {
				Name string `json:"name"`
			} `json:"secrets"`
		}
		if err := decodeJSON(resp, &body); err != nil {
			return false, fmt.Errorf("decode shared organization secrets page %d: %w", page, err)
		}
		if body.TotalCount == nil || body.Secrets == nil ||
			len(names)+len(body.Secrets) > *body.TotalCount ||
			(len(body.Secrets) == 0 && len(names) < *body.TotalCount) {
			return false, fmt.Errorf("incomplete shared organization secrets page %d", page)
		}
		for _, secret := range body.Secrets {
			if secret.Name == "" {
				return false, fmt.Errorf("missing organization secret name on page %d", page)
			}
			names = append(names, strings.ToUpper(secret.Name))
		}
		if len(names) == *body.TotalCount {
			slices.Sort(names)
			return slices.Contains(names[:min(len(names), workflowLimit)], strings.ToUpper(name)), nil
		}
	}
	return false, fmt.Errorf("list shared organization secrets: pagination exceeded %d pages", maxPages)
}

// secretReadError identifies authorization failures on both Actions secret
// endpoints and leaves rate-limit errors for the caller to handle.
func secretReadError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && !IsRateLimitError(err) &&
		(apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode == http.StatusUnauthorized) {
		if apiErr.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("check that the GitHub token is valid and has repository Secrets: read permission: %w: %w", forge.ErrForbidden, err)
		}
		return fmt.Errorf("reading Actions secrets requires repository Secrets: read permission: %w: %w", forge.ErrForbidden, err)
	}
	return err
}
