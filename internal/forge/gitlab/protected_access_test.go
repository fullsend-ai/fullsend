package gitlab

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listProtectedRule(t *testing.T, rule map[string]any) (push, merge []bool, pushMissing, mergeMissing bool, rulePtr any) {
	t.Helper()
	client, mux := setupTest(t)
	handlerCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		handlerCalled = true
		writeJSON(t, w, http.StatusOK, []map[string]any{rule})
	})
	rules, err := client.ListProtectedBranches(context.Background(), "myorg", "myrepo")
	require.NoError(t, err)
	assert.True(t, handlerCalled, "handler was not called — URL path mismatch")
	require.Len(t, rules, 1)
	for _, g := range rules[0].PushAccessLevels {
		push = append(push, g.UnresolvedPrincipal)
	}
	for _, g := range rules[0].MergeAccessLevels {
		merge = append(merge, g.UnresolvedPrincipal)
	}
	return push, merge, rules[0].PushAccessLevelsMissing, rules[0].MergeAccessLevelsMissing, rules[0]
}

// A grant to a principal GitLab does not identify must stay marked as such,
// instead of collapsing into a principal-less grant (often level 0, "No one").
func TestListProtectedBranches_PreservesUnresolvedPrincipal(t *testing.T) {
	push, merge, pushMissing, mergeMissing, _ := listProtectedRule(t, map[string]any{
		"name": "release",
		"push_access_levels": []map[string]any{
			{"id": 1, "access_level": 0, "access_level_description": "No one", "user_id": nil, "group_id": nil},
			{"id": 2, "access_level": 0, "access_level_description": "Hidden Group", "user_id": nil, "group_id": nil},
			{"id": 3, "access_level": 40, "access_level_description": "Some deploy key", "deploy_key_id": nil},
			{"id": 4, "access_level": 0, "user_id": nil, "group_id": nil},
		},
		"merge_access_levels": []map[string]any{
			{"id": 5, "access_level": 40, "access_level_description": "Maintainers", "user_id": nil, "group_id": nil},
			{"id": 6, "access_level": 30, "access_level_description": "Developers + Maintainers"},
			{"id": 7, "access_level": 40, "access_level_description": "Alice", "user_id": 12},
			{"id": 8, "access_level": 0, "access_level_description": "Visible Group", "group_id": 9},
			{"id": 9, "access_level": 30, "access_level_description": "Maintainers"},
		},
	})
	assert.False(t, pushMissing)
	assert.False(t, mergeMissing)
	assert.Equal(t, []bool{false, true, true, true}, push,
		"explicit No one stays resolved; a named hidden principal, a hidden deploy key and a null ID without a role description are unresolved")
	assert.Equal(t, []bool{false, false, false, false, true}, merge,
		"role grants and grants with a resolved principal are resolved; a description that does not fit the level is unresolved")
}

// These pin the shapes GitLab really sends (gitlab-org/gitlab@95677df3): a
// hidden group or deploy key has a null ID and the generic label "Group" or
// "Deploy key", user IDs are never hidden, and a role grant carries exactly
// GitLab's human_access_levels label for its level.
func TestListProtectedBranches_PrincipalAndRoleShapes(t *testing.T) {
	cases := map[string]struct {
		grant          map[string]any
		wantUnresolved bool
		wantGroupID    int
	}{
		"hidden group": {
			grant:          map[string]any{"id": 1, "access_level": 40, "access_level_description": "Group", "group_id": nil},
			wantUnresolved: true,
		},
		"hidden deploy key": {
			grant:          map[string]any{"id": 1, "access_level": 40, "access_level_description": "Deploy key", "deploy_key_id": nil},
			wantUnresolved: true,
		},
		"visible group named Maintainers": {
			grant:       map[string]any{"id": 1, "access_level": 40, "access_level_description": "Maintainers", "group_id": 7},
			wantGroupID: 7,
		},
		"Maintainers label at level 30": {
			grant:          map[string]any{"id": 1, "access_level": 30, "access_level_description": "Maintainers"},
			wantUnresolved: true,
		},
		"wrong-case label at level 40": {
			grant:          map[string]any{"id": 1, "access_level": 40, "access_level_description": "maintainers"},
			wantUnresolved: true,
		},
		"empty description": {
			grant:          map[string]any{"id": 1, "access_level": 40, "access_level_description": ""},
			wantUnresolved: true,
		},
		"missing description": {
			grant:          map[string]any{"id": 1, "access_level": 40},
			wantUnresolved: true,
		},
		"level 50 is not a protected-branch role": {
			grant:          map[string]any{"id": 1, "access_level": 50, "access_level_description": "Owners"},
			wantUnresolved: true,
		},
		"alias label": {
			grant:          map[string]any{"id": 1, "access_level": 30, "access_level_description": "Developers"},
			wantUnresolved: true,
		},
		"No one at level 0":                 {grant: map[string]any{"id": 1, "access_level": 0, "access_level_description": "No one"}},
		"Developers + Maintainers at 30":    {grant: map[string]any{"id": 1, "access_level": 30, "access_level_description": "Developers + Maintainers"}},
		"Maintainers at level 40":           {grant: map[string]any{"id": 1, "access_level": 40, "access_level_description": "Maintainers"}},
		"Instance admins at level 60":       {grant: map[string]any{"id": 1, "access_level": 60, "access_level_description": "Instance admins"}},
		"role grant with explicit null IDs": {grant: map[string]any{"id": 1, "access_level": 40, "access_level_description": "Maintainers", "user_id": nil, "group_id": nil, "deploy_key_id": nil}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client, mux := setupTest(t)
			handlerCalled := false
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
				handlerCalled = true
				writeJSON(t, w, http.StatusOK, []map[string]any{{
					"name":                "release",
					"push_access_levels":  []map[string]any{tc.grant},
					"merge_access_levels": []map[string]any{tc.grant},
				}})
			})
			rules, err := client.ListProtectedBranches(context.Background(), "myorg", "myrepo")
			require.NoError(t, err)
			assert.True(t, handlerCalled, "handler was not called — URL path mismatch")
			require.Len(t, rules, 1)
			require.Len(t, rules[0].PushAccessLevels, 1)
			got := rules[0].PushAccessLevels[0]
			assert.Equal(t, tc.wantUnresolved, got.UnresolvedPrincipal)
			assert.Equal(t, tc.wantGroupID, got.GroupID)
		})
	}
}

