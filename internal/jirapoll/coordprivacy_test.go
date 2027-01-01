package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

const secretRepo = "github.com/acme/secret"

// visibilities answers RepoVisibility from a table; a repository missing
// from it fails to read. calls counts the reads.
type visibilities struct {
	known map[string]Visibility
	calls map[string]int
}

func newVisibilities(known map[string]Visibility) *visibilities {
	return &visibilities{known: known, calls: map[string]int{}}
}

func (v *visibilities) read(_ context.Context, id string) (Visibility, error) {
	v.calls[id]++
	if got, ok := v.known[id]; ok {
		return got, nil
	}
	return VisibilityUnknown, errors.New("forge api: 404 " + id)
}

func TestVisibilityOf(t *testing.T) {
	logs := captureLog(t)
	v := newVisibilities(map[string]Visibility{selfRepo: VisibilityPublic})
	p := &Poller{selfRepoID: selfRepo, opts: Options{RepoVisibility: v.read}}
	ctx := context.Background()
	if got := p.visibilityOf(ctx, selfRepo); got != VisibilityPublic {
		t.Errorf("self = %v, want public", got)
	}
	p.visibilityOf(ctx, selfRepo)
	if v.calls[selfRepo] != 1 {
		t.Errorf("read self %d times, want once per cycle", v.calls[selfRepo])
	}
	if got := p.visibilityOf(ctx, secretRepo); got != VisibilityUnknown {
		t.Errorf("unreadable = %v, want unknown", got)
	}
	if out := logs.String(); !strings.Contains(out, "the visibility of another repository could not be read, so it counts as private") || strings.Contains(out, "acme/secret") {
		t.Errorf("log names the unreadable repository or lacks the warning:\n%s", out)
	}

	p = &Poller{selfRepoID: selfRepo, opts: Options{RepoVisibility: newVisibilities(nil).read}}
	p.visibilityOf(ctx, selfRepo)
	if !strings.Contains(logs.String(), "the visibility of github.com/acme/platform could not be read (forge api: 404 github.com/acme/platform), so it counts as public") {
		t.Errorf("no warning for this repository's unreadable visibility:\n%s", logs.String())
	}
	if got := (&Poller{}).visibilityOf(ctx, selfRepo); got != VisibilityUnknown {
		t.Errorf("without RepoVisibility = %v, want unknown", got)
	}
}

func TestShowLabel(t *testing.T) {
	public := &Poller{selfRepoID: selfRepo}
	private := &Poller{selfRepoID: selfRepo, selfIsPrivate: true}
	tests := []struct{ label, public, private string }{
		{"candidate:" + secretRepo, "candidate:<withheld>", "candidate:" + secretRepo},
		{"Force-Target:acme/secret", "force-target:<withheld>", "Force-Target:acme/secret"},
		{"lead:GitHub.com/Acme/Platform/", "lead:GitHub.com/Acme/Platform/", "lead:GitHub.com/Acme/Platform/"},
		{"target:prod", "target:prod", "target:prod"},
		{"retry:2", "retry:2", "retry:2"},
		{"team-a", "team-a", "team-a"},
	}
	for _, tt := range tests {
		if got := public.showLabel(tt.label); got != tt.public {
			t.Errorf("public showLabel(%q) = %q, want %q", tt.label, got, tt.public)
		}
		if got := private.showLabel(tt.label); got != tt.private {
			t.Errorf("private showLabel(%q) = %q, want %q", tt.label, got, tt.private)
		}
	}
}

func TestPrivateNames(t *testing.T) {
	labels := []string{"candidate:" + selfRepo, "candidate:" + secretRepo, "target:github.com/acme/open", "lead:GitHub.com/Acme/Unknown",
		"target:prod", "team-a", "force-target:Acme/Hidden!/", "candidate:gitlab.example.com/code"}
	v := newVisibilities(map[string]Visibility{secretRepo: VisibilityPrivate, "github.com/acme/open": VisibilityPublic})
	p := &Poller{selfRepoID: selfRepo, opts: Options{RepoVisibility: v.read}}
	// A malformed value counts; a one-segment path adds no bare name that
	// would match ordinary labels such as ready-to-code.
	want := []string{"acme/hidden!", "acme/secret", "acme/unknown", secretRepo, "github.com/acme/unknown", "gitlab.example.com/code"}
	if got := p.privateNames(context.Background(), labels); !slices.Equal(got, want) {
		t.Errorf("privateNames = %v, want %v", got, want)
	}
	if v.calls[selfRepo] != 0 {
		t.Errorf("read this repository's visibility for its own name")
	}
	if v.calls["acme/hidden!"] != 0 {
		t.Errorf("asked the forge about a malformed identity")
	}
	p.selfIsPrivate = true
	if got := p.privateNames(context.Background(), labels); got != nil {
		t.Errorf("a private repository withholds %v", got)
	}
}

