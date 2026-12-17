// Package roleattest implements the host-side writer of Role attestation
// v1 (docs/normative/role-attestation/v1, ADR 0168): it builds the signed
// in-toto statement, obtains the workflow OIDC token in the trusted host
// process, authorizes the signing workflow with the token mint's rules,
// loads the Sigstore trust configuration, and produces a Sigstore bundle
// with keyless signing. The OIDC token and the signing key never leave the
// host process and never appear in the bundle, the statement, an error, or
// a log. Carriers and receiver-side verification live elsewhere.
package roleattest

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"

	"github.com/fullsend-ai/fullsend/internal/telemetry/tracecontext"
)

// Protocol constants of Role attestation v1.
const (
	StatementType     = "https://in-toto.io/Statement/v1"
	PredicateType     = "https://fullsend.sh/attestations/role/v1"
	SubjectName       = "fullsend:content"
	DSSEPayloadType   = "application/vnd.in-toto+json"
	BundleMediaType   = "application/vnd.dev.sigstore.bundle.v0.3+json"
	RunPlatformGitHub = "github-actions"
	// MaxEncodedBundle is the largest standard-base64 bundle a carrier may
	// hold, in characters.
	MaxEncodedBundle = 32000
)

// Contribution kinds.
const (
	KindCommentCreate = "comment.create"
	KindCommentUpdate = "comment.update"
	KindReviewCreate  = "review.create"
	KindReviewUpdate  = "review.update"
	KindEntityCreate  = "entity.create"
	KindEntityUpdate  = "entity.update"
)

// Entity and object kinds.
const (
	EntityWorkItem       = "work_item"
	EntityChangeProposal = "change_proposal"
	ObjectComment        = "comment"
	ObjectReview         = "review"
)

// profile describes one v1 content profile: the platform it belongs to and
// the contribution kinds it allows.
type profile struct {
	system string
	kinds  []string
}

var (
	commentKinds = []string{KindCommentCreate, KindCommentUpdate}
	reviewKinds  = []string{KindReviewCreate, KindReviewUpdate}
	entityKinds  = []string{KindEntityCreate, KindEntityUpdate}
)

// profiles is the v1 profile table.
var profiles = map[string]profile{
	"github.issue_comment.v1":       {"github", commentKinds},
	"github.pull_request_review.v1": {"github", reviewKinds},
	"github.issue.v1":               {"github", entityKinds},
	"gitlab.note.v1":                {"gitlab", commentKinds},
	"gitlab.issue.v1":               {"gitlab", entityKinds},
	"forgejo.issue_comment.v1":      {"forgejo", commentKinds},
	"forgejo.pull_review.v1":        {"forgejo", []string{KindReviewCreate}},
	"forgejo.issue.v1":              {"forgejo", entityKinds},
	"jira.comment.v1":               {"jira", commentKinds},
	"jira.issue.v1":                 {"jira", entityKinds},
}

// Statement is the signed in-toto Statement v1 with the fullsend role
// predicate.
type Statement struct {
	Type          string    `json:"_type"`
	Subject       []Subject `json:"subject"`
	PredicateType string    `json:"predicateType"`
	Predicate     Predicate `json:"predicate"`
}

// Subject is the statement subject: the content digest.
type Subject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

// Predicate is the fullsend role predicate.
type Predicate struct {
	AttestationID string       `json:"attestation_id"`
	Source        Source       `json:"source"`
	Target        Target       `json:"target"`
	Contribution  Contribution `json:"contribution"`
	Role          string       `json:"role"`
	Run           Run          `json:"run"`
}

// Source names the platform that receives the write.
type Source struct {
	System   string `json:"system"`
	Instance string `json:"instance"`
}

// Target binds the write to its container, entity and, for updates, the
// object.
type Target struct {
	Container string `json:"container"`
	Entity    *Ref   `json:"entity,omitempty"`
	Object    *Ref   `json:"object,omitempty"`
}

// Ref is an entity or object reference by database ID.
type Ref struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// Contribution names the write kind and its content profile.
type Contribution struct {
	Kind    string `json:"kind"`
	Profile string `json:"profile"`
}

// Run names the run platform and the run invocation URI of the signing
// run.
type Run struct {
	Platform   string `json:"platform"`
	Invocation string `json:"invocation"`
}

// Content describes the write a statement attests, as supplied by trusted
// host-side code. The role and run context never come from the model.
type Content struct {
	// Digest is the content digest: 64 lowercase hex characters.
	Digest string
	Source Source
	Target Target
	// Kind is the contribution kind; Profile the content profile.
	Kind    string
	Profile string
	// Role is the canonical agent role, supplied by trusted host-side
	// dispatch code.
	Role string
}

var (
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	attestationID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	rolePattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	decimalID     = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

// NewAttestationID returns 32 lowercase hex characters from a
// cryptographic random source, never all zero.
func NewAttestationID() (string, error) {
	var b [16]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("generating attestation ID: %w", err)
		}
		if b != [16]byte{} {
			return hex.EncodeToString(b[:]), nil
		}
	}
}

// NewStatement builds and validates the statement for c, signed by the run
// whose invocation URI is invocation, with a new attestation ID.
func NewStatement(c Content, invocation string) (Statement, error) {
	id, err := NewAttestationID()
	if err != nil {
		return Statement{}, err
	}
	instance, err := tracecontext.NormalizeInstance(c.Source.Instance)
	if err != nil {
		return Statement{}, fmt.Errorf("source.instance: %w", err)
	}
	st := Statement{
		Type:          StatementType,
		Subject:       []Subject{{Name: SubjectName, Digest: map[string]string{"sha256": c.Digest}}},
		PredicateType: PredicateType,
		Predicate: Predicate{
			AttestationID: id,
			Source:        Source{System: c.Source.System, Instance: instance},
			Target:        cloneTarget(c.Target),
			Contribution:  Contribution{Kind: c.Kind, Profile: c.Profile},
			Role:          c.Role,
			Run:           Run{Platform: RunPlatformGitHub, Invocation: invocation},
		},
	}
	if err := st.Validate(); err != nil {
		return Statement{}, err
	}
	return st, nil
}

