package jirapoll

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// Visibility is who can see a repository (ADR 0186 item 7).
type Visibility int

const (
	// VisibilityUnknown is a visibility that could not be read. Another
	// repository of unknown visibility counts as private, so its name is
	// withheld; this repository of unknown visibility counts as public, so
	// it withholds other names and never leads a step that reads private
	// code.
	VisibilityUnknown Visibility = iota
	VisibilityPublic
	VisibilityPrivate // readable only by those the forge grants access; not GitLab internal
)

// VisibilityFunc reports the visibility of the repository with a
// coordination identity (<host>/<path>).
type VisibilityFunc func(ctx context.Context, repoID string) (Visibility, error)

// agentRepoFinder is the agent that sets the code targets of a shared
// issue, led like triage (ADR 0186 item 6).
const agentRepoFinder = "repo-finder"

// visibilityTimeout bounds one visibility read; it comes out of the
// cycle's reading budget.
const visibilityTimeout = 5 * time.Second

// visibilityOf returns the visibility of repoID, read once per cycle.
// Without Options.RepoVisibility, or when the read fails, it is unknown.
func (p *Poller) visibilityOf(ctx context.Context, repoID string) Visibility {
	if v, ok := p.visibility[repoID]; ok {
		return v
	}
	v := VisibilityUnknown
	if p.opts.RepoVisibility != nil {
		vctx, cancel := context.WithTimeout(ctx, visibilityTimeout)
		got, err := p.opts.RepoVisibility(vctx, repoID)
		cancel()
		switch {
		case err != nil && repoID == p.selfRepoID:
			log.Printf("WARNING: the visibility of %s could not be read (%v), so it counts as public: it withholds other repositories' names and leads no step that reads private code (ADR 0186)", repoID, err)
		case err != nil:
			log.Printf("WARNING: the visibility of another repository could not be read, so it counts as private (ADR 0186)")
		default:
			v = got
		}
	}
	if p.visibility == nil {
		p.visibility = map[string]Visibility{}
	}
	p.visibility[repoID] = v
	return v
}

// otherRepoValue returns the value of a coordination label lowercased and
// without edge slashes, and whether it may name a repository other than
// this one: it holds a slash, as every <host>/<path> and <owner>/<repo>
// does, valid or not. A value such as prod or 2 names none.
func (p *Poller) otherRepoValue(label string) (string, bool) {
	_, rest, ok := coordKindOf(label)
	if !ok {
		return "", false
	}
	v := strings.Trim(strings.ToLower(strings.TrimSpace(rest)), "/")
	return v, strings.Contains(v, "/") && v != p.selfRepoID
}

// showLabel returns label as a log line of a repository not known to be
// private may show it: a coordination label that may name another
// repository loses its value.
func (p *Poller) showLabel(label string) string {
	if _, other := p.otherRepoValue(label); !other || p.selfIsPrivate {
		return label
	}
	kind, _, _ := coordKindOf(label)
	return kind + ":<withheld>"
}

// privateNames returns, for a repository that is not known to be private,
// the names of the other repositories in coordination labels that are not
// known to be public, lowercased: each value, and its path without the
// host when that path still holds a slash. A malformed value counts too,
// since a person may have meant a private repository. A private repository
// needs none withheld.
func (p *Poller) privateNames(ctx context.Context, labels []string) []string {
	if p.selfIsPrivate {
		return nil
	}
	var names []string
	for _, label := range labels {
		v, other := p.otherRepoValue(label)
		if !other || (validRepoID(v) && p.visibilityOf(ctx, v) == VisibilityPublic) {
			continue
		}
		names = append(names, v)
		if _, path, ok := strings.Cut(v, "/"); ok && strings.Contains(path, "/") {
			names = append(names, path)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// changelogLabels returns every label the issue's changelog shows it had,
// so that a coordination label removed since still withholds its name.
func changelogLabels(changelog []jira.ChangelogEntry) []string {
	var labels []string
	for _, e := range changelog {
		for _, item := range e.Items {
			if item.Field == "labels" {
				labels = append(labels, strings.Fields(item.FromString)...)
				labels = append(labels, strings.Fields(item.ToString)...)
			}
		}
	}
	return labels
}

// namesAny reports whether s names any of names, compared without regard
// to case.
func namesAny(s string, names []string) bool {
	s = strings.ToLower(s)
	return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(s, n) })
}

// withoutPrivateNames keeps the names in names out of what events dispatch
// (ADR 0186 item 7): labels that name one leave each event's labels, and a
// label change that names one produces no event. Comments never reach
// dispatch on Jira, so no other text carries a name.
func withoutPrivateNames(issueKey string, events []JiraEvent, names []string) []JiraEvent {
	if len(names) == 0 {
		return events
	}
	out := make([]JiraEvent, 0, len(events))
	dropped := 0
	for _, e := range events {
		if e.Type == "label_changed" && namesAny(e.ChangedLabel, names) {
			dropped++
			continue
		}
		e.Labels = slices.DeleteFunc(slices.Clone(e.Labels), func(l string) bool { return namesAny(l, names) })
		out = append(out, e)
	}
	if dropped > 0 {
		log.Printf("WARNING: %s: %d change(s) of a label that names another repository start nothing here, because this repository may be public (ADR 0186)", issueKey, dropped)
	}
	return out
}

// mayLead reports whether this repository may take the lead of agent's
// step, whose registration closes at regClose (ADR 0186 item 7). Any
// registered candidate may lead triage. repo-finder reads every candidate's
// code, so when any candidate that registered in time is not known to be
// public, only a repository known to be private may lead it; and a
// repository that registered after registration closed cannot join a step
// already started.
func (p *Poller) mayLead(ctx context.Context, agent string, st *coordState, regClose time.Time) bool {
	if agent != agentRepoFinder {
		return true
	}
	at, ok := st.candidateAt(p.selfRepoID)
	if !ok || at.After(regClose) {
		return false
	}
	if p.selfIsPrivate {
		return true
	}
	for repo, at := range st.candidates {
		if repo != p.selfRepoID && !at.After(regClose) && p.visibilityOf(ctx, repo) != VisibilityPublic {
			return false
		}
	}
	return true
}
