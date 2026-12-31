package jirapoll

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// coordInput is what deriveCoordState reads: an issue's complete
// changelog, its creation, its current labels, and how to tell the
// poller's own Jira account and people apart (ADR 0186 item 1).
type coordInput struct {
	changelog []jira.ChangelogEntry
	created   time.Time // when the issue was created; labels it was created with count from then
	creator   jira.User // who created the issue (never the editable reporter); the author of the labels it was created with (ADR 0182)
	current   []string  // the issue's labels now
	selfID    string    // the shared fullsend account: the only valid author of candidate:, lead:, retry: and target:
	isPerson  func(jira.User) bool
}

// coordState is the coordination state of one issue: which coordination
// labels are on it with a valid author, every turn a repository held the
// lead, and the labels that are on it but carry no meaning.
type coordState struct {
	candidates   map[string]time.Time   // repository identity → when its present candidate: label was last added by the shared account
	targets      map[string]time.Time   // repository identity → when its present target: label was last added by the shared account
	forceTargets map[string]time.Time   // repository identity → when its present force-target: label was last added by a person
	leads        []leadTurn             // every lead: addition by the shared account, oldest first
	retries      map[string]time.Time   // value → when its present retry: label was last added by the shared account
	needsHuman   map[string][]time.Time // agent → every addition of fs:<agent>:needs-human, by anyone, oldest first, whether or not it is still on
	ignored      []ignoredLabel         // present coordination labels whose last addition had the wrong author
}

// leadTurn is one addition of a lead: label by the shared account and what
// became of it.
type leadTurn struct {
	repo          string
	addedAt       time.Time
	removedAt     time.Time // zero while the label is still on the issue
	removedBySelf bool      // the shared account removed it: a release, or a cleanup after the lease
}

// ignoredLabel is a coordination label on the issue that counts for nothing,
// because its last addition came from an account that may not write it.
type ignoredLabel struct {
	label    string
	kind     string
	byPerson bool      // the author was a person, not a bot
	at       time.Time // when that addition was made
}

// labelChange is one addition or removal of a coordination label, in
// changelog order.
type labelChange struct {
	kind, repo string // from parseCoordLabel; repo is the lowercased value
	label      string // as written
	added      bool
	at         time.Time
	by         jira.User
	creation   bool // on the issue when it was created, not added later
}

