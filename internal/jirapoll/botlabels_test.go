package jirapoll

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
)

// selfAccount is the account the mock's /myself returns: the poller's own.
const selfAccount = "poller-service-account"

var automationActor = jira.User{AccountID: "automation-id", AccountType: "app", DisplayName: "Automation for Jira"}

func TestFilterBotEvents_AdmitsBotLabelAdds(t *testing.T) {
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian", DisplayName: "Fullsend"}
	writeBot := jira.User{AccountID: "write-app", AccountType: "app"}
	triageBot := jira.User{AccountID: "triage-bot", AccountType: "atlassian", DisplayName: "Release Bot"}
	groupBot := jira.User{AccountID: "group-app", AccountType: "app"}
	noID := jira.User{AccountType: "app"}
	person := jira.User{AccountID: "person", AccountType: "atlassian"}
	added := func(u jira.User) JiraEvent {
		return JiraEvent{Type: "label_changed", LabelAction: "added", ChangedLabel: "fs:code:ready", ChangeAuthor: u}
	}

	p := &Poller{selfAccountID: selfAccount, opts: Options{Authorization: Authorization{
		Configured: true,
		Write:      ActorList{Accounts: []string{writeBot.AccountID}, Groups: []string{"bots"}},
		// An empty entry must not admit an author without an ID.
		Triage: ActorList{Accounts: []string{triageBot.AccountID, ""}},
	}},
		// A listed group admits no bot, even when the cycle's cache holds it.
		userGroups: map[string][]jira.UserGroupInfo{groupBot.AccountID: {{Name: "bots"}}},
	}
	tests := []struct {
		name  string
		event JiraEvent
		want  bool
	}{
		{"own account adds a label", added(self), true},
		{"account in the write list adds a label", added(writeBot), true},
		{"account in the triage list adds a label", added(triageBot), true},
		{"unlisted automation adds a label", added(automationActor), false},
		{"app in a listed group adds a label", added(groupBot), false},
		{"app without an account ID adds a label", added(noID), false},
		{"own account removes a label", JiraEvent{Type: "label_changed", LabelAction: "removed", ChangedLabel: "fs:code:ready", ChangeAuthor: self}, false},
		{"own account edits the issue", JiraEvent{Type: "edited", ChangeAuthor: self}, false},
		{"own account closes the issue", JiraEvent{Type: "closed", ChangeAuthor: self}, false},
		{"own account reopens the issue", JiraEvent{Type: "reopened", ChangeAuthor: self}, false},
		{"own account opens the issue", JiraEvent{Type: "opened", Reporter: self}, false},
		{"own account comments", JiraEvent{Type: "comment_added", CommentAuthor: self}, false},
		{"listed account comments", JiraEvent{Type: "comment_added", CommentAuthor: writeBot}, false},
		{"person adds a label", added(person), true},
		{"person comments", JiraEvent{Type: "comment_added", CommentAuthor: person}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := len(p.filterBotEvents([]JiraEvent{tt.event})) == 1; got != tt.want {
				t.Errorf("kept = %v, want %v", got, tt.want)
			}
		})
	}

	// With no /myself account ID, an author without one is not the poller.
	if got := (&Poller{}).filterBotEvents([]JiraEvent{added(noID)}); len(got) != 0 {
		t.Errorf("an app without an account ID was admitted with no self account ID: %+v", got)
	}
}

// TestResolveRole_BotIgnoresCachedGroups covers ADR 0172, Decision 3: under
// allowlist a bot takes its role from account entries alone, even when the
// cycle's group cache holds a listed group for it. A person in that group
// still takes the group's role.
func TestResolveRole_BotIgnoresCachedGroups(t *testing.T) {
	bot := jira.User{AccountID: "group-app", AccountType: "app"}
	person := jira.User{AccountID: "dev", AccountType: "atlassian"}
	p := &Poller{
		opts: Options{Authorization: Authorization{
			Configured: true, Labels: LabelsAllowlist, Write: ActorList{Groups: []string{"bots"}},
		}},
		userGroups: map[string][]jira.UserGroupInfo{
			bot.AccountID:    {{Name: "bots"}},
			person.AccountID: {{Name: "bots"}},
		},
	}
	added := func(u jira.User) JiraEvent {
		return JiraEvent{Type: "label_changed", LabelAction: "added", ChangedLabel: "fs:code:ready", ChangeAuthor: u}
	}
	if got := p.resolveRole(added(bot)); got != unresolvedRole {
		t.Errorf("bot in a listed group: role %q, want %q", got, unresolvedRole)
	}
	if got := p.resolveRole(added(person)); got != "write" {
		t.Errorf("person in a listed group: role %q, want write", got)
	}
}

