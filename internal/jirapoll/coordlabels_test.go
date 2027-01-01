package jirapoll

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
)

func TestParseCoordLabel(t *testing.T) {
	long := "github.com/o/" + strings.Repeat("r", 250)
	tests := []struct {
		label     string
		wantKind  string
		wantValue string
		wantOK    bool
	}{
		{"candidate:github.com/acme/platform", coordCandidate, "github.com/acme/platform", true},
		{"lead:github.com/acme/platform", coordLead, "github.com/acme/platform", true},
		{"target:github.com/acme/platform", coordTarget, "github.com/acme/platform", true},
		{"force-target:github.com/acme/platform", coordForceTarget, "github.com/acme/platform", true},
		{"Force-Target:GitHub.com/Acme/Platform", coordForceTarget, "github.com/acme/platform", true},
		{"TARGET:gitlab.example.com/gitlab/group/sub/project", coordTarget, "gitlab.example.com/gitlab/group/sub/project", true},
		{"retry:3", coordRetry, "3", true},
		{"retry:", "", "", false},
		{"target:", "", "", false},
		{"target:github.com", "", "", false},
		{"target:github.com/", "", "", false},
		{"target:github.com//repo", "", "", false},
		{"target:/github.com/acme", "", "", false},
		{"target:" + long, "", "", false},
		{"target:github.com/acme/./platform", "", "", false},
		{"target:github.com/../acme/platform", "", "", false},
		{"target:github.com/acme/plat#form", "", "", false},
		{"target:github.com/acme/plat:form", "", "", false},
		{"target:git_hub.com/acme/platform", "", "", false},
		{"target:github.com/acme/plat\u00e9form", "", "", false},
		{"target:gitlab.example.com:8443/group/my_project.v2", coordTarget, "gitlab.example.com:8443/group/my_project.v2", true},
		{"retry:a b", "", "", false},
		{"retry:..", "", "", false},
		{"targetx:github.com/acme/platform", "", "", false},
		{"candidatex:github.com/acme/platform", "", "", false},
		{"xtarget:github.com/acme/platform", "", "", false},
		{"ready-to-code", "", "", false},
		{"", "", "", false},
		{"lea", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			kind, value, ok := parseCoordLabel(tt.label)
			if kind != tt.wantKind || value != tt.wantValue || ok != tt.wantOK {
				t.Errorf("parseCoordLabel(%q) = (%q, %q, %v), want (%q, %q, %v)", tt.label, kind, value, ok, tt.wantKind, tt.wantValue, tt.wantOK)
			}
		})
	}
}

func TestIsReservedLabel(t *testing.T) {
	reserved := []string{
		"candidate:github.com/a/b", "lead:github.com/a/b", "retry:1", "target:github.com/a/b",
		"force-target:github.com/a/b", "LEAD:x", "target:", "retry:", "Candidate:",
	}
	for _, l := range reserved {
		if !isReservedLabel(l) {
			t.Errorf("isReservedLabel(%q) = false, want true: every label with a coordination prefix is reserved, even a malformed one", l)
		}
	}
	notReserved := []string{
		"", "ready-to-code", "fs:code:ready", "fs:triage:needs-human", "targets", "target",
		"targetx:github.com/a/b", "my-target:github.com/a/b", "leader:x", "candidates:x",
		// A Kelvin sign folds to "k" under Unicode case folding; no prefix
		// has a k, but a multibyte rune at the prefix boundary must not
		// panic or match.
		"\u212Aead:x", "lea\u00e9:x",
	}
	for _, l := range notReserved {
		if isReservedLabel(l) {
			t.Errorf("isReservedLabel(%q) = true, want false", l)
		}
	}
}