func TestWithoutPrivateNames(t *testing.T) {
	logs := captureLog(t)
	names := []string{"acme/secret", secretRepo}
	labels := []string{"ready-to-code", "Acme/Secret-team", "team-a"}
	events := []JiraEvent{
		{Type: "label_changed", ChangedLabel: "ready-to-code", LabelAction: "added", Labels: labels},
		{Type: "label_changed", ChangedLabel: "acme/secret-release", LabelAction: "added", Labels: labels},
		{Type: "edited", Labels: labels},
	}
	got := withoutPrivateNames("PROJ-1", events, names)
	if len(got) != 2 || got[0].ChangedLabel != "ready-to-code" || got[1].Type != "edited" {
		t.Fatalf("kept %+v", got)
	}
	for _, e := range got {
		if !slices.Equal(e.Labels, []string{"ready-to-code", "team-a"}) {
			t.Errorf("labels = %v, want the private name left out", e.Labels)
		}
	}
	if !slices.Equal(labels, []string{"ready-to-code", "Acme/Secret-team", "team-a"}) {
		t.Errorf("the caller's labels changed: %v", labels)
	}
	if out := logs.String(); !strings.Contains(out, "WARNING: PROJ-1: 1 change(s) of a label that names another repository start nothing here") || strings.Contains(out, "secret") {
		t.Errorf("log:\n%s", out)
	}
	if got := withoutPrivateNames("PROJ-1", events, nil); len(got) != 3 {
		t.Errorf("no names dropped events: %+v", got)
	}
}

func TestMayLead(t *testing.T) {
	regClose := coordT0.Add(registrationWindow)
	inTime, late := coordT0.Add(time.Minute), regClose.Add(time.Minute)
	tests := []struct {
		name        string
		agent       string
		selfPrivate bool
		candidates  map[string]time.Time
		known       map[string]Visibility
		want        bool
	}{
		{name: "anyone registered leads triage", agent: agentTriage, candidates: map[string]time.Time{secretRepo: inTime}, want: true},
		{name: "unregistered", agent: agentRepoFinder, candidates: map[string]time.Time{}, want: false},
		{name: "registered late", agent: agentRepoFinder, selfPrivate: true, candidates: map[string]time.Time{selfRepo: late}, want: false},
		{name: "only public candidates", agent: agentRepoFinder, candidates: map[string]time.Time{selfRepo: inTime, otherRepo: inTime}, known: map[string]Visibility{otherRepo: VisibilityPublic}, want: true},
		{name: "a private candidate", agent: agentRepoFinder, candidates: map[string]time.Time{selfRepo: inTime, secretRepo: inTime}, known: map[string]Visibility{secretRepo: VisibilityPrivate}, want: false},
		{name: "a candidate of unknown visibility", agent: agentRepoFinder, candidates: map[string]time.Time{selfRepo: inTime, secretRepo: inTime}, want: false},
		{name: "a private candidate that registered late", agent: agentRepoFinder, candidates: map[string]time.Time{selfRepo: inTime, secretRepo: late}, want: true},
		{name: "a private lead", agent: agentRepoFinder, selfPrivate: true, candidates: map[string]time.Time{selfRepo: inTime, secretRepo: inTime}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Poller{selfRepoID: selfRepo, selfIsPrivate: tt.selfPrivate, opts: Options{RepoVisibility: newVisibilities(tt.known).read}}
			st := &coordState{candidates: tt.candidates}
			if tt.agent == agentTriage {
				st.candidates[selfRepo] = late
			}
			if got := p.mayLead(context.Background(), tt.agent, st, regClose); got != tt.want {
				t.Errorf("mayLead = %v, want %v", got, tt.want)
			}
		})
	}
}

// A repository not known to be private dispatches no label that names a
// repository not known to be public; a private one dispatches them.
func TestRunSharedJira_PrivateNamesLeaveDispatch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	current := []string{"ready-to-code", "force-target:" + selfRepo, "candidate:" + secretRepo, "candidate:github.com/acme/open", "acme/secret-team", "open-team", "team-a"}
	entry := jira.ChangelogEntry{
		ID: "100", Created: now.Add(-30 * time.Minute).Format(jiraTimeLayout), Author: coordPerson,
		Items: []jira.ChangeItem{{Field: "labels", FromString: "team-a", ToString: strings.Join(current, " ")}},
	}
	known := map[string]Visibility{selfRepo: VisibilityPublic, secretRepo: VisibilityPrivate, "github.com/acme/open": VisibilityPublic}
	tests := []struct {
		name       string
		self       Visibility
		wantSeen   []string
		wantLabels []string
	}{
		{name: "public", self: VisibilityPublic, wantSeen: []string{"open-team", "ready-to-code"}, wantLabels: []string{"ready-to-code", "open-team", "team-a"}},
		{name: "unknown", self: VisibilityUnknown, wantSeen: []string{"open-team", "ready-to-code"}, wantLabels: []string{"ready-to-code", "open-team", "team-a"}},
		{name: "private", self: VisibilityPrivate, wantSeen: []string{"acme/secret-team", "open-team", "ready-to-code"}, wantLabels: []string{"ready-to-code", "acme/secret-team", "open-team", "team-a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCoordRun(t, true, current, entry)
			k := map[string]Visibility{}
			for id, v := range known {
				k[id] = v
			}
			k[selfRepo] = tt.self
			if tt.self == VisibilityUnknown {
				delete(k, selfRepo)
			}
			r.poller.opts.RepoVisibility = newVisibilities(k).read
			r.run(t)
			seen := r.seenLabels()
			slices.Sort(seen)
			if !slices.Equal(seen, tt.wantSeen) {
				t.Errorf("label additions that reached the matcher = %v, want %v", seen, tt.wantSeen)
			}
			if len(r.matcher.events) == 0 {
				t.Fatal("no event reached the matcher")
			}
			for _, ev := range r.matcher.events {
				if !slices.Equal(ev.State.Labels, tt.wantLabels) {
					t.Errorf("state.labels = %v, want %v", ev.State.Labels, tt.wantLabels)
				}
			}
		})
	}
}