// TestRunAuth_BotLabelAdds covers ADR 0172, Decision 2: an admitted bot
// label addition goes through the repository's labels: rule like a person's,
// except that under allowlist a bot's role comes from account entries only.
func TestRunAuth_BotLabelAdds(t *testing.T) {
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	editors := harnessdispatch.AuthOptions{JiraLabelsByEditPermission: true}
	threshold := harnessdispatch.AuthOptions{}
	tests := []struct {
		name     string
		auth     Authorization
		gate     harnessdispatch.AuthOptions
		roles    map[string]string               // project role membership
		groups   map[string][]jira.UserGroupInfo // the actor's groups
		author   jira.User
		want     []string // agents dispatched
		wantRole string   // actor.role the gate saw; "" when the event never reached it
	}{
		{name: "jira_editors: own account", auth: Authorization{Configured: true}, gate: editors,
			author: self, want: []string{"code", "triage"}, wantRole: "none"},
		{name: "jira_editors: listed automation", gate: editors,
			auth:   Authorization{Configured: true, Triage: ActorList{Accounts: []string{automationActor.AccountID}}},
			author: automationActor, want: []string{"code", "triage"}, wantRole: "none"},
		{name: "jira_editors: unlisted automation", auth: Authorization{Configured: true}, gate: editors,
			author: automationActor},
		{name: "allowlist: own account listed for write", gate: threshold,
			auth:   Authorization{Configured: true, Labels: LabelsAllowlist, Write: ActorList{Accounts: []string{selfAccount}}},
			author: self, want: []string{"code", "triage"}, wantRole: "write"},
		{name: "allowlist: own account listed for triage", gate: threshold,
			auth:   Authorization{Configured: true, Labels: LabelsAllowlist, Triage: ActorList{Accounts: []string{selfAccount}}},
			author: self, want: []string{"triage"}, wantRole: "triage"},
		{name: "allowlist: own account not listed", gate: threshold,
			auth:   Authorization{Configured: true, Labels: LabelsAllowlist, Write: ActorList{Accounts: []string{"dev"}}},
			author: self, wantRole: "none"},
		{name: "allowlist: own account in a listed group", gate: threshold,
			auth:   Authorization{Configured: true, Labels: LabelsAllowlist, Write: ActorList{Groups: []string{"fullsend-bots"}}},
			groups: map[string][]jira.UserGroupInfo{selfAccount: {{Name: "fullsend-bots"}}},
			author: self, wantRole: "none"},
		{name: "project_roles: own account with a role", gate: threshold,
			auth:  Authorization{Configured: true, Labels: LabelsProjectRoles},
			roles: map[string]string{selfAccount: "Developers"}, author: self, want: []string{"code", "triage"}, wantRole: "write"},
		{name: "project_roles: own account without a role", gate: threshold,
			auth:   Authorization{Configured: true, Labels: LabelsProjectRoles},
			author: self, wantRole: "external"},
		{name: "project_roles: listed automation without a role", gate: threshold,
			auth:   Authorization{Configured: true, Labels: LabelsProjectRoles, Write: ActorList{Accounts: []string{automationActor.AccountID}}},
			author: automationActor, wantRole: "external"},
		{name: "no jira entry: own account with a role", gate: threshold,
			roles: map[string]string{selfAccount: "Developers"}, author: self, want: []string{"code", "triage"}, wantRole: "write"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			mc.roleMembership = tt.roles
			mc.userGroups = tt.groups
			mc.searchResult = []jira.Issue{authTestIssue("PROJ-1", now)}
			mc.changelog["PROJ-1"] = []jira.ChangelogEntry{
				labelAdd("100", tt.author, now.Add(-10*time.Minute), "ready-to-code"),
			}

			m := newGateMatcher(tt.gate)
			p := authTestPoller(mc, m, tt.auth)
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			assertAgents(t, p, tt.author.AccountID, tt.want...)
			if got := m.roleOf(tt.author.AccountID); got != tt.wantRole {
				t.Errorf("actor.role = %q, want %q", got, tt.wantRole)
			}
			if n := mc.userGroupsCalls[selfAccount]; tt.auth.labelMode() == LabelsAllowlist && n != 0 {
				t.Errorf("GetUserGroups called %d times for the poller's own account, want 0", n)
			}
		})
	}
}

