package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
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
	kind        string // coordCandidate or coordLead: this repository's own label of that kind
	label       string // instead of kind, a label written as is, such as fs:triage:needs-human
	add         bool
	afterCommit bool // only once the issue's lastCheck is committed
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
	issues, err := p.client.SearchIssues(ctx, jql, 0, p.lastCheckKey(), p.holdsKey())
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
			log.Printf("WARNING: %s: label %q was not added by a person, so it is ignored; only a person may set force-target: (ADR 0186)", issue.Key, p.showLabel(ig.label))
			continue
		}
		log.Printf("WARNING: %s: label %q was not added by this poller's Jira account, so it is ignored; repositories that share a Jira project must use one Jira account (ADR 0186)", issue.Key, p.showLabel(ig.label))
	}
	return st
}

// isPerson reports whether u is a person: an account with an ID that
// actorKind does not take for a bot. A change with no author, such as one
// from a deleted user or a system process, is no person's.
func (p *Poller) isPerson(u jira.User) bool {
	return userID(u) != "" && p.actorKind(JiraEvent{Type: "label_changed", ChangeAuthor: u}) == "human"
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
// coordination, so a slow dispatch does not use up their time. An issue in
// failed, whose dispatch or commit failed, gets no writes: they would act
// on a cycle that did not happen, and the next cycle reads it again. A write
// that fails or runs out of time logs a WARNING and the cycle goes on: the
// labels are best effort, as the lock is (ADR 0186).
func (p *Poller) writeCoordLabels(ctx context.Context, pending, committed []pendingCheckpoint, failed map[string]bool) {
	ctx, cancelAll := context.WithTimeout(ctx, p.opts.RemoveLabelsTimeout)
	defer cancelAll()
	done := make(map[string]bool, len(committed))
	for _, pc := range committed {
		done[pc.issueKey] = true
	}
	for _, pc := range pending {
		if failed[pc.issueKey] {
			continue
		}
		added := map[string]bool{} // labels this pass added
		blocked := p.postStopComments(ctx, pc)
		for _, w := range pc.coordWrites {
			if w.afterCommit && !done[pc.issueKey] {
				continue
			}
			if w.label != "" && blocked[strings.ToLower(w.label)] {
				continue
			}
			label := w.label
			if label == "" {
				var err error
				if label, err = formatCoordLabel(w.kind, p.selfRepoID); err != nil {
					log.Printf("WARNING: %s: %v", pc.issueKey, err)
					continue
				}
			}
			verb := "removing"
			if w.add {
				verb = "adding"
			}
			// The deadline is compared too: its timer can fire a little
			// after it passes.
			if dl, _ := ctx.Deadline(); ctx.Err() != nil || !time.Now().Before(dl) {
				err := ctx.Err()
				if err == nil {
					err = context.DeadlineExceeded
				}
				log.Printf("WARNING: %s label %s on %s: no time was left (%v)", verb, label, pc.issueKey, err)
				continue
			}
			wctx, cancel := context.WithTimeout(ctx, p.opts.RemoveLabelTimeout)
			var err error
			if w.add {
				err = p.client.AddIssueLabel(wctx, pc.issueKey, label)
			} else {
				err = p.client.RemoveIssueLabel(wctx, pc.issueKey, label)
			}
			cancel()
			if err != nil {
				log.Printf("WARNING: %s label %s on %s failed: %v", verb, label, pc.issueKey, err)
			} else if w.add {
				added[label] = true
			}
		}
		for _, c := range pc.coordComments {
			// A comment goes with its label: posted only once the label is
			// on, so a failed label write does not repeat the comment.
			if c.stopLabel != "" || c.label != "" && !added[c.label] {
				continue
			}
			if ctx.Err() != nil {
				log.Printf("WARNING: commenting on %s: no time was left (%v)", pc.issueKey, ctx.Err())
				continue
			}
			wctx, cancel := context.WithTimeout(ctx, p.opts.RemoveLabelTimeout)
			_, err := p.client.CreateCommentWithProperties(wctx, pc.issueKey, c.body, c.properties)
			cancel()
			if err != nil {
				log.Printf("WARNING: commenting on %s failed: %v", pc.issueKey, err)
			}
		}
	}
}

// postStopComments posts the stop comments of pc (see stopStep) before
// their labels are written, and returns the labels not to write: those
// whose comment could not be posted, lowercase, so the stop is not recorded
// without its explanation and the next cycle makes it again. A step the shared
// account already explained, by a comment that carries the step in
// stopProperty, is not explained again.
func (p *Poller) postStopComments(ctx context.Context, pc pendingCheckpoint) map[string]bool {
	blocked := map[string]bool{}
	var comments []jira.Comment
	listed := false
	for _, c := range pc.coordComments {
		if c.stopLabel == "" {
			continue
		}
		if ctx.Err() != nil {
			log.Printf("WARNING: commenting on %s: no time was left (%v)", pc.issueKey, ctx.Err())
			blocked[strings.ToLower(c.stopLabel)] = true
			continue
		}
		if !listed {
			wctx, cancel := context.WithTimeout(ctx, p.opts.RemoveLabelTimeout)
			var err error
			comments, err = p.client.ListComments(wctx, pc.issueKey)
			cancel()
			if err != nil {
				log.Printf("WARNING: listing the comments of %s to explain a stop failed: %v; the stop is made again next cycle", pc.issueKey, err)
				blocked[strings.ToLower(c.stopLabel)] = true
				continue
			}
			listed = true
		}
		if p.stopExplained(comments, c.properties) {
			continue
		}
		wctx, cancel := context.WithTimeout(ctx, p.opts.RemoveLabelTimeout)
		_, err := p.client.CreateCommentWithProperties(wctx, pc.issueKey, c.body, c.properties)
		cancel()
		if err != nil {
			log.Printf("WARNING: commenting on %s failed: %v; %s is not added, and the stop is made again next cycle", pc.issueKey, err, c.stopLabel)
			blocked[strings.ToLower(c.stopLabel)] = true
		}
	}
	return blocked
}

// stopExplained reports whether one of comments, by the shared account,
// carries the stopProperty of properties for the same agent and step.
func (p *Poller) stopExplained(comments []jira.Comment, properties []jira.CommentProperty) bool {
	var want stopMark
	for _, prop := range properties {
		if prop.Key == stopProperty {
			_ = json.Unmarshal(prop.Value, &want)
		}
	}
	for _, c := range comments {
		if p.selfAccountID == "" || userID(c.Author) != p.selfAccountID {
			continue
		}
		for _, prop := range c.Properties {
			var got stopMark
			if prop.Key == stopProperty && json.Unmarshal(prop.Value, &got) == nil && got.Agent == want.Agent && got.Step == want.Step {
				return true
			}
		}
	}
	return false
}

// targetSet is the repositories the code of an issue goes to, and which
// source named them (ADR 0186 item 4).
type targetSet struct {
	repos  map[string]bool
	source string // "force-target:", "repository field" or "target:"; "" when none is set
	// invalid reports a repository field whose value is not a repository
	// URL: the field is set, so target: does not apply, but it names no
	// repository, so code waits until a person corrects it (fail closed).
	invalid bool
}

// resolveTargets returns the code targets of an issue: those a person named
// with force-target:, else the repository in the ADR 0176 field, else those
// the shared account named with target:. A field value that is not a
// repository URL logs a WARNING and names no target, without falling back
// to target:. Only target: labels a released lead turn wrote count
// (committedTargets). A failed read of the field is an error, so the issue
// is read again next cycle.
func (p *Poller) resolveTargets(ctx context.Context, issueKey string, st *coordState) (targetSet, error) {
	if len(st.forceTargets) > 0 {
		return targetSet{repos: keySet(st.forceTargets), source: "force-target:"}, nil
	}
	id, ok, err := p.repositoryFieldTarget(ctx, issueKey)
	switch {
	case errors.Is(err, errInvalidRepoField):
		// The value may name a private repository (ADR 0186 item 7).
		shown := err.Error()
		var rfe *repoFieldError
		if !p.selfIsPrivate && errors.As(err, &rfe) {
			shown = strings.Replace(shown, rfe.Error(), rfe.withheld(), 1)
		}
		log.Printf("WARNING: %s; code waits until a person corrects it or adds force-target: (ADR 0186)", shown)
		return targetSet{invalid: true}, nil
	case err != nil:
		return targetSet{}, err
	case ok:
		return targetSet{repos: map[string]bool{id: true}, source: "repository field"}, nil
	}
	if committed := committedTargets(st); len(committed) > 0 {
		return targetSet{repos: keySet(committed), source: "target:"}, nil
	}
	return targetSet{}, nil
}

// committedTargets returns the target: labels whose last addition a
// finished lead turn made: one the shared account added between a lead:
// label's addition and its release (ADR 0186 item 5). repo-finder's apply
// writes the whole target set under its lease and the run releases only
// after that, so a target: label written under a lease that is still
// live, or that ended without a release, is not yet part of a choice:
// nobody reads the set until its writer commits it.
func committedTargets(st *coordState) map[string]time.Time {
	out := map[string]time.Time{}
	for repo, add := range st.targets {
		if slices.ContainsFunc(st.leads, func(t leadTurn) bool {
			return released(t) && !add.Before(t.addedAt) && !add.After(t.removedAt)
		}) {
			out[repo] = add
		}
	}
	return out
}

func keySet(m map[string]time.Time) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// codeOutcome is what a cycle's code request means for this repository.
type codeOutcome int

const (
	codeNone       codeOutcome = iota // no code request among the records
	codeWaiting                       // an invalid repository field: a person must correct it
	codeUntargeted                    // no code target yet: repo-finder chooses one
	codeElsewhere                     // targets are set and this repository is not one
	codeHere                          // this repository is a code target
)

// gateCodeRecords keeps a code record only when this repository is a code
// target of the issue (ADR 0186 item 4). Other agents' records pass. It
// returns the records kept, what the code request means for this
// repository and the time of the earliest code request a label addition
// made, which is the one a hold can replay (zero when there is none).
func (p *Poller) gateCodeRecords(ctx context.Context, issueKey string, st *coordState, records []issueRecord) ([]issueRecord, codeOutcome, time.Time, error) {
	if !slices.ContainsFunc(records, isCodeRecord) {
		return records, codeNone, time.Time{}, nil
	}
	var requestAt time.Time
	if r := firstLabelAddedCode(records); r != nil {
		requestAt = r.at
	}
	targets, err := p.resolveTargets(ctx, issueKey, st)
	switch {
	case err != nil:
		return nil, codeNone, time.Time{}, err
	case targets.invalid:
		warnUnholdable(issueKey, requestAt)
		return withoutAgent(records, agentCode), codeWaiting, requestAt, nil
	case targets.source == "":
		log.Printf("%s: a code request waits for a target; code runs only in repositories named by force-target:, the repository field or target: (ADR 0186)", issueKey)
		warnUnholdable(issueKey, requestAt)
		return withoutAgent(records, agentCode), codeUntargeted, requestAt, nil
	case !targets.repos[p.selfRepoID]:
		log.Printf("%s: this repository is not a code target (targets from %s), so the code request starts nothing here", issueKey, targets.source)
		return withoutAgent(records, agentCode), codeElsewhere, requestAt, nil
	}
	return records, codeHere, requestAt, nil
}

func isCodeRecord(r issueRecord) bool { return r.record.Agent == agentCode }

// firstLabelAddedCode returns the earliest code record a label addition
// made, or nil.
func firstLabelAddedCode(records []issueRecord) *issueRecord {
	var first *issueRecord
	for i, r := range records {
		if isCodeRecord(r) && r.eventType == "label_changed" && r.labelAction == "added" && (first == nil || r.at.Before(first.at)) {
			first = &records[i]
		}
	}
	return first
}

// labelAddedCode returns copies of the code records label additions made,
// oldest first.
func labelAddedCode(records []issueRecord) []issueRecord {
	var out []issueRecord
	for _, r := range records {
		if isCodeRecord(r) && r.eventType == "label_changed" && r.labelAction == "added" {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b issueRecord) int { return a.at.Compare(b.at) })
	return out
}

// warnUnholdable logs a WARNING when a code request that waits for a target
// cannot be held: only a label addition stays in the changelog to be read
// again, not, for example, the opened event of an issue created with the
// request label.
func warnUnholdable(issueKey string, requestAt time.Time) {
	if requestAt.IsZero() {
		log.Printf("WARNING: %s: a code request that did not come from adding a label cannot wait for a target, so it is dropped; add the request label again once a target is set (ADR 0186)", issueKey)
	}
}

// heldCodeDropped reports whether the record cap dropped every code record
// that gating kept.
func heldCodeDropped(gated []issueRecord, kept []DispatchRecord) bool {
	return slices.ContainsFunc(gated, isCodeRecord) && !slices.ContainsFunc(kept, func(r DispatchRecord) bool { return r.Agent == agentCode })
}

// planCandidate queues the write of this repository's candidate: label
// (ADR 0186 item 2). The label is needed while this repository has a step
// open for the issue, which is while it holds a request or an open
// repo-finder step. A step that needs
// it registers the repository; once nothing needs it, the repository
// removes it: after the commit when it dispatches code as a target, so a
// failed commit keeps the label for the replay, and otherwise right away.
// The hold of a step that stops this cycle registers nothing; a code
// request that a stopped repo-finder step served stays held, and keeps the
// repository registered, until a target is set or it expires.
func (p *Poller) planCandidate(pc *pendingCheckpoint, st *coordState, code codeOutcome) {
	_, registered := st.candidateAt(p.selfRepoID)
	holds := pc.holds
	if len(pc.stopping) > 0 && !registered {
		holds = maps.Clone(pc.holds)
		maps.DeleteFunc(holds, func(key string, _ time.Time) bool { return pc.stopping[key] })
	}
	_, finder := holds[agentRepoFinder]
	needed := finder || !holds.earliest().IsZero()
	switch {
	case needed && !registered:
		// A present candidate: label that another account added last is
		// removed first: adding a label the issue has changes nothing, and
		// the shared account must be its last author.
		own, err := formatCoordLabel(coordCandidate, p.selfRepoID)
		if err == nil && slices.ContainsFunc(st.ignored, func(l ignoredLabel) bool { return strings.EqualFold(l.label, own) }) {
			pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordCandidate})
		}
		pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordCandidate, add: true})
	case needed || !registered:
	case code == codeHere:
		pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordCandidate, afterCommit: true})
	default:
		pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordCandidate})
	}
}

// withoutAgent returns records without those of agent.
func withoutAgent(records []issueRecord, agent string) []issueRecord {
	var kept []issueRecord
	for _, r := range records {
		if r.record.Agent != agent {
			kept = append(kept, r)
		}
	}
	return kept
}
