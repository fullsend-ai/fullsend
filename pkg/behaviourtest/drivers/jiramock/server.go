// Package jiramock provides a stateful mock Jira REST API server for
// behaviour tests. The mock implements the endpoints that jira.LiveClient calls,
// backed by in-memory state that step definitions manipulate between requests.
package jiramock

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// State holds the mutable mock data. All methods are safe for concurrent use.
type State struct {
	mu         sync.Mutex
	issues     map[string]*jira.Issue                // key → issue
	comments   map[string][]jira.Comment             // issueKey → comments
	changelog  map[string][]jira.ChangelogEntry      // issueKey → changelog
	properties map[string]map[string]json.RawMessage // issueKey → propKey → value
	nextID     int
	roleGroups map[string]string   // role name → group ID, for roles backed by a group actor (in addition to the canned "Developers" direct-user role)
	userGroups map[string][]string // accountID → group IDs, backing GET /user/groups
	editClock  func() time.Time    // when a label edit sent to the API is recorded
}

// testChanger is the author of the label changes tests make through State.
var testChanger = jira.User{
	AccountID:   "changer-001",
	DisplayName: "Test Changer",
	AccountType: "atlassian",
	Active:      true,
}

// apiUser is the account /myself reports, and so the author of the label
// edits sent to the API.
var apiUser = jira.User{
	AccountID:   "bot-001",
	DisplayName: "Fullsend Bot",
	AccountType: "app",
	Active:      true,
}

// jiraTimeLayout is the timestamp format Jira Cloud serves.
const jiraTimeLayout = "2006-01-02T15:04:05.000-0700"

// coordLabelPredicateRe matches the label predicate of the search for a
// coordination label (ADR 0186) and captures the label.
var coordLabelPredicateRe = regexp.MustCompile(`labels = "((?i:candidate|lead|retry|target|force-target):[^"]*)"`)

// updatedOrderRe matches an ORDER BY clause whose first key is updated,
// unquoted and not its updatedDate alias, and captures its direction.
var updatedOrderRe = regexp.MustCompile(`(?i)^order\s+by\s+updated(?:\s+(asc|desc))?\s*(?:,|$)`)

// AddIssue inserts an issue with the given key and labels. A synthetic
// numeric ID and creation time are assigned automatically, and updated
// starts equal to created; the activity helpers move it forward as Jira
// does, while entity property calls leave it alone. An issue without
// labels is served with an empty list, as Jira Cloud was observed serving it
// (checked 2026-11-01). The issue reports the project its key names, as
// Jira reports an issue's project.
func (s *State) AddIssue(key string, labels []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if labels == nil {
		labels = []string{}
	}

	s.nextID++
	id := strconv.Itoa(s.nextID + 10000)
	created := time.Now().Add(-1 * time.Hour).Format(jiraTimeLayout)
	project, _, _ := strings.Cut(key, "-")

	s.issues[key] = &jira.Issue{
		ID:  id,
		Key: key,
		Fields: jira.IssueFields{
			Summary: "Test issue " + key,
			Project: &jira.ProjectRef{Key: project},
			Status: jira.Status{
				Name:           "Open",
				StatusCategory: jira.StatusCategory{Key: "new"},
			},
			Labels: labels,
			Reporter: jira.User{
				AccountID:   "reporter-001",
				DisplayName: "Test Reporter",
				AccountType: "atlassian",
				Active:      true,
			},
			Created: created,
			Updated: created,
		},
	}
}

// SetIssueID replaces the synthetic numeric ID of an issue added with
// AddIssue, so a test can serve an issue whose ID fullsend cannot map.
// It reports whether the issue exists.
func (s *State) SetIssueID(key, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	issue, ok := s.issues[key]
	if ok {
		issue.ID = id
	}
	return ok
}

// AddComment appends a comment to the given issue. The comment is authored
// by a canned human user (not a bot).
func (s *State) AddComment(issueKey, body string) {
	s.AddCommentFromActor(issueKey, body, "commenter-001", "Test Commenter")
}