func TestListProtectedBranches_ExplicitNoOneGrantIsNotUnresolved(t *testing.T) {
	push, merge, _, _, rule := listProtectedRule(t, map[string]any{
		"name": "prod",
		"push_access_levels": []map[string]any{
			{"id": 1, "access_level": 0, "access_level_description": "No one", "user_id": nil, "group_id": nil, "deploy_key_id": nil},
		},
		"merge_access_levels": []map[string]any{
			{"id": 2, "access_level": 0, "access_level_description": "No one", "user_id": nil, "group_id": nil},
		},
	})
	assert.Equal(t, []bool{false}, push)
	assert.Equal(t, []bool{false}, merge)
	assert.NotNil(t, rule)
}

// An omitted or null push or merge list is not the same as an empty one.
func TestListProtectedBranches_RecordsMissingAccessLists(t *testing.T) {
	grant := []map[string]any{{"id": 1, "access_level": 40, "access_level_description": "Maintainers"}}
	cases := map[string]struct {
		rule                      map[string]any
		pushMissing, mergeMissing bool
	}{
		"both present":           {rule: map[string]any{"name": "r", "push_access_levels": grant, "merge_access_levels": grant}},
		"push omitted":           {rule: map[string]any{"name": "r", "merge_access_levels": grant}, pushMissing: true},
		"merge omitted":          {rule: map[string]any{"name": "r", "push_access_levels": grant}, mergeMissing: true},
		"push null":              {rule: map[string]any{"name": "r", "push_access_levels": nil, "merge_access_levels": grant}, pushMissing: true},
		"merge null":             {rule: map[string]any{"name": "r", "push_access_levels": grant, "merge_access_levels": nil}, mergeMissing: true},
		"push explicitly empty":  {rule: map[string]any{"name": "r", "push_access_levels": []map[string]any{}, "merge_access_levels": grant}},
		"merge explicitly empty": {rule: map[string]any{"name": "r", "push_access_levels": grant, "merge_access_levels": []map[string]any{}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, pushMissing, mergeMissing, _ := listProtectedRule(t, tc.rule)
			assert.Equal(t, tc.pushMissing, pushMissing)
			assert.Equal(t, tc.mergeMissing, mergeMissing)
		})
	}
}

// Merging the exact rule with wildcard rules keeps a half-read rule marked.
func TestGetProtectedBranch_MergedRuleKeepsMissingAndUnresolved(t *testing.T) {
	client, mux := setupTest(t)
	exactCalled := false
	listCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		exactCalled = true
		writeJSON(t, w, http.StatusOK, map[string]any{
			"name":                "main",
			"push_access_levels":  []map[string]any{{"id": 1, "access_level": 40, "access_level_description": "Maintainers"}},
			"merge_access_levels": []map[string]any{{"id": 2, "access_level": 40, "access_level_description": "Maintainers"}},
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		listCalled = true
		writeJSON(t, w, http.StatusOK, []map[string]any{{
			"name":                "ma*",
			"push_access_levels":  []map[string]any{{"id": 3, "access_level": 0, "access_level_description": "Hidden Group"}},
			"merge_access_levels": nil,
		}})
	})

	rule, err := client.GetProtectedBranch(context.Background(), "myorg", "myrepo", "main")
	require.NoError(t, err)
	assert.True(t, exactCalled, "exact-rule handler was not called — URL path mismatch")
	assert.True(t, listCalled, "wildcard-rule handler was not called — URL path mismatch")
	require.NotNil(t, rule)
	assert.False(t, rule.PushAccessLevelsMissing)
	assert.True(t, rule.MergeAccessLevelsMissing)
	require.Len(t, rule.PushAccessLevels, 2)
	assert.True(t, rule.PushAccessLevels[1].UnresolvedPrincipal)
}
