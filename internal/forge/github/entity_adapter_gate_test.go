package github

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/entityacquire"
	ne "github.com/fullsend-ai/fullsend/internal/normentity"
)

const (
	gateBranchPath = "/repos/owner/repo/branches/main"
	gateRulesPath  = "/repos/owner/repo/rules/branches/main"
)

var gateFacts = []entityacquire.Need{entityacquire.NeedChangeProposal, entityacquire.NeedApprovalGate}

// gateFake serves an open pull request into "main" whose base branch has
// classic protection enabled or not, the classic rule's review settings
// (rule, or nil when there is none), the given ruleset rules, and GitHub's
// review decision (nil when no review is required).
func gateFake(classic bool, rule any, rules []any, decision any) *fakeEntityGraphQL {
	b := pullBase()
	b["state"] = "OPEN"
	if rules == nil {
		rules = []any{}
	}
	return &fakeEntityGraphQL{
		base:     b,
		approval: approvalRead(decision, rule),
		rest: map[string]any{
			gateBranchPath: map[string]any{"name": "main", "protected": true, "protection": map[string]any{"enabled": classic}},
			gateRulesPath:  rules,
		},
	}
}

// approvalRead is the pull request returned by an approval-gate query at the
// base read's revision.
func approvalRead(decision, rule any) map[string]any {
	return map[string]any{
		"id": "PR_kwDOExample9", "updatedAt": entityUpdated, "headRefOid": entityHead,
		"reviewDecision": decision,
		"baseRef":        map[string]any{"name": "main", "refUpdateRule": rule},
	}
}

func pullRequestRule(params map[string]any) map[string]any {
	return map[string]any{
		"type": "pull_request", "parameters": params,
		"ruleset_source_type": "Repository", "ruleset_source": "owner/repo", "ruleset_id": 1,
	}
}

func classicRule(count any, codeOwners bool) map[string]any {
	return map[string]any{"requiredApprovingReviewCount": count, "requiresCodeOwnerReviews": codeOwners}
}

// readGate reads the base with the approval gate requested.
func readGate(t *testing.T, f *fakeEntityGraphQL) (ne.Field[ne.ApprovalGate], *entityacquire.Base) {
	t.Helper()
	a := newEntityTest(t, f)
	base, err := a.ReadBase(context.Background(), gateFacts)
	require.NoError(t, err)
	cp, ok := base.Entity.ChangeProposal.Value()
	require.True(t, ok)
	ap, ok := cp.Approval.Value()
	require.True(t, ok, "a requested gate is carried in a known approval")
	return ap.Gate, base
}