// AddCommentFromActor appends a comment to the given issue, authored by
// the given account, for tests that need a comment from an actor other
// than the default canned commenter.
func (s *State) AddCommentFromActor(issueKey, body, accountID, displayName string) {
	s.AddCommentFromActorAt(issueKey, body, accountID, displayName, time.Now())
}

// AddCommentFromActorAt is AddCommentFromActor with an explicit creation
// time. Tests that run several poll cycles use it to place each comment
// before the poller's change-detection safety margin and after the
// previous cycle's checkpoint.
func (s *State) AddCommentFromActorAt(issueKey, body, accountID, displayName string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := strconv.Itoa(len(s.comments[issueKey]) + 1)
	now := at.Format(jiraTimeLayout)
	if issue, ok := s.issues[issueKey]; ok {
		touch(issue, at)
	}

	s.comments[issueKey] = append(s.comments[issueKey], jira.Comment{
		ID:   id,
		Body: body,
		Author: jira.User{
			AccountID:   accountID,
			DisplayName: displayName,
			AccountType: "atlassian",
			Active:      true,
		},
		Created: now,
		Updated: now,
	})
}

// SetRoleGroup registers a project role as backed by the given group ID,
// in addition to the canned "Developers" role (whose direct users are
// commenter-001 and changer-001). Backs GET /project/{key}/role[/{id}]
// with a group-actor role, for testing per-actor group-based role
// resolution (GetProjectRoleActors + GetUserGroups) end-to-end.
func (s *State) SetRoleGroup(roleName, groupID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.roleGroups == nil {
		s.roleGroups = make(map[string]string)
	}
	s.roleGroups[roleName] = groupID
}

// SetUserGroups registers the groups a Jira user belongs to, backing
// GET /user/groups for per-actor role resolution.
func (s *State) SetUserGroups(accountID string, groupIDs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userGroups == nil {
		s.userGroups = make(map[string][]string)
	}
	s.userGroups[accountID] = groupIDs
}

// Labels returns the issue's current label list.
func (s *State) Labels(issueKey string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	issue, ok := s.issues[issueKey]
	if !ok {
		return nil
	}
	return issue.Fields.Labels
}

// SetIssueLabels replaces an issue's label list without recording a
// changelog entry. Scenarios that need a large label state (for example the
// dispatch transport's labels bound) use it to place the labels at issue
// creation time rather than emitting one label-change event per label.
func (s *State) SetIssueLabels(issueKey string, labels []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	issue, ok := s.issues[issueKey]
	if !ok {
		return
	}
	issue.Fields.Labels = labels
}

// AddLabelChange appends a changelog entry representing a label addition
// and updates the issue's label list.
func (s *State) AddLabelChange(issueKey, label string) {
	s.AddLabelChangeAt(issueKey, label, time.Now())
}

// AddLabelChangeAt is AddLabelChange with an explicit changelog time.
func (s *State) AddLabelChangeAt(issueKey, label string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	issue, ok := s.issues[issueKey]
	if !ok {
		return
	}

	s.recordLabels(issue, append(issue.Fields.Labels, label), testChanger, at)
}

// RemoveLabelChange appends a changelog entry representing a label removal
// and updates the issue's label list.
func (s *State) RemoveLabelChange(issueKey, label string) {
	s.RemoveLabelChangeAt(issueKey, label, time.Now())
}

// RemoveLabelChangeAt is RemoveLabelChange with an explicit changelog time.
// It records nothing when the issue does not carry label.
func (s *State) RemoveLabelChangeAt(issueKey, label string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	issue, ok := s.issues[issueKey]
	if !ok || !slices.Contains(issue.Fields.Labels, label) {
		return
	}

	s.recordLabels(issue, withoutLabel(issue.Fields.Labels, label), testChanger, at)
}

