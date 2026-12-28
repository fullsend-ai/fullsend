package github

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func (c *LiveClient) SetCommitStatus(ctx context.Context, owner, repo, sha string, status forge.CommitStatus) error {
	if err := checkMutationGuard(ctx, "set commit status"); err != nil {
		return err
	}
	status.ID, status.CreatedAt = 0, ""
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/statuses/%s", owner, repo, url.PathEscape(sha)), status)
	if err != nil {
		return fmt.Errorf("set commit status: %w", wrapForbidden(err))
	}
	return resp.Body.Close()
}

func (c *LiveClient) GetCommitStatus(ctx context.Context, owner, repo, sha, name string) (*forge.CommitStatus, error) {
	// The statuses endpoint returns newest first. Look at the individual
	// context, never the combined result of unrelated checks.
	for page := 1; page <= 100; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/commits/%s/statuses?per_page=100&page=%d", owner, repo, url.PathEscape(sha), page))
		if err != nil {
			return nil, fmt.Errorf("list commit statuses: %w", err)
		}
		var entries []struct {
			forge.CommitStatus
			Author struct {
				Login string `json:"login"`
			} `json:"creator"`
		}
		if err := decodeJSON(resp, &entries); err != nil {
			return nil, fmt.Errorf("decode commit statuses: %w", err)
		}
		for _, s := range entries {
			if strings.EqualFold(s.Context, name) {
				s.Creator = s.Author.Login
				return &s.CommitStatus, nil
			}
		}
		if len(entries) < 100 {
			return nil, nil
		}
	}
	return nil, forge.ErrPaginationLimit
}
