package gitlab

import (
	"context"
	"fmt"
	"net/url"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

var _ forge.GitLabRunnerInspector = (*LiveClient)(nil)

// maxRunnerPages bounds the pages of GET /projects/:id/runners read per
// lookup (100 runners a page), so a misbehaving server cannot loop it.
const maxRunnerPages = 10

// ProjectHasUntaggedRunner implements forge.GitLabRunnerInspector. It reads
// the project's shared_runners_enabled and group_runners_enabled settings
// (GET /projects/:id), lists the runners available to the project (GET
// /projects/:id/runners), and reads each online, unpaused runner that the
// settings leave eligible (GET /runners/:id) until one has run_untagged set.
// It stops at the first such runner. If maxRunnerPages full pages are read
// without finding one, the listing is not proven exhausted and an error is
// returned instead of a negative result. These calls need only project
// Maintainer access.
func (c *LiveClient) ProjectHasUntaggedRunner(ctx context.Context, owner, repo string) (bool, error) {
	proj := projectPath(owner, repo)

	resp, err := c.get(ctx, "/projects/"+proj)
	if err != nil {
		return false, fmt.Errorf("get project %s/%s: %w", owner, repo, err)
	}
	var project struct {
		SharedRunnersEnabled bool `json:"shared_runners_enabled"`
		GroupRunnersEnabled  bool `json:"group_runners_enabled"`
	}
	if err := decodeJSON(resp, &project); err != nil {
		return false, fmt.Errorf("decode project %s/%s: %w", owner, repo, err)
	}

	for page := 1; page <= maxRunnerPages; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/projects/%s/runners?per_page=100&page=%d", proj, page))
		if err != nil {
			return false, fmt.Errorf("list runners of %s/%s page %d: %w", owner, repo, page, err)
		}
		var runners []struct {
			ID         int64  `json:"id"`
			Online     bool   `json:"online"`
			Paused     bool   `json:"paused"`
			Active     *bool  `json:"active"`
			RunnerType string `json:"runner_type"`
		}
		if err := decodeJSON(resp, &runners); err != nil {
			return false, fmt.Errorf("decode runners of %s/%s page %d: %w", owner, repo, page, err)
		}

		for _, r := range runners {
			// A runner that is offline or paused runs nothing, and an
			// instance or group runner the project has switched off is not
			// available to it, whatever its own configuration says.
			if !r.Online || r.Paused || (r.Active != nil && !*r.Active) {
				continue
			}
			if (r.RunnerType == "instance_type" && !project.SharedRunnersEnabled) ||
				(r.RunnerType == "group_type" && !project.GroupRunnersEnabled) {
				continue
			}
			resp, err := c.get(ctx, fmt.Sprintf("/runners/%s", url.PathEscape(fmt.Sprint(r.ID))))
			if err != nil {
				return false, fmt.Errorf("get runner %d: %w", r.ID, err)
			}
			var detail struct {
				RunUntagged bool `json:"run_untagged"`
			}
			if err := decodeJSON(resp, &detail); err != nil {
				return false, fmt.Errorf("decode runner %d: %w", r.ID, err)
			}
			if detail.RunUntagged {
				return true, nil
			}
		}

		if len(runners) < 100 {
			return false, nil
		}
	}
	// Every scanned page was full, so the listing may hold more runners than
	// were inspected. That is an incomplete lookup, not a negative verdict.
	return false, fmt.Errorf("list runners of %s/%s: more than %d runners, search stopped after %d pages", owner, repo, maxRunnerPages*100, maxRunnerPages)
}