// SetEditClock replaces time.Now as the time source for label edits and
// comments sent to the API, for tests that place their activity in the past. now is called
// once per edit that changes the issue, on the goroutine that serves the
// request and before the client gets the answer. The state is locked during
// the call, so calls never overlap and now must not call State methods.
func (s *State) SetEditClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.editClock = now
}

// Comments returns a copy of the issue's comments, oldest first.
func (s *State) Comments(issueKey string) []jira.Comment {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.comments[issueKey])
}

// recordLabels replaces the issue's labels and appends the changelog entry
// Jira writes for the change. The caller holds s.mu.
func (s *State) recordLabels(issue *jira.Issue, labels []string, author jira.User, at time.Time) {
	touch(issue, at)
	s.changelog[issue.Key] = append(s.changelog[issue.Key], jira.ChangelogEntry{
		ID:      strconv.Itoa(len(s.changelog[issue.Key]) + 1),
		Author:  author,
		Created: at.Format(jiraTimeLayout),
		Items: []jira.ChangeItem{
			{
				Field:      "labels",
				FromString: strings.Join(issue.Fields.Labels, " "),
				ToString:   strings.Join(labels, " "),
			},
		},
	})
	issue.Fields.Labels = labels
}

// withoutLabel returns a copy of labels without label.
func withoutLabel(labels []string, label string) []string {
	return slices.DeleteFunc(slices.Clone(labels), func(l string) bool { return l == label })
}

// touch moves the issue's updated value forward to at, never back. The
// caller holds s.mu.
func touch(issue *jira.Issue, at time.Time) {
	if cur, err := time.Parse(jiraTimeLayout, issue.Fields.Updated); err == nil && !at.After(cur) {
		return
	}
	issue.Fields.Updated = at.Format(jiraTimeLayout)
}

// NewServer creates a mock Jira REST API server and returns the httptest
// server and its backing state. The caller should defer srv.Close().
func NewServer() (*httptest.Server, *State) {
	state := &State{
		issues:     make(map[string]*jira.Issue),
		comments:   make(map[string][]jira.Comment),
		changelog:  make(map[string][]jira.ChangelogEntry),
		properties: make(map[string]map[string]json.RawMessage),
		editClock:  time.Now,
	}

	mux := http.NewServeMux()
	registerHandlers(mux, state)
	srv := httptest.NewServer(requireAuth(mux))
	return srv, state
}

// requireAuth rejects requests without a plausible Basic or Bearer
// Authorization header, mirroring the auth methods jira.LiveClient
// supports. This catches misconfiguration in the real client early,
// since a request with no auth header would otherwise be served
// identically to an authenticated one.
func requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Basic ") && !strings.HasPrefix(auth, "Bearer ") {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"errorMessages": []string{"Unauthorized"},
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func registerHandlers(mux *http.ServeMux, s *State) {
	mux.HandleFunc("/rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
		handleSearch(w, r, s)
	})
	mux.HandleFunc("/rest/api/3/myself", func(w http.ResponseWriter, r *http.Request) {
		handleMyself(w, r)
	})
	// Catch-all for /rest/api/3/ routes using path-based dispatch.
	mux.HandleFunc("/rest/api/3/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/rest/api/3/")
		handleAPIRoute(w, r, s, path)
	})
}

