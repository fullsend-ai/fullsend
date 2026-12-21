package jirapoll

import (
	"context"
	"fmt"
	"log"
	"slices"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// roleSource says where an event's actor.role comes from.
type roleSource int

const (
	// roleFromProjectRoles resolves the actor through the Jira project
	// role roster (GET /project/{key}/role), which Jira Cloud only serves
	// to accounts with the Administer Projects permission.
	roleFromProjectRoles roleSource = iota
	// roleFromLists resolves the actor against the jira authorization
	// provider's write and triage lists.
	roleFromLists
	// roleNotResolved leaves the role unresolved. It applies to every
	// comment: a comment, typed command or not, starts no agent on Jira
	// (ADR 0096), so it needs no role. To other events it applies only
	// when a jira provider entry is present (and does not select labels:
	// project_roles with no lists, which resolves every other event
	// through the roster): to label-added events under the
	// jira_editors rule, which the dispatch gate authorizes by Jira's Edit
	// Issues permission, not by actor.role; and, when the entry sets no
	// lists, to every event that is not a label addition, so that none
	// requires the admin-only project role roster. With no jira entry the
	// roster resolves every event but a comment.
	roleNotResolved
)

// unresolvedRole is the actor.role of an actor the jira lists do not name
// and of an event whose role is not resolved (roleNotResolved). It is below
// every dispatch threshold.
const unresolvedRole = "none"

// roleSourceFor picks the role source for event per the jira
// authorization provider:
//
//   - a comment is not resolved, whatever the provider says;
//   - with no jira entry (Authorization.Configured false), every other
//     event uses the project role roster;
//   - with labels: project_roles and no lists, every other event uses the
//     project role roster, exactly as with no jira entry (the explicit
//     way to keep that behaviour);
//   - otherwise a label-added event follows the labels: rule (jira_editors: not
//     resolved; allowlist: the lists; project_roles: the roster);
//   - any other event uses the lists when any are configured;
//   - otherwise the event is not resolved.
//
// Only roleFromProjectRoles events make the poller load the roster, and
// only they and roleFromLists events can make it look up an actor's
// groups, so a comment makes neither call, and a setup whose jira entry
// does not select labels: project_roles never calls GET /project/{key}/role.
func (p *Poller) roleSourceFor(event JiraEvent) roleSource {
	if event.Type == "comment_added" {
		return roleNotResolved
	}
	if !p.opts.Authorization.Configured {
		return roleFromProjectRoles
	}
	auth := p.opts.Authorization
	if auth.labelMode() == LabelsProjectRoles && !auth.HasLists() {
		return roleFromProjectRoles
	}
	if event.Type == "label_changed" && event.LabelAction == "added" {
		switch auth.labelMode() {
		case LabelsAllowlist:
			return roleFromLists
		case LabelsProjectRoles:
			return roleFromProjectRoles
		default:
			return roleNotResolved
		}
	}
	if auth.HasLists() {
		return roleFromLists
	}
	return roleNotResolved
}

// roleLoadError marks a failure to load a project role roster. Run fails
// the whole cycle on it, without committing any checkpoint, instead of
// failing only the issue being processed.
type roleLoadError struct {
	project string
	err     error
}

func (e *roleLoadError) Error() string { return e.err.Error() }
func (e *roleLoadError) Unwrap() error { return e.err }

// ensureRoleStructure returns project's role roster, loading it once per
// cycle the first time an event of that project needs it. It returns nil,
// and loads nothing, for a project outside Options.JiraProjects: the
// search is scoped to the set, so such an issue (for example one moved
// between projects) gets no project role and resolveRole fails it closed
// to "external". A load failure is returned as a *roleLoadError: with no
// roster every actor would resolve to "external", write-gated events would
// route to nothing, and the checkpoint would still advance past them,
// permanently dropping real events over a transient roles-API error.
func (p *Poller) ensureRoleStructure(ctx context.Context, project string) (*projectRoster, error) {
	if roster, ok := p.rosters[project]; ok {
		return roster, nil
	}
	if !slices.Contains(p.opts.JiraProjects, project) {
		return nil, nil
	}
	roster, err := p.loadRoleStructure(ctx, project)
	if err != nil {
		return nil, &roleLoadError{project: project, err: err}
	}
	if p.rosters == nil {
		p.rosters = make(map[string]*projectRoster)
	}
	p.rosters[project] = roster
	return roster, nil
}

// resolveEventRoles fetches what toNormalizedEvent needs to resolve each
// event's actor.role: the role roster of the event's issue project, only
// when some event of that project uses it, and the group memberships of
// actors that the jira lists or the roster's role-assigned groups may
// match. Group memberships are cached per actor for the cycle.
//
// Any group lookup failure, partial or total, fails this issue so it is
// retried next cycle, rather than dispatching a role downgraded by the
// missing membership.
func (p *Poller) resolveEventRoles(ctx context.Context, events []JiraEvent) error {
	var listActors, rosterProjects []string
	roleActors := make(map[string][]string) // issue project → actors resolved through its roster
	for _, event := range events {
		// An event that fails validation is skipped after this, so it must
		// not make the cycle depend on the roster or group lookups. Ask
		// Validate itself: toNormalizedEvent reads only what is already
		// loaded, and before roles resolve actor.role is external or none,
		// never empty, so the verdict here is the one processIssue gets.
		if ne := p.toNormalizedEvent(event); ne.Validate() != nil {
			continue
		}
		aid := actorID(event)
		switch p.roleSourceFor(event) {
		case roleFromLists:
			// A bot's role comes from the account entries alone (see
			// listRole), so it needs no group lookup.
			if p.actorKind(event) != "bot" && p.listsNeedGroups(aid) && !slices.Contains(listActors, aid) {
				listActors = append(listActors, aid)
			}
		case roleFromProjectRoles:
			project := issueProjectKey(event.IssueKey)
			if _, ok := roleActors[project]; !ok {
				rosterProjects = append(rosterProjects, project)
			}
			if !slices.Contains(roleActors[project], aid) {
				roleActors[project] = append(roleActors[project], aid)
			}
		}
	}

	if err := p.lookupUserGroups(ctx, listActors); err != nil {
		return fmt.Errorf("resolve jira list groups: %w", err)
	}

	for _, project := range rosterProjects {
		roster, err := p.ensureRoleStructure(ctx, project)
		if err != nil {
			return err
		}
		if roster == nil || len(roster.groups) == 0 {
			continue
		}
		// Check groups for actors below the highest possible priority
		// (Administrators). A direct role assignment doesn't rule out also
		// belonging to a higher-priority group, so every such actor is
		// checked, not just ones with no role yet. groupsChecked skips
		// actors already resolved via this project's groups this cycle.
		var candidates []string
		for _, aid := range roleActors[project] {
			if !roster.groupsChecked[aid] && jira.RolePriority(roster.membership[aid]) < maxRolePriority {
				candidates = append(candidates, aid)
			}
		}
		if err := p.resolveActorRoles(ctx, roster, candidates); err != nil {
			return err
		}
	}
	return nil
}

// listsNeedGroups reports whether resolving aid against the jira lists
// needs the actor's group memberships: some list names a group that could
// raise the role the account entries alone give. resolveEventRoles does not
// ask it for a bot, whose role comes from the account entries alone.
func (p *Poller) listsNeedGroups(aid string) bool {
	auth := p.opts.Authorization
	if slices.Contains(auth.Write.Accounts, aid) {
		return false
	}
	if len(auth.Write.Groups) > 0 {
		return true
	}
	return len(auth.Triage.Groups) > 0 && !slices.Contains(auth.Triage.Accounts, aid)
}

// lookupUserGroups fetches and caches the group memberships of each actor
// not already cached this cycle.
func (p *Poller) lookupUserGroups(ctx context.Context, actorIDs []string) error {
	var lastErr error
	var errorCount int
	for _, aid := range actorIDs {
		if _, err := p.userGroupsFor(ctx, aid); err != nil {
			log.Printf("WARNING: getting groups for actor %s: %v", aid, err)
			lastErr = err
			errorCount++
		}
	}
	if errorCount > 0 {
		return fmt.Errorf("%d of %d actor group lookups failed: %w", errorCount, len(actorIDs), lastErr)
	}
	return nil
}

// userGroupsFor returns aid's group memberships, calling GetUserGroups
// (GET /user/groups, which needs only the Browse users and groups global
// permission) at most once per actor per cycle.
func (p *Poller) userGroupsFor(ctx context.Context, aid string) ([]jira.UserGroupInfo, error) {
	if groups, ok := p.userGroups[aid]; ok {
		return groups, nil
	}
	groups, err := p.client.GetUserGroups(ctx, aid)
	if err != nil {
		return nil, err
	}
	if p.userGroups == nil {
		p.userGroups = make(map[string][]jira.UserGroupInfo)
	}
	p.userGroups[aid] = groups
	return groups, nil
}

// listRole resolves event's actor against the jira lists: write if a write
// entry names the account or one of its groups, else triage if a triage
// entry does, else unresolvedRole (denied by every threshold). Group
// membership comes from the cycle cache filled by resolveEventRoles; an
// actor with no cached groups matches no group entry (fail closed). A bot
// matches account entries alone, even when the cache holds its groups: a
// group entry gives no bot a role, the poller's own account included.
func (p *Poller) listRole(event JiraEvent) string {
	auth := p.opts.Authorization
	aid := actorID(event)
	var groups []jira.UserGroupInfo
	if p.actorKind(event) != "bot" {
		groups = p.userGroups[aid]
	}
	if listMatches(auth.Write, aid, groups) {
		return "write"
	}
	if listMatches(auth.Triage, aid, groups) {
		return "triage"
	}
	return unresolvedRole
}

// listMatches reports whether list names aid directly or names one of
// groups by name or group ID.
func listMatches(list ActorList, aid string, groups []jira.UserGroupInfo) bool {
	if slices.Contains(list.Accounts, aid) {
		return true
	}
	for _, g := range groups {
		if (g.Name != "" && slices.Contains(list.Groups, g.Name)) ||
			(g.GroupID != "" && slices.Contains(list.Groups, g.GroupID)) {
			return true
		}
	}
	return false
}
