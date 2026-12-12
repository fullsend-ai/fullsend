// Package jiradispatch holds the Jira dispatch core shared by the
// production jira-poll driver (internal/cli) and the behaviour
// scenarios (pkg/behaviourtest): the CEL trigger matcher that turns a
// normalized event into jirapoll dispatch records, and the GitLab record
// dispatcher that recovers the embedded normalized event and starts the
// agent pipeline. Both callers carried their own copy of each before
// this package, so the scenarios exercised a mirror of the production
// path instead of the path itself. It also holds the GitHub record
// dispatcher, which sends each record, signed, as a workflow_dispatch
// event, and the check the record's run makes (VerifyRecord).
package jiradispatch

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// Matcher evaluates a normalized event against harness CEL triggers and
// returns one dispatch record per matching harness. Candidates are
// loaded once at construction and reused for every event in the cycle;
// Auth is the dispatch gate policy, derived by the production caller
// from the configured jira authorization provider and left at the zero
// value by the behaviour scenarios.
type Matcher struct {
	Candidates []harnessdispatch.TriggeredHarness
	Auth       harnessdispatch.AuthOptions
}

// Match evaluates the event against all CEL trigger candidates and
// returns dispatch records for each matching harness: events the gate
// policy refuses are dropped silently, and each matching harness is
// projected into a jirapoll.DispatchRecord carrying its execution ref
// and the normalized event as the record's event payload.
func (m *Matcher) Match(_ context.Context, event *normevent.Event) ([]jirapoll.DispatchRecord, error) {
	if !harnessdispatch.IsEventAuthorizedWith(event, m.Auth) {
		return nil, nil
	}
	candidates := harnessdispatch.FilterAuthorizedHarnessesWith(m.Candidates, event, m.Auth)
	matched, err := harnessdispatch.MatchHarnesses(candidates, event)
	if err != nil {
		return nil, err
	}
	var records []jirapoll.DispatchRecord
	for _, h := range matched {
		ref, err := harnessdispatch.ProjectExecutionRef(h.Name, h.Harness.Role, event)
		if err != nil {
			return nil, fmt.Errorf("build execution ref for %s: %w", h.Name, err)
		}
		records = append(records, jirapoll.DispatchRecord{
			Agent:         ref.Agent,
			Role:          ref.Role,
			SourceRepo:    ref.SourceRepo,
			EventType:     ref.EventType,
			EventPayload:  ref.EventPayload,
			TriggerSource: ref.TriggerSource,
			StatusRepo:    ref.StatusRepo,
			StatusNumber:  ref.StatusNumber,
		})
	}
	return records, nil
}

// EventPipelineDispatcher is the GitLab dispatch surface the record
// dispatcher needs; poll.Poller implements it.
type EventPipelineDispatcher interface {
	DispatchJiraEvent(ctx context.Context, stage string, event *normevent.Event) error
}

// GitLabDispatcher is the jirapoll output driver for GitLab targets. It
// recovers the normalized event the CEL matcher embedded in the record's
// event_payload, validates it, and starts the agent pipeline for the
// record's agent.
type GitLabDispatcher struct {
	Poller EventPipelineDispatcher
}

// Dispatch implements jirapoll.RecordDispatcher.
func (d GitLabDispatcher) Dispatch(ctx context.Context, record jirapoll.DispatchRecord) error {
	var payload struct {
		NormalizedEvent json.RawMessage `json:"_normalized_event"`
	}
	if err := json.Unmarshal([]byte(record.EventPayload), &payload); err != nil {
		return fmt.Errorf("parse event payload for %s: %w", record.Agent, err)
	}
	if len(payload.NormalizedEvent) == 0 {
		return fmt.Errorf("event payload for %s has no _normalized_event", record.Agent)
	}
	event, err := normevent.ParseJSON(payload.NormalizedEvent)
	if err != nil {
		return fmt.Errorf("event payload for %s: %w", record.Agent, err)
	}
	return d.Poller.DispatchJiraEvent(ctx, record.Agent, event)
}

// WorkflowDispatcher is the GitHub dispatch surface the record dispatcher
// needs; forge.Client implements it.
type WorkflowDispatcher interface {
	DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error
}