// deriveCoordState reads the coordination labels of an issue from its
// changelog. A label counts only while it is on the issue and only when its
// last addition had the author ADR 0186 item 1 requires: the shared account
// for candidate:, lead:, retry: and target:, a person for force-target:.
// Labels the issue was created with count as added by its creator at
// creation (ADR 0182), so force-target: set by a person at creation counts
// and the shared account's labels never come from there. Labels with a
// coordination prefix that parseCoordLabel rejects are not coordination
// labels and are skipped. Entries with an unparseable time are skipped;
// the changelog is taken in time order, ties in the order Jira served
// them.
func deriveCoordState(in coordInput) coordState {
	st := coordState{
		candidates:   map[string]time.Time{},
		targets:      map[string]time.Time{},
		forceTargets: map[string]time.Time{},
		retries:      map[string]time.Time{},
		needsHuman:   map[string][]time.Time{},
	}

	type timed struct {
		at    time.Time
		entry jira.ChangelogEntry
	}
	var entries []timed
	untimedLabelChange := false
	for _, e := range in.changelog {
		at, err := parseJiraTimestamp(e.Created)
		if err != nil {
			if _, ok := labelsItem(e); ok {
				untimedLabelChange = true
			}
			continue
		}
		entries = append(entries, timed{at, e})
	}
	slices.SortStableFunc(entries, func(a, b timed) int { return a.at.Compare(b.at) })

	// The labels the issue was created with are what its first label
	// change started from; with no label change, they are its labels now.
	// A label change with no usable time could be the first one, so then
	// no label counts as present at creation (fail closed).
	createdWith := in.current
	for _, t := range entries {
		if item, ok := labelsItem(t.entry); ok {
			createdWith = strings.Fields(item.FromString)
			break
		}
	}
	if untimedLabelChange {
		createdWith = nil
	}

	var changes []labelChange
	for _, label := range createdWith {
		if agent, ok := parseNeedsHumanLabel(label); ok && !in.created.IsZero() {
			st.needsHuman[agent] = append(st.needsHuman[agent], in.created) // a stop asked for at creation, by anyone
		}
		if kind, repo, ok := parseCoordLabel(label); ok {
			changes = append(changes, labelChange{kind: kind, repo: repo, label: label, added: true, at: in.created, by: in.creator, creation: true})
		}
	}
	for _, t := range entries {
		for _, item := range t.entry.Items {
			if item.Field != "labels" {
				continue
			}
			for _, ev := range diffLabels(item.FromString, item.ToString, JiraEvent{}) {
				if agent, ok := parseNeedsHumanLabel(ev.ChangedLabel); ok && ev.LabelAction == "added" {
					st.needsHuman[agent] = append(st.needsHuman[agent], t.at)
				}
				kind, repo, ok := parseCoordLabel(ev.ChangedLabel)
				if !ok {
					continue
				}
				changes = append(changes, labelChange{kind: kind, repo: repo, label: ev.ChangedLabel, added: ev.LabelAction == "added", at: t.at, by: t.entry.Author})
			}
		}
	}

	// lastAdd is the last addition of each label still on the issue,
	// keyed by kind and lowercased value.
	type key struct{ kind, repo string }
	present := map[key]bool{}
	for _, label := range in.current {
		if kind, repo, ok := parseCoordLabel(label); ok {
			present[key{kind, repo}] = true
		}
	}
	lastAdd := map[key]labelChange{}
	openLead := map[string]int{} // repo → index in st.leads of its turn still open
	for _, c := range changes {
		k := key{c.kind, c.repo}
		if c.added {
			lastAdd[k] = c
		}
		if c.kind != coordLead {
			continue
		}
		switch {
		case c.added && !c.creation && in.selfID != "" && userID(c.by) == in.selfID:
			if _, open := openLead[c.repo]; !open {
				openLead[c.repo] = len(st.leads)
				st.leads = append(st.leads, leadTurn{repo: c.repo, addedAt: c.at})
			}
		case !c.added:
			if i, open := openLead[c.repo]; open {
				st.leads[i].removedAt = c.at
				st.leads[i].removedBySelf = userID(c.by) == in.selfID && in.selfID != ""
				delete(openLead, c.repo)
			}
		}
	}

	keys := slices.Collect(maps.Keys(present))
	slices.SortFunc(keys, func(a, b key) int { return strings.Compare(a.kind+":"+a.repo, b.kind+":"+b.repo) })
	for _, k := range keys {
		add, ok := lastAdd[k]
		if !ok {
			continue // on the issue with no addition we can see: nothing to trust
		}
		person := in.isPerson != nil && in.isPerson(add.by)
		valid := false
		switch k.kind {
		case coordForceTarget:
			valid = person
		default:
			valid = !add.creation && in.selfID != "" && userID(add.by) == in.selfID
		}
		if !valid {
			st.ignored = append(st.ignored, ignoredLabel{label: add.label, kind: k.kind, byPerson: person, at: add.at})
			continue
		}
		switch k.kind {
		case coordCandidate:
			st.candidates[k.repo] = add.at
		case coordTarget:
			st.targets[k.repo] = add.at
		case coordForceTarget:
			st.forceTargets[k.repo] = add.at
		case coordRetry:
			st.retries[k.repo] = add.at
		}
	}
	return st
}

// labelsItem returns the first labels item of entry.
func labelsItem(entry jira.ChangelogEntry) (jira.ChangeItem, bool) {
	for _, item := range entry.Items {
		if item.Field == "labels" {
			return item, true
		}
	}
	return jira.ChangeItem{}, false
}

// candidateAt returns when repo's candidate: label was added, and whether
// it counts; a nil state has no candidates.
func (st *coordState) candidateAt(repo string) (time.Time, bool) {
	if st == nil {
		return time.Time{}, false
	}
	t, ok := st.candidates[repo]
	return t, ok
}

// stoppedSince returns the first addition of fs:<agent>:needs-human at or
// after t: the moment a step of agent that started at t stopped, the same
// for every candidate however often the label was added again later.
func (st *coordState) stoppedSince(agent string, t time.Time) (time.Time, bool) {
	for _, at := range st.needsHuman[agent] {
		if !at.Before(t) {
			return at, true
		}
	}
	return time.Time{}, false
}