func cloneTarget(t Target) Target {
	out := Target{Container: t.Container}
	if t.Entity != nil {
		e := *t.Entity
		out.Entity = &e
	}
	if t.Object != nil {
		o := *t.Object
		out.Object = &o
	}
	return out
}

// Validate checks every statement rule a writer controls: the fixed
// members, the digest, the attestation ID, the source, the binding for the
// contribution kind, the profile, the role, and the run.
func (s Statement) Validate() error {
	if s.Type != StatementType || s.PredicateType != PredicateType {
		return errors.New("statement: wrong _type or predicateType")
	}
	if len(s.Subject) != 1 || s.Subject[0].Name != SubjectName || len(s.Subject[0].Digest) != 1 ||
		!digestPattern.MatchString(s.Subject[0].Digest["sha256"]) {
		return errors.New("statement: subject must be one fullsend:content entry with a 64 lowercase hex sha256 digest")
	}
	p := s.Predicate
	if !attestationID.MatchString(p.AttestationID) || p.AttestationID == "00000000000000000000000000000000" {
		return errors.New("statement: attestation_id must be 32 lowercase hex characters, not all zero")
	}
	prof, ok := profiles[p.Contribution.Profile]
	if !ok {
		return fmt.Errorf("statement: unknown profile %q", p.Contribution.Profile)
	}
	if p.Source.System != prof.system {
		return fmt.Errorf("statement: profile %q belongs to %s, not source.system %q", p.Contribution.Profile, prof.system, p.Source.System)
	}
	if norm, err := tracecontext.NormalizeInstance(p.Source.Instance); err != nil || norm != p.Source.Instance {
		return errors.New("statement: source.instance must be a normalized instance base URL")
	}
	if !containsString(prof.kinds, p.Contribution.Kind) {
		return fmt.Errorf("statement: profile %q does not allow contribution kind %q", p.Contribution.Profile, p.Contribution.Kind)
	}
	if err := validateBinding(p.Contribution.Kind, p.Target); err != nil {
		return err
	}
	if !rolePattern.MatchString(p.Role) {
		return errors.New("statement: role must match ^[a-z][a-z0-9-]{0,62}$")
	}
	if p.Run.Platform != RunPlatformGitHub {
		return fmt.Errorf("statement: run.platform must be %s", RunPlatformGitHub)
	}
	if p.Run.Invocation == "" {
		return errors.New("statement: run.invocation is required")
	}
	return nil
}

// validateBinding applies the binding table: which of target.entity and
// target.object each kind carries, and their kinds and IDs.
func validateBinding(kind string, t Target) error {
	if !validDecimalID(t.Container) {
		return errors.New("statement: target.container must be a decimal database ID in [1, 2^63-1] without leading zeros")
	}
	var wantEntity, wantObject bool
	var entityKinds []string
	var objectKind string
	switch kind {
	case KindCommentCreate:
		wantEntity, entityKinds = true, []string{EntityWorkItem, EntityChangeProposal}
	case KindCommentUpdate:
		wantEntity, entityKinds, wantObject, objectKind = true, []string{EntityWorkItem, EntityChangeProposal}, true, ObjectComment
	case KindReviewCreate:
		wantEntity, entityKinds = true, []string{EntityChangeProposal}
	case KindReviewUpdate:
		wantEntity, entityKinds, wantObject, objectKind = true, []string{EntityChangeProposal}, true, ObjectReview
	case KindEntityCreate:
	case KindEntityUpdate:
		wantEntity, entityKinds = true, []string{EntityWorkItem, EntityChangeProposal}
	default:
		return fmt.Errorf("statement: unknown contribution kind %q", kind)
	}
	switch {
	case !wantEntity && t.Entity != nil:
		return fmt.Errorf("statement: %s must not carry target.entity", kind)
	case wantEntity && t.Entity == nil:
		return fmt.Errorf("statement: %s requires target.entity", kind)
	case wantEntity && (!containsString(entityKinds, t.Entity.Kind) || !validDecimalID(t.Entity.ID)):
		return fmt.Errorf("statement: %s target.entity must be a %v with a decimal database ID", kind, entityKinds)
	}
	switch {
	case !wantObject && t.Object != nil:
		return fmt.Errorf("statement: %s must not carry target.object", kind)
	case wantObject && t.Object == nil:
		return fmt.Errorf("statement: %s requires target.object", kind)
	case wantObject && (t.Object.Kind != objectKind || !validDecimalID(t.Object.ID)):
		return fmt.Errorf("statement: %s target.object must be a %s with a decimal database ID", kind, objectKind)
	}
	return nil
}

// validDecimalID reports whether s is a decimal string in [1, 2^63-1]
// without leading zeros.
func validDecimalID(s string) bool {
	if !decimalID.MatchString(s) {
		return false
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func containsString(list []string, s string) bool {
	return slices.Contains(list, s)
}

// CanonicalJSON returns the JCS (RFC 8785) serialization of the statement:
// the DSSE payload.
func (s Statement) CanonicalJSON() ([]byte, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encoding statement: %w", err)
	}
	out, err := jsoncanonicalizer.Transform(raw)
	if err != nil {
		return nil, fmt.Errorf("canonicalizing statement: %w", err)
	}
	return out, nil
}
