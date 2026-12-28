package repos

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/gitlabroles"
)

// GitLabBotUserIDsResult describes the outcome of EnsureGitLabBotUserIDs.
type GitLabBotUserIDsResult struct {
	// Action is "none" (already current), "update" (written), "remove"
	// (a stale value deleted because no account is recorded), "would-update"
	// or "would-remove" (dry run).
	Action string
	// Detail is one human-readable line. It names the variable and the
	// number of accounts, never the IDs.
	Detail string
}

// GitLabBotUserIDs returns the managed accounts whose notes the GitLab
// dispatcher driver always ignores as bot-authored (#10174), sorted and
// deduplicated:
//
//   - The Poller. The driver's bot filter matches the Poller by the
//     authenticated user ID of the credential the dispatcher job selects
//     (poll.Options.BotUserID), which is the current generation. During a
//     cutover the rotation state already names the replacement while the
//     generation document still names the old account, so both are listed.
//   - The Analyst, matched by poll.Options.AnalystUserID.
//
// Other managed roles (the Coder, custom roles) and superseded, pending or
// abandoned Poller generations are deliberately not listed. The driver only
// ignores them when GitLab's note author object reports bot: true, and that
// field can be omitted from nested author objects, including for service
// accounts (see PollClient.GetUserBot). Listing them would let the shell drop a
// note the driver would still route. A role or generation whose ID is not
// recorded (an administrator-supplied account, or none yet) is skipped.
//
// Unreadable rotation or generation state fails closed: the caller keeps
// whatever value is already published.
func GitLabBotUserIDs(ctx context.Context, client forge.Client, owner, repo string) ([]int, error) {
	state, err := loadManagedAccountOwnership(ctx, client, owner, repo)
	if err != nil {
		return nil, err
	}
	gen, err := loadPollerGenerations(ctx, client, owner, repo)
	if err != nil {
		return nil, fmt.Errorf("reading recorded GitLab Poller generation accounts: %w", err)
	}
	var ids []int
	add := func(id int) {
		if id > 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	add(state.Roles[string(gitlabroles.RolePoller)].ManagedUserID)
	add(state.Roles[string(gitlabroles.RoleAnalyst)].ManagedUserID)
	add(int(gen.CurrentUserID))
	slices.Sort(ids)
	return ids, nil
}

// FormatGitLabBotUserIDs renders IDs as the comma-separated
// forge.VarGitLabBotUserIDs value.
func FormatGitLabBotUserIDs(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ",")
}

// EnsureGitLabBotUserIDs converges forge.VarGitLabBotUserIDs to the accounts
// GitLabBotUserIDs reports, so the dispatcher job can end early for a note
// those accounts authored before it installs the CLI (#10174). It runs on every
// install: a Poller generation change or a newly recorded managed account
// rewrites the value. The variable is protected and unmasked (IDs are not
// secrets). With no recorded account a stale variable is deleted rather than
// left behind, which keeps the job from dropping on an outdated list.
func EnsureGitLabBotUserIDs(ctx context.Context, client forge.Client, owner, repo string, dryRun bool) (GitLabBotUserIDsResult, error) {
	ids, err := GitLabBotUserIDs(ctx, client, owner, repo)
	if err != nil {
		return GitLabBotUserIDsResult{}, err
	}
	want := FormatGitLabBotUserIDs(ids)
	have, exists, err := client.GetRepoVariable(ctx, owner, repo, forge.VarGitLabBotUserIDs)
	if err != nil {
		return GitLabBotUserIDsResult{}, safeAPIError("reading "+forge.VarGitLabBotUserIDs, err)
	}
	if want == "" {
		if !exists {
			return GitLabBotUserIDsResult{Action: "none", Detail: forge.VarGitLabBotUserIDs + ": no managed bot accounts recorded"}, nil
		}
		if dryRun {
			return GitLabBotUserIDsResult{Action: "would-remove", Detail: "would remove " + forge.VarGitLabBotUserIDs + ": no managed bot accounts are recorded"}, nil
		}
		if err := client.DeleteRepoVariable(ctx, owner, repo, forge.VarGitLabBotUserIDs); err != nil && !forge.IsNotFound(err) {
			return GitLabBotUserIDsResult{}, safeAPIError("removing "+forge.VarGitLabBotUserIDs, err)
		}
		return GitLabBotUserIDsResult{Action: "remove", Detail: "Removed " + forge.VarGitLabBotUserIDs + ": no managed bot accounts are recorded"}, nil
	}
	if exists && have == want {
		return GitLabBotUserIDsResult{Action: "none", Detail: fmt.Sprintf("%s is current (%d accounts)", forge.VarGitLabBotUserIDs, len(ids))}, nil
	}
	if dryRun {
		return GitLabBotUserIDsResult{Action: "would-update", Detail: fmt.Sprintf("would write %s (%d accounts)", forge.VarGitLabBotUserIDs, len(ids))}, nil
	}
	if err := client.UpdateCIVariable(ctx, owner, repo, forge.VarGitLabBotUserIDs, want, true); err != nil {
		return GitLabBotUserIDsResult{}, safeAPIError("writing "+forge.VarGitLabBotUserIDs, err)
	}
	return GitLabBotUserIDsResult{Action: "update", Detail: fmt.Sprintf("Wrote %s (%d accounts)", forge.VarGitLabBotUserIDs, len(ids))}, nil
}