func TestFormatCoordLabel(t *testing.T) {
	got, err := formatCoordLabel(coordCandidate, "GitHub.com/Acme/Platform")
	if err != nil || got != "candidate:github.com/acme/platform" {
		t.Errorf("formatCoordLabel = %q, %v; want the lowercased label", got, err)
	}
	if kind, value, ok := parseCoordLabel(got); !ok || kind != coordCandidate || value != "github.com/acme/platform" {
		t.Errorf("formatted label %q does not parse back: (%q, %q, %v)", got, kind, value, ok)
	}
	for _, kind := range []string{coordLead, coordTarget, coordForceTarget} {
		if _, err := formatCoordLabel(kind, "github.com/a/b"); err != nil {
			t.Errorf("formatCoordLabel(%q) error: %v", kind, err)
		}
	}
	bad := []struct{ kind, id string }{
		{coordRetry, "github.com/a/b"},
		{"owner", "github.com/a/b"},
		{coordTarget, ""},
		{coordTarget, "github.com"},
		{coordTarget, "github.com/a b/c"},
		{coordTarget, "github.com/a\tb"},
		{coordForceTarget, "github.com/o/" + strings.Repeat("r", 240)},
	}
	for _, b := range bad {
		if got, err := formatCoordLabel(b.kind, b.id); err == nil {
			t.Errorf("formatCoordLabel(%q, %q) = %q, want an error", b.kind, b.id, got)
		}
	}
}

