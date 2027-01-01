package jirapoll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// newTestPoller creates a Poller for tests.
func newTestPoller(client JiraClient, matcher EventMatcher, opts Options) *Poller {
	return New(client, matcher, opts)
}

// mockClient implements JiraClient with configurable return values.
type mockClient struct {
	mu sync.Mutex

	searchResult []jira.Issue
	searchErr    error
	lastQuery    string
	lastLimit    int

	lastSearchProperties []string
	queries              []string // every SearchIssues JQL, in order

	issues   map[string]*jira.Issue
	issueErr map[string]error

	comments   map[string][]jira.Comment
	commentErr map[string]error

	changelog    map[string][]jira.ChangelogEntry
	changelogErr map[string]error

	properties     map[string]map[string]json.RawMessage // issueKey -> propertyKey -> value
	propertyGetErr map[string]error                      // propertyKey -> error
	propertySetErr map[string]error                      // propertyKey -> error

	myselfUser *jira.User
	myselfErr  error

	statuses  map[string]jira.Status // status name -> status (with category)
	statusErr map[string]error       // status name -> error

	roleMembership map[string]string // accountID -> role name
	roleErr        error

	roleActors    map[string]jira.ProjectRoleActors // explicit role actors
	roleActorsErr error

	userGroups     map[string][]jira.UserGroupInfo // accountID -> groups
	userGroupsErr  error                           // global error
	userGroupsErrs map[string]error                // per-actor error (overrides global)

	roleActorsCalls int            // GetProjectRoleActors call count
	userGroupsCalls map[string]int // accountID -> GetUserGroups call count

	// Per-issue call counts, so a test can show an issue cost nothing,
	// including a write that the end state would not show.
	listCommentsCalls  map[string]int // issueKey -> ListComments calls
	listChangelogCalls map[string]int // issueKey -> ListChangelog calls
	propertySetCalls   map[string]int // issueKey -> SetEntityProperty calls

	addedLabels  []string // one "KEY label" per AddIssueLabel call
	addLabelErr  error    // returned by every AddIssueLabel call
	addLabelHook func(ctx context.Context, key, label string) error

	fieldValues map[string]map[string]json.RawMessage // issueKey -> field ID -> raw value, for GetIssueFieldValues
	fieldErr    error                                 // returned by every GetIssueFieldValues call
	fieldReads  []string                              // one "KEY field..." per GetIssueFieldValues call

	postedComments   []postedComment // one per CreateCommentWithProperties call
	createCommentErr error           // returned by every CreateCommentWithProperties call

	// applyLabelWrites makes AddIssueLabel and RemoveIssueLabel change the
	// issue's labels in searchResult and append a changelog entry by the
	// /myself account at clock(), the way Jira records them, so a test can
	// run several cycles against the labels a cycle wrote. Off, the label
	// writes are only recorded.
	applyLabelWrites bool
	clock            func() time.Time // defaults to time.Now
	writeSeq         int              // numbers the changelog entries applyLabelWrites adds

	removedLabels  []string // one "KEY label" per RemoveIssueLabel call
	removeLabelErr error    // returned by every RemoveIssueLabel call
	// removeLabelHook, when set, answers RemoveIssueLabel instead of
	// removeLabelErr.
	removeLabelHook func(ctx context.Context) error
	// recheckChangelog, when set, answers ListChangelogWithCompleteness,
	// the read just before a refused label is removed, instead of
	// changelog, so a test can change the history after the poller read it.
	recheckChangelog func(ctx context.Context, key string) ([]jira.ChangelogEntry, bool, error)

	// getPropertyHook, if set, runs after each GetEntityProperty call
	// captures its return value, and before that value is returned. Used
	// to simulate a concurrent writer changing the stored property
	// between reads.
	getPropertyHook func(issueKey, propKey string)
	// setPropertyHook, if set, runs at the start of each SetEntityProperty
	// call, so a test can make a commit slow.
	setPropertyHook func(issueKey, propKey string)
}

func newMockClient() *mockClient {
	return &mockClient{
		issues:         make(map[string]*jira.Issue),
		issueErr:       make(map[string]error),
		comments:       make(map[string][]jira.Comment),
		commentErr:     make(map[string]error),
		changelog:      make(map[string][]jira.ChangelogEntry),
		changelogErr:   make(map[string]error),
		properties:     make(map[string]map[string]json.RawMessage),
		propertyGetErr: make(map[string]error),
		propertySetErr: make(map[string]error),
		statuses:       make(map[string]jira.Status),
		statusErr:      make(map[string]error),
		myselfUser:     &jira.User{AccountID: "poller-service-account", AccountType: "atlassian", Active: true},

		listCommentsCalls:  make(map[string]int),
		listChangelogCalls: make(map[string]int),
		propertySetCalls:   make(map[string]int),
	}
}

// coordLabelPredicateRe matches the label predicate of the search for a
// coordination label (ADR 0186), the only JQL predicate mockClient applies.
var coordLabelPredicateRe = regexp.MustCompile(`labels = "((?i:candidate|lead|retry|target|force-target):[^"]*)"`)

func (m *mockClient) SearchIssues(_ context.Context, jql string, limit int, properties ...string) ([]jira.Issue, error) {
	m.lastQuery = jql
	m.lastLimit = limit
	m.lastSearchProperties = properties
	m.queries = append(m.queries, jql)
	if m.searchErr != nil {
		return nil, m.searchErr
	}
	// The default mock serves an issue without labels with "labels": []
	// (one shape Jira serves); rawSearchClient serves the raw nil shape
	// instead, so tests pin both.
	for i := range m.searchResult {
		if m.searchResult[i].Fields.Labels == nil {
			m.searchResult[i].Fields.Labels = []string{}
		}
	}
	rows := m.searchResult
	if sub := coordLabelPredicateRe.FindStringSubmatch(jql); sub != nil {
		rows = nil
		for _, issue := range m.searchResult {
			if slices.ContainsFunc(issue.Fields.Labels, func(l string) bool { return strings.EqualFold(l, sub[1]) }) {
				rows = append(rows, issue)
			}
		}
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	// Like Jira, return each requested entity property the issue has.
	out := make([]jira.Issue, len(rows))
	for i, issue := range rows {
		for _, key := range properties {
			if v, ok := m.properties[issue.Key][key]; ok {
				issue.Properties = maps.Clone(issue.Properties)
				if issue.Properties == nil {
					issue.Properties = map[string]json.RawMessage{}
				}
				issue.Properties[key] = v
			}
		}
		out[i] = issue
	}
	return out, nil
}

func (m *mockClient) GetIssue(_ context.Context, key string) (*jira.Issue, error) {
	if err, ok := m.issueErr[key]; ok && err != nil {
		return nil, err
	}
	issue, ok := m.issues[key]
	if !ok {
		return nil, nil
	}
	return issue, nil
}

func (m *mockClient) ListComments(_ context.Context, key string) ([]jira.Comment, error) {
	m.mu.Lock()
	m.listCommentsCalls[key]++
	m.mu.Unlock()
	if err, ok := m.commentErr[key]; ok && err != nil {
		return nil, err
	}
	return m.comments[key], nil
}

func (m *mockClient) ListChangelog(_ context.Context, key string) ([]jira.ChangelogEntry, error) {
	m.mu.Lock()
	m.listChangelogCalls[key]++
	m.mu.Unlock()
	if err, ok := m.changelogErr[key]; ok && err != nil {
		return nil, err
	}
	return m.changelog[key], nil
}

func (m *mockClient) GetEntityProperty(_ context.Context, issueKey, propKey string) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err, ok := m.propertyGetErr[propKey]; ok && err != nil {
		return nil, err
	}
	props, ok := m.properties[issueKey]
	if !ok {
		// Match real Jira behavior: 404 when property doesn't exist.
		return nil, fmt.Errorf("property %s not found on %s: %w", propKey, issueKey, forge.ErrNotFound)
	}
	val, ok := props[propKey]
	if !ok {
		return nil, fmt.Errorf("property %s not found on %s: %w", propKey, issueKey, forge.ErrNotFound)
	}
	if m.getPropertyHook != nil {
		m.getPropertyHook(issueKey, propKey)
	}
	return val, nil
}

