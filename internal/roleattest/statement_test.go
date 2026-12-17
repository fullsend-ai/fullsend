package roleattest

import (
	"strings"
	"testing"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// specExample is the statement example in the Role attestation v1
// specification.
const specExample = `{
  "_type": "https://in-toto.io/Statement/v1",
  "subject": [
    {
      "name": "fullsend:content",
      "digest": {
        "sha256": "abef3974f72f056f65236f836ec646103e144bbe326bf17a4e0d4e9e9f4426aa"
      }
    }
  ],
  "predicateType": "https://fullsend.sh/attestations/role/v1",
  "predicate": {
    "attestation_id": "5f0c3a9e1d7b4e26a8c91f02b3d4e5f6",
    "source": {
      "system": "github",
      "instance": "https://github.com"
    },
    "target": {
      "container": "274390431",
      "entity": {
        "kind": "change_proposal",
        "id": "2468913570"
      }
    },
    "contribution": {
      "kind": "comment.create",
      "profile": "github.issue_comment.v1"
    },
    "role": "review",
    "run": {
      "platform": "github-actions",
      "invocation": "https://github.com/acme/widgets/actions/runs/12345678901/attempts/1"
    }
  }
}`

func TestNewStatement_MatchesSpecExample(t *testing.T) {
	st, err := NewStatement(testContent(), "https://github.com/acme/widgets/actions/runs/12345678901/attempts/1")
	require.NoError(t, err)
	st.Predicate.AttestationID = "5f0c3a9e1d7b4e26a8c91f02b3d4e5f6"

	got, err := st.CanonicalJSON()
	require.NoError(t, err)
	want, err := jsoncanonicalizer.Transform([]byte(specExample))
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}

func TestNewStatement_NormalizesInstanceAndCopiesTarget(t *testing.T) {
	c := testContent()
	c.Source.Instance = "HTTPS://GitHub.com/"
	st, err := NewStatement(c, "https://github.com/a/b/actions/runs/1/attempts/1")
	require.NoError(t, err)
	assert.Equal(t, "https://github.com", st.Predicate.Source.Instance)
	c.Target.Entity.ID = "1"
	assert.Equal(t, "2468913570", st.Predicate.Target.Entity.ID)

	other, err := NewStatement(testContent(), "https://github.com/a/b/actions/runs/1/attempts/1")
	require.NoError(t, err)
	assert.NotEqual(t, st.Predicate.AttestationID, other.Predicate.AttestationID)
}

func TestNewStatement_Rejects(t *testing.T) {
	entity := func(kind, id string) *Ref { return &Ref{Kind: kind, ID: id} }
	tests := map[string]func(*Content){
		"uppercase digest":          func(c *Content) { c.Digest = strings.ToUpper(c.Digest) },
		"short digest":              func(c *Content) { c.Digest = "abcd" },
		"unknown profile":           func(c *Content) { c.Profile = "github.commit.v1" },
		"profile of other platform": func(c *Content) { c.Source.System = "gitlab" },
		"kind not allowed":          func(c *Content) { c.Kind = KindReviewCreate },
		"unknown kind":              func(c *Content) { c.Kind = "comment.delete" },
		"bad instance":              func(c *Content) { c.Source.Instance = "github.com" },
		"container leading zero":    func(c *Content) { c.Target.Container = "0274390431" },
		"container zero":            func(c *Content) { c.Target.Container = "0" },
		"container overflow":        func(c *Content) { c.Target.Container = "9223372036854775808" },
		"missing entity":            func(c *Content) { c.Target.Entity = nil },
		"bad entity kind":           func(c *Content) { c.Target.Entity = entity("issue", "1") },
		"object on create":          func(c *Content) { c.Target.Object = &Ref{Kind: ObjectComment, ID: "1"} },
		"role with uppercase":       func(c *Content) { c.Role = "Review" },
		"empty role":                func(c *Content) { c.Role = "" },
		"update without object":     func(c *Content) { c.Kind = KindCommentUpdate },
		"update with review object": func(c *Content) { c.Kind, c.Target.Object = KindCommentUpdate, &Ref{Kind: ObjectReview, ID: "5"} },
		"review on a work item": func(c *Content) {
			c.Kind, c.Profile, c.Target.Entity = KindReviewCreate, "github.pull_request_review.v1", entity(EntityWorkItem, "1")
		},
		"entity.create with entity": func(c *Content) { c.Kind, c.Profile = KindEntityCreate, "github.issue.v1" },
		"forgejo review update kind": func(c *Content) {
			c.Source.System, c.Kind, c.Profile = "forgejo", KindReviewUpdate, "forgejo.pull_review.v1"
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			c := testContent()
			mutate(&c)
			_, err := NewStatement(c, "https://github.com/a/b/actions/runs/1/attempts/1")
			require.Error(t, err)
		})
	}

	_, err := NewStatement(testContent(), "")
	require.Error(t, err, "empty invocation")
}

func TestNewStatement_AcceptsEveryBindingShape(t *testing.T) {
	tests := map[string]Content{
		"comment update": {
			Source: Source{System: "github", Instance: "https://github.com"}, Kind: KindCommentUpdate, Profile: "github.issue_comment.v1",
			Target: Target{Container: "1", Entity: &Ref{Kind: EntityWorkItem, ID: "2"}, Object: &Ref{Kind: ObjectComment, ID: "3"}},
		},
		"review update": {
			Source: Source{System: "github", Instance: "https://github.com"}, Kind: KindReviewUpdate, Profile: "github.pull_request_review.v1",
			Target: Target{Container: "1", Entity: &Ref{Kind: EntityChangeProposal, ID: "2"}, Object: &Ref{Kind: ObjectReview, ID: "3"}},
		},
		"entity create": {
			Source: Source{System: "jira", Instance: "https://acme.atlassian.net"}, Kind: KindEntityCreate, Profile: "jira.issue.v1",
			Target: Target{Container: "10001"},
		},
		"entity update": {
			Source: Source{System: "gitlab", Instance: "https://gitlab.com"}, Kind: KindEntityUpdate, Profile: "gitlab.issue.v1",
			Target: Target{Container: "1", Entity: &Ref{Kind: EntityWorkItem, ID: "2"}},
		},
	}
	for name, c := range tests {
		t.Run(name, func(t *testing.T) {
			c.Digest = testContent().Digest
			c.Role = "coder"
			st, err := NewStatement(c, "https://github.com/a/b/actions/runs/1/attempts/1")
			require.NoError(t, err)
			out, err := st.CanonicalJSON()
			require.NoError(t, err)
			if c.Target.Object == nil {
				assert.NotContains(t, string(out), `"object"`)
			}
			if c.Target.Entity == nil {
				assert.NotContains(t, string(out), `"entity"`)
			}
		})
	}
}

func TestStatementValidate_FixedMembers(t *testing.T) {
	st, err := NewStatement(testContent(), "https://github.com/a/b/actions/runs/1/attempts/1")
	require.NoError(t, err)

	bad := st
	bad.PredicateType = "https://fullsend.sh/attestations/role/v2"
	require.Error(t, bad.Validate())

	bad = st
	bad.Subject = append([]Subject{}, st.Subject[0], st.Subject[0])
	require.Error(t, bad.Validate())

	bad = st
	bad.Predicate.AttestationID = strings.Repeat("0", 32)
	require.Error(t, bad.Validate())

	bad = st
	bad.Predicate.Run.Platform = "gitlab-ci"
	require.Error(t, bad.Validate())
}

func TestNewAttestationID(t *testing.T) {
	id, err := NewAttestationID()
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f]{32}$`, id)
}
