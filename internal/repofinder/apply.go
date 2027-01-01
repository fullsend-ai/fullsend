package repofinder

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
)

// Agent is the name of the repo-finder agent.
const Agent = "repo-finder"

// maxReasonRunes bounds the agent's reason quoted in the issue comment.
const maxReasonRunes = 4000

// Result is the agent's output: the targets it chose among the readable
// candidates, and why.
type Result struct {
	Targets []string `json:"targets"`
	Reason  string   `json:"reason"`
}

// ReadResult reads and parses the agent's result file.
func ReadResult(path string) (Result, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Result{}, fmt.Errorf("reading result: %w", err)
	}
	var r Result
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Result{}, fmt.Errorf("parsing result: %w", err)
	}
	return r, nil
}

// JiraWriter is the Jira access Apply needs, with the shared Jira account.
type JiraWriter interface {
	GetIssue(ctx context.Context, issueIDOrKey string) (*jira.Issue, error)
	AddIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	RemoveIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	CreateCommentWithProperties(ctx context.Context, issueIDOrKey, body string, properties []jira.CommentProperty) (*jira.Comment, error)
}

// Outcome is what Apply did.
type Outcome struct {
	Targets  []string // the target: labels it added, by repository
	Rejected []string // chosen targets that were not readable candidates
	Stopped  bool     // no target: it stopped the step for a person
}

// Apply writes the agent's choice to the issue (ADR 0186 items 3, 5, 6 and
// 7): it makes the issue's target: labels exactly the chosen targets that
// are readable candidates in the manifest, then posts a comment that names
// only public repositories. A target: label that is not chosen is removed,
// and each chosen one is removed and added again, so every target counts
// from this lead turn: targets count only once the turn that wrote them is
// released, so a turn that fails part way leaves nothing that counts. With
// no such target it stops the step: a comment first, then
// fs:repo-finder:needs-human, so a person can set force-target:.
func Apply(ctx context.Context, c JiraWriter, m Manifest, r Result) (Outcome, error) {
	readable := map[string]bool{}
	for _, cand := range m.Candidates {
		if cand.Readable {
			readable[cand.ID] = true
		}
	}
	var out Outcome
	for _, id := range r.Targets {
		id = strings.ToLower(strings.TrimSpace(id))
		switch {
		case !readable[id]:
			if !slices.Contains(out.Rejected, id) {
				out.Rejected = append(out.Rejected, id)
			}
		case !slices.Contains(out.Targets, id):
			out.Targets = append(out.Targets, id)
		}
	}
	slices.Sort(out.Targets)

	if len(out.Targets) == 0 {
		out.Stopped = true
		return out, stop(ctx, c, m, r)
	}
	chosen := map[string]bool{}
	for _, id := range out.Targets {
		label, err := jirapoll.TargetLabel(id)
		if err != nil {
			return out, err
		}
		chosen[strings.ToLower(label)] = true
	}
	issue, err := c.GetIssue(ctx, m.Issue)
	if err != nil {
		return out, fmt.Errorf("get issue %s: %w", m.Issue, err)
	}
	if issue == nil {
		return out, fmt.Errorf("get issue %s: no issue returned", m.Issue)
	}
	for _, l := range issue.Fields.Labels {
		if strings.HasPrefix(strings.ToLower(l), "target:") && !chosen[strings.ToLower(l)] {
			if err := c.RemoveIssueLabel(ctx, m.Issue, l); err != nil {
				return out, fmt.Errorf("removing %s: %w", l, err)
			}
		}
	}
	for _, id := range out.Targets {
		label, _ := jirapoll.TargetLabel(id)
		if err := c.RemoveIssueLabel(ctx, m.Issue, label); err != nil {
			return out, fmt.Errorf("removing %s: %w", label, err)
		}
		if err := c.AddIssueLabel(ctx, m.Issue, label); err != nil {
			return out, fmt.Errorf("adding %s: %w", label, err)
		}
	}
	body := fmt.Sprintf("Fullsend repo-finder set the code target%s: %s.%s%s",
		plural(len(out.Targets)), describe(m, out.Targets), unreadableNote(m), reasonNote(m, r.Reason))
	return out, comment(ctx, c, m, body, "targets")
}

