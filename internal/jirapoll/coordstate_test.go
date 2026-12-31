package jirapoll

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

var (
	coordT0     = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	coordSelf   = jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	coordPerson = jira.User{AccountID: "person-id", AccountType: "atlassian"}
	coordOther  = jira.User{AccountID: "other-fullsend", AccountType: "atlassian"}
	coordBot    = jira.User{AccountID: "automation-id", AccountType: "app", DisplayName: "Automation for Jira"}
)

// change returns a changelog entry at coordT0+minutes in which author
// changes the labels from `from` to `to`.
func change(id string, author jira.User, minutes int, from, to string) jira.ChangelogEntry {
	return jira.ChangelogEntry{
		ID:      id,
		Created: coordT0.Add(time.Duration(minutes) * time.Minute).Format(jiraTimeLayout),
		Author:  author,
		Items:   []jira.ChangeItem{{Field: "labels", FromString: from, ToString: to}},
	}
}

func at(minutes int) time.Time { return coordT0.Add(time.Duration(minutes) * time.Minute) }

func coordIn(current []string, log ...jira.ChangelogEntry) coordInput {
	return coordInput{
		changelog: log,
		created:   coordT0.Add(-time.Hour),
		creator:   coordPerson,
		current:   current,
		selfID:    selfAccount,
		isPerson:  func(u jira.User) bool { return u.AccountType == "atlassian" && u.AccountID != selfAccount },
	}
}

func TestDeriveCoordState_LabelsCountOnlyWithTheirAuthor(t *testing.T) {
	cand := "candidate:github.com/acme/a"
	tgt := "target:github.com/acme/a"
	force := "force-target:github.com/acme/b"
	tests := []struct {
		name        string
		in          coordInput
		candidates  []string
		targets     []string
		forced      []string
		ignoredKind []string
	}{
		{
			name:       "own candidate: label",
			in:         coordIn([]string{cand}, change("1", coordSelf, 1, "", cand)),
			candidates: []string{"github.com/acme/a"},
		},
		{
			name: "removed, then added again",
			in: coordIn([]string{cand},
				change("1", coordSelf, 1, "", cand), change("2", coordSelf, 2, cand, ""), change("3", coordSelf, 3, "", cand)),
			candidates: []string{"github.com/acme/a"},
		},
		{
			name: "removed",
			in:   coordIn(nil, change("1", coordSelf, 1, "", cand), change("2", coordSelf, 2, cand, "")),
		},
		{
			name:        "target: from another Jira account",
			in:          coordIn([]string{tgt}, change("1", coordOther, 1, "", tgt)),
			ignoredKind: []string{coordTarget},
		},
		{
			name:        "target: from a person",
			in:          coordIn([]string{tgt}, change("1", coordPerson, 1, "", tgt)),
			ignoredKind: []string{coordTarget},
		},
		{
			name:   "force-target: from a person",
			in:     coordIn([]string{force}, change("1", coordPerson, 1, "", force)),
			forced: []string{"github.com/acme/b"},
		},
		{
			name:        "force-target: from an automation",
			in:          coordIn([]string{force}, change("1", coordBot, 1, "", force)),
			ignoredKind: []string{coordForceTarget},
		},
		{
			name:        "force-target: from the shared account",
			in:          coordIn([]string{force}, change("1", coordSelf, 1, "", force)),
			ignoredKind: []string{coordForceTarget},
		},
		{
			name: "the last addition decides: a person re-adds the poller's target:",
			in: coordIn([]string{tgt},
				change("1", coordSelf, 1, "", tgt), change("2", coordPerson, 2, tgt, ""), change("3", coordPerson, 3, "", tgt)),
			ignoredKind: []string{coordTarget},
		},
		{
			name:       "labels compare without regard to case",
			in:         coordIn([]string{"candidate:github.com/acme/a"}, change("1", coordSelf, 1, "", "Candidate:GitHub.com/Acme/A")),
			candidates: []string{"github.com/acme/a"},
		},
		{
			name: "malformed coordination labels are not coordination labels",
			in:   coordIn([]string{"target:prod"}, change("1", coordSelf, 1, "", "target:prod")),
		},
		{
			name:   "created with force-target: by a person (ADR 0182)",
			in:     coordIn([]string{force}),
			forced: []string{"github.com/acme/b"},
		},
		{
			name: "created with target: by the shared account: never from creation",
			in: func() coordInput {
				in := coordIn([]string{tgt})
				in.creator = coordSelf
				return in
			}(),
			ignoredKind: []string{coordTarget},
		},
		{
			name:   "creation labels come from the first label change",
			in:     coordIn([]string{force, "bug"}, change("1", coordSelf, 1, force, force+" bug")),
			forced: []string{"github.com/acme/b"},
		},
		{
			name: "a label on the issue with no addition to see counts for nothing",
			in:   coordIn([]string{cand, "bug"}, change("1", coordPerson, 1, "", "bug")),
		},
		{
			name: "unparseable entry times are skipped",
			// A label change with no usable time could be the first,
			// so no label counts as present at creation either.
			in: coordIn([]string{cand}, jira.ChangelogEntry{ID: "1", Created: "yesterday", Author: coordSelf,
				Items: []jira.ChangeItem{{Field: "labels", ToString: cand}}}),
		},
		{
			name: "an untimed first label change cannot fake a creation label",
			in: coordIn([]string{force, "bug"},
				jira.ChangelogEntry{ID: "1", Created: "garbage", Author: coordBot, Items: []jira.ChangeItem{{Field: "labels", ToString: force}}},
				change("2", coordPerson, 5, force, force+" bug")),
		},
		{
			name: "the changelog is read in time order",
			in: coordIn([]string{tgt},
				change("2", coordSelf, 5, "", tgt), change("1", coordPerson, 1, "", tgt)),
			targets: []string{"github.com/acme/a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := deriveCoordState(tt.in)
			assertKeys(t, "candidates", st.candidates, tt.candidates)
			assertKeys(t, "targets", st.targets, tt.targets)
			assertKeys(t, "force-targets", st.forceTargets, tt.forced)
			var kinds []string
			for _, ig := range st.ignored {
				kinds = append(kinds, ig.kind)
			}
			if !slices.Equal(kinds, tt.ignoredKind) {
				t.Errorf("ignored kinds = %v, want %v", kinds, tt.ignoredKind)
			}
		})
	}
}

