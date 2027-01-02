package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestListBranchRulesets(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		assert.Equal(t, http.MethodGet, r.Method)
		switch r.URL.Path {
		case "/repos/owner/repo/rules/branches/main":
			assert.Equal(t, "1", r.URL.Query().Get("page"))
			fmt.Fprint(w, `[
				{"type":"deletion","ruleset_source_type":"Repository","ruleset_source":"owner/repo","ruleset_id":7},
			{"type":"pull_request","ruleset_source_type":"Repository","ruleset_source":"owner/repo","ruleset_id":7,
			 "parameters":{"required_approving_review_count":1,"require_code_owner_review":true,"dismiss_stale_reviews_on_push":true,"require_last_push_approval":true}},
				{"type":"non_fast_forward","ruleset_source_type":"Organization","ruleset_source":"owner","ruleset_id":9}
			]`)
		case "/repos/owner/repo/rulesets/7":
			fmt.Fprint(w, `{"id":7,"name":"protect manifest","enforcement":"active","current_user_can_bypass":"never"}`)
		case "/repos/owner/repo/rulesets/9":
			fmt.Fprint(w, `{"id":9,"name":"org","enforcement":"active","current_user_can_bypass":"always"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	got, err := client.ListBranchRulesets(context.Background(), "owner", "repo", "main")
	require.NoError(t, err)
	assert.Equal(t, []forge.BranchRuleset{
		{
			ID: 7, Name: "protect manifest", SourceType: "Repository", Source: "owner/repo",
			Enforcement: "active", CurrentUserCanBypass: "never",
			PullRequest: &forge.PullRequestRule{RequiredApprovingReviewCount: 1, RequireCodeOwnerReview: true, DismissStaleReviewsOnPush: true, RequireLastPushApproval: true},
		},
		{ID: 9, Name: "org", SourceType: "Organization", Source: "owner", Enforcement: "active", CurrentUserCanBypass: "always"},
	}, got)
	assert.Equal(t, []string{"/repos/owner/repo/rules/branches/main", "/repos/owner/repo/rulesets/7", "/repos/owner/repo/rulesets/9"}, paths)
}

func TestListBranchRulesets_CombinesRulesWithinRuleset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/rules/branches/main":
			fmt.Fprint(w, `[
				{"type":"pull_request","ruleset_source_type":"Repository","ruleset_source":"owner/repo","ruleset_id":7,
				 "parameters":{"required_approving_review_count":2,"require_code_owner_review":true}},
				{"type":"pull_request","ruleset_source_type":"Repository","ruleset_source":"owner/repo","ruleset_id":7,
				 "parameters":{"required_approving_review_count":1,"dismiss_stale_reviews_on_push":true,"require_last_push_approval":true}}
			]`)
		case "/repos/owner/repo/rulesets/7":
			fmt.Fprint(w, `{"id":7,"name":"split rules","enforcement":"active","current_user_can_bypass":"never"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).ListBranchRulesets(context.Background(), "owner", "repo", "main")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].PullRequest)
	// The two rules of one ruleset combine: the highest approving-review
	// count wins and every boolean requirement is kept.
	assert.Equal(t, &forge.PullRequestRule{
		RequiredApprovingReviewCount: 2,
		RequireCodeOwnerReview:       true,
		DismissStaleReviewsOnPush:    true,
		RequireLastPushApproval:      true,
	}, got[0].PullRequest)
}

func TestListBranchRulesets_NoRules(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).ListBranchRulesets(context.Background(), "owner", "repo", "main")
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestListBranchRulesets_Paginates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/owner/repo/rulesets/") {
			fmt.Fprint(w, `{"name":"r","enforcement":"active"}`)
			return
		}
		if r.URL.Query().Get("page") == "1" {
			rules := make([]string, 100)
			for i := range rules {
				rules[i] = `{"type":"deletion","ruleset_id":1}`
			}
			fmt.Fprint(w, "["+strings.Join(rules, ",")+"]")
			return
		}
		fmt.Fprint(w, `[{"type":"pull_request","ruleset_id":2,"parameters":{"require_code_owner_review":true}}]`)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).ListBranchRulesets(context.Background(), "owner", "repo", "main")
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Nil(t, got[0].PullRequest)
	require.NotNil(t, got[1].PullRequest)
	assert.True(t, got[1].PullRequest.RequireCodeOwnerReview)
	assert.Equal(t, "", got[1].CurrentUserCanBypass)
}

func TestListBranchRulesets_Errors(t *testing.T) {
	t.Run("rules", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv).ListBranchRulesets(context.Background(), "owner", "repo", "main")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list rules for branch main")
	})
	t.Run("ruleset", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/repos/owner/repo/rulesets/") {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"message":"Not Found"}`)
				return
			}
			fmt.Fprint(w, `[{"type":"pull_request","ruleset_id":3}]`)
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv).ListBranchRulesets(context.Background(), "owner", "repo", "main")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read ruleset 3")
	})
	t.Run("decode", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{not json`)
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv).ListBranchRulesets(context.Background(), "owner", "repo", "main")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode rules")
	})
}