func handleSearch(w http.ResponseWriter, r *http.Request, s *State) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Like Jira, return each requested entity property an issue has. A
	// body the mock cannot read names no properties and no order.
	var req struct {
		JQL        string   `json:"jql"`
		Properties []string `json:"properties"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	// The mock applies one JQL predicate: the search for a coordination
	// label of a shared Jira project (ADR 0186), which keeps only the
	// issues that carry that label, compared without regard to case. Every
	// other query gets every issue.
	labelOnly := ""
	if m := coordLabelPredicateRe.FindStringSubmatch(req.JQL); m != nil {
		labelOnly = m[1]
	}

	s.mu.Lock()
	issues := make([]jira.Issue, 0, len(s.issues))
	for _, issue := range s.issues {
		if labelOnly != "" && !slices.ContainsFunc(issue.Fields.Labels, func(l string) bool { return strings.EqualFold(l, labelOnly) }) {
			continue
		}
		row := *issue
		for _, key := range req.Properties {
			if v, ok := s.properties[row.Key][key]; ok {
				if row.Properties == nil {
					row.Properties = make(map[string]json.RawMessage)
				}
				row.Properties[key] = append(json.RawMessage(nil), v...)
			}
		}
		issues = append(issues, row)
	}
	s.mu.Unlock()

	// Like Jira, sort the rows by updated when the first key of the
	// query's ORDER BY is an unquoted updated: oldest change first for
	// ASC, and newest first for DESC or no direction, which Jira sorts
	// newest first (see newestChangeFirstRe in internal/jirapoll). The
	// mock ignores any second sort key: rows with the same updated come in
	// byte order of the key, the mock's own choice. Any other query,
	// including one that sorts by "updated" or updatedDate, gets the rows
	// in map order, which Go randomizes on every search.
	_, orderBy := config.SplitJQLOrderBy(req.JQL)
	if m := updatedOrderRe.FindStringSubmatch(orderBy); m != nil {
		dir := -1
		if strings.EqualFold(m[1], "asc") {
			dir = 1
		}
		slices.SortFunc(issues, func(a, b jira.Issue) int {
			ta, _ := time.Parse(jiraTimeLayout, a.Fields.Updated)
			tb, _ := time.Parse(jiraTimeLayout, b.Fields.Updated)
			return cmp.Or(dir*ta.Compare(tb), strings.Compare(a.Key, b.Key))
		})
	}

	writeJSON(w, http.StatusOK, jira.SearchResult{
		Issues: issues,
		IsLast: true,
	})
}

func handleMyself(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, apiUser)
}

func handleAPIRoute(w http.ResponseWriter, r *http.Request, s *State, path string) {
	// /issue/{key}/comment
	// /issue/{key}/changelog
	// /issue/{key}/properties/{propKey}
	// /project/{key}/role
	// /project/{key}/role/{id}
	// /user/groups

	parts := strings.Split(path, "/")

	if len(parts) >= 2 && parts[0] == "project" {
		handleProjectRoute(w, r, s, parts)
		return
	}

	if len(parts) >= 2 && parts[0] == "issue" {
		handleIssueRoute(w, r, s, parts)
		return
	}

	if len(parts) >= 2 && parts[0] == "user" && parts[1] == "groups" {
		handleUserGroups(w, r, s)
		return
	}

	http.NotFound(w, r)
}

// groupBackedRoleNames returns the names of roles registered via
// SetRoleGroup, sorted for deterministic role-ID assignment across the
// separate list and detail requests below.
func groupBackedRoleNames(s *State) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.roleGroups))
	for name := range s.roleGroups {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func handleProjectRoute(w http.ResponseWriter, _ *http.Request, s *State, parts []string) {
	// GET /project/{key}/role → role list
	// GET /project/{key}/role/{id} → role detail
	if len(parts) < 3 || parts[2] != "role" {
		http.NotFound(w, nil)
		return
	}

	// Group-backed roles registered via SetRoleGroup get role IDs
	// starting at 10002, assigned in sorted-name order so the list and
	// detail responses agree on which ID maps to which role.
	groupRoleNames := groupBackedRoleNames(s)

	if len(parts) == 3 {
		roleList := jira.ProjectRoleList{
			"Developers": fmt.Sprintf("http://localhost/rest/api/3/project/%s/role/10001", parts[1]),
		}
		for i, name := range groupRoleNames {
			roleList[name] = fmt.Sprintf("http://localhost/rest/api/3/project/%s/role/%d", parts[1], 10002+i)
		}
		writeJSON(w, http.StatusOK, roleList)
		return
	}

	if len(parts) == 4 {
		if parts[3] == "10001" {
			// Role detail — return the commenter and changer as developers.
			writeJSON(w, http.StatusOK, jira.ProjectRoleDetail{
				Name: "Developers",
				Actors: []jira.RoleActor{
					{
						ID:          1,
						DisplayName: "Test Commenter",
						Type:        "atlassian-user-role-actor",
						ActorUser:   &jira.RoleActorUser{AccountID: "commenter-001"},
					},
					{
						ID:          2,
						DisplayName: "Test Changer",
						Type:        "atlassian-user-role-actor",
						ActorUser:   &jira.RoleActorUser{AccountID: "changer-001"},
					},
				},
			})
			return
		}
		for i, name := range groupRoleNames {
			if parts[3] == strconv.Itoa(10002+i) {
				s.mu.Lock()
				groupID := s.roleGroups[name]
				s.mu.Unlock()
				writeJSON(w, http.StatusOK, jira.ProjectRoleDetail{
					Name: name,
					Actors: []jira.RoleActor{
						{
							ID:          3,
							DisplayName: name + "-group",
							Type:        "atlassian-group-role-actor",
							ActorGroup:  &jira.RoleActorGroup{GroupID: groupID, Name: name + "-group"},
						},
					},
				})
				return
			}
		}
	}
	http.NotFound(w, nil)
}

func handleUserGroups(w http.ResponseWriter, r *http.Request, s *State) {
	accountID := r.URL.Query().Get("accountId")
	s.mu.Lock()
	groupIDs := s.userGroups[accountID]
	s.mu.Unlock()

	groups := make([]jira.UserGroupInfo, 0, len(groupIDs))
	for _, gid := range groupIDs {
		groups = append(groups, jira.UserGroupInfo{GroupID: gid, Name: gid})
	}
	writeJSON(w, http.StatusOK, groups)
}

func handleIssueRoute(w http.ResponseWriter, r *http.Request, s *State, parts []string) {
	issueKey := parts[1]

	if len(parts) == 2 {
		switch r.Method {
		case http.MethodGet:
			handleGetIssue(w, s, issueKey)
		case http.MethodPut:
			handleEditIssue(w, r, s, issueKey)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	switch parts[2] {
	case "comment":
		if r.Method == http.MethodPost {
			handleCreateComment(w, r, s, issueKey)
			return
		}
		handleComments(w, r, s, issueKey)
	case "changelog":
		handleChangelog(w, s, issueKey)
	case "properties":
		if len(parts) < 4 {
			http.NotFound(w, r)
			return
		}
		propKey := strings.Join(parts[3:], "/")
		handleProperty(w, r, s, issueKey, propKey)
	default:
		http.NotFound(w, r)
	}
}

func handleGetIssue(w http.ResponseWriter, s *State, key string) {
	s.mu.Lock()
	var issue jira.Issue
	stored, ok := s.issues[key]
	if ok {
		// Copy under the lock, as handleSearch does: the State helpers
		// write the stored issue's fields.
		issue = *stored
	}
	s.mu.Unlock()

	if !ok {
		writeIssueNotFound(w)
		return
	}
	writeJSON(w, http.StatusOK, issue)
}

// handleEditIssue applies the add and remove operations of update.labels,
// which AddIssueLabel and RemoveIssueLabel send. Like Jira, it writes one
// changelog entry per request and none when the labels stay the same. Any
// other edit gets a 400, so a test cannot pass on an edit the mock ignored.
func handleEditIssue(w http.ResponseWriter, r *http.Request, s *State, key string) {
	type labelOp struct {
		Add    string `json:"add"`
		Remove string `json:"remove"`
	}
	var req struct {
		Update struct {
			Labels []labelOp `json:"labels"`
		} `json:"update"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "jiramock applies only update.labels add and remove: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Update.Labels) == 0 || slices.Contains(req.Update.Labels, labelOp{}) || !errors.Is(dec.Decode(new(any)), io.EOF) {
		http.Error(w, "jiramock needs update.labels operations that each add or remove a label, and nothing after them", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	issue, ok := s.issues[key]
	if !ok {
		writeIssueNotFound(w)
		return
	}
	labels := slices.Clone(issue.Fields.Labels)
	for _, op := range req.Update.Labels {
		if op.Remove != "" {
			labels = withoutLabel(labels, op.Remove)
		}
		if op.Add != "" && !slices.Contains(labels, op.Add) {
			labels = append(labels, op.Add)
		}
	}
	if !slices.Equal(labels, issue.Fields.Labels) {
		s.recordLabels(issue, labels, apiUser, s.editClock())
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeIssueNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"errorMessages": []string{"Issue does not exist"},
	})
}