func assertKeys(t *testing.T, what string, got map[string]time.Time, want []string) {
	t.Helper()
	keys := slices.Sorted(maps.Keys(got))
	if len(keys) == 0 && len(want) == 0 {
		return
	}
	if !slices.Equal(keys, want) {
		t.Errorf("%s = %v, want %v", what, keys, want)
	}
}

func TestDeriveCoordState_AddedAtIsTheLastAddition(t *testing.T) {
	cand := "candidate:github.com/acme/a"
	st := deriveCoordState(coordIn([]string{cand},
		change("1", coordSelf, 1, "", cand), change("2", coordSelf, 2, cand, ""), change("3", coordSelf, 7, "", cand)))
	if got := st.candidates["github.com/acme/a"]; !got.Equal(at(7)) {
		t.Errorf("candidate added at %v, want %v", got, at(7))
	}
}

func TestDeriveCoordState_LeadTurns(t *testing.T) {
	a := "lead:github.com/acme/a"
	b := "lead:github.com/acme/b"
	st := deriveCoordState(coordIn([]string{b},
		change("1", coordSelf, 1, "", a),
		change("2", coordSelf, 2, a, a+" "+b),
		change("3", coordSelf, 30, a+" "+b, b),   // a released by the shared account
		change("4", coordOther, 40, b, b+" "+a),  // another account: not a turn
		change("5", coordPerson, 50, b+" "+a, b), // a person removes that label
		change("6", coordSelf, 60, b, b+" "+a),   // a second turn for a
		change("7", coordPerson, 70, b+" "+a, b), // removed by a person
	))
	want := []leadTurn{
		{repo: "github.com/acme/a", addedAt: at(1), removedAt: at(30), removedBySelf: true},
		{repo: "github.com/acme/b", addedAt: at(2)},
		{repo: "github.com/acme/a", addedAt: at(60), removedAt: at(70)},
	}
	sameTurn := func(a, b leadTurn) bool {
		return a.repo == b.repo && a.addedAt.Equal(b.addedAt) && a.removedAt.Equal(b.removedAt) && a.removedBySelf == b.removedBySelf
	}
	if !slices.EqualFunc(st.leads, want, sameTurn) {
		t.Errorf("leads =\n%+v\nwant\n%+v", st.leads, want)
	}

	// A lead: label the issue was created with is no turn, even when the
	// shared account created the issue.
	in := coordIn([]string{a})
	in.creator = coordSelf
	if got := deriveCoordState(in).leads; len(got) != 0 {
		t.Errorf("a lead: label from creation made turns: %+v", got)
	}
	// With no known shared account, nothing is the shared account's.
	in = coordIn([]string{a}, change("1", coordSelf, 1, "", a))
	in.selfID = ""
	if got := deriveCoordState(in); len(got.leads) != 0 || len(got.ignored) != 1 {
		t.Errorf("with no shared account: leads %+v, ignored %+v", got.leads, got.ignored)
	}
}

// An issue created with fs:<agent>:needs-human is stopped from its creation.
func TestDeriveCoordState_NeedsHumanAtCreation(t *testing.T) {
	st := deriveCoordState(coordInput{
		created: coordT0,
		creator: coordPerson,
		current: []string{"fs:triage:needs-human", "ready-for-triage"},
		selfID:  selfAccount,
	})
	if got := st.needsHuman[agentTriage]; len(got) != 1 || !got[0].Equal(coordT0) {
		t.Errorf("needsHuman[triage] = %v, want the creation time", got)
	}
	if v := evalStep(&st, agentTriage, coordT0, coordT0.Add(time.Hour), selfRepo); v.state != stepStopped {
		t.Errorf("step = %v, want stopped", v.state)
	}
}