// The inputs of the workflow_dispatch event that carries one record.
const (
	RecordInput    = "record"    // the record, as compact JSON
	SignatureInput = "signature" // SignRecord of the record
)

// maxDispatchInputs is GitHub's limit on the inputs of one
// workflow_dispatch event: 65,535 characters. The dispatcher counts the
// bytes of the inputs' JSON encoding against it.
const maxDispatchInputs = 65535

// GitHubDispatcher is the jirapoll output driver for GitHub targets. It
// sends each record, signed, to a workflow as a workflow_dispatch event;
// the run it starts checks the signature (VerifyRecord) before the agent
// runs.
type GitHubDispatcher struct {
	Client   WorkflowDispatcher
	Owner    string    // repository of the workflow
	Repo     string    // repository of the workflow
	Workflow string    // file name under .github/workflows
	Ref      string    // branch the workflow runs on
	Secret   string    // FULLSEND_DISPATCH_SECRET
	Deadline time.Time // no dispatch call runs past it; zero means none
}

// Dispatch implements jirapoll.RecordDispatcher. A record whose inputs
// exceed GitHub's limit is refused with dispatch.ErrTransportBudget. A rate
// limit, or a call that ends because the deadline or the cycle passed,
// wraps jirapoll.ErrStopDispatch: every later call would fail the same way.
// The client resends after a 5xx or a timeout, so one call can start the
// record's run more than once.
func (d GitHubDispatcher) Dispatch(ctx context.Context, record jirapoll.DispatchRecord) error {
	if d.Secret == "" {
		return errors.New("no dispatch secret: the record's run would reject it unsigned")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode record: %w", err)
	}
	inputs := map[string]string{
		RecordInput:    string(raw),
		SignatureInput: SignRecord(d.Secret, d.Owner+"/"+d.Repo, raw),
	}
	encoded, _ := json.Marshal(inputs) // a map of strings always encodes
	if len(encoded) > maxDispatchInputs {
		return fmt.Errorf("its inputs take %d bytes, over GitHub's limit of %d: %w", len(encoded), maxDispatchInputs, dispatch.ErrTransportBudget)
	}
	if !d.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d.Deadline)
		defer cancel()
	}
	err = d.Client.DispatchWorkflow(ctx, d.Owner, d.Repo, d.Workflow, d.Ref, inputs)
	if err != nil && (gh.IsRateLimitError(err) || ctx.Err() != nil) {
		return fmt.Errorf("%w: %w", jirapoll.ErrStopDispatch, err)
	}
	return err
}

// recordSigningDomain starts every signed message, so a record signature
// can never verify a message of another kind signed with the same secret.
const recordSigningDomain = "fullsend-jira-record-v1"

// SignRecord returns the hex HMAC-SHA256, under secret, of record bound
// to repo, the owner/repo slug of the repository whose workflow runs it.
// GitHub names are case-insensitive, so repo is lower-cased: the poll and
// the record's run read it from different GitHub values.
func SignRecord(secret, repo string, record []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(recordSigningDomain + "\n" + strings.ToLower(repo) + "\n"))
	mac.Write(record)
	return hex.EncodeToString(mac.Sum(nil))
}

// ErrBadRecordSignature is returned by VerifyRecord when the signature
// does not match the record.
var ErrBadRecordSignature = errors.New("the record's signature does not match")

// VerifyRecord checks that signature is SignRecord's for record and repo
// under secret, and returns the record. The record's run calls it with
// its own repository, so a record signed for another repository fails.
func VerifyRecord(secret, repo, record, signature string) (jirapoll.DispatchRecord, error) {
	if secret == "" || repo == "" {
		return jirapoll.DispatchRecord{}, errors.New("verify record: the dispatch secret and the repository are required")
	}
	if !hmac.Equal([]byte(SignRecord(secret, repo, []byte(record))), []byte(signature)) {
		return jirapoll.DispatchRecord{}, ErrBadRecordSignature
	}
	var r jirapoll.DispatchRecord
	if err := json.Unmarshal([]byte(record), &r); err != nil {
		return jirapoll.DispatchRecord{}, fmt.Errorf("parse signed record: %w", err)
	}
	return r, nil
}
