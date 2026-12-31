package jirapoll

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// Agents whose requests start the coordination of a shared issue
// (ADR 0186): triage and repo-finder run in one lead repository, and code
// runs in each target repository.
const (
	agentTriage = "triage"
	agentCode   = "code"
)

// coordWrite is one coordination label the poller adds to or removes from
// an issue after the commit, for this repository.
type coordWrite struct {
	kind string // coordCandidate, coordLead, ...
	add  bool
}

// searchOwnCandidates returns the issues of the project set that carry this
// repository's candidate: label, with no updated restriction (ADR 0186
// item 2), and marks them so filterActive reads them every cycle. A search
// cut short by the client's pagination cap returns what it read, with a
// WARNING.
func (p *Poller) searchOwnCandidates(ctx context.Context) ([]jira.Issue, error) {
	label, err := formatCoordLabel(coordCandidate, p.selfRepoID)
	if err != nil {
		return nil, fmt.Errorf("shared_jira: %w", err)
	}
	jql := config.ScopeJQLToProjects(p.opts.JiraProjects, fmt.Sprintf("labels = %q", label)) + " ORDER BY updated ASC"
	issues, err := p.client.SearchIssues(ctx, jql, 0, p.lastCheckKey())
	if errors.Is(err, jira.ErrSearchTruncated) {
		log.Printf("WARNING: the search for issues labelled %s stopped after %d issues with more remaining; the open steps beyond them were not examined this cycle", label, len(issues))
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("search issues labelled %s: %w", label, err)
	}
	p.candidateKeys = make(map[string]bool, len(issues))
	for _, issue := range issues {
		p.candidateKeys[issue.Key] = true
	}
	return issues, nil
}

// coordStateOf derives the coordination state of issue from its whole
// changelog and logs a WARNING for each coordination label on it that
// counts for nothing because of its author, when that label was added
// after lastCheck: repositories that share a project must use one Jira
// account, and only a person may name a force-target:. Account IDs are not
// printed.
func (p *Poller) coordStateOf(issue jira.Issue, changelog []jira.ChangelogEntry, lastCheck time.Time) coordState {
	created, _ := parseJiraTimestamp(issue.Fields.Created)
	st := deriveCoordState(coordInput{
		changelog: changelog,
		created:   created,
		creator:   issue.Fields.Creator,
		current:   issue.Fields.Labels,
		selfID:    p.selfAccountID,
		isPerson:  p.isPerson,
	})
	for _, ig := range st.ignored {
		if !ig.at.After(lastCheck) {
			continue
		}
		if ig.kind == coordForceTarget {
			log.Printf("WARNING: %s: label %q was not added by a person, so it is ignored; only a person may set force-target: (ADR 0186)", issue.Key, ig.label)
			continue
		}
		log.Printf("WARNING: %s: label %q was not added by this poller's Jira account, so it is ignored; repositories that share a Jira project must use one Jira account (ADR 0186)", issue.Key, ig.label)
	}
	return st
}

// isPerson reports whether u is a person: an account with an ID that
// actorKind does not take for a bot. A change with no author, such as one
// from a deleted user or a system process, is no person's.
func (p *Poller) isPerson(u jira.User) bool {
	return userID(u) != "" && p.actorKind(JiraEvent{Type: "label_changed", ChangeAuthor: u}) == "human"
}

// hasRequest reports whether records include a request for triage or code,
// the agents whose requests register candidates (ADR 0186 item 2).
func hasRequest(records []issueRecord) bool {
	for _, r := range records {
		if r.record.Agent == agentTriage || r.record.Agent == agentCode {
			return true
		}
	}
	return false
}

// registerCandidate adds this repository's candidate: label to the issue of
// pc, if pc plans it, before the issue's records are sent or its checkpoint
// is saved (ADR 0186 item 2). The search for open steps finds an issue only
// by that label, so an issue whose request was taken without it could leave
// a step that no later cycle finds. The writes it makes, up to the last
// candidate: addition, are taken out of pc's writes, so they are not made
// again after the commit. Each write gets RemoveLabelTimeout.
func (p *Poller) registerCandidate(ctx context.Context, pc *pendingCheckpoint) error {
	upTo := 0
	for i, w := range pc.coordWrites {
		if w.kind == coordCandidate && w.add {
			upTo = i + 1
		}
	}
	if upTo == 0 {
		return nil
	}
	var rest []coordWrite
	for _, w := range pc.coordWrites[:upTo] {
		if w.kind != coordCandidate {
			rest = append(rest, w)
			continue
		}
		label, err := formatCoordLabel(w.kind, p.selfRepoID)
		if err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(ctx, p.opts.RemoveLabelTimeout)
		if w.add {
			err = p.client.AddIssueLabel(wctx, pc.issueKey, label)
		} else {
			err = p.client.RemoveIssueLabel(wctx, pc.issueKey, label)
		}
		cancel()
		if err != nil {
			return fmt.Errorf("registering as a candidate with label %s failed: %w", label, err)
		}
	}
	pc.coordWrites = append(rest, pc.coordWrites[upTo:]...)
	return nil
}

// writeCoordLabels applies the coordination label writes of the issues the
// cycle took, after the checkpoint commit. Each write gets
// RemoveLabelTimeout and all of them share RemoveLabelsTimeout, counted
// from the call: unlike refused labels, these writes are part of the
// coordination, so a slow dispatch does not use up their time. A write
// that fails or runs out of time logs a WARNING and the cycle goes on: the
// labels are best effort, as the lock is (ADR 0186).
func (p *Poller) writeCoordLabels(ctx context.Context, pending []pendingCheckpoint) {
	ctx, cancelAll := context.WithTimeout(ctx, p.opts.RemoveLabelsTimeout)
	defer cancelAll()
	for _, pc := range pending {
		for _, w := range pc.coordWrites {
			label, err := formatCoordLabel(w.kind, p.selfRepoID)
			if err != nil {
				log.Printf("WARNING: %s: %v", pc.issueKey, err)
				continue
			}
			verb := "removing"
			if w.add {
				verb = "adding"
			}
			if err := ctx.Err(); err != nil {
				log.Printf("WARNING: %s label %s on %s: no time was left (%v)", verb, label, pc.issueKey, err)
				continue
			}
			wctx, cancel := context.WithTimeout(ctx, p.opts.RemoveLabelTimeout)
			if w.add {
				err = p.client.AddIssueLabel(wctx, pc.issueKey, label)
			} else {
				err = p.client.RemoveIssueLabel(wctx, pc.issueKey, label)
			}
			cancel()
			if err != nil {
				log.Printf("WARNING: %s label %s on %s failed: %v", verb, label, pc.issueKey, err)
			}
		}
	}
}