// Verify re-checks a manifest read back from the workspace against what may
// have changed on Jira and the forge since the snapshot: a candidate the
// step no longer lists is dropped, and a candidate stays public only when
// vis still reports it public. Readable is the snapshot's own record and is
// not checked again: the sandbox receives only copies of the workspace
// files (host_files), so the agent cannot change the host's manifest.
func Verify(ctx context.Context, m Manifest, candidates []string, vis func(context.Context, string) jirapoll.Visibility) Manifest {
	// A candidate that was not public in the snapshot keeps the reason
	// unquoted even after it leaves the step.
	out := Manifest{Issue: m.Issue, Turn: m.Turn, SawPrivate: m.SawPrivate || slices.ContainsFunc(m.Candidates, func(c Candidate) bool { return !c.Public })}
	for _, c := range m.Candidates {
		if !slices.Contains(candidates, c.ID) || slices.ContainsFunc(out.Candidates, func(o Candidate) bool { return o.ID == c.ID }) {
			continue
		}
		c.Public = c.Public && vis != nil && vis(ctx, c.ID) == jirapoll.VisibilityPublic
		out.SawPrivate = out.SawPrivate || !c.Public
		out.Candidates = append(out.Candidates, c)
	}
	return out
}

// stop stops the step for a person: a comment that says why, with the
// step's turn, and then fs:repo-finder:needs-human, removed first when it
// is on the issue from an earlier step so the stop is recorded for this
// one (ADR 0186 item 3).
func stop(ctx context.Context, c JiraWriter, m Manifest, r Result) error {
	label := jirapoll.NeedsHumanLabel(Agent)
	issue, err := c.GetIssue(ctx, m.Issue)
	if err != nil {
		return fmt.Errorf("get issue %s: %w", m.Issue, err)
	}
	if issue == nil {
		return fmt.Errorf("get issue %s: no issue returned", m.Issue)
	}
	body := "Fullsend repo-finder found no candidate repository whose code supports this issue, so the code request waits for a person: add force-target:<host>/<path> naming the repository to change, then ask for code again." +
		unreadableNote(m) + reasonNote(m, r.Reason)
	if err := comment(ctx, c, m, body, "stopped"); err != nil {
		return err
	}
	for _, l := range issue.Fields.Labels {
		if strings.EqualFold(l, label) {
			if err := c.RemoveIssueLabel(ctx, m.Issue, l); err != nil {
				return fmt.Errorf("removing %s: %w", l, err)
			}
		}
	}
	if err := c.AddIssueLabel(ctx, m.Issue, label); err != nil {
		return fmt.Errorf("adding %s: %w", label, err)
	}
	return nil
}

// comment posts body with a property that marks it as repo-finder's, with
// the step it was posted for.
func comment(ctx context.Context, c JiraWriter, m Manifest, body, outcome string) error {
	mark := map[string]string{"agent": Agent, "outcome": outcome}
	if !m.Turn.Request.IsZero() {
		mark["step"] = m.Turn.Request.UTC().Format(time.RFC3339Nano)
	}
	value, err := json.Marshal(mark)
	if err != nil {
		return err
	}
	if _, err := c.CreateCommentWithProperties(ctx, m.Issue, body, []jira.CommentProperty{{Key: "fullsend.repo-finder", Value: value}}); err != nil {
		return fmt.Errorf("commenting on %s: %w", m.Issue, err)
	}
	return nil
}

// describe names the public repositories among ids and counts the rest.
func describe(m Manifest, ids []string) string {
	var named []string
	hidden := 0
	for _, id := range ids {
		if isPublic(m, id) {
			named = append(named, id)
		} else {
			hidden++
		}
	}
	if hidden > 0 {
		named = append(named, fmt.Sprintf("%d private repositor%s", hidden, map[bool]string{true: "y", false: "ies"}[hidden == 1]))
	}
	return strings.Join(named, ", ")
}

// unreadableNote names the candidates that could not be read, within the
// same rule.
func unreadableNote(m Manifest) string {
	var ids []string
	for _, c := range m.Candidates {
		if !c.Readable {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	return fmt.Sprintf(" Candidates that could not be read, and so were never targets: %s.", describe(m, ids))
}

// reasonNote quotes the agent's reason only when every candidate is known
// to be public, and was when the snapshot was taken. The reason is free text, so no scrubbing can be sure it
// names no private repository, even in part (ADR 0186 item 7).
func reasonNote(m Manifest, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	if m.SawPrivate || slices.ContainsFunc(m.Candidates, func(c Candidate) bool { return !c.Public }) {
		return "\n\nThe agent's reason is not quoted, because not every candidate is known to be public."
	}
	if r := []rune(reason); len(r) > maxReasonRunes {
		reason = string(r[:maxReasonRunes]) + "…"
	}
	return "\n\nReason given by the agent:\n\n" + quote(reason)
}

// quote renders s as a Markdown block quote.
func quote(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
}

func isPublic(m Manifest, id string) bool {
	return slices.ContainsFunc(m.Candidates, func(c Candidate) bool { return c.ID == id && c.Public })
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