// TestRunAuth_SelfAuthoredEventsBesideLabelAddsFiltered covers the #6835
// guard that ADR 0172 keeps: the poller's own comments, label removals and
// issue edits never reach the matcher, even when its account is listed.
func TestRunAuth_SelfAuthoredEventsBesideLabelAddsFiltered(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	mc := newMockClient()
	mc.searchResult = []jira.Issue{authTestIssue("PROJ-1", now)}
	mc.comments["PROJ-1"] = []jira.Comment{
		authTestComment("1", selfAccount, "/fs-code", now.Add(-20*time.Minute)),
	}
	mc.changelog["PROJ-1"] = []jira.ChangelogEntry{
		{ID: "100", Created: now.Add(-15 * time.Minute).Format(jiraTimeLayout), Author: self,
			Items: []jira.ChangeItem{{Field: "labels", FromString: "ready-to-code", ToString: ""}}},
		{ID: "101", Created: now.Add(-10 * time.Minute).Format(jiraTimeLayout), Author: self,
			Items: []jira.ChangeItem{{Field: "summary", FromString: "old", ToString: "new"}}},
	}

	m := newGateMatcher(harnessdispatch.AuthOptions{JiraLabelsByEditPermission: true})
	p := authTestPoller(mc, m, Authorization{Configured: true, Write: ActorList{Accounts: []string{selfAccount}}})
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got := m.roleOf(selfAccount); got != "" {
		t.Errorf("a self-authored event reached the matcher with actor.role %q", got)
	}
	if got := dispatchedBy(p, selfAccount); len(got) != 0 {
		t.Errorf("self-authored events dispatched %v", got)
	}
}