func (m *mockClient) SetEntityProperty(_ context.Context, issueKey, propKey string, value any) error {
	if m.setPropertyHook != nil {
		m.setPropertyHook(issueKey, propKey)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.propertySetCalls[issueKey]++

	if err, ok := m.propertySetErr[propKey]; ok && err != nil {
		return err
	}
	if m.properties[issueKey] == nil {
		m.properties[issueKey] = make(map[string]json.RawMessage)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.properties[issueKey][propKey] = data
	return nil
}

func (m *mockClient) GetMyself(_ context.Context) (*jira.User, error) {
	if m.myselfErr != nil {
		return nil, m.myselfErr
	}
	return m.myselfUser, nil
}

func (m *mockClient) GetStatus(_ context.Context, idOrName string) (*jira.Status, error) {
	if err, ok := m.statusErr[idOrName]; ok && err != nil {
		return nil, err
	}
	status, ok := m.statuses[idOrName]
	if !ok {
		return nil, fmt.Errorf("status %s not found: %w", idOrName, forge.ErrNotFound)
	}
	return &status, nil
}

func (m *mockClient) GetProjectRoleActors(_ context.Context, _ string) (map[string]jira.ProjectRoleActors, error) {
	m.roleActorsCalls++
	if m.roleActorsErr != nil {
		return nil, m.roleActorsErr
	}
	if m.roleErr != nil {
		return nil, m.roleErr
	}
	if m.roleActors != nil {
		return m.roleActors, nil
	}
	// Build from roleMembership for backward compat: existing tests set
	// roleMembership with direct user→role entries, so we convert them
	// into ProjectRoleActors with DirectUsers only (no groups).
	result := make(map[string]jira.ProjectRoleActors)
	for aid, roleName := range m.roleMembership {
		ra, ok := result[roleName]
		if !ok {
			ra = jira.ProjectRoleActors{DirectUsers: make(map[string]bool)}
		}
		ra.DirectUsers[aid] = true
		result[roleName] = ra
	}
	return result, nil
}

func (m *mockClient) GetUserGroups(_ context.Context, accountID string) ([]jira.UserGroupInfo, error) {
	if m.userGroupsCalls == nil {
		m.userGroupsCalls = make(map[string]int)
	}
	m.userGroupsCalls[accountID]++
	if err, ok := m.userGroupsErrs[accountID]; ok {
		return nil, err
	}
	if m.userGroupsErr != nil {
		return nil, m.userGroupsErr
	}
	if m.userGroups != nil {
		return m.userGroups[accountID], nil
	}
	return nil, nil
}

func (m *mockClient) ListChangelogWithCompleteness(ctx context.Context, key string) ([]jira.ChangelogEntry, bool, error) {
	if m.recheckChangelog != nil {
		return m.recheckChangelog(ctx, key)
	}
	return m.changelog[key], true, nil
}

func (m *mockClient) RemoveIssueLabel(ctx context.Context, issueIDOrKey, label string) error {
	m.removedLabels = append(m.removedLabels, issueIDOrKey+" "+label)
	var err error
	if m.removeLabelHook != nil {
		err = m.removeLabelHook(ctx)
	} else {
		err = m.removeLabelErr
	}
	if err == nil && m.applyLabelWrites {
		m.writeLabels(issueIDOrKey, func(labels []string) []string {
			return slices.DeleteFunc(slices.Clone(labels), func(l string) bool { return l == label })
		})
	}
	return err
}

func (m *mockClient) AddIssueLabel(ctx context.Context, issueIDOrKey, label string) error {
	m.addedLabels = append(m.addedLabels, issueIDOrKey+" "+label)
	var err error
	if m.addLabelHook != nil {
		err = m.addLabelHook(ctx, issueIDOrKey, label)
	} else {
		err = m.addLabelErr
	}
	if err == nil && m.applyLabelWrites {
		m.writeLabels(issueIDOrKey, func(labels []string) []string {
			if slices.Contains(labels, label) {
				return labels
			}
			return append(slices.Clone(labels), label)
		})
	}
	return err
}

// writeLabels applies edit to the labels of key in searchResult and, when
// they change, records the change in its changelog as the /myself account.
func (m *mockClient) writeLabels(key string, edit func([]string) []string) {
	now := time.Now
	if m.clock != nil {
		now = m.clock
	}
	for i := range m.searchResult {
		issue := &m.searchResult[i]
		if issue.Key != key {
			continue
		}
		before := issue.Fields.Labels
		after := edit(before)
		if slices.Equal(before, after) {
			return
		}
		m.writeSeq++
		at := now()
		m.changelog[key] = append(m.changelog[key], jira.ChangelogEntry{
			ID:      fmt.Sprintf("w%d", m.writeSeq),
			Created: at.Format(jiraTimeLayout),
			Author:  *m.myselfUser,
			Items:   []jira.ChangeItem{{Field: "labels", FromString: strings.Join(before, " "), ToString: strings.Join(after, " ")}},
		})
		issue.Fields.Labels = after
		issue.Fields.Updated = at.Format(jiraTimeLayout)
		return
	}
}

func (m *mockClient) GetIssueFieldValues(_ context.Context, issueIDOrKey string, fieldIDs ...string) (*jira.IssueFieldValues, error) {
	m.fieldReads = append(m.fieldReads, issueIDOrKey+" "+strings.Join(fieldIDs, ","))
	if m.fieldErr != nil {
		return nil, m.fieldErr
	}
	out := &jira.IssueFieldValues{Values: map[string]json.RawMessage{}}
	for _, id := range fieldIDs {
		if v, ok := m.fieldValues[issueIDOrKey][id]; ok {
			out.Values[id] = v
		}
	}
	return out, nil
}

// postedComment is one CreateCommentWithProperties call.
type postedComment struct {
	key        string
	body       string
	properties []jira.CommentProperty
}

func (m *mockClient) CreateCommentWithProperties(_ context.Context, issueIDOrKey, body string, properties []jira.CommentProperty) (*jira.Comment, error) {
	m.postedComments = append(m.postedComments, postedComment{key: issueIDOrKey, body: body, properties: properties})
	if m.createCommentErr != nil {
		return nil, m.createCommentErr
	}
	c := &jira.Comment{ID: fmt.Sprintf("c%d", len(m.postedComments)), Body: body, Author: *m.myselfUser, Properties: properties}
	if m.applyLabelWrites {
		m.comments[issueIDOrKey] = append(m.comments[issueIDOrKey], *c)
	}
	return c, nil
}

// labelAdd returns changelog entry id in which author adds label at t, the
// way a person asks for an agent on Jira (ADR 0096).
func labelAdd(id string, author jira.User, t time.Time, label string) jira.ChangelogEntry {
	return jira.ChangelogEntry{
		ID:      id,
		Created: t.Format(jiraTimeLayout),
		Author:  author,
		Items:   []jira.ChangeItem{{Field: "labels", ToString: label}},
	}
}

// stubMatcher implements EventMatcher for testing. It returns a
// DispatchRecord per agent name for every event, or the configured error.
type stubMatcher struct {
	agents []string
	err    error
}

func (m *stubMatcher) Match(_ context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	var records []DispatchRecord
	for _, agent := range m.agents {
		records = append(records, DispatchRecord{
			Agent:        agent,
			Role:         agent,
			SourceRepo:   event.Repo,
			EventType:    event.Source.RawType,
			StatusRepo:   event.Repo,
			StatusNumber: fmt.Sprintf("%d", event.Entity.ID),
		})
	}
	return records, nil
}

func TestNew_AppliesDefaults(t *testing.T) {
	wantMax := config.DefaultJiraPollMaxDispatchesPerCycle
	wantWindow := time.Duration(config.DefaultJiraPollBackfillWindowHours) * time.Hour
	mc := newMockClient()
	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	if p.opts.MaxDispatchesPerCycle != wantMax {
		t.Errorf("MaxDispatchesPerCycle = %d, want the config default %d", p.opts.MaxDispatchesPerCycle, wantMax)
	}
	if p.opts.CycleTimeLimit != 5*time.Minute || p.opts.IssueTimeLimit != 2*time.Minute {
		t.Errorf("time limits = %v per cycle, %v per issue; want the ADR 0085 defaults 5m and 2m", p.opts.CycleTimeLimit, p.opts.IssueTimeLimit)
	}
	if p.opts.RemoveLabelTimeout != 15*time.Second || p.opts.RemoveLabelsTimeout != time.Minute {
		t.Errorf("removal budgets = %v per label, %v in all; want the defaults 15s and 1m", p.opts.RemoveLabelTimeout, p.opts.RemoveLabelsTimeout)
	}
	if p.opts.FirstPollBackfillWindow != wantWindow {
		t.Errorf("FirstPollBackfillWindow = %v, want the config default %v", p.opts.FirstPollBackfillWindow, wantWindow)
	}
	// A limit below zero gets the default too. Otherwise every read would
	// start past its deadline, and a cycle would stop before its first issue.
	// A window below zero would make a search Jira rejects, updated >= "--1h".
	p = New(mc, nil, Options{MaxDispatchesPerCycle: -5, CycleTimeLimit: -time.Second, IssueTimeLimit: -time.Second, FirstPollBackfillWindow: -time.Hour, RemoveLabelTimeout: -time.Second, RemoveLabelsTimeout: -time.Second})
	if p.opts.MaxDispatchesPerCycle != wantMax {
		t.Errorf("MaxDispatchesPerCycle below zero = %d, want the config default %d", p.opts.MaxDispatchesPerCycle, wantMax)
	}
	if p.opts.CycleTimeLimit != 5*time.Minute || p.opts.IssueTimeLimit != 2*time.Minute {
		t.Errorf("time limits below zero = %v per cycle, %v per issue; want the defaults", p.opts.CycleTimeLimit, p.opts.IssueTimeLimit)
	}
	if p.opts.RemoveLabelTimeout != 15*time.Second || p.opts.RemoveLabelsTimeout != time.Minute {
		t.Errorf("removal budgets below zero = %v per label, %v in all; want the defaults", p.opts.RemoveLabelTimeout, p.opts.RemoveLabelsTimeout)
	}
	if p.opts.FirstPollBackfillWindow != wantWindow {
		t.Errorf("FirstPollBackfillWindow below zero = %v, want the config default %v", p.opts.FirstPollBackfillWindow, wantWindow)
	}
}

func TestRun_EmptyPoll(t *testing.T) {
	mc := newMockClient()

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	p := newTestPoller(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(data) != "[]\n" {
		t.Errorf("output = %q, want empty JSON array", string(data))
	}
}

// TestRun_AuthPreflightFailure verifies that Run returns a clear
// authentication error when GetMyself fails (e.g. 401/403), and that no
// JQL discovery is attempted — preventing the silent-zero-candidates
// failure mode described in #6831.
func TestRun_AuthPreflightFailure(t *testing.T) {
	mc := newMockClient()
	mc.myselfErr = fmt.Errorf("jira api: 401 unauthorized")

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	p := newTestPoller(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	err := p.Run(context.Background())
	if err == nil {
		t.Fatal("expected Run() to return an error when authentication preflight fails")
	}
	if got := err.Error(); !strings.Contains(got, "authentication preflight") {
		t.Errorf("error = %q, want it to mention authentication preflight", got)
	}
	// SearchIssues must not have been called — the preflight short-circuits.
	if mc.lastQuery != "" {
		t.Errorf("SearchIssues was called with JQL %q; expected no JQL discovery after auth failure", mc.lastQuery)
	}
	// The error must not expose credential material (the mock error is a
	// status-code string, so this validates the wrapping does not inject
	// secrets).
	if strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "password") {
		t.Errorf("error exposes credential material: %q", err.Error())
	}
}

// TestRun_AuthPreflightInactiveAccount verifies that an inactive Jira
// account is treated as an authentication failure.
func TestRun_AuthPreflightInactiveAccount(t *testing.T) {
	mc := newMockClient()
	mc.myselfUser = &jira.User{
		AccountID:   "deactivated-service-account",
		AccountType: "atlassian",
		Active:      false,
	}

	p := newTestPoller(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	err := p.Run(context.Background())
	if err == nil {
		t.Fatal("expected Run() to return an error for an inactive account")
	}
	if got := err.Error(); !strings.Contains(got, "inactive") {
		t.Errorf("error = %q, want it to mention 'inactive'", got)
	}
	if mc.lastQuery != "" {
		t.Errorf("SearchIssues was called; expected no JQL discovery after inactive-account check")
	}
}

// TestRun_AuthPreflightSuccess verifies that a valid, active account
// proceeds to JQL discovery as normal.
func TestRun_AuthPreflightSuccess(t *testing.T) {
	mc := newMockClient()
	// myselfUser is already set to an active user by newMockClient.

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	p := newTestPoller(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	// Verify SearchIssues was called — preflight passed and discovery ran.
	if mc.lastQuery == "" {
		t.Error("SearchIssues was not called; expected JQL discovery after successful auth preflight")
	}
	if p.selfAccountID != "poller-service-account" {
		t.Errorf("selfAccountID = %q, want poller-service-account from GetMyself", p.selfAccountID)
	}
}

func TestRunHappyPath_TriageLabel(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{
		"557058:abc123def456": "Developers",
	}
	mc.searchResult = []jira.Issue{
		{
			ID:   "10042",
			Key:  "PROJ-123",
			Self: "https://acme.atlassian.net/rest/api/3/issue/10042",
			Fields: jira.IssueFields{
				Summary: "Test issue",
				Labels:  []string{"needs-info", "bug"},
				Status: jira.Status{
					Name:           "Open",
					StatusCategory: jira.StatusCategory{Key: "new"},
				},
				Reporter: jira.User{
					AccountID:   "reporter-id",
					AccountType: "atlassian",
				},
				Created: now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated: now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("50001", jira.User{AccountID: "557058:abc123def456", AccountType: "atlassian"}, now, "ready-for-triage"),
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	found := false
	for _, d := range dispatches {
		if d.Agent == "triage" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected triage dispatch, got dispatches: %+v", dispatches)
	}
}

// captureLog sends the standard logger's output to the returned buffer for
// the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// An event that fails normalized-event validation (here an issue id that
// does not parse as an int, which becomes entity.id 0) is skipped instead of
// dispatched: fullsend run would stop on it. strconv.Atoi returns the max int
// with ErrRange for an out-of-range numeric id, so that row pins that
// parseIssueID returns 0 on every parse error. A cycle in which every event
// failed validation fails and holds the checkpoint (criterion 1 as amended
// on PR #9191's review): the events are retried next cycle instead of being
// dropped for good behind a green run.
func TestRun_InvalidEventNotDispatched(t *testing.T) {
	for _, id := range []string{"not-a-number", "99999999999999999999"} {
		t.Run(id, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			mc.roleMembership = map[string]string{"557058:abc123def456": "Developers"}
			mc.searchResult = []jira.Issue{{
				ID:   id,
				Key:  "PROJ-123",
				Self: "https://acme.atlassian.net/rest/api/3/issue/" + id,
				Fields: jira.IssueFields{
					Summary:  "Test issue",
					Labels:   []string{"bug"},
					Status:   jira.Status{Name: "Open", StatusCategory: jira.StatusCategory{Key: "new"}},
					Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
					Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
					Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
				},
			}}
			mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
				labelAdd("50001", jira.User{AccountID: "557058:abc123def456", AccountType: "atlassian"}, now, "ready-for-triage"),
			}

			outputPath := filepath.Join(t.TempDir(), "dispatches.json")
			p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
				TargetRepo:   "acme/platform",
				JiraBaseURL:  "https://acme.atlassian.net",
				JiraProjects: []string{"PROJ"},
				OutputPath:   outputPath,
			})
			logBuf := captureLog(t)
			err := p.Run(context.Background())
			if err == nil {
				t.Fatalf("Run() = nil error, want the all-invalid cycle to fail")
			}
			const wantErr = "failed normalized-event validation"
			if !strings.Contains(err.Error(), wantErr) {
				t.Errorf("Run() error = %q, want it to name %q", err.Error(), wantErr)
			}
			// A label event's key names the issue and the label, so the
			// warning tells the operator which label to add again.
			const want = "WARNING: skipping event label-PROJ-123-ready-for-triage-added-entry-50001 for issue PROJ-123: normalized event: "
			if !strings.Contains(logBuf.String(), want) {
				t.Errorf("poll log lacks %q:\n%s", want, logBuf.String())
			}
			const summary = "WARNING: skipped 2 of 2 events this cycle because they failed normalized-event validation"
			if !strings.Contains(logBuf.String(), summary) {
				t.Errorf("poll log lacks %q:\n%s", summary, logBuf.String())
			}
			data, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatalf("read output: %v", err)
			}
			var dispatches []DispatchRecord
			if err := json.Unmarshal(data, &dispatches); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(dispatches) != 0 {
				t.Errorf("expected no dispatches for an invalid event, got %+v", dispatches)
			}
			if got, err := p.readLastCheck(context.Background(), "PROJ-123"); err != nil || !got.IsZero() {
				t.Errorf("PROJ-123 lastCheck = %v (err %v), want held at zero so the cycle retries the events", got, err)
			}
		})
	}
}

// TestRunDispatchWriteFailure_NoCheckpointCommitted is a regression test:
// checkpoints must not advance in Jira until the dispatch file has been
// durably written. Previously each issue's lastCheck advanced inline
// during processing, before the dispatch file write in Step 5 — a local
// write failure after that point meant every event this cycle found was
// checkpointed past with no record of it ever written anywhere.
func TestRunDispatchWriteFailure_NoCheckpointCommitted(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{
		"557058:abc123def456": "Developers",
	}
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("50001", jira.User{AccountID: "557058:abc123def456", AccountType: "atlassian"}, now, "ready-for-triage"),
	}

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		// A path under a nonexistent directory: os.WriteFile fails.
		OutputPath: filepath.Join(t.TempDir(), "no-such-dir", "dispatches.json"),
	})

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("expected Run() to return an error when the dispatch file write fails")
	}

	lastCheck, err := p.readLastCheck(context.Background(), "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	if !lastCheck.IsZero() {
		t.Errorf("expected lastCheck to remain unset after a failed dispatch write, got %v", lastCheck)
	}
}