func TestEntityAdapterApprovalGate(t *testing.T) {
	noApprovals := pullRequestRule(map[string]any{
		"required_approving_review_count": 0, "dismiss_stale_reviews_on_push": false,
		"require_code_owner_review": false, "require_last_push_approval": false,
		"required_review_thread_resolution": true, "required_reviewers": []any{},
		"allowed_merge_methods": []any{"merge", "squash"},
	})
	oneApproval := pullRequestRule(map[string]any{"required_approving_review_count": 1})
	other := []any{
		map[string]any{"type": "deletion"},
		map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": []any{}}},
	}
	tests := map[string]struct {
		classic  bool
		rule     any
		rules    []any
		decision any
		want     ne.Field[ne.ApprovalGate]
	}{
		"no rules": {want: ne.Known(ne.GateNotRequired)},
		"rules that require no approval": {
			rules: append([]any{noApprovals}, other...), want: ne.Known(ne.GateNotRequired),
		},
		"classic protection without reviews": {
			classic: true, rule: classicRule(nil, false), want: ne.Known(ne.GateNotRequired),
		},
		"ruleset approval given": {
			rules: []any{oneApproval}, decision: "APPROVED", want: ne.Known(ne.GateSatisfied),
		},
		"ruleset approval missing": {
			rules: []any{oneApproval}, decision: "REVIEW_REQUIRED", want: ne.Known(ne.GateUnsatisfied),
		},
		"code owner review with changes requested": {
			rules:    []any{pullRequestRule(map[string]any{"require_code_owner_review": true})},
			decision: "CHANGES_REQUESTED", want: ne.Known(ne.GateUnsatisfied),
		},
		"required reviewers": {
			rules:    []any{pullRequestRule(map[string]any{"required_reviewers": []any{map[string]any{"minimum_approvals": 1}}})},
			decision: "APPROVED", want: ne.Known(ne.GateSatisfied),
		},
		"classic approval given": {
			classic: true, rule: classicRule(2, false), decision: "APPROVED", want: ne.Known(ne.GateSatisfied),
		},
		"classic code owner review missing": {
			classic: true, rule: classicRule(0, true), decision: "REVIEW_REQUIRED", want: ne.Known(ne.GateUnsatisfied),
		},
		"classic review settings unreadable": {
			classic: true, want: ne.Unknown[ne.ApprovalGate](ne.ReasonFailed),
		},
		"classic rule without classic protection": {
			rule: classicRule(1, false), decision: "APPROVED", want: ne.Unknown[ne.ApprovalGate](ne.ReasonConsistencyUnknown),
		},
		"unrecognised rule type": {
			rules: []any{map[string]any{"type": "future_rule"}}, want: ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"unrecognised pull request parameter": {
			rules: []any{pullRequestRule(map[string]any{"required_approving_review_count": 0, "future_setting": true})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"malformed approval count": {
			rules: []any{pullRequestRule(map[string]any{"required_approving_review_count": "one"})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"malformed flag": {
			rules: []any{pullRequestRule(map[string]any{"require_last_push_approval": "yes"})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"pull request rule without parameters": {
			rules: []any{map[string]any{"type": "pull_request"}},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"pull request rule with null parameters": {
			rules: []any{pullRequestRule(nil)},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"pull request rule with empty parameters": {
			rules: []any{pullRequestRule(map[string]any{})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"null approval count": {
			rules: []any{pullRequestRule(map[string]any{"required_approving_review_count": nil})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"null flag": {
			rules: []any{pullRequestRule(map[string]any{"require_code_owner_review": nil})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"null required reviewers": {
			rules: []any{pullRequestRule(map[string]any{"required_reviewers": nil})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"malformed required reviewers": {
			rules: []any{pullRequestRule(map[string]any{"required_reviewers": "team"})},
			want:  ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
		"review decision without a readable rule is never not_required": {
			decision: "REVIEW_REQUIRED", want: ne.Unknown[ne.ApprovalGate](ne.ReasonConsistencyUnknown),
		},
		"rule that GitHub does not apply": {
			rules: []any{oneApproval}, want: ne.Unknown[ne.ApprovalGate](ne.ReasonConsistencyUnknown),
		},
		"unrecognised review decision": {
			rules: []any{oneApproval}, decision: "FUTURE", want: ne.Unknown[ne.ApprovalGate](ne.ReasonUnsupported),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := gateFake(tt.classic, tt.rule, tt.rules, tt.decision)
			gate, base := readGate(t, f)
			assert.Equal(t, tt.want, gate)
			assert.Empty(t, base.Inconsistent)
			assert.Equal(t, entityUpdated+"@"+entityHead, base.Revision)
			// The rules are read between the base read and the review
			// decision, which confirms the revision.
			require.Len(t, f.requests, 2)
			assert.Contains(t, f.requests[1].Query, "reviewDecision")
			assert.Contains(t, f.requests[1].Query, "refUpdateRule")
			assert.Equal(t, []string{gateBranchPath, gateRulesPath + "?per_page=100&page=1"}, f.restReads)
		})
	}
}

func TestEntityAdapterApprovalGateUnreadable(t *testing.T) {
	failed := ne.Unknown[ne.ApprovalGate](ne.ReasonFailed)
	tests := map[string]func(f *fakeEntityGraphQL){
		"branch unreadable": func(f *fakeEntityGraphQL) { f.rest[gateBranchPath] = restStatus(http.StatusForbidden) },
		"rules unreadable":  func(f *fakeEntityGraphQL) { f.rest[gateRulesPath] = restStatus(http.StatusNotFound) },
		"no protection summary": func(f *fakeEntityGraphQL) {
			f.rest[gateBranchPath] = map[string]any{"name": "main", "protected": true}
		},
		"another branch": func(f *fakeEntityGraphQL) {
			f.rest[gateBranchPath] = map[string]any{"name": "other", "protection": map[string]any{"enabled": false}}
		},
		"malformed branch": func(f *fakeEntityGraphQL) { f.rest[gateBranchPath] = []any{} },
		"malformed rules":  func(f *fakeEntityGraphQL) { f.rest[gateRulesPath] = map[string]any{} },
		"null rules":       func(f *fakeEntityGraphQL) { f.rest[gateRulesPath] = nil },
		"review decision forbidden": func(f *fakeEntityGraphQL) {
			f.respond = func(w http.ResponseWriter, req gqlRequest) bool {
				if !strings.Contains(req.Query, "reviewDecision") {
					return false
				}
				w.Write([]byte(`{"data":null,"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]}`))
				return true
			}
		},
		"no pull request":      func(f *fakeEntityGraphQL) { f.approval = map[string]any{} },
		"another pull request": func(f *fakeEntityGraphQL) { f.approval["id"] = "PR_other" },
		"deleted base branch":  func(f *fakeEntityGraphQL) { f.approval["baseRef"] = nil },
		"too many rules": func(f *fakeEntityGraphQL) {
			rules := make([]any, entityPageSize)
			for i := range rules {
				rules[i] = map[string]any{"type": "deletion"}
			}
			f.rest[gateRulesPath] = rules
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			f := gateFake(false, nil, nil, nil)
			mutate(f)
			gate, base := readGate(t, f)
			assert.Equal(t, failed, gate)
			assert.Empty(t, base.Inconsistent)
		})
	}

	t.Run("no approval-gate response", func(t *testing.T) {
		f := gateFake(false, nil, nil, nil)
		f.respond = func(w http.ResponseWriter, req gqlRequest) bool {
			if !strings.Contains(req.Query, "reviewDecision") {
				return false
			}
			w.Write([]byte(`{"data":{"repository":null}}`))
			return true
		}
		gate, _ := readGate(t, f)
		assert.Equal(t, failed, gate)
	})

	t.Run("rule pages are bounded", func(t *testing.T) {
		f := gateFake(false, nil, nil, nil)
		tests["too many rules"](f)
		readGate(t, f)
		assert.Len(t, f.restReads, 1+entityBranchRulePages)
		assert.Equal(t, gateRulesPath+"?per_page=100&page=10", f.restReads[len(f.restReads)-1])
	})
}

func TestEntityAdapterApprovalGateRevisionChange(t *testing.T) {
	f := gateFake(false, nil, nil, nil)
	f.approval["updatedAt"] = "2026-11-24T10:05:00Z"
	gate, base := readGate(t, f)
	assert.Equal(t, ne.Unknown[ne.ApprovalGate](ne.ReasonConsistencyUnknown), gate)
	assert.Contains(t, base.Inconsistent, "source revision changed")

	f = gateFake(false, nil, nil, nil)
	f.approval["headRefOid"] = "def456"
	_, base = readGate(t, f)
	assert.Contains(t, base.Inconsistent, "while reading the approval gate")

	// A retargeted base branch at the same revision cannot be bound to the
	// rules that were read.
	f = gateFake(false, nil, nil, nil)
	f.approval["baseRef"] = map[string]any{"name": "release", "refUpdateRule": nil}
	gate, base = readGate(t, f)
	assert.Equal(t, ne.Unknown[ne.ApprovalGate](ne.ReasonConsistencyUnknown), gate)
	assert.Empty(t, base.Inconsistent)
}

func TestEntityAdapterApprovalGateNeedsChangeProposal(t *testing.T) {
	// Without a resolvable change proposal there is no gate to read.
	b := pullBase()
	b["baseRepository"] = nil
	f := &fakeEntityGraphQL{base: b}
	a := newEntityTest(t, f)
	base, err := a.ReadBase(context.Background(), gateFacts)
	require.NoError(t, err)
	assert.Equal(t, ne.Unknown[ne.ChangeProposal](ne.ReasonFailed), base.Entity.ChangeProposal)
	assert.Len(t, f.requests, 1)
	assert.Empty(t, f.restReads)

	// The gate is read only with the change proposal it belongs to.
	f = gateFake(false, nil, nil, nil)
	a = newEntityTest(t, f)
	base, err = a.ReadBase(context.Background(), []entityacquire.Need{entityacquire.NeedApprovalGate})
	require.NoError(t, err)
	assert.True(t, base.Entity.ChangeProposal.IsZero())
	assert.Empty(t, f.restReads)

	// An unresolved revision cannot bind the gate.
	f = gateFake(false, nil, nil, nil)
	f.base["updatedAt"] = ""
	gate, base := readGate(t, f)
	assert.Equal(t, ne.Unknown[ne.ApprovalGate](ne.ReasonFailed), gate)
	assert.Empty(t, base.Revision)
	assert.Empty(t, f.restReads)
}

func TestEntityAdapterApprovalGateBranchPathEscaping(t *testing.T) {
	f := gateFake(false, nil, nil, nil)
	f.base["baseRefName"] = "release/v1 rc"
	f.approval["baseRef"] = map[string]any{"name": "release/v1 rc", "refUpdateRule": nil}
	f.rest = map[string]any{
		"/repos/owner/repo/branches/release/v1 rc":       map[string]any{"name": "release/v1 rc", "protection": map[string]any{"enabled": false}},
		"/repos/owner/repo/rules/branches/release/v1 rc": []any{},
	}
	gate, _ := readGate(t, f)
	assert.Equal(t, ne.Known(ne.GateNotRequired), gate)
	assert.Equal(t, "/repos/owner/repo/branches/release/v1%20rc", f.restReads[0])
}

func TestEntityAdapterAcquireApprovalGate(t *testing.T) {
	const predicate = `entity.change_proposal.approval.gate == "satisfied"`

	t.Run("predicate without the gate reads no review policy", func(t *testing.T) {
		f := gateFake(false, nil, nil, nil)
		res := acquireGitHub(t, f, `entity.change_proposal.draft == false && entity.change_proposal.base_ref == "main"`)
		assert.Equal(t, entityacquire.StatusSettled, res.Status)
		assert.Equal(t, "true", res.Value.String())
		require.Len(t, f.requests, 1, "only the base read")
		assert.Equal(t, true, f.requests[0].Variables["changeProposal"])
		assert.NotContains(t, f.requests[0].Query, "reviewDecision")
		assert.NotContains(t, f.requests[0].Query, "refUpdateRule")
		assert.Empty(t, f.restReads, "no branch protection or ruleset read")
	})

	t.Run("satisfied gate settles", func(t *testing.T) {
		f := gateFake(false, nil, []any{pullRequestRule(map[string]any{"required_approving_review_count": 1})}, "APPROVED")
		res := acquireGitHub(t, f, predicate)
		assert.Equal(t, entityacquire.StatusSettled, res.Status)
		assert.Equal(t, "true", res.Value.String())
		assert.Len(t, f.restReads, 2)
		// The gate is independent of the actor-attributed collections.
		assert.Empty(t, f.pageQueries(), "no current approvals or reviewers read")
		assert.Empty(t, res.Reads)
	})

	t.Run("unsatisfied gate settles false", func(t *testing.T) {
		f := gateFake(false, nil, []any{pullRequestRule(map[string]any{"required_approving_review_count": 1})}, "REVIEW_REQUIRED")
		res := acquireGitHub(t, f, predicate)
		assert.Equal(t, entityacquire.StatusSettled, res.Status)
		assert.Equal(t, "false", res.Value.String())
	})

	t.Run("unrecognised rule defers", func(t *testing.T) {
		f := gateFake(false, nil, []any{map[string]any{"type": "future_rule"}}, "APPROVED")
		res := acquireGitHub(t, f, predicate)
		assert.Equal(t, entityacquire.StatusIncomplete, res.Status)
		assert.True(t, res.Retryable())
	})

	t.Run("unreadable rules defer", func(t *testing.T) {
		f := gateFake(false, nil, nil, nil)
		f.rest[gateRulesPath] = restStatus(http.StatusForbidden)
		res := acquireGitHub(t, f, `entity.change_proposal.approval.gate == "not_required"`)
		assert.Equal(t, entityacquire.StatusIncomplete, res.Status)
		assert.True(t, res.Retryable())
	})

	t.Run("gate at another revision produces no result", func(t *testing.T) {
		f := gateFake(false, nil, []any{pullRequestRule(map[string]any{"required_approving_review_count": 1})}, "APPROVED")
		f.approval["updatedAt"] = "2026-11-24T10:05:00Z"
		res := acquireGitHub(t, f, predicate)
		assert.Equal(t, entityacquire.StatusInconsistent, res.Status)
		assert.True(t, res.Retryable())
		_, err := res.ResolvedEntity()
		require.Error(t, err)
	})

	t.Run("an issue has no gate to read", func(t *testing.T) {
		f := &fakeEntityGraphQL{base: issueBase()}
		res := acquireGitHub(t, f, `entity.kind == "change_proposal" && `+predicate)
		assert.Equal(t, entityacquire.StatusSettled, res.Status)
		assert.Equal(t, "false", res.Value.String())
		assert.Len(t, f.requests, 1)
		assert.Empty(t, f.restReads)
	})
}