// TestRun_BotLabelAddLimit covers the per-issue backstop of ADR 0172,
// Decision 5: at most maxBotLabelAdds admitted bot label additions on one
// issue within botLabelAddWindow reach the matcher, counted from the whole
// changelog.
func TestRun_BotLabelAddLimit(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-2 * time.Hour)
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	person := jira.User{AccountID: "person-id", AccountType: "atlassian"}
	adds := func(author jira.User, prefix string, n int, from time.Time) []jira.ChangelogEntry {
		var out []jira.ChangelogEntry
		for i := range n {
			at := from.Add(time.Duration(i) * time.Minute)
			out = append(out, labelAdd(prefix+at.Format("150405"), author, at, prefix+"-"+string(rune('a'+i))))
		}
		return out
	}
	// warn is the documented warning for label, whose addition is the nth
	// bot label addition on PROJ-1 in the 24 hours up to it.
	warn := func(label string, n int) string {
		return fmt.Sprintf("WARNING: PROJ-1: label %q that a bot added starts no agent: %d bot label additions on the issue in the 24 hours up to it, over the limit of 10; the label stays on the issue", label, n)
	}
	listed := Authorization{Configured: true, Triage: ActorList{Accounts: []string{automationActor.AccountID}}}
	tests := []struct {
		name      string
		auth      Authorization // the jira entry; Configured with no lists when zero
		firstPoll bool          // no lastCheck, and a one-hour backfill window
		log       []jira.ChangelogEntry
		wantSeen  []string // labels whose additions reached the matcher
		wantWarn  []string // limit warnings, in any order
	}{
		{
			name:     "the eleventh addition in the window starts nothing",
			log:      adds(self, "new", 11, now.Add(-90*time.Minute)),
			wantSeen: []string{"new-a", "new-b", "new-c", "new-d", "new-e", "new-f", "new-g", "new-h", "new-i", "new-j"},
			wantWarn: []string{warn("new-k", 11)},
		},
		{
			name:     "additions before lastCheck count, and those before the window do not",
			log:      slices.Concat(adds(self, "older", 1, now.Add(-26*time.Hour)), adds(self, "old", 10, now.Add(-20*time.Hour)), adds(self, "new", 1, now.Add(-30*time.Minute))),
			wantWarn: []string{warn("new-a", 11)},
		},
		{
			name:      "a first poll counts additions before the backfill window",
			firstPoll: true,
			log:       append(adds(self, "old", 10, now.Add(-5*time.Hour)), adds(self, "new", 1, now.Add(-30*time.Minute))...),
			wantWarn:  []string{warn("new-a", 11)},
		},
		{
			name:     "the window restores the budget",
			log:      append(adds(self, "old", 10, now.Add(-26*time.Hour)), adds(self, "new", 1, now.Add(-30*time.Minute))...),
			wantSeen: []string{"new-a"},
		},
		{
			name: "a listed person's additions do not count",
			auth: Authorization{Configured: true, Write: ActorList{Accounts: []string{person.AccountID}}},
			log: slices.Concat(adds(self, "old", 9, now.Add(-20*time.Hour)), adds(person, "dev", 5, now.Add(-19*time.Hour)),
				adds(self, "new", 1, now.Add(-30*time.Minute))),
			wantSeen: []string{"new-a"},
		},
		{
			name:     "a person's addition past the limit still reaches the matcher",
			log:      slices.Concat(adds(self, "old", 11, now.Add(-20*time.Hour)), adds(person, "dev", 1, now.Add(-31*time.Minute)), adds(self, "new", 1, now.Add(-30*time.Minute))),
			wantSeen: []string{"dev-a"},
			wantWarn: []string{warn("new-a", 12)},
		},
		{
			name:     "a listed person's addition past the limit still reaches the matcher",
			auth:     Authorization{Configured: true, Write: ActorList{Accounts: []string{person.AccountID}}},
			log:      slices.Concat(adds(self, "old", 11, now.Add(-20*time.Hour)), adds(person, "dev", 1, now.Add(-31*time.Minute)), adds(self, "new", 1, now.Add(-30*time.Minute))),
			wantSeen: []string{"dev-a"},
			wantWarn: []string{warn("new-a", 12)},
		},
		{
			name:     "unlisted bots' additions do not count",
			log:      append(adds(automationActor, "rule", 10, now.Add(-20*time.Hour)), adds(self, "new", 1, now.Add(-30*time.Minute))...),
			wantSeen: []string{"new-a"},
		},
		{
			name:     "a listed bot's eleventh addition starts nothing",
			auth:     listed,
			log:      adds(automationActor, "rule", 11, now.Add(-90*time.Minute)),
			wantSeen: []string{"rule-a", "rule-b", "rule-c", "rule-d", "rule-e", "rule-f", "rule-g", "rule-h", "rule-i", "rule-j"},
			wantWarn: []string{warn("rule-k", 11)},
		},
		{
			name:     "the poller's and a listed bot's additions count together",
			auth:     listed,
			log:      append(adds(automationActor, "rule", 10, now.Add(-20*time.Hour)), adds(self, "new", 1, now.Add(-30*time.Minute))...),
			wantWarn: []string{warn("new-a", 11)},
		},
		{
			name: "a change that crosses the limit is dropped whole",
			log: append(adds(self, "old", 9, now.Add(-20*time.Hour)), jira.ChangelogEntry{
				ID: "200", Created: now.Add(-30 * time.Minute).Format(jiraTimeLayout), Author: self,
				Items: []jira.ChangeItem{{Field: "labels", FromString: "", ToString: "new-a new-b"}},
			}),
			wantWarn: []string{warn("new-a", 11), warn("new-b", 11)},
		},
		{
			name:     "a changelog out of time order counts the same",
			log:      slices.Concat(adds(self, "new", 1, now.Add(-30*time.Minute)), adds(self, "older", 1, now.Add(-26*time.Hour)), adds(self, "old", 10, now.Add(-20*time.Hour))),
			wantWarn: []string{warn("new-a", 11)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			mc := newMockClient()
			mc.searchResult = []jira.Issue{authTestIssue("PROJ-1", now)}
			mc.changelog["PROJ-1"] = tt.log
			if !tt.firstPoll {
				setLastCheck(mc, "PROJ-1", "acme", "platform", lastCheck)
			}
			auth := tt.auth
			if !auth.Configured {
				auth = Authorization{Configured: true}
			}

			m := newGateMatcher(harnessdispatch.AuthOptions{JiraLabelsByEditPermission: true})
			p := authTestPoller(mc, m, auth)
			if tt.firstPoll {
				p.opts.FirstPollBackfillWindow = time.Hour
			}
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			var seen []string
			for _, ev := range m.events {
				if ev.Transition.Label != nil {
					seen = append(seen, ev.Transition.Label.Name)
				}
			}
			if !slices.Equal(seen, tt.wantSeen) {
				t.Errorf("label additions that reached the matcher = %v, want %v", seen, tt.wantSeen)
			}
			var warned []string
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "that a bot added starts no agent") {
					warned = append(warned, line)
					// A listed account's ID can come from accounts_from,
					// which the poller never prints.
					for _, id := range []string{selfAccount, automationActor.AccountID, person.AccountID} {
						if strings.Contains(line, id) {
							t.Errorf("the limit warning names account %s: %s", id, line)
						}
					}
				}
			}
			if len(warned) != len(tt.wantWarn) {
				t.Errorf("limit warnings = %q, want %q", warned, tt.wantWarn)
			}
			for _, want := range tt.wantWarn {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("log lacks the warning %q; log:\n%s", want, logs.String())
				}
			}
		})
	}
}