// handleCreateComment stores a comment posted to the API, authored by the
// API account, with its body (ADF, as sent) and entity properties, the way
// CreateCommentWithProperties writes and then finds it.
func handleCreateComment(w http.ResponseWriter, r *http.Request, s *State, issueKey string) {
	var req struct {
		Body       any                    `json:"body"`
		Properties []jira.CommentProperty `json:"properties"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || req.Body == nil {
		http.Error(w, "jiramock needs a comment body", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	issue, ok := s.issues[issueKey]
	if !ok {
		writeIssueNotFound(w)
		return
	}
	at := s.editClock()
	touch(issue, at)
	comment := jira.Comment{
		ID:         strconv.Itoa(len(s.comments[issueKey]) + 1),
		Body:       req.Body,
		Author:     apiUser,
		Created:    at.Format(jiraTimeLayout),
		Updated:    at.Format(jiraTimeLayout),
		Properties: req.Properties,
	}
	s.comments[issueKey] = append(s.comments[issueKey], comment)
	writeJSON(w, http.StatusCreated, comment)
}

// handleComments serves an issue's comments oldest first, or newest first
// for orderBy=-created, as ListNewestComments asks.
func handleComments(w http.ResponseWriter, r *http.Request, s *State, issueKey string) {
	s.mu.Lock()
	comments := slices.Clone(s.comments[issueKey])
	s.mu.Unlock()

	if comments == nil {
		comments = []jira.Comment{}
	}
	if r.URL.Query().Get("orderBy") == "-created" {
		slices.Reverse(comments)
	}

	writeJSON(w, http.StatusOK, jira.CommentPage{
		Comments:   comments,
		Total:      len(comments),
		MaxResults: 100,
		StartAt:    0,
	})
}

func handleChangelog(w http.ResponseWriter, s *State, issueKey string) {
	s.mu.Lock()
	entries := s.changelog[issueKey]
	s.mu.Unlock()

	if entries == nil {
		entries = []jira.ChangelogEntry{}
	}

	writeJSON(w, http.StatusOK, struct {
		Values     []jira.ChangelogEntry `json:"values"`
		Total      int                   `json:"total"`
		MaxResults int                   `json:"maxResults"`
		StartAt    int                   `json:"startAt"`
		IsLast     bool                  `json:"isLast"`
	}{
		Values:     entries,
		Total:      len(entries),
		MaxResults: 100,
		StartAt:    0,
		IsLast:     true,
	})
}

func handleProperty(w http.ResponseWriter, r *http.Request, s *State, issueKey, propKey string) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		props := s.properties[issueKey]
		var val json.RawMessage
		if props != nil {
			val = props[propKey]
		}
		s.mu.Unlock()

		if val == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"errorMessages": []string{fmt.Sprintf("Property '%s' not found", propKey)},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"key":   propKey,
			"value": json.RawMessage(val),
		})

	case http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		if s.properties[issueKey] == nil {
			s.properties[issueKey] = make(map[string]json.RawMessage)
		}
		s.properties[issueKey][propKey] = json.RawMessage(body)
		s.mu.Unlock()

		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		s.mu.Lock()
		if props := s.properties[issueKey]; props != nil {
			delete(props, propKey)
		}
		s.mu.Unlock()

		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