// TestRun_CheckpointRespectsSafetyMargin is a regression test: processIssue
// previously lifted the checkpoint to each dispatched event's timestamp,
// which could only ever fire when detectChanges' cross-fetch clamp had
// lowered maxSeen — silently undoing the clamp and re-opening permanent
// loss of an entry created between the comment and changelog fetches. The
// committed checkpoint must stay at or below fetch-start minus the margin
// even when an in-margin event dispatches.
func TestRun_CheckpointRespectsSafetyMargin(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	labelTime := now.Add(-2 * time.Second) // inside the 10s safety margin
	mc := newMockClient()
	mc.roleMembership = map[string]string{"u1": "Developers"}
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("1", jira.User{AccountID: "u1", AccountType: "atlassian"}, labelTime, "ready-for-triage"),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(p.dispatches) == 0 {
		t.Fatal("expected the in-margin label add to dispatch")
	}

	lastCheck, err := p.readLastCheck(context.Background(), "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	if !lastCheck.IsZero() && !lastCheck.Before(labelTime) {
		t.Errorf("committed lastCheck %v must stay below the in-margin label add time %v (safety margin defeated)", lastCheck, labelTime)
	}
}

// TestProcessIssue_CheckpointNeverRegresses: when the safety-margin clamp
// pushes the candidate checkpoint at or below the stored lastCheck (two
// cycles within the margin of each other), the advance must be skipped
// entirely rather than moving lastCheck backwards.
func TestProcessIssue_CheckpointNeverRegresses(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	storedLastCheck := now.Add(-5 * time.Second)
	labelTime := now.Add(-2 * time.Second) // after lastCheck, inside margin
	mc := newMockClient()
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("1", jira.User{AccountID: "u1", AccountType: "atlassian"}, labelTime, "ready-for-triage"),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	if err := p.advanceLastCheck(context.Background(), "PROJ-123", storedLastCheck); err != nil {
		t.Fatalf("seed lastCheck: %v", err)
	}

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Labels:   []string{},
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
		},
	}
	pc, err := p.processIssue(context.Background(), issue)
	if err != nil {
		t.Fatalf("processIssue() error: %v", err)
	}
	// The clamp puts maxSeen ~10s before now, which is before the stored
	// lastCheck — the returned checkpoint must be zero (skip advance), not
	// an earlier-than-stored value.
	if !pc.t.IsZero() && pc.t.Before(storedLastCheck) {
		t.Errorf("checkpoint %v regresses behind stored lastCheck %v; expected zero (skip)", pc.t, storedLastCheck)
	}
	if len(pc.records) == 0 {
		t.Error("expected the label add after lastCheck to still dispatch")
	}
}

// processIssue hands back an issue's records together with its checkpoint
// and adds nothing to the cycle itself, so Run takes or leaves an issue's
// records as one unit. The records are the issue's own events, in the order
// of its label adds, and the checkpoint is the newest label add's time.
func TestProcessIssue_ReturnsRecordsAsOneUnit(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	addTriageLabel(mc, "PROJ-1", "501", now.Add(-2*time.Minute))
	addTriageLabel(mc, "PROJ-1", "502", now.Add(-time.Minute))
	p := idleTestPoller(mc, t)
	p.matcher = perLabelMatcher{embeddingMatcher{}} // each record carries its event

	pc, err := p.processIssue(context.Background(), idleTestIssue(1, now.Add(-48*time.Hour), now.Add(-time.Minute)))
	if err != nil {
		t.Fatalf("processIssue() error: %v", err)
	}
	if len(p.dispatches) != 0 {
		t.Errorf("processIssue added %d records to the cycle, want 0", len(p.dispatches))
	}
	if pc.issueKey != "PROJ-1" || pc.t.IsZero() || len(pc.records) != 2 {
		t.Fatalf("processIssue() = key %q, checkpoint %v, %d records; want PROJ-1, a checkpoint and both label adds' records", pc.issueKey, pc.t, len(pc.records))
	}
	if want := now.Add(-time.Minute); !pc.t.Equal(want) {
		t.Errorf("checkpoint = %v, want the newest label add's time %v", pc.t, want)
	}
	for i, want := range []string{`"name":"triage-501"`, `"name":"triage-502"`} {
		if rec := pc.records[i]; rec.StatusNumber != "PROJ-1" || !strings.Contains(string(rec.EventPayload), want) {
			t.Errorf("record %d = issue %q, payload %s; want PROJ-1's %s label add", i, rec.StatusNumber, rec.EventPayload, want)
		}
	}
}

// TestRun_NoActorEventSkippedWithoutRoster: an event with no actor fails
// validation and is skipped, so it must not load the project-role roster;
// a roster failure would otherwise fail the cycle and hold the checkpoint.
// With every event of the cycle invalid, Run fails and holds the checkpoint
// (criterion 1 as amended on PR #9191's review).
func TestRun_NoActorEventSkippedWithoutRoster(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleErr = fmt.Errorf("jira api: 503 service unavailable")
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("1", jira.User{}, now.Add(-30*time.Minute), "ready-to-code"),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"code"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	logBuf := captureLog(t)
	if err := p.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "failed normalized-event validation") {
		t.Fatalf("Run() error = %v, want the all-invalid cycle to fail", err)
	}
	if mc.roleActorsCalls != 0 {
		t.Errorf("GetProjectRoleActors called %d times, want 0", mc.roleActorsCalls)
	}
	if !strings.Contains(logBuf.String(), "WARNING: skipping event label-PROJ-123-ready-to-code-added-") {
		t.Errorf("poll log lacks the skip warning:\n%s", logBuf.String())
	}
	if got, err := p.readLastCheck(context.Background(), "PROJ-123"); err != nil || !got.IsZero() {
		t.Errorf("PROJ-123 lastCheck = %v (err %v), want held at zero so the cycle retries the events", got, err)
	}
}

// TestRunRoleLoadFailure_FailsCycle: a role-membership load failure must
// fail the cycle instead of degrading to an empty map. With an empty map
// every actor resolves to external, write-gated events route to nothing,
// and the checkpoint would advance past them — permanently dropping real
// events over a transient roles-API error.
func TestRunRoleLoadFailure_FailsCycle(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleErr = fmt.Errorf("jira api: 503 service unavailable")
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("1", jira.User{AccountID: "u1", AccountType: "atlassian"}, now.Add(-30*time.Minute), "ready-to-code"),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"code"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("expected Run() to fail when role membership cannot be loaded")
	}
	lastCheck, err := p.readLastCheck(context.Background(), "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	if !lastCheck.IsZero() {
		t.Errorf("expected lastCheck to remain unset after a failed role load, got %v", lastCheck)
	}
}

// TestDetectChanges_EditedCommentAttributedToEditor: a comment edited by
// someone other than its author must be attributed to the EDITOR, not the
// original author — otherwise attacker-injected slash-command text runs
// under the author's (possibly privileged) role.
func TestDetectChanges_EditedCommentAttributedToEditor(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-1 * time.Hour)
	created := now.Add(-48 * time.Hour)
	updated := now.Add(-10 * time.Minute)
	mc := newMockClient()
	mc.comments["PROJ-123"] = []jira.Comment{
		{
			ID:           "1",
			Body:         "/fs-code injected instruction",
			Created:      created.Format("2006-01-02T15:04:05.000-0700"),
			Updated:      updated.Format("2006-01-02T15:04:05.000-0700"),
			Author:       jira.User{AccountID: "admin-victim", AccountType: "atlassian"},
			UpdateAuthor: jira.User{AccountID: "attacker-editor", AccountType: "atlassian"},
		},
	}

	p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net", JiraProjects: []string{"PROJ"}})
	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  created.Format("2006-01-02T15:04:05.000-0700"),
		},
	}
	result, err := p.detectChanges(context.Background(), issue, lastCheck)
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}
	var found bool
	for _, e := range result.events {
		if e.Type == "comment_added" && e.CommentID == "1" {
			found = true
			if e.CommentAuthor.AccountID != "attacker-editor" {
				t.Errorf("edited comment attributed to %q, want the editor %q", e.CommentAuthor.AccountID, "attacker-editor")
			}
		}
	}
	if !found {
		t.Fatal("expected the edited comment to surface")
	}
}

// TestEditedComment_IsEntityAssigneeFollowsEditor checks that an edited
// comment is judged by its editor: the assignee editing someone else's
// comment yields true, and another user editing the assignee's comment
// yields false.
func TestEditedComment_IsEntityAssigneeFollowsEditor(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-1 * time.Hour)
	created := now.Add(-48 * time.Hour).Format("2006-01-02T15:04:05.000-0700")
	updated := now.Add(-10 * time.Minute).Format("2006-01-02T15:04:05.000-0700")

	tests := []struct {
		name         string
		author       string
		editor       string
		wantAssignee bool
	}{
		{"assignee edits another user's comment", "other-b", "assignee-a", true},
		{"another user edits the assignee's comment", "assignee-a", "other-b", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mc := newMockClient()
			mc.comments["PROJ-123"] = []jira.Comment{{
				ID:           "1",
				Body:         "/fs-code",
				Created:      created,
				Updated:      updated,
				Author:       jira.User{AccountID: tc.author, AccountType: "atlassian"},
				UpdateAuthor: jira.User{AccountID: tc.editor, AccountType: "atlassian"},
			}}
			p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net", JiraProjects: []string{"PROJ"}})
			issue := jira.Issue{
				ID:  "10042",
				Key: "PROJ-123",
				Fields: jira.IssueFields{
					Reporter: jira.User{AccountID: "reporter-r"},
					Assignee: jira.User{AccountID: "assignee-a"},
					Created:  created,
				},
			}
			result, err := p.detectChanges(context.Background(), issue, lastCheck)
			if err != nil {
				t.Fatalf("detectChanges() error: %v", err)
			}
			var found bool
			for _, e := range result.events {
				if e.Type != "comment_added" || e.CommentID != "1" {
					continue
				}
				found = true
				ne := p.toNormalizedEvent(e)
				if ne.Actor.ID != tc.editor {
					t.Errorf("actor.id = %q, want the editor %q", ne.Actor.ID, tc.editor)
				}
				if ne.Actor.IsEntityAssignee != tc.wantAssignee {
					t.Errorf("actor.is_entity_assignee = %v, want %v", ne.Actor.IsEntityAssignee, tc.wantAssignee)
				}
			}
			if !found {
				t.Fatal("expected the edited comment to surface")
			}
		})
	}
}

// TestDetectChanges_CarriesAssignee checks that opened, comment and
// changelog events carry the issue's assignee for the
// actor.is_entity_assignee check.
func TestDetectChanges_CarriesAssignee(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ts := now.Add(-time.Minute).Format("2006-01-02T15:04:05.000-0700")
	mc := newMockClient()
	mc.comments["PROJ-123"] = []jira.Comment{
		{ID: "1", Body: "/fs-code", Created: ts, Author: jira.User{AccountID: "assignee-a"}},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "100",
			Created: ts,
			Author:  jira.User{AccountID: "assignee-a"},
			Items:   []jira.ChangeItem{{Field: "labels", ToString: "ready-to-code"}},
		},
	}

	p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net", JiraProjects: []string{"PROJ"}})
	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Reporter: jira.User{AccountID: "reporter-r"},
			Assignee: jira.User{AccountID: "assignee-a"},
			Created:  ts,
		},
	}
	result, err := p.detectChanges(context.Background(), issue, time.Time{})
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}
	types := map[string]bool{}
	for _, e := range result.events {
		types[e.Type] = true
		if e.Assignee.AccountID != "assignee-a" {
			t.Errorf("%s event Assignee = %q, want assignee-a", e.Type, e.Assignee.AccountID)
		}
	}
	for _, want := range []string{"opened", "comment_added", "label_changed"} {
		if !types[want] {
			t.Errorf("expected a %s event, got %v", want, types)
		}
	}
}