// A run's visibility of this repository is read again each cycle.
func TestRunSharedJira_SelfVisibilityPerCycle(t *testing.T) {
	r := newTargetRun(t, true, nil)
	v := newVisibilities(map[string]Visibility{selfRepo: VisibilityPrivate})
	r.p.opts.RepoVisibility = v.read
	r.run(t)
	if !r.p.selfIsPrivate {
		t.Error("selfIsPrivate = false for a private repository")
	}
	v.known[selfRepo] = VisibilityPublic
	r.run(t)
	if r.p.selfIsPrivate || v.calls[selfRepo] != 2 {
		t.Errorf("selfIsPrivate = %v after %d reads, want false after 2", r.p.selfIsPrivate, v.calls[selfRepo])
	}
}

// An ignored coordination label naming another repository is withheld from
// the log of a repository not known to be private.
func TestRunSharedJira_IgnoredLabelLogWithheld(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, private := range []bool{false, true} {
		logs := captureLog(t)
		r := newTargetRun(t, true, []string{"candidate:" + secretRepo},
			labelAdd("100", coordOther, now.Add(-10*time.Minute), "candidate:"+secretRepo))
		if private {
			r.p.opts.RepoVisibility = newVisibilities(map[string]Visibility{selfRepo: VisibilityPrivate}).read
		}
		r.run(t)
		want := `label "candidate:<withheld>" was not added by this poller's Jira account`
		if private {
			want = `label "candidate:` + secretRepo + `" was not added by this poller's Jira account`
		}
		if !strings.Contains(logs.String(), want) {
			t.Errorf("private=%v: log lacks %q:\n%s", private, want, logs.String())
		}
	}
}

// A private repository logs an invalid repository field with its value.
func TestRunSharedJira_InvalidFieldLoggedWhenPrivate(t *testing.T) {
	logs := captureLog(t)
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, true, []string{codeRequest}, labelAdd("100", coordPerson, now.Add(-10*time.Minute), codeRequest))
	r.p.opts.RepoVisibility = newVisibilities(map[string]Visibility{selfRepo: VisibilityPrivate}).read
	r.p.opts.RepositoryURLField = repoField
	r.mc.fieldValues = map[string]map[string]json.RawMessage{"PROJ-1": {repoField: json.RawMessage(`"git@github.com:acme/secret"`)}}
	r.run(t)
	if want := `WARNING: repository field ` + repoField + ` of PROJ-1: invalid repository URL "git@github.com:acme/secret"`; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs.String())
	}
}

// A coordination label removed in the window still withholds its name.
func TestRunSharedJira_RemovedCoordinationLabelStillWithholds(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newCoordRun(t, true, []string{"ready-to-code", "acme/secret-hotfix"},
		labelAdd("100", coordSelf, now.Add(-40*time.Minute), "candidate:"+secretRepo),
		labelRemove("101", coordSelf, now.Add(-35*time.Minute), "candidate:"+secretRepo),
		labelAdd("102", coordPerson, now.Add(-30*time.Minute), "acme/secret-hotfix"),
		labelAdd("103", coordPerson, now.Add(-29*time.Minute), "ready-to-code"))
	r.run(t)
	if got := r.seenLabels(); !slices.Equal(got, []string{"ready-to-code"}) {
		t.Errorf("label additions that reached the matcher = %v, want only ready-to-code", got)
	}
	for _, ev := range r.matcher.events {
		if !slices.Equal(ev.State.Labels, []string{"ready-to-code"}) {
			t.Errorf("state.labels = %v, want the private name left out", ev.State.Labels)
		}
	}
}

func TestChangelogLabels(t *testing.T) {
	got := changelogLabels([]jira.ChangelogEntry{
		{Items: []jira.ChangeItem{{Field: "labels", FromString: "a b", ToString: "a c"}, {Field: "status", FromString: "x", ToString: "y"}}},
	})
	if !slices.Equal(got, []string{"a", "b", "a", "c"}) {
		t.Errorf("changelogLabels = %v", got)
	}
}