// TestRun_BotLabelAddsPastLimitDoNotCapOutLabelAdd: the poller drops bot
// label additions past the per-issue limit (ADR 0172, Decision 5) before
// the per-issue event cap. A poll that reads maxEventsPerIssue of the
// poller's own label additions on one issue still passes a person's label
// add from the same poll to the matcher.
func TestRun_BotLabelAddsPastLimitDoNotCapOutLabelAdd(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	person := jira.User{AccountID: "person-id", AccountType: "atlassian"}
	mc := newMockClient()
	mc.searchResult = []jira.Issue{authTestIssue("PROJ-1", now)}
	setLastCheck(mc, "PROJ-1", "acme", "platform", now.Add(-time.Hour))
	// The bot's additions come before the person's, so without the limit
	// they would fill the cap ahead of it.
	for i := range maxEventsPerIssue {
		at := now.Add(-50*time.Minute + time.Duration(i)*time.Second)
		mc.changelog["PROJ-1"] = append(mc.changelog["PROJ-1"], labelAdd(fmt.Sprintf("%d", i), self, at, fmt.Sprintf("bot-%d", i)))
	}
	mc.changelog["PROJ-1"] = append(mc.changelog["PROJ-1"], labelAdd("200", person, now.Add(-time.Minute), "ready-to-code"))

	logs := captureLog(t)
	m := newGateMatcher(harnessdispatch.AuthOptions{JiraLabelsByEditPermission: true})
	p := authTestPoller(mc, m, Authorization{Configured: true})
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if m.roleOf(person.AccountID) == "" {
		t.Error("the person's label add never reached the matcher")
	}
	if strings.Contains(logs.String(), "capping dispatch") {
		t.Error("bot label additions past the limit counted toward the per-issue event cap")
	}
}

// TestAdmittedBotAdds_LabelAddsOfAdmittedBots pins what one changelog
// entry adds to the per-issue limit: the entry's time once for each label
// that an admitted bot adds, from the entry's labels item alone.
func TestAdmittedBotAdds_LabelAddsOfAdmittedBots(t *testing.T) {
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	self := jira.User{AccountID: selfAccount, AccountType: "atlassian"}
	listedBot := jira.User{AccountID: "write-app", AccountType: "app"}
	person := jira.User{AccountID: "person", AccountType: "atlassian"}
	labels := func(from, to string) jira.ChangeItem {
		return jira.ChangeItem{Field: "labels", FromString: from, ToString: to}
	}
	p := &Poller{selfAccountID: selfAccount, opts: Options{Authorization: Authorization{
		Configured: true,
		Write:      ActorList{Accounts: []string{listedBot.AccountID, person.AccountID}},
	}}}
	tests := []struct {
		name   string
		author jira.User
		items  []jira.ChangeItem
		want   int // additions counted, each at the entry's time
	}{
		{"own account adds two labels in one change", self, []jira.ChangeItem{labels("kept", "kept a b")}, 2},
		{"listed bot adds a label", listedBot, []jira.ChangeItem{labels("", "a")}, 1},
		{"only the labels item of a change counts", self, []jira.ChangeItem{
			{Field: "summary", FromString: "old", ToString: "old new"},
			labels("", "a"),
			{Field: "status", FromString: "To Do", ToString: "In Progress"},
		}, 1},
		{"own account edits a field other than labels", self, []jira.ChangeItem{{Field: "description", ToString: "fs:code:ready"}}, 0},
		{"own account removes a label", self, []jira.ChangeItem{labels("a b", "a")}, 0},
		{"unlisted automation adds a label", automationActor, []jira.ChangeItem{labels("", "a")}, 0},
		{"listed person adds a label", person, []jira.ChangeItem{labels("", "a")}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.admittedBotAdds(jira.ChangelogEntry{Author: tt.author, Items: tt.items}, at)
			if len(got) != tt.want {
				t.Errorf("admittedBotAdds counted %d additions, want %d", len(got), tt.want)
			}
			for _, g := range got {
				if !g.Equal(at) {
					t.Errorf("an addition counted at %v, want the entry's time %v", g, at)
				}
			}
		})
	}
}

// TestCountBotAdds_24HourWindow pins the window: an addition counts toward
// the one at t when it falls in the 24 hours up to and including t.
func TestCountBotAdds_24HourWindow(t *testing.T) {
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	times := []time.Time{
		at.Add(-24 * time.Hour),                  // out: exactly 24 hours before
		at.Add(-24*time.Hour + time.Millisecond), // in
		at.Add(-22 * time.Hour),                  // in
		at,                                       // in: the addition itself
		at.Add(time.Millisecond),                 // out: after it
	}
	if got := countBotAdds(times, at); got != 3 {
		t.Errorf("countBotAdds = %d, want 3", got)
	}
}