// TestReadLastCheck_ClampsUntrustedValues: lastCheck is attacker-writable,
// so a future value is treated as unset (bounded first-poll path) and a
// value older than the backfill window is floored.
func TestReadLastCheck_ClampsUntrustedValues(t *testing.T) {
	now := time.Now()
	mc := newMockClient()
	p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net"})

	// Future value → treated as unset (zero).
	if err := p.advanceLastCheck(context.Background(), "PROJ-1", now.Add(48*time.Hour)); err != nil {
		t.Fatalf("seed future lastCheck: %v", err)
	}
	got, err := p.readLastCheck(context.Background(), "PROJ-1")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	if !got.IsZero() {
		t.Errorf("future lastCheck = %v, want zero (treated as unset)", got)
	}

	// Ancient rewind → floored at now - backfill window (default 24h).
	if err := p.advanceLastCheck(context.Background(), "PROJ-2", time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("seed ancient lastCheck: %v", err)
	}
	got, err = p.readLastCheck(context.Background(), "PROJ-2")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	floor := now.Add(-24 * time.Hour)
	if got.Before(floor.Add(-time.Minute)) {
		t.Errorf("ancient lastCheck = %v, want clamped to ~%v (backfill floor)", got, floor)
	}
}

// TestPropertyKey_DottedSlugsDoNotCollide: distinct target repos with dots
// must not collapse to the same writeCheck/lastCheck property key.
func TestPropertyKey_DottedSlugsDoNotCollide(t *testing.T) {
	o1, r1 := splitOwnerRepo("a.b/c")
	o2, r2 := splitOwnerRepo("a/b.c")
	if writeCheckPropertyKey(o1, r1) == writeCheckPropertyKey(o2, r2) {
		t.Errorf("dotted slugs a.b/c and a/b.c collide on write-check key %q", writeCheckPropertyKey(o1, r1))
	}
	// Common dot-free slug keeps the readable, documented format.
	if got := writeCheckPropertyKey(splitOwnerRepo("acme/platform")); got != "fullsend.poll.acme.platform.writeCheck" {
		t.Errorf("dot-free key = %q, want the documented fullsend.poll.acme.platform.writeCheck", got)
	}
}

// TestProcessIssue_CapsEventsPerIssue: a single issue producing more than
// maxEventsPerIssue routable events truncates dispatch to the cap.
func TestProcessIssue_CapsEventsPerIssue(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-1 * time.Hour)
	mc := newMockClient()
	var entries []jira.ChangelogEntry
	for i := range maxEventsPerIssue + 25 {
		entries = append(entries, labelAdd(fmt.Sprintf("%d", i), jira.User{AccountID: "u1", AccountType: "atlassian"}, now.Add(-time.Duration(i)*time.Second), fmt.Sprintf("label-%d", i)))
	}
	mc.changelog["PROJ-123"] = entries
	mc.roleMembership = map[string]string{"u1": "Developers"}

	p := newTestPoller(mc, perLabelMatcher{&stubMatcher{agents: []string{"triage"}}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	pc, err := p.processIssue(context.Background(), jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Labels:   []string{},
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
		},
	})
	if err != nil {
		// seed a lastCheck so it's not a first poll
		_ = lastCheck
		t.Fatalf("processIssue() error: %v", err)
	}
	if len(pc.records) != maxEventsPerIssue {
		t.Errorf("dispatched %d records, want capped at %d", len(pc.records), maxEventsPerIssue)
	}
}