func TestRepoIdentity(t *testing.T) {
	gitlab := func(url, repo string) Options {
		return Options{TargetRepo: repo, TargetForge: TargetForgeGitLab, GitLabURL: url}
	}
	tests := []struct {
		name string
		opts Options
		want string // "" when repoIdentity must fail
	}{
		{"GitHub", Options{TargetRepo: "Acme/Platform"}, "github.com/acme/platform"},
		{"GitHub, explicit forge", Options{TargetRepo: "acme/platform", TargetForge: TargetForgeGitHub}, "github.com/acme/platform"},
		{"GitLab.com nested groups", gitlab("https://gitlab.com", "Group/Sub/Project"), "gitlab.com/group/sub/project"},
		{"self-managed GitLab with a path prefix", gitlab("https://GitLab.Example.com/GitLab/", "group/project"), "gitlab.example.com/gitlab/group/project"},
		{"default HTTPS port", gitlab("https://gitlab.example.com:443/", "g/p"), "gitlab.example.com/g/p"},
		{"default HTTP port with a path prefix", gitlab("http://gitlab.example.com:80/gl", "g/p"), "gitlab.example.com/gl/g/p"},
		{"port 80 over HTTPS stays", gitlab("https://gitlab.example.com:80", "g/p"), "gitlab.example.com:80/g/p"},
		{"other port kept", gitlab("https://gitlab.example.com:8443", "g/p"), "gitlab.example.com:8443/g/p"},
		{"empty GitLab URL", gitlab("", "g/p"), ""},
		{"GitHub repo without an owner", Options{TargetRepo: "platform"}, "github.com/platform"},
		{"GitHub repo with a dot segment", Options{TargetRepo: "acme/.."}, ""},
		{"GitHub repo that is empty", Options{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := repoIdentity(tt.opts)
			if tt.want == "" {
				if err == nil {
					t.Errorf("repoIdentity = %q, want an error", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("repoIdentity = %q, %v; want %q", got, err, tt.want)
			}
			if _, err := formatCoordLabel(coordCandidate, got); err != nil {
				t.Errorf("identity %q does not make a valid label: %v", got, err)
			}
		})
	}
	https, _ := repoIdentity(gitlab("https://gitlab.example.com", "g/p"))
	port, _ := repoIdentity(gitlab("https://GITLAB.example.com:443/", "G/P"))
	if https != port {
		t.Errorf("two spellings of one GitLab instance give %q and %q", https, port)
	}
}

func TestWithoutReservedLabels(t *testing.T) {
	in := []string{"a", "target:github.com/x/y", "b", "lead:github.com/x/y"}
	orig := slices.Clone(in)
	got := withoutReservedLabels(in)
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("withoutReservedLabels = %v, want [a b]", got)
	}
	if !slices.Equal(in, orig) {
		t.Errorf("withoutReservedLabels changed its input: %v", in)
	}
	plain := []string{"a", "b"}
	if got := withoutReservedLabels(plain); &got[0] != &plain[0] {
		t.Error("withoutReservedLabels copied a slice with no reserved labels")
	}
	if got := withoutReservedLabels([]string{}); got == nil || len(got) != 0 {
		t.Errorf("withoutReservedLabels of an empty list = %#v, want an empty non-nil list", got)
	}
}

func TestDropReservedLabelEvents_WarnsOnInvalidCoordinationLabel(t *testing.T) {
	logs := captureLog(t)
	(&Poller{selfIsPrivate: true}).dropReservedLabelEvents([]JiraEvent{
		{IssueKey: "PROJ-1", Type: "label_changed", ChangedLabel: "target:prod", LabelAction: "added"},
		{IssueKey: "PROJ-1", Type: "label_changed", ChangedLabel: "lead:old", LabelAction: "removed"},
		{IssueKey: "PROJ-1", Type: "label_changed", ChangedLabel: "target:github.com/a/b", LabelAction: "added"},
	})
	out := logs.String()
	if !strings.Contains(out, `WARNING: PROJ-1: label "target:prod" starts with a coordination prefix reserved by shared_jira`) {
		t.Errorf("no warning for target:prod; log:\n%s", out)
	}
	if strings.Count(out, "WARNING") != 1 {
		t.Errorf("want one warning (not for a removal or a valid label); log:\n%s", out)
	}
}

func TestDropReservedLabelEvents(t *testing.T) {
	events := []JiraEvent{
		{Type: "label_changed", ChangedLabel: "ready-to-code", LabelAction: "added"},
		{Type: "label_changed", ChangedLabel: "target:github.com/a/b", LabelAction: "added"},
		{Type: "label_changed", ChangedLabel: "lead:github.com/a/b", LabelAction: "removed"},
		{Type: "edited"},
		{Type: "comment_added", CommentBody: "target:github.com/a/b"},
	}
	got := (&Poller{}).dropReservedLabelEvents(events)
	var kinds []string
	for _, e := range got {
		kinds = append(kinds, e.Type+":"+e.ChangedLabel)
	}
	want := []string{"label_changed:ready-to-code", "edited:", "comment_added:"}
	if !slices.Equal(kinds, want) {
		t.Errorf("kept %v, want %v", kinds, want)
	}
}

// coordRunFixture is one issue whose changelog adds labels after its
// lastCheck, polled by acme/platform with the given SharedJira setting.
type coordRunFixture struct {
	mc      *mockClient
	matcher *gateMatcher
	poller  *Poller
}

func newCoordRun(t *testing.T, shared bool, current []string, log ...jira.ChangelogEntry) coordRunFixture {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	issue := authTestIssue("PROJ-1", now)
	issue.Fields.Labels = current
	mc.searchResult = []jira.Issue{issue}
	mc.changelog["PROJ-1"] = log
	setLastCheck(mc, "PROJ-1", "acme", "platform", now.Add(-2*time.Hour))
	m := newGateMatcher(harnessdispatch.AuthOptions{JiraLabelsByEditPermission: true})
	p := authTestPoller(mc, m, Authorization{Configured: true})
	p.opts.SharedJira = shared
	return coordRunFixture{mc: mc, matcher: m, poller: p}
}

func (f coordRunFixture) run(t *testing.T) {
	t.Helper()
	if err := f.poller.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
}

// seenLabels returns the label transitions that reached the matcher.
func (f coordRunFixture) seenLabels() []string {
	var out []string
	for _, ev := range f.matcher.events {
		if ev.Transition.Label != nil {
			out = append(out, ev.Transition.Label.Name)
		}
	}
	return out
}

// TestRunSharedJira_PersonForceTargetStartsNothing covers ADR 0186 item 8: a
// person's force-target: produces no event, so nothing matches, nothing is
// refused or removed, and the checkpoint still moves past the change.
func TestRunSharedJira_PersonForceTargetStartsNothing(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	person := jira.User{AccountID: "person-id", AccountType: "atlassian"}
	label := "force-target:github.com/acme/platform"
	for _, shared := range []bool{true, false} {
		f := newCoordRun(t, shared, []string{label}, labelAdd("100", person, now.Add(-30*time.Minute), label))
		before := storedLastCheckAt(t, f.mc, "PROJ-1")
		f.run(t)

		seen := f.seenLabels()
		if shared {
			if len(seen) != 0 || len(f.poller.dispatches) != 0 {
				t.Errorf("shared: force-target: reached the matcher (%v) or dispatched %d records", seen, len(f.poller.dispatches))
			}
			if len(f.mc.removedLabels) != 0 {
				t.Errorf("shared: labels removed: %v", f.mc.removedLabels)
			}
			if after := storedLastCheckAt(t, f.mc, "PROJ-1"); !after.After(before) {
				t.Errorf("shared: lastCheck stayed at %v, want it past the force-target: change", after)
			}
		} else if !slices.Equal(seen, []string{label}) {
			// Without the setting the label is an ordinary label, as today.
			t.Errorf("not shared: label additions that reached the matcher = %v, want [%s]", seen, label)
		}
	}
}

// TestRunSharedJira_CoordinationLabelsLeaveDispatchedState covers ADR 0186
// item 7: a request added in the same change as a person's force-target:
// naming this repository still dispatches, and neither the transition nor
// state.labels carries a coordination label.
func TestRunSharedJira_CoordinationLabelsLeaveDispatchedState(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	person := jira.User{AccountID: "person-id", AccountType: "atlassian"}
	current := []string{"ready-to-code", "force-target:github.com/acme/platform", "candidate:github.com/acme/other", "team-a"}
	entry := jira.ChangelogEntry{
		ID: "100", Created: now.Add(-30 * time.Minute).Format(jiraTimeLayout), Author: person,
		Items: []jira.ChangeItem{{Field: "labels", FromString: "team-a", ToString: strings.Join(current, " ")}},
	}

	shared := newCoordRun(t, true, current, entry)
	shared.run(t)
	if got := shared.seenLabels(); !slices.Equal(got, []string{"ready-to-code"}) {
		t.Errorf("shared: label additions that reached the matcher = %v, want [ready-to-code]", got)
	}
	// Triage waits for its lead (ADR 0186 item 2); code runs here.
	assertAgents(t, shared.poller, "person-id", "code")
	for _, ev := range shared.matcher.events {
		if !slices.Equal(ev.State.Labels, []string{"ready-to-code", "team-a"}) {
			t.Errorf("shared: state.labels = %v, want the coordination labels left out", ev.State.Labels)
		}
	}
	if !slices.Equal(shared.mc.searchResult[0].Fields.Labels, current) {
		t.Errorf("the issue's own label list changed: %v", shared.mc.searchResult[0].Fields.Labels)
	}

	// Flag-off parity: today's behaviour, coordination labels included.
	plain := newCoordRun(t, false, current, entry)
	plain.run(t)
	if got := plain.seenLabels(); len(got) != 3 {
		t.Errorf("not shared: label additions that reached the matcher = %v, want all three", got)
	}
	for _, ev := range plain.matcher.events {
		if !slices.Equal(ev.State.Labels, current) {
			t.Errorf("not shared: state.labels = %v, want %v", ev.State.Labels, current)
		}
	}
}

// TestRunSharedJira_CoordinationLabelsOutsideBotLimit covers ADR 0186's
// exemption from ADR 0172: the poller's own coordination label additions do
// not count toward the limit on bot label additions.
func TestRunSharedJira_CoordinationLabelsOutsideBotLimit(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	var log []jira.ChangelogEntry
	for i := range 11 {
		at := now.Add(time.Duration(-20*60+i) * time.Minute)
		log = append(log, labelAdd("c"+at.Format("150405"), self, at, "candidate:github.com/acme/repo"+string(rune('a'+i))))
	}
	log = append(log, labelAdd("req", self, now.Add(-30*time.Minute), "ready-to-code"))

	shared := newCoordRun(t, true, nil, log...)
	shared.run(t)
	if got := shared.seenLabels(); !slices.Equal(got, []string{"ready-to-code"}) {
		t.Errorf("shared: label additions that reached the matcher = %v, want [ready-to-code]", got)
	}

	// Without the setting the eleven additions count, as today, and the
	// request is the twelfth: past the limit.
	logs := captureLog(t)
	plain := newCoordRun(t, false, nil, log...)
	plain.run(t)
	if slices.Contains(plain.seenLabels(), "ready-to-code") {
		t.Error("not shared: the twelfth bot label addition reached the matcher")
	}
	if !strings.Contains(logs.String(), `label "ready-to-code" that a bot added starts no agent: 12 bot label additions`) {
		t.Errorf("not shared: no limit warning for the request; log:\n%s", logs.String())
	}
}

func TestAdmittedBotAdds_SharedJiraSkipsCoordinationLabels(t *testing.T) {
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	entry := jira.ChangelogEntry{Author: self, Items: []jira.ChangeItem{{
		Field: "labels", ToString: "lead:github.com/a/b target:github.com/a/b retry:1 ready-to-code",
	}}}
	shared := &Poller{selfAccountID: selfAccount, opts: Options{SharedJira: true, Authorization: Authorization{Configured: true}}}
	if got := len(shared.admittedBotAdds(entry, at)); got != 1 {
		t.Errorf("shared: counted %d additions, want 1 (only ready-to-code)", got)
	}
	plain := &Poller{selfAccountID: selfAccount, opts: Options{Authorization: Authorization{Configured: true}}}
	if got := len(plain.admittedBotAdds(entry, at)); got != 4 {
		t.Errorf("not shared: counted %d additions, want 4", got)
	}
}

// TestRunGitLabTarget_SharedJiraLabelsOutsideTransportBound: coordination
// labels are left out before the GitLab transport bound, so they cannot push
// an ordinary label past it.
func TestRunGitLabTarget_SharedJiraLabelsOutsideTransportBound(t *testing.T) {
	// Twenty-four forty-character coordination labels would fill the
	// 1024-byte bound on their own (see
	// TestRunGitLabTarget_LabelsBoundBeforeTriggerMatch).
	labels := make([]string, 0, 25)
	for i := range 24 {
		labels = append(labels, "candidate:github.com/acme/"+strings.Repeat(string(rune('a'+i)), 14))
	}
	labels = append(labels, "ready-to-code")

	for _, shared := range []bool{true, false} {
		mc := newMockClient()
		seedLabeledTriageLabelIssues(mc, []string{"PROJ-1"}, map[string][]string{"PROJ-1": labels})
		d := &recordingDispatcher{}
		opts := gitlabTargetOptions(d)
		opts.SharedJira = shared
		m := &labelTriggerMatcher{trigger: "ready-to-code"}
		p := newTestPoller(mc, m, opts)
		if err := p.Run(context.Background()); err != nil {
			t.Fatalf("shared=%v: Run() error: %v", shared, err)
		}
		if want := map[bool]int{true: 1, false: 0}[shared]; len(m.matched) != want {
			t.Errorf("shared=%v: the trigger saw ready-to-code %d times, want %d", shared, len(m.matched), want)
		}
	}
}

// Without shared_jira, an added coordination label means a repository on
// the project turned shared_jira on: the poller warns once per issue,
// whoever added it, without the label's value, and dispatches as before. A
// reserved prefix that is not a coordination label, or a removal, is not
// mixed mode.
func TestRunMixedModeWarns(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	secret := "candidate:github.com/acme/secret"
	tests := []struct {
		name   string
		shared bool
		log    []jira.ChangelogEntry
		warn   bool
	}{
		{name: "own account adds coordination labels", log: []jira.ChangelogEntry{
			labelAdd("100", coordSelf, now.Add(-10*time.Minute), secret),
			labelAdd("101", coordSelf, now.Add(-9*time.Minute), "lead:github.com/acme/secret")}, warn: true},
		{name: "another account", log: []jira.ChangelogEntry{labelAdd("100", coordOther, now.Add(-10*time.Minute), secret)}, warn: true},
		{name: "a reserved prefix that is not a coordination label", log: []jira.ChangelogEntry{labelAdd("100", coordSelf, now.Add(-10*time.Minute), "candidate:not a repo")}},
		{name: "a removal", log: []jira.ChangelogEntry{labelRemove("100", coordSelf, now.Add(-10*time.Minute), secret)}},
		{name: "with shared_jira", shared: true, log: []jira.ChangelogEntry{labelAdd("100", coordSelf, now.Add(-10*time.Minute), secret)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			r := newCoordRun(t, tt.shared, []string{secret}, tt.log...)
			r.run(t)
			const want = "a candidate: label was added, so a repository polls project PROJ with shared_jira"
			if got := strings.Count(logs.String(), "label was added, so a repository polls"); got != map[bool]int{true: 1}[tt.warn] {
				t.Errorf("warned %d times, want %v:\n%s", got, tt.warn, logs.String())
			}
			if tt.warn && !strings.Contains(logs.String(), want) {
				t.Errorf("log lacks %q:\n%s", want, logs.String())
			}
			if strings.Contains(logs.String(), "acme/secret") {
				t.Errorf("log names the repository:\n%s", logs.String())
			}
		})
	}
}