// TestRun_CommentsDoNotCapOutLabelAdd: a comment starts no agent on Jira
// (ADR 0096), so the poller drops comments before the per-issue event cap.
// A poll that reads more than maxEventsPerIssue human comments on one issue
// still dispatches a label add from the same poll, and the checkpoint moves
// past the comments and the label add.
func TestRun_CommentsDoNotCapOutLabelAdd(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-time.Hour)
	mc := newMockClient()
	mc.roleMembership = map[string]string{"u1": "Developers"}
	mc.searchResult = []jira.Issue{idleTestIssue(123, now.Add(-48*time.Hour), now.Add(-time.Minute))}
	setLastCheck(mc, "PROJ-123", "acme", "platform", lastCheck)
	author := jira.User{AccountID: "u1", AccountType: "atlassian"}
	commenter := jira.User{AccountID: "commenter", AccountType: "atlassian"}
	newestComment := now.Add(-20 * time.Second)
	// The comments are listed before the changelog, so without the drop
	// they would fill the cap ahead of the label add.
	for i := range maxEventsPerIssue + 25 {
		mc.comments["PROJ-123"] = append(mc.comments["PROJ-123"], jira.Comment{
			ID:      fmt.Sprintf("%d", i),
			Body:    "/fs-triage go",
			Created: newestComment.Add(-time.Duration(i) * time.Second).Format(jiraTimeLayout),
			Author:  commenter,
		})
	}
	labelAt := now.Add(-time.Minute)
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{labelAdd("100", author, labelAt, "ready-to-code")}

	logs := captureLog(t)
	p := newTestPoller(mc, &stubMatcher{agents: []string{"code"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(p.dispatches) != 1 || p.dispatches[0].EventType != "changelog" {
		t.Errorf("dispatches = %+v, want one record for the label add", p.dispatches)
	}
	if strings.Contains(logs.String(), "capping dispatch") {
		t.Errorf("comments counted toward the per-issue cap:\n%s", logs)
	}
	if mc.userGroupsCalls[commenter.AccountID] != 0 {
		t.Error("looked up the commenter's role")
	}
	if got := storedLastCheckAt(t, mc, "PROJ-123"); !got.Equal(newestComment) {
		t.Errorf("lastCheck = %v, want newest comment at %v", got, newestComment)
	}
}

func TestRun_LabelChange(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{
		"user1": "Developers",
	}
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels: []string{"ready-to-code"},
				Status: jira.Status{
					Name:           "Open",
					StatusCategory: jira.StatusCategory{Key: "new"},
				},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "100",
			Created: now.Format("2006-01-02T15:04:05.000-0700"),
			Author: jira.User{
				AccountID:   "user1",
				AccountType: "atlassian",
			},
			Items: []jira.ChangeItem{
				{
					Field:      "labels",
					FromString: "",
					ToString:   "ready-to-code",
				},
			},
		},
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"code"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	found := false
	for _, d := range dispatches {
		if d.Agent == "code" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected code dispatch from label change, got: %+v", dispatches)
	}
}

func TestRun_BotFiltering(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels: []string{"bug"},
				Status: jira.Status{
					Name:           "Open",
					StatusCategory: jira.StatusCategory{Key: "new"},
				},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	setLastCheck(mc, "PROJ-123", "acme", "platform", now.Add(-30*time.Minute))

	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("50001", jira.User{AccountID: "bot-account", AccountType: "app"}, now, "ready-for-triage"),
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(dispatches) != 0 {
		t.Errorf("expected 0 dispatches (bot filtered), got %d", len(dispatches))
	}
}

// TestRun_SelfAuthoredEventsFiltered covers the service-account loop in
// #6835: comments and label removals from the authenticated poller
// account (accountType: atlassian, ordinary display name) must not
// dispatch, but lastCheck must still advance past them. Its label
// additions are hand-offs that reach the gate (ADR 0172; see
// TestRunAuth_BotLabelAdds).
func TestRun_SelfAuthoredEventsFiltered(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	self := *mc.myselfUser
	self.DisplayName = "Fullsend Test Account"
	self.AccountType = "atlassian"
	mc.myselfUser = &self

	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels: []string{"bug"},
				Status: jira.Status{
					Name:           "Open",
					StatusCategory: jira.StatusCategory{Key: "new"},
				},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	setLastCheck(mc, "PROJ-123", "acme", "platform", now.Add(-30*time.Minute))

	selfCommentTime := now.Add(-2 * time.Minute)
	selfLabelTime := now.Add(-1 * time.Minute)
	mc.comments["PROJ-123"] = []jira.Comment{
		{
			ID:      "50001",
			Body:    "Applied needs-info; waiting on more detail.",
			Created: selfCommentTime.Format("2006-01-02T15:04:05.000-0700"),
			Author:  self,
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "100",
			Created: selfLabelTime.Format("2006-01-02T15:04:05.000-0700"),
			Author:  self,
			Items: []jira.ChangeItem{
				{
					Field:      "labels",
					FromString: "bug needs-info",
					ToString:   "bug",
				},
			},
		},
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(dispatches) != 0 {
		t.Errorf("expected 0 dispatches (self-authored filtered), got %d: %+v", len(dispatches), dispatches)
	}

	lastCheck, err := p.readLastCheck(context.Background(), "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	if lastCheck.IsZero() {
		t.Fatal("lastCheck should have advanced past self-authored events, but is zero")
	}
	if !lastCheck.After(now.Add(-30 * time.Minute)) {
		t.Errorf("lastCheck = %v, expected it to advance past the original checkpoint", lastCheck)
	}
}

// TestRun_HumanFollowupAlongsideSelfAuthored verifies a human label add
// still dispatches when mixed with self-authored activity on a needs-info
// issue (a comment, and the request label coming off as triage's run
// started), while the human's comments, /fs-triage included, start nothing.
func TestRun_HumanFollowupAlongsideSelfAuthored(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	self := *mc.myselfUser
	self.DisplayName = "Fullsend Test Account"
	self.AccountType = "atlassian"
	mc.myselfUser = &self

	human := jira.User{
		AccountID:   "human-user",
		AccountType: "atlassian",
		DisplayName: "Jane Doe",
	}
	mc.roleMembership = map[string]string{
		human.AccountID: "Developers",
	}

	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels: []string{"needs-info", "bug"},
				Status: jira.Status{
					Name:           "Open",
					StatusCategory: jira.StatusCategory{Key: "new"},
				},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	setLastCheck(mc, "PROJ-123", "acme", "platform", now.Add(-30*time.Minute))

	mc.comments["PROJ-123"] = []jira.Comment{
		{
			ID:      "50001",
			Body:    "Applied needs-info; waiting on more detail.",
			Created: now.Add(-3 * time.Minute).Format("2006-01-02T15:04:05.000-0700"),
			Author:  self,
		},
		{
			ID:      "50002",
			Body:    "Here is the missing stack trace.",
			Created: now.Add(-2 * time.Minute).Format("2006-01-02T15:04:05.000-0700"),
			Author:  human,
		},
		{
			ID:      "50003",
			Body:    "/fs-triage please re-evaluate",
			Created: now.Add(-1 * time.Minute).Format("2006-01-02T15:04:05.000-0700"),
			Author:  human,
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "100",
			Created: now.Add(-150 * time.Second).Format("2006-01-02T15:04:05.000-0700"),
			Author:  self,
			Items: []jira.ChangeItem{
				{
					Field:      "labels",
					FromString: "bug needs-info ready-for-triage",
					ToString:   "bug needs-info",
				},
			},
		},
		labelAdd("101", human, now.Add(-30*time.Second), "ready-for-triage"),
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(dispatches) != 1 {
		t.Fatalf("expected 1 dispatch for the human label add, got %d: %+v", len(dispatches), dispatches)
	}
	if d := dispatches[0]; d.EventType != "changelog" || d.Agent != "triage" {
		t.Errorf("dispatch = %+v, want triage for the human label add", d)
	}

	lastCheck, err := p.readLastCheck(context.Background(), "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	if lastCheck.IsZero() {
		t.Fatal("lastCheck should have advanced, but is zero")
	}
	if !lastCheck.After(now.Add(-30 * time.Minute)) {
		t.Errorf("lastCheck = %v, expected it to advance past the original checkpoint", lastCheck)
	}
}

// A lock property left by an earlier version is neither read, honoured nor
// removed (ADR 0085, Decision item 1): the issue is processed, and the
// write-access check writes its own property, which is never read either.
func TestRun_IgnoresLegacyLock(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels:   []string{"bug"},
				Reporter: jira.User{AccountID: "reporter-id"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}

	const legacyLockKey = "fullsend.poll.acme.platform.lock"
	writeCheckKey := writeCheckPropertyKey("acme", "platform")
	legacyLock := json.RawMessage(`{"id":"other-poller-uuid","ts":"` + now.Format(time.RFC3339) + `","phase":"running"}`)
	// An earlier cycle's write check is stored too: the mock only calls the
	// hook for a property that exists, so without it a read would go unseen.
	earlierCheck := now.Add(-time.Hour)
	mc.properties["PROJ-123"] = map[string]json.RawMessage{
		legacyLockKey: legacyLock,
		writeCheckKey: json.RawMessage(`"` + earlierCheck.Format(time.RFC3339) + `"`),
	}
	mc.getPropertyHook = func(issueKey, propKey string) {
		switch propKey {
		case legacyLockKey:
			t.Errorf("read the legacy lock of %s", issueKey)
		case writeCheckKey:
			t.Errorf("read the write-check property of %s", issueKey)
		}
	}

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(p.dispatches) != 1 {
		t.Errorf("dispatched %d, want 1: a legacy lock must not hold the issue back", len(p.dispatches))
	}
	if got := string(mc.properties["PROJ-123"][legacyLockKey]); got != string(legacyLock) {
		t.Errorf("legacy lock = %s, want it untouched", got)
	}
	var checked string
	if err := json.Unmarshal(mc.properties["PROJ-123"][writeCheckKey], &checked); err != nil {
		t.Fatalf("write-check property: %v", err)
	}
	if got, err := time.Parse(time.RFC3339, checked); err != nil || !got.After(earlierCheck) {
		t.Errorf("write-check property = %q (parse error %v), want this cycle's RFC 3339 time", checked, err)
	}
	if n := mc.propertySetCalls["PROJ-123"]; n != 2 {
		t.Errorf("wrote %d properties, want 2: one write check and one lastCheck", n)
	}
}

// writeDeniedClient fails every entity property write on the issues in deny,
// as Jira does for a credential that can read an issue but not edit it.
type writeDeniedClient struct {
	*mockClient
	deny map[string]bool
}

func (c writeDeniedClient) SetEntityProperty(ctx context.Context, issueKey, propKey string, value any) error {
	if c.deny[issueKey] {
		return fmt.Errorf("403 forbidden")
	}
	return c.mockClient.SetEntityProperty(ctx, issueKey, propKey, value)
}

// An issue that fails the write-access check yields no records and its
// comments and history are not read; the other issues are processed. A
// cycle in which every issue fails ends in an error (ADR 0085, Decision
// item 1).
func TestRun_WriteAccessCheck(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	newMC := func() *mockClient {
		mc := newMockClient()
		for n := 1; n <= 2; n++ {
			key := fmt.Sprintf("PROJ-%d", n)
			mc.searchResult = append(mc.searchResult, idleTestIssue(n, now.Add(-48*time.Hour), now.Add(-time.Minute)))
			addTriageLabel(mc, key, fmt.Sprintf("50%d", n), now.Add(-time.Minute))
		}
		return mc
	}
	poller := func(c JiraClient) *Poller {
		return newTestPoller(c, &stubMatcher{agents: []string{"triage"}}, Options{
			TargetRepo:   "acme/platform",
			JiraBaseURL:  "https://acme.atlassian.net",
			JiraProjects: []string{"PROJ"},
			OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
		})
	}

	t.Run("one issue denied", func(t *testing.T) {
		logs := captureLog(t)
		mc := newMC()
		p := poller(writeDeniedClient{mc, map[string]bool{"PROJ-1": true}})
		if err := p.Run(context.Background()); err != nil {
			t.Fatalf("Run() error: %v", err)
		}
		if len(p.dispatches) != 1 {
			t.Errorf("dispatched %d, want 1 (PROJ-2 only)", len(p.dispatches))
		}
		if c := mc.listCommentsCalls["PROJ-1"] + mc.listChangelogCalls["PROJ-1"]; c != 0 {
			t.Errorf("read PROJ-1's comments or history %d times after its write check failed", c)
		}
		if mc.listCommentsCalls["PROJ-2"] == 0 {
			t.Error("PROJ-2 was not read")
		}
		if !storedLastCheckAt(t, mc, "PROJ-1").IsZero() {
			t.Error("the denied issue's lastCheck advanced, so its request would not be retried")
		}
		if storedLastCheckAt(t, mc, "PROJ-2").IsZero() {
			t.Error("the served issue's lastCheck was not committed")
		}
		if want := "WARNING: processing PROJ-1: check write access to PROJ-1"; !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}

		// Cycle 2, with the denial lifted: the denied issue is picked again
		// and its request goes out; the served issue has nothing new.
		p2 := poller(mc)
		if err := p2.Run(context.Background()); err != nil {
			t.Fatalf("cycle 2: %v", err)
		}
		if len(p2.dispatches) != 1 || p2.dispatches[0].StatusNumber != "10001" {
			t.Errorf("cycle 2 dispatched %+v, want PROJ-1's request only", p2.dispatches)
		}
		if storedLastCheckAt(t, mc, "PROJ-1").IsZero() {
			t.Error("cycle 2 did not commit the retried issue's lastCheck")
		}
	})

	t.Run("every issue denied", func(t *testing.T) {
		mc := newMC()
		p := poller(writeDeniedClient{mc, map[string]bool{"PROJ-1": true, "PROJ-2": true}})
		err := p.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "all 2 active issues failed to process") {
			t.Fatalf("Run() error = %v, want the all-failed guard", err)
		}
		if len(p.dispatches) != 0 {
			t.Errorf("dispatched %d, want 0", len(p.dispatches))
		}
	})
}

// TestSearchCandidates_QuotesProjectKey checks that the default JQL quotes
// the project key rather than interpolating it bare, as defense in depth
// against JQL injection even though the key is already validated upstream.
func TestSearchCandidates_QuotesProjectKey(t *testing.T) {
	mc := newMockClient()
	p := newTestPoller(mc, nil, Options{JiraProjects: []string{"PROJ"}})

	jql, err := p.searchJQL()
	if err != nil {
		t.Fatalf("searchJQL() error: %v", err)
	}
	if _, err := p.searchCandidates(context.Background(), jql); err != nil {
		t.Fatalf("searchCandidates() error: %v", err)
	}

	// The default predicate is config.DefaultJiraPollQuery, scoped exactly
	// as the CLI's tracker.jira.poll default is.
	want := `(project = "PROJ" AND (statusCategory != Done)) AND updated >= "-24h" ORDER BY updated ASC`
	if mc.lastQuery != want {
		t.Errorf("JQL = %q, want %q", mc.lastQuery, want)
	}
}

// TestSearchCandidates_HasNoRowLimit checks that searchCandidates reads every
// row of the search instead of the first 50 (ADR 0085, Decision item 2).
func TestSearchCandidates_HasNoRowLimit(t *testing.T) {
	mc := newMockClient()
	mc.searchResult = make([]jira.Issue, 200)
	for i := range mc.searchResult {
		mc.searchResult[i] = jira.Issue{ID: fmt.Sprintf("%d", i+1), Key: fmt.Sprintf("PROJ-%d", i+1)}
	}
	p := newTestPoller(mc, nil, Options{JiraProjects: []string{"PROJ"}})

	candidates, err := p.searchCandidates(context.Background(), `project = "PROJ"`)
	if err != nil {
		t.Fatalf("searchCandidates() error: %v", err)
	}
	if len(candidates) != 200 {
		t.Errorf("len(candidates) = %d, want all 200", len(candidates))
	}
	if mc.lastLimit != 0 {
		t.Errorf("SearchIssues called with limit %d, want 0 (no row limit)", mc.lastLimit)
	}
}

// TestWindowJQL_WindowAndOrder: the search is limited to the backfill
// window, keeps the query's own ORDER BY, defaults to oldest change first,
// and warns only when the query sorts newest change first (ADR 0085,
// Decision item 2).
func TestWindowJQL_WindowAndOrder(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		window time.Duration
		want   string
		warn   bool
	}{
		{name: "no order by", query: `project = "PROJ" AND (labels = "fullsend")`, want: `(project = "PROJ" AND (labels = "fullsend")) AND updated >= "-24h" ORDER BY updated ASC`},
		{name: "newest change first", query: `project = "PROJ" ORDER BY updated DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY updated DESC`, warn: true},
		{name: "newest change first, lowercase alias and a second key", query: `project = "PROJ" order by updatedDate desc, key`, want: `(project = "PROJ") AND updated >= "-24h" order by updatedDate desc, key`, warn: true},
		{name: "oldest change first", query: `project = "PROJ" ORDER BY updated ASC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY updated ASC`},
		{name: "updated without a direction", query: `project = "PROJ" ORDER BY updated`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY updated`, warn: true},
		{name: "updated without a direction and a second key", query: `project = "PROJ" ORDER BY updatedDate, key`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY updatedDate, key`, warn: true},
		{name: "oldest change first and a second key", query: `project = "PROJ" ORDER BY updated ASC, key`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY updated ASC, key`},
		{name: "a field whose name starts with updated", query: `project = "PROJ" ORDER BY updatedBy DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY updatedBy DESC`},
		{name: "a quoted field name", query: `project = "PROJ" ORDER BY "updated" DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY "updated" DESC`, warn: true},
		{name: "a single-quoted alias without a direction", query: `project = "PROJ" ORDER BY 'updatedDate'`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY 'updatedDate'`, warn: true},
		{name: "a single-quoted field name", query: `project = "PROJ" ORDER BY 'updated' DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY 'updated' DESC`, warn: true},
		{name: "a quoted alias with no space around it", query: `project = "PROJ" ORDER BY"updatedDate"DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY"updatedDate"DESC`, warn: true},
		{name: "oldest change first, quoted", query: `project = "PROJ" ORDER BY "updated" ASC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY "updated" ASC`},
		{name: "a quoted field whose name starts with updated", query: `project = "PROJ" ORDER BY "updatedBy" DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY "updatedBy" DESC`},
		{name: "a space before the comma", query: `project = "PROJ" ORDER BY updated , key`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY updated , key`, warn: true},
		{name: "tabs and newlines between the words", query: "project = \"PROJ\" ORDER\tBY\nupdated\nDESC", want: "(project = \"PROJ\") AND updated >= \"-24h\" ORDER\tBY\nupdated\nDESC", warn: true},
		{name: "another order", query: `project = "PROJ" ORDER BY created DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY created DESC`},
		{name: "updated as a later key", query: `project = "PROJ" ORDER BY priority, updated DESC`, want: `(project = "PROJ") AND updated >= "-24h" ORDER BY priority, updated DESC`},
		{name: "order by inside quotes", query: `summary ~ "order by updated desc"`, want: `(summary ~ "order by updated desc") AND updated >= "-24h" ORDER BY updated ASC`},
		{name: "only an order by", query: `ORDER BY key`, want: `updated >= "-24h" ORDER BY key`},
		{name: "longer window", query: `project = "PROJ"`, window: 72 * time.Hour, want: `(project = "PROJ") AND updated >= "-72h" ORDER BY updated ASC`},
		{name: "part of an hour rounds up", query: `project = "PROJ"`, window: 90 * time.Minute, want: `(project = "PROJ") AND updated >= "-2h" ORDER BY updated ASC`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			p := newTestPoller(newMockClient(), nil, Options{JiraProjects: []string{"PROJ"}, FirstPollBackfillWindow: tc.window})
			if got := p.windowJQL(tc.query); got != tc.want {
				t.Errorf("windowJQL() = %q, want %q", got, tc.want)
			}
			if got := strings.Contains(logs.String(), "WARNING: the poll query sorts newest change first"); got != tc.warn {
				t.Errorf("warned = %v, want %v:\n%s", got, tc.warn, logs)
			}
		})
	}
}

// truncatedSearchClient serves the mock's rows as a search the client cut
// short at its page cap.
type truncatedSearchClient struct {
	*mockClient
}

func (c truncatedSearchClient) SearchIssues(ctx context.Context, jql string, limit int, properties ...string) ([]jira.Issue, error) {
	issues, err := c.mockClient.SearchIssues(ctx, jql, limit, properties...)
	if err != nil {
		return nil, err
	}
	return issues, jira.ErrSearchTruncated
}

// A search cut short at the client's page cap is not silent: the cycle
// warns, serves the rows it has, and exits normally. A query that sorts
// newest change first draws its warning once per cycle.
func TestRun_SearchWarnings(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	mc := newMockClient()
	mc.searchResult = []jira.Issue{idleTestIssue(1, now.Add(-48*time.Hour), now.Add(-time.Minute))}
	addTriageLabel(mc, "PROJ-1", "501", now.Add(-time.Minute))
	p := newTestPoller(truncatedSearchClient{mc}, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		JQL:          `project = "PROJ" ORDER BY updated DESC`,
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(p.dispatches) != 1 {
		t.Errorf("dispatched %d, want the returned row served", len(p.dispatches))
	}
	if want := "WARNING: the search stopped after 1 issues with more remaining"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
	if n := strings.Count(logs.String(), "WARNING: the poll query sorts newest change first"); n != 1 {
		t.Errorf("newest-first warning logged %d times, want once per cycle:\n%s", n, logs)
	}
}

// A search that fails before the cycle time limit fails the cycle with the
// search error rather than being folded into the time-limit warning, and
// nothing is dispatched or committed, so the next run retries.
func TestRun_SearchFailure(t *testing.T) {
	logs := captureLog(t)
	mc := newMockClient()
	searchErr := errors.New("jira api: 500 internal server error")
	mc.searchErr = searchErr
	out := filepath.Join(t.TempDir(), "dispatches.json")
	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   out,
	})

	err := p.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "search candidates") {
		t.Fatalf("Run() error = %v, want the search candidates error", err)
	}
	if !errors.Is(err, searchErr) {
		t.Errorf("Run() error = %v, want it to wrap the search error", err)
	}
	if strings.Contains(logs.String(), "cycle time limit") {
		t.Errorf("search failure logged as a time-limit warning:\n%s", logs)
	}
	if len(p.dispatches) != 0 {
		t.Errorf("dispatched %d, want none after a failed search", len(p.dispatches))
	}
	if _, statErr := os.Stat(out); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("dispatch file stat = %v, want no dispatch file after a failed search", statErr)
	}
	if len(mc.propertySetCalls) != 0 {
		t.Errorf("committed checkpoints %v after a failed search", mc.propertySetCalls)
	}
}

func TestRun_NoChangesSinceLastCheck(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels:   []string{"bug"},
				Reporter: jira.User{AccountID: "reporter-id"},
				Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}

	// lastCheck at "now" (present, not future): all activity below is
	// older, so nothing dispatches. A future value would be treated as an
	// untrusted suppression attempt and reset (see readLastCheck clamp).
	setLastCheck(mc, "PROJ-123", "acme", "platform", now)

	mc.comments["PROJ-123"] = []jira.Comment{
		{
			ID:      "50001",
			Body:    "old comment",
			Created: now.Add(-30 * time.Minute).Format("2006-01-02T15:04:05.000-0700"),
			Author: jira.User{
				AccountID:   "user1",
				AccountType: "atlassian",
			},
		},
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(data) != "[]\n" {
		t.Errorf("expected empty dispatches (no changes), got %q", string(data))
	}
}

func TestRun_MultipleEvents(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{
		"user1": "Developers",
	}
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels: []string{"ready-to-code", "bug"},
				Status: jira.Status{
					Name:           "Open",
					StatusCategory: jira.StatusCategory{Key: "new"},
				},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}

	setLastCheck(mc, "PROJ-123", "acme", "platform", now.Add(-30*time.Minute))

	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("99", jira.User{AccountID: "user1", AccountType: "atlassian"}, now.Add(-time.Minute), "ready-for-triage"),
		{
			ID:      "100",
			Created: now.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
			Items: []jira.ChangeItem{
				{
					Field:      "labels",
					FromString: "bug",
					ToString:   "ready-to-code bug",
				},
			},
		},
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := perLabelMatcher{&stubMatcher{agents: []string{"triage"}}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(dispatches) < 2 {
		t.Errorf("expected at least 2 dispatches (two label adds), got %d: %+v", len(dispatches), dispatches)
	}
}

func TestDeduplicate_RepeatedComment(t *testing.T) {
	now := time.Now()
	events := []JiraEvent{
		{Type: "comment_added", CommentID: "123", IssueKey: "PROJ-1", UpdatedAt: now},
		{Type: "comment_added", CommentID: "123", IssueKey: "PROJ-1", UpdatedAt: now},
		{Type: "comment_added", CommentID: "456", IssueKey: "PROJ-1", UpdatedAt: now},
	}

	unique := deduplicate(events)
	if len(unique) != 2 {
		t.Errorf("expected 2 unique events, got %d", len(unique))
	}
}

func TestDeduplicate_LabelChanges(t *testing.T) {
	first := JiraEvent{
		Type: "label_changed", IssueKey: "PROJ-1", UpdatedAt: time.Unix(10, 0),
		ChangedLabel: "ready-to-code", LabelAction: "added", ChangelogID: "10",
	}
	again := first
	again.ChangelogID = "12"

	// Two copies of one entry count once. A different entry at the same
	// timestamp is a separate request.
	got := deduplicate([]JiraEvent{first, first, again})
	if len(got) != 2 || got[0].ChangelogID != "10" || got[1].ChangelogID != "12" {
		t.Errorf("deduplicated events = %+v, want entries 10 and 12", got)
	}
}

func TestFilterBotEvents_AppAccount(t *testing.T) {
	events := []JiraEvent{
		{
			Type:          "comment_added",
			CommentAuthor: jira.User{AccountID: "bot", AccountType: "app"},
		},
		{
			Type:          "comment_added",
			CommentAuthor: jira.User{AccountID: "human", AccountType: "atlassian"},
		},
	}

	filtered := (&Poller{}).filterBotEvents(events)
	if len(filtered) != 1 {
		t.Errorf("expected 1 event after bot filter, got %d", len(filtered))
	}
	if filtered[0].CommentAuthor.AccountID != "human" {
		t.Error("expected human event to remain")
	}
}

func TestFilterBotEvents_SelfAccount(t *testing.T) {
	const selfID = "poller-service-account"
	p := &Poller{selfAccountID: selfID}
	events := []JiraEvent{
		{
			Type: "comment_added",
			CommentAuthor: jira.User{
				AccountID:   selfID,
				AccountType: "atlassian",
				DisplayName: "Fullsend Test Account",
			},
		},
		{
			Type: "label_changed",
			ChangeAuthor: jira.User{
				AccountID:   selfID,
				AccountType: "atlassian",
			},
		},
		{
			Type: "comment_added",
			CommentAuthor: jira.User{
				AccountID:   "human-user",
				AccountType: "atlassian",
			},
		},
	}

	filtered := p.filterBotEvents(events)
	if len(filtered) != 1 {
		t.Fatalf("expected 1 event after self-account filter, got %d", len(filtered))
	}
	if filtered[0].CommentAuthor.AccountID != "human-user" {
		t.Errorf("expected human event to remain, got %q", filtered[0].CommentAuthor.AccountID)
	}
}

func TestSplitOwnerRepo_SplitsAtLastSlash(t *testing.T) {
	tests := []struct {
		input     string
		wantOwner string
		wantRepo  string
	}{
		{"acme/platform", "acme", "platform"},
		{"org/sub/project", "org/sub", "project"},
		{"project", "", "project"},
	}
	for _, tc := range tests {
		owner, repo := splitOwnerRepo(tc.input)
		if owner != tc.wantOwner || repo != tc.wantRepo {
			t.Errorf("splitOwnerRepo(%q) = (%q, %q), want (%q, %q)",
				tc.input, owner, repo, tc.wantOwner, tc.wantRepo)
		}
	}
}

func TestDetectChanges_FirstPoll(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()

	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Labels:   []string{"bug"},
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  now.Format("2006-01-02T15:04:05.000-0700"),
		},
	}

	result, err := p.detectChanges(context.Background(), issue, time.Time{})
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}

	found := false
	for _, e := range result.events {
		if e.Type == "opened" {
			found = true
		}
	}
	if !found {
		t.Error("expected 'opened' event on first poll")
	}
}

func TestDetectChanges_FirstPoll_BackfillWindow(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	recent := now.Add(-1 * time.Hour)   // inside default 24h backfill window
	ancient := now.Add(-72 * time.Hour) // outside default 24h backfill window
	mc := newMockClient()

	mc.comments["PROJ-123"] = []jira.Comment{
		{ID: "1", Created: recent.Format("2006-01-02T15:04:05.000-0700"), Author: jira.User{AccountID: "human"}},
		{ID: "2", Created: ancient.Format("2006-01-02T15:04:05.000-0700"), Author: jira.User{AccountID: "human"}},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "200",
			Created: ancient.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
			Items: []jira.ChangeItem{
				{Field: "labels", FromString: "", ToString: "bug"},
			},
		},
	}

	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Labels:   []string{"bug"},
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  ancient.Format("2006-01-02T15:04:05.000-0700"),
		},
	}

	result, err := p.detectChanges(context.Background(), issue, time.Time{})
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}

	var sawOpened, sawRecentComment, sawAncientComment, sawLabelChange bool
	for _, e := range result.events {
		switch {
		case e.Type == "opened":
			sawOpened = true
		case e.Type == "comment_added" && e.CommentID == "1":
			sawRecentComment = true
		case e.Type == "comment_added" && e.CommentID == "2":
			sawAncientComment = true
		case e.Type == "label_changed":
			sawLabelChange = true
		}
	}
	if sawOpened {
		t.Error("expected no 'opened' event for an issue created outside the backfill window")
	}
	if !sawRecentComment {
		t.Error("expected comment within the backfill window to be included")
	}
	if sawAncientComment {
		t.Error("expected comment outside the backfill window to be excluded")
	}
	if sawLabelChange {
		t.Error("expected changelog entry outside the backfill window to be excluded")
	}

	// maxSeen must reflect the true latest activity overall (the recent
	// comment, the newest entry here) regardless of the backfill window,
	// so the next poll's lastCheck starts past all history and doesn't
	// re-flood on cycle two.
	if !result.maxSeen.Equal(recent) {
		t.Errorf("maxSeen = %v, want %v (latest activity overall, regardless of backfill window)", result.maxSeen, recent)
	}
}

// The window's length is a setting (ADR 0085, Decision item 2). With a
// 72-hour window, a first poll reads a comment 48 hours old and a lastCheck
// 48 hours old is kept; a lastCheck older than the window is floored at 72
// hours. TestWindowJQL_WindowAndOrder covers the search.
func TestBackfillWindow_Length(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	inside := now.Add(-48 * time.Hour)
	mc := newMockClient()
	mc.comments["PROJ-1"] = []jira.Comment{
		{ID: "1", Created: inside.Format(jiraTimeLayout), Author: jira.User{AccountID: "human"}},
	}
	p := New(mc, nil, Options{
		TargetRepo:              "acme/platform",
		JiraBaseURL:             "https://acme.atlassian.net",
		JiraProjects:            []string{"PROJ"},
		FirstPollBackfillWindow: 72 * time.Hour,
	})

	issue := jira.Issue{ID: "10001", Key: "PROJ-1", Fields: jira.IssueFields{Created: now.Add(-96 * time.Hour).Format(jiraTimeLayout)}}
	result, err := p.detectChanges(context.Background(), issue, time.Time{})
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}
	if len(result.events) != 1 || result.events[0].CommentID != "1" {
		t.Errorf("first poll events = %+v, want only the comment 48 hours old", result.events)
	}

	for key, stored := range map[string]time.Time{"PROJ-2": inside, "PROJ-3": now.Add(-96 * time.Hour)} {
		if err := p.advanceLastCheck(context.Background(), key, stored); err != nil {
			t.Fatalf("seed lastCheck for %s: %v", key, err)
		}
	}
	if got, err := p.readLastCheck(context.Background(), "PROJ-2"); err != nil || !got.Equal(inside) {
		t.Errorf("lastCheck inside the window = %v, %v; want %v unchanged", got, err, inside)
	}
	floor := now.Add(-72 * time.Hour)
	if got, err := p.readLastCheck(context.Background(), "PROJ-3"); err != nil || got.Sub(floor).Abs() > time.Minute {
		t.Errorf("lastCheck before the window = %v, %v; want it floored at about %v", got, err, floor)
	}
}

func TestDetectChanges_EditedComment(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-1 * time.Hour)
	created := now.Add(-48 * time.Hour) // before lastCheck: already seen when posted
	updated := now.Add(-10 * time.Minute)
	mc := newMockClient()

	mc.comments["PROJ-123"] = []jira.Comment{
		{
			ID:      "1",
			Created: created.Format("2006-01-02T15:04:05.000-0700"),
			Updated: updated.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "human"},
		},
		{
			ID:      "2",
			Created: created.Format("2006-01-02T15:04:05.000-0700"),
			Updated: created.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "human"},
		},
	}

	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  created.Format("2006-01-02T15:04:05.000-0700"),
		},
	}

	result, err := p.detectChanges(context.Background(), issue, lastCheck)
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}

	var sawEdited, sawUnedited bool
	for _, e := range result.events {
		switch {
		case e.Type == "comment_added" && e.CommentID == "1":
			sawEdited = true
			if !e.UpdatedAt.Equal(updated) {
				t.Errorf("edited comment UpdatedAt = %v, want %v (the edit time)", e.UpdatedAt, updated)
			}
			if !e.CommentEdited {
				t.Error("expected CommentEdited to be set on an edit-detected comment")
			}
		case e.Type == "comment_added" && e.CommentID == "2":
			sawUnedited = true
		}
	}
	if !sawEdited {
		t.Error("expected a comment edited after lastCheck to be detected even though it was created before lastCheck")
	}
	if sawUnedited {
		t.Error("expected an unedited comment created before lastCheck to stay filtered out")
	}
	if !result.maxSeen.Equal(updated) {
		t.Errorf("maxSeen = %v, want %v (the edit time)", result.maxSeen, updated)
	}
}

func TestDetectChanges_FirstPoll_UnparseableCreated(t *testing.T) {
	mc := newMockClient()

	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  "not-a-timestamp",
		},
	}

	result, err := p.detectChanges(context.Background(), issue, time.Time{})
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}

	for _, e := range result.events {
		if e.Type == "opened" {
			t.Error("expected no 'opened' event when the issue created timestamp is unparseable (fail closed)")
		}
	}
	if !result.maxSeen.IsZero() {
		t.Errorf("maxSeen = %v, want zero (no wall-clock fallback in the checkpoint)", result.maxSeen)
	}
}

func TestDetectChanges_CommentTimestampFallbacks(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-1 * time.Hour)
	recent := now.Add(-10 * time.Minute)
	old := now.Add(-48 * time.Hour)
	mc := newMockClient()

	mc.comments["PROJ-123"] = []jira.Comment{
		// Unparseable Created but valid recent Updated: still considered.
		{
			ID:      "1",
			Created: "not-a-timestamp",
			Updated: recent.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "human"},
		},
		// Updated before Created (inconsistent data): Created wins.
		{
			ID:      "2",
			Created: recent.Format("2006-01-02T15:04:05.000-0700"),
			Updated: old.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "human"},
		},
		// Neither timestamp parseable: skipped.
		{
			ID:      "3",
			Created: "not-a-timestamp",
			Updated: "also-not-a-timestamp",
			Author:  jira.User{AccountID: "human"},
		},
	}

	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  old.Format("2006-01-02T15:04:05.000-0700"),
		},
	}

	result, err := p.detectChanges(context.Background(), issue, lastCheck)
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}

	got := make(map[string]JiraEvent)
	for _, e := range result.events {
		if e.Type == "comment_added" {
			got[e.CommentID] = e
		}
	}

	if e, ok := got["1"]; !ok {
		t.Error("expected comment with unparseable Created but valid recent Updated to be considered")
	} else if !e.UpdatedAt.Equal(recent) {
		t.Errorf("comment 1 UpdatedAt = %v, want %v (the Updated time)", e.UpdatedAt, recent)
	}
	if e, ok := got["2"]; !ok {
		t.Error("expected comment with Updated before Created to be filtered on Created")
	} else {
		if !e.UpdatedAt.Equal(recent) {
			t.Errorf("comment 2 UpdatedAt = %v, want %v (the Created time)", e.UpdatedAt, recent)
		}
		if e.CommentEdited {
			t.Error("expected CommentEdited unset when Updated is not after Created")
		}
	}
	if _, ok := got["3"]; ok {
		t.Error("expected comment with neither timestamp parseable to be skipped")
	}
	if !result.maxSeen.Equal(recent) {
		t.Errorf("maxSeen = %v, want %v", result.maxSeen, recent)
	}
}

func TestDetectChanges_StatusChange(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-30 * time.Minute)
	mc := newMockClient()

	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "200",
			Created: now.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
			Items: []jira.ChangeItem{
				{
					Field:      "status",
					FromString: "Open",
					ToString:   "Done",
				},
			},
		},
	}
	mc.statuses["Done"] = jira.Status{Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}}
	mc.statuses["Open"] = jira.Status{Name: "Open", StatusCategory: jira.StatusCategory{Key: "new"}}

	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Labels: []string{"bug"},
			Status: jira.Status{
				Name:           "Done",
				StatusCategory: jira.StatusCategory{Key: "done"},
			},
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
		},
	}

	result, err := p.detectChanges(context.Background(), issue, lastCheck)
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}

	found := false
	for _, e := range result.events {
		if e.Type == "closed" {
			found = true
		}
	}
	if !found {
		t.Error("expected 'closed' event from status change to Done category")
	}
}

func TestMapStatusTransition_CustomWorkflowNames(t *testing.T) {
	// Regression test: status names are fully customizable per project, so
	// classification must go through statusCategory rather than matching
	// English substrings like "done"/"closed"/"reopen" against the name.
	cases := []struct {
		name       string
		fromStatus string
		fromCat    string
		toStatus   string
		toCat      string
		want       string
	}{
		{"custom done-category name maps to closed", "In Progress", "indeterminate", "Won't Fix", "done", "closed"},
		{"non-English name lacking any recognizable substring is not miscategorized", "Open", "new", "Live", "indeterminate", ""},
		{"transition from a done-category status back to new is reopened", "Won't Fix", "done", "Open", "new", "reopened"},
		{"done-to-done workflow hygiene move is not a second closed", "Done", "done", "Won't Do", "done", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mc := newMockClient()
			mc.statuses[tc.fromStatus] = jira.Status{Name: tc.fromStatus, StatusCategory: jira.StatusCategory{Key: tc.fromCat}}
			mc.statuses[tc.toStatus] = jira.Status{Name: tc.toStatus, StatusCategory: jira.StatusCategory{Key: tc.toCat}}

			p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net"})
			item := jira.ChangeItem{Field: "status", FromString: tc.fromStatus, ToString: tc.toStatus}
			got, err := p.mapStatusTransition(context.Background(), item)
			if err != nil {
				t.Fatalf("mapStatusTransition(%q, %q) error: %v", tc.fromStatus, tc.toStatus, err)
			}
			if got != tc.want {
				t.Errorf("mapStatusTransition(%q, %q) = %q, want %q", tc.fromStatus, tc.toStatus, got, tc.want)
			}
		})
	}
}

func TestMapStatusTransition_PrefersStableID(t *testing.T) {
	// The changelog's stable status IDs survive renames and stay unambiguous
	// where team-managed projects reuse names, so resolution must use the ID
	// when present and only fall back to the display name.
	mc := newMockClient()
	mc.statuses["10001"] = jira.Status{Name: "Completed", StatusCategory: jira.StatusCategory{Key: "done"}}
	mc.statuses["3"] = jira.Status{Name: "In Progress", StatusCategory: jira.StatusCategory{Key: "indeterminate"}}

	p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net"})
	// The historical display names are stale (status since renamed) and are
	// NOT in the mock's status table — only ID resolution can succeed.
	item := jira.ChangeItem{Field: "status", From: "3", FromString: "Old Name", To: "10001", ToString: "Stale Name"}
	got, err := p.mapStatusTransition(context.Background(), item)
	if err != nil {
		t.Fatalf("mapStatusTransition() error: %v", err)
	}
	if got != "closed" {
		t.Errorf("mapStatusTransition() = %q, want %q (resolved via stable IDs)", got, "closed")
	}
}

func TestDetectChanges_StatusResolutionFailure(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-1 * time.Hour)
	changeTime := now.Add(-10 * time.Minute)

	newIssue := func() jira.Issue {
		return jira.Issue{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id"},
				Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
			},
		}
	}
	changelog := []jira.ChangelogEntry{
		{
			ID:      "400",
			Created: changeTime.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
			Items: []jira.ChangeItem{
				{Field: "status", FromString: "Open", ToString: "Done"},
			},
		},
	}

	t.Run("transient error propagates so the issue retries next cycle", func(t *testing.T) {
		mc := newMockClient()
		mc.changelog["PROJ-123"] = changelog
		mc.statuses["Open"] = jira.Status{Name: "Open", StatusCategory: jira.StatusCategory{Key: "new"}}
		mc.statusErr["Done"] = fmt.Errorf("jira api: 429 rate limited")

		p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net"})
		if _, err := p.detectChanges(context.Background(), newIssue(), lastCheck); err == nil {
			t.Error("expected detectChanges to propagate a transient status-resolution error")
		}
	})

	t.Run("deleted status drops the event without failing the issue", func(t *testing.T) {
		mc := newMockClient()
		mc.changelog["PROJ-123"] = changelog
		mc.statuses["Open"] = jira.Status{Name: "Open", StatusCategory: jira.StatusCategory{Key: "new"}}
		// "Done" absent from the mock: GetStatus returns forge.ErrNotFound.

		p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net"})
		result, err := p.detectChanges(context.Background(), newIssue(), lastCheck)
		if err != nil {
			t.Fatalf("detectChanges() error: %v", err)
		}
		for _, e := range result.events {
			if e.Type == "closed" || e.Type == "reopened" {
				t.Errorf("expected no transition event for a deleted status, got %q", e.Type)
			}
		}
		if !result.maxSeen.Equal(changeTime) {
			t.Errorf("maxSeen = %v, want %v", result.maxSeen, changeTime)
		}
	})

	t.Run("forbidden status drops the event without failing the issue", func(t *testing.T) {
		// A 403 can never resolve by retrying under the same credentials,
		// so it must drop the transition (like a 404) rather than
		// propagate — propagating would perpetually block dispatch of the
		// issue's other events.
		mc := newMockClient()
		mc.changelog["PROJ-123"] = changelog
		mc.statuses["Open"] = jira.Status{Name: "Open", StatusCategory: jira.StatusCategory{Key: "new"}}
		mc.statusErr["Done"] = fmt.Errorf("get status Done: %w", forge.ErrForbidden)

		p := New(mc, nil, Options{TargetRepo: "acme/platform", JiraBaseURL: "https://acme.atlassian.net"})
		result, err := p.detectChanges(context.Background(), newIssue(), lastCheck)
		if err != nil {
			t.Fatalf("detectChanges() error: %v (403 must drop, not propagate)", err)
		}
		for _, e := range result.events {
			if e.Type == "closed" || e.Type == "reopened" {
				t.Errorf("expected no transition event for a forbidden status, got %q", e.Type)
			}
		}
	})
}

func TestDetectChanges_UnsupportedFieldAdvancesMaxSeen(t *testing.T) {
	// Regression test: when a changelog entry has only unsupported fields
	// (e.g., "assignee"), detectChanges should still report the timestamp
	// in maxSeen so processIssue can advance lastCheck past it, preventing
	// the poller from stalling on the same updates every cycle.
	now := time.Now().Truncate(time.Second)
	lastCheck := now.Add(-30 * time.Minute)
	mc := newMockClient()

	assigneeChangeTime := now.Add(-10 * time.Minute)
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "300",
			Created: assigneeChangeTime.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
			Items: []jira.ChangeItem{
				{
					Field:      "assignee",
					FromString: "Alice",
					ToString:   "Bob",
				},
			},
		},
	}

	p := New(mc, nil, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})

	issue := jira.Issue{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Labels:   []string{"bug"},
			Reporter: jira.User{AccountID: "reporter-id"},
			Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
		},
	}

	result, err := p.detectChanges(context.Background(), issue, lastCheck)
	if err != nil {
		t.Fatalf("detectChanges() error: %v", err)
	}

	if len(result.events) != 0 {
		t.Errorf("expected 0 routable events for unsupported field, got %d", len(result.events))
	}
	if result.maxSeen.IsZero() {
		t.Fatal("maxSeen should be non-zero for unsupported changelog entries")
	}
	if !result.maxSeen.Equal(assigneeChangeTime) {
		t.Errorf("maxSeen = %v, want %v", result.maxSeen, assigneeChangeTime)
	}
}

func TestParseJiraTimestamp_Formats(t *testing.T) {
	tests := []struct {
		input string
		valid bool
	}{
		{"2026-01-15T10:30:00.000-0500", true},
		{"2026-01-15T10:30:00.000+0000", true},
		{"2026-01-15T10:30:00.000Z", true},
		{"2026-01-15T10:30:00Z", true},
		{"garbage", false},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			_, err := parseJiraTimestamp(tc.input)
			if tc.valid && err != nil {
				t.Errorf("parseJiraTimestamp(%q) unexpected error: %v", tc.input, err)
			}
			if !tc.valid && err == nil {
				t.Errorf("parseJiraTimestamp(%q) expected error, got nil", tc.input)
			}
		})
	}
}

// setLastCheck is a test helper to pre-populate lastCheck for an issue.
func setLastCheck(mc *mockClient, issueKey, owner, repo string, t time.Time) {
	propKey := lastCheckPropertyKey(owner, repo)
	ts, _ := json.Marshal(t.UTC().Format(time.RFC3339Nano))
	if mc.properties[issueKey] == nil {
		mc.properties[issueKey] = make(map[string]json.RawMessage)
	}
	mc.properties[issueKey][propKey] = ts
}

func TestReadLastCheck_NotFound(t *testing.T) {
	mc := newMockClient()
	p := New(mc, nil, Options{TargetRepo: "acme/platform"})

	// No properties set — mock returns forge.ErrNotFound.
	lastCheck, err := p.readLastCheck(context.Background(), "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() should return zero time for missing property, got error: %v", err)
	}
	if !lastCheck.IsZero() {
		t.Errorf("readLastCheck() = %v, want zero time", lastCheck)
	}
}

func TestLastCheck_SubSecondPrecision(t *testing.T) {
	mc := newMockClient()
	p := newTestPoller(mc, nil, Options{TargetRepo: "acme/platform"})

	ctx := context.Background()
	// A recent value (within the backfill window) with sub-second nanos:
	// recent so the untrusted-value clamp in readLastCheck leaves it
	// intact, letting this pin the RFC3339Nano round-trip precision.
	ts := time.Now().Add(-1 * time.Hour).UTC().Truncate(time.Millisecond)

	if err := p.advanceLastCheck(ctx, "PROJ-123", ts); err != nil {
		t.Fatalf("advanceLastCheck() error: %v", err)
	}

	got, err := p.readLastCheck(ctx, "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}

	if !got.Equal(ts) {
		t.Errorf("readLastCheck() = %v, want %v (sub-second precision lost)", got, ts)
	}

	// A comment at the exact same timestamp should NOT pass the After check.
	if ts.After(got) {
		t.Error("timestamp.After(lastCheck) should be false for equal times")
	}
}

func TestRunFirstPoll_NoLockProperty(t *testing.T) {
	// Verifies the full poll cycle works when no entity properties exist
	// (first poll on a fresh issue), which is the forge.ErrNotFound path.
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels:   []string{"bug"},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		labelAdd("50001", jira.User{AccountID: "user1", AccountType: "atlassian"}, now, "ready-for-triage"),
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(dispatches) == 0 {
		t.Error("expected dispatches on first poll with no prior entity properties")
	}
}

func TestRunUnsupportedChangelogField_AdvancesLastCheck(t *testing.T) {
	// Regression test: when a changelog entry contains only unsupported fields
	// (e.g., "assignee"), processIssue should still advance lastCheck so the
	// poller does not re-scan the same updates every cycle.
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Labels:   []string{"bug"},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}

	setLastCheck(mc, "PROJ-123", "acme", "platform", now.Add(-30*time.Minute))

	// Only an unsupported changelog field — should produce zero routable events
	// but still advance lastCheck.
	assigneeChangeTime := now.Add(-10 * time.Minute)
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "300",
			Created: assigneeChangeTime.Format("2006-01-02T15:04:05.000-0700"),
			Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
			Items: []jira.ChangeItem{
				{
					Field:      "assignee",
					FromString: "Alice",
					ToString:   "Bob",
				},
			},
		},
	}

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Verify no dispatches were produced (unsupported field).
	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(data) != "[]\n" {
		t.Errorf("expected empty dispatches for unsupported field change, got %q", string(data))
	}

	// Verify lastCheck was advanced past the changelog entry.
	lastCheck, err := p.readLastCheck(context.Background(), "PROJ-123")
	if err != nil {
		t.Fatalf("readLastCheck() error: %v", err)
	}
	if lastCheck.IsZero() {
		t.Fatal("lastCheck should have been advanced, but is zero")
	}
	if !lastCheck.Equal(assigneeChangeTime) && !lastCheck.After(now.Add(-30*time.Minute)) {
		t.Errorf("lastCheck = %v, expected it to be advanced past the original %v", lastCheck, now.Add(-30*time.Minute))
	}
}

// TestRunPerActorGroupResolution_GroupMatch verifies that an actor who
// belongs to a group assigned to a project role (but is NOT a direct user
// actor) resolves to the correct role via per-actor group lookup,
// overcoming the 100-page group member pagination cap.
func TestRunPerActorGroupResolution_GroupMatch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()

	// Set up role actors: the Developers role has a group, no direct users.
	mc.roleActors = map[string]jira.ProjectRoleActors{
		"Developers": {
			DirectUsers: make(map[string]bool),
			GroupIDs:    []string{"group-devs"},
		},
	}
	// The actor belongs to the group.
	mc.userGroups = map[string][]jira.UserGroupInfo{
		"group-member-user": {
			{Name: "dev-group", GroupID: "group-devs"},
		},
	}

	mc.searchResult = []jira.Issue{
		{
			ID:   "10042",
			Key:  "PROJ-123",
			Self: "https://acme.atlassian.net/rest/api/3/issue/10042",
			Fields: jira.IssueFields{
				Summary: "Test issue",
				Labels:  []string{"bug"},
				Status: jira.Status{
					Name:           "Open",
					StatusCategory: jira.StatusCategory{Key: "new"},
				},
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		authTestLabelAdded("50001", "group-member-user", "ready-for-triage", now),
	}
	// Not a first poll, so the label is the issue's only new event.
	setLastCheck(mc, "PROJ-123", "acme", "platform", now.Add(-30*time.Minute))

	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")

	router := &stubMatcher{agents: []string{"triage"}}
	p := newTestPoller(mc, router, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Verify the actor was resolved to "write" (Developers role) via group.
	if role, ok := membershipOf(p, "PROJ")["group-member-user"]; !ok {
		t.Error("expected group-member-user to be in roleMembership")
	} else if role != "Developers" {
		t.Errorf("roleMembership[group-member-user] = %q, want %q", role, "Developers")
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(dispatches) == 0 {
		t.Error("expected dispatches for group-resolved actor")
	}

	// The stub matcher produces an agent="triage" record for every event.
	// Verify at least one dispatch was produced (the label
	// group-member-user added). Role verification is done above via
	// roleMembership; the matcher stub does not carry actor-level payload.
	var foundTriage bool
	for _, d := range dispatches {
		if d.Agent == "triage" {
			foundTriage = true
			break
		}
	}
	if !foundTriage {
		t.Error("expected a triage dispatch for group-member-user")
	}
}

// TestRunPerActorGroupResolution_HighestPriorityWins verifies that when
// an actor belongs to groups assigned to multiple roles, the highest-
// priority role wins.
func TestRunPerActorGroupResolution_HighestPriorityWins(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()

	mc.roleActors = map[string]jira.ProjectRoleActors{
		"Administrators": {
			DirectUsers: make(map[string]bool),
			GroupIDs:    []string{"group-admins"},
		},
		"Developers": {
			DirectUsers: make(map[string]bool),
			GroupIDs:    []string{"group-devs"},
		},
	}
	// Actor belongs to both groups.
	mc.userGroups = map[string][]jira.UserGroupInfo{
		"dual-group-user": {
			{Name: "dev-group", GroupID: "group-devs"},
			{Name: "admin-group", GroupID: "group-admins"},
		},
	}

	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		authTestLabelAdded("50001", "dual-group-user", "ready-for-triage", now),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	if role := membershipOf(p, "PROJ")["dual-group-user"]; role != "Administrators" {
		t.Errorf("roleMembership[dual-group-user] = %q, want %q (highest priority)", role, "Administrators")
	}
}

// TestRunPerActorGroupResolution_DirectPlusGroupPriority verifies that an
// actor who is a direct member of a lower-priority role AND a member of
// a group mapped to a higher-priority role resolves to the higher
// priority role, rather than being capped at the direct assignment (see
// PR #6048 review).
func TestRunPerActorGroupResolution_DirectPlusGroupPriority(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()

	mc.roleActors = map[string]jira.ProjectRoleActors{
		"Developers": {
			DirectUsers: map[string]bool{"dev-and-admin-user": true},
		},
		"Administrators": {
			DirectUsers: make(map[string]bool),
			GroupIDs:    []string{"group-admins"},
		},
	}
	// The actor is also a member of the Administrators-mapped group.
	mc.userGroups = map[string][]jira.UserGroupInfo{
		"dev-and-admin-user": {
			{Name: "admin-group", GroupID: "group-admins"},
		},
	}

	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		authTestLabelAdded("50001", "dev-and-admin-user", "ready-for-triage", now),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	if role := membershipOf(p, "PROJ")["dev-and-admin-user"]; role != "Administrators" {
		t.Errorf("roleMembership[dev-and-admin-user] = %q, want %q (direct Developers + group Administrators should upgrade)", role, "Administrators")
	}
}

// TestRunPerActorGroupResolution_NoGroupMatch verifies that an actor
// not in any project-role group resolves to "external".
func TestRunPerActorGroupResolution_NoGroupMatch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()

	mc.roleActors = map[string]jira.ProjectRoleActors{
		"Developers": {
			DirectUsers: make(map[string]bool),
			GroupIDs:    []string{"group-devs"},
		},
	}
	// Actor belongs to a different group that is NOT assigned to any role.
	mc.userGroups = map[string][]jira.UserGroupInfo{
		"outsider-user": {
			{Name: "other-group", GroupID: "group-other"},
		},
	}

	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		authTestLabelAdded("50001", "outsider-user", "ready-for-triage", now),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	if _, ok := membershipOf(p, "PROJ")["outsider-user"]; ok {
		t.Error("expected outsider-user to NOT be in roleMembership")
	}
}

// TestRunPerActorGroupResolution_APIError verifies that a GetUserGroups
// error for even one actor fails the issue closed (Run() returns an
// error, checkpoint untouched, retried next cycle) rather than silently
// leaving that actor unresolved (defaulting to "external" in resolveRole)
// and dispatching their event anyway with an unrecoverable privilege
// downgrade for this cycle (see PR #6048 review).
func TestRunPerActorGroupResolution_APIError(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()

	// direct-user and reporter-id are direct Developers members, but a
	// direct assignment doesn't rule out also being in a higher-priority
	// group, so they're still checked. Two group users: one whose lookup
	// fails, one succeeds.
	mc.roleActors = map[string]jira.ProjectRoleActors{
		"Developers": {
			DirectUsers: map[string]bool{
				"direct-user": true,
				"reporter-id": true,
			},
			GroupIDs: []string{"group-devs"},
		},
	}
	// Per-actor error: only group-user-fail fails.
	mc.userGroupsErrs = map[string]error{
		"group-user-fail": fmt.Errorf("jira api: 503 service unavailable"),
	}
	// group-user-ok succeeds and resolves via group membership.
	mc.userGroups = map[string][]jira.UserGroupInfo{
		"group-user-ok": {
			{Name: "dev-group", GroupID: "group-devs"},
		},
	}

	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		authTestLabelAdded("1", "direct-user", "ready-for-triage", now),
		authTestLabelAdded("2", "group-user-fail", "ready-for-triage", now.Add(1*time.Second)),
		authTestLabelAdded("3", "group-user-ok", "ready-for-triage", now.Add(2*time.Second)),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	// Should fail closed: even one actor's lookup failure fails this
	// issue's processing, so it's retried next cycle instead of silently
	// dispatching a downgraded role for the failed actor.
	if err := p.Run(context.Background()); err == nil {
		t.Fatal("expected Run() to fail when any actor group lookup fails (fail-closed)")
	}

	// group-user-fail should NOT be in roleMembership (API failed).
	if _, ok := membershipOf(p, "PROJ")["group-user-fail"]; ok {
		t.Error("expected group-user-fail to NOT be in roleMembership after API error")
	}
}

// TestRunPerActorGroupResolution_AllActorsAPIError verifies that when
// ALL per-actor group lookups fail, the error propagates and the issue
// processing fails.
func TestRunPerActorGroupResolution_AllActorsAPIError(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()

	mc.roleActors = map[string]jira.ProjectRoleActors{
		"Developers": {
			DirectUsers: make(map[string]bool),
			GroupIDs:    []string{"group-devs"},
		},
	}
	mc.userGroupsErr = fmt.Errorf("jira api: 503 service unavailable")

	mc.searchResult = []jira.Issue{
		{
			ID:  "10042",
			Key: "PROJ-123",
			Fields: jira.IssueFields{
				Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
				Created:  now.Add(-1 * time.Hour).Format("2006-01-02T15:04:05.000-0700"),
				Updated:  now.Format("2006-01-02T15:04:05.000-0700"),
			},
		},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		authTestLabelAdded("1", "unknown-user", "ready-for-triage", now),
	}

	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})

	// Should fail because ALL actors have errors and only 1 issue → all failed.
	if err := p.Run(context.Background()); err == nil {
		t.Fatal("expected Run() to fail when all actor group lookups fail for all issues")
	}
}

func TestPoller_DispatchesStructuredEventPayload(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "dispatches.json")
	p := &Poller{
		dispatches: []DispatchRecord{
			{
				Agent:        "code",
				Role:         "code",
				SourceRepo:   "acme/platform",
				EventType:    "comment_added",
				EventPayload: json.RawMessage(`{"entity":{"key":"PROJ-123"},"comment":{"id":"comment-456"},"pull_request":{"head":{"sha":"abc1234"}}}`),
				StatusRepo:   "acme/platform",
				StatusNumber: "100",
			},
		},
	}

	if err := WriteDispatchFile(outputPath, p.dispatches); err != nil {
		t.Fatalf("WriteDispatchFile: %v", err)
	}

	content, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read dispatches: %v", err)
	}

	// Ensure event_payload was marshaled as an unescaped object, not a JSON string literal.
	if strings.Contains(string(content), `"event_payload": "{\`) {
		t.Errorf("event_payload is string-escaped, want structured JSON object:\n%s", string(content))
	}
	if !strings.Contains(string(content), `"event_payload": {`) {
		t.Errorf("event_payload missing structured object format:\n%s", string(content))
	}

	// Verify unmarshaling into a matrix slice of maps (matching GitHub Actions strategy matrix)
	var matrix []map[string]any
	if err := json.Unmarshal(content, &matrix); err != nil {
		t.Fatalf("unmarshal into matrix: %v", err)
	}
	if len(matrix) != 1 {
		t.Fatalf("matrix len = %d, want 1", len(matrix))
	}
	payloadMap, ok := matrix[0]["event_payload"].(map[string]any)
	if !ok {
		t.Fatalf("event_payload is type %T, want map[string]any", matrix[0]["event_payload"])
	}
	commentMap, ok := payloadMap["comment"].(map[string]any)
	if !ok || commentMap["id"] != "comment-456" {
		t.Errorf("payloadMap[comment][id] = %v, want comment-456", payloadMap["comment"])
	}
	prMap, ok := payloadMap["pull_request"].(map[string]any)
	if !ok {
		t.Fatalf("payloadMap[pull_request] is type %T, want map[string]any", payloadMap["pull_request"])
	}
	headMap, ok := prMap["head"].(map[string]any)
	if !ok || headMap["sha"] != "abc1234" {
		t.Errorf("payloadMap[pull_request][head][sha] = %v, want abc1234", headMap["sha"])
	}
}
