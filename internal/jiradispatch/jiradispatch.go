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
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/harness"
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
// policy refuses, a nil event included, are dropped silently, a Jira
// comment starts nothing, and each matching harness is projected into a
// jirapoll.DispatchRecord carrying its execution ref and the normalized
// event as the record's event payload.
func (m *Matcher) Match(_ context.Context, event *normevent.Event) ([]jirapoll.DispatchRecord, error) {
	// The gate refuses a nil event, so the checks below can read it.
	if !harnessdispatch.IsEventAuthorizedWith(event, m.Auth) {
		return nil, nil
	}
	// On Jira a person asks for an agent by adding a label (ADR 0096), so
	// no trigger is evaluated for a comment there: not a typed command
	// such as /fs-code, and not a custom rule that reads comment text.
	if event.Source.System == normevent.SystemJira && event.Transition.Kind == normevent.TransitionCommentAdded {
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

			RunMinutes: RunMinutes(h.Harness),
		})
	}
	return records, nil
}

var _ jirapoll.RefusalReporter = (*Matcher)(nil)

// DefaultTimeoutMinutes is the per-iteration budget fullsend run gives a
// harness that sets no timeout_minutes.
const DefaultTimeoutMinutes = 30

// RunMinutes is the longest a run of h can take: its timeout_minutes, or
// DefaultTimeoutMinutes, for each iteration its validation loop allows.
func RunMinutes(h *harness.Harness) int {
	timeout := h.TimeoutMinutes
	if timeout <= 0 {
		timeout = DefaultTimeoutMinutes
	}
	if h.ValidationLoop != nil && h.ValidationLoop.MaxIterations > 1 {
		return timeout * h.ValidationLoop.MaxIterations
	}
	return timeout
}

// RefusedAgents names the agents whose trigger matches a person's Jira
// label add but whose role threshold the person does not meet, so the
// poller can remove the label as its answer to the refused request (ADR
// 0096). A label that no trigger matches is not a request and stays on, as
// does a label added by a bot or by an actor whose role lookup failed. It
// is for an event Match returned no record for: when the actor may start
// an agent the label matches, the run removes the label instead. Match
// skips an agent whose trigger fails to evaluate, so when the trigger of
// an agent the actor may start fails while another agent is refused, the
// refusal is not proven: RefusedAgents returns an error, and the label
// stays on.
func (m *Matcher) RefusedAgents(event *normevent.Event) ([]string, error) {
	if event.Source.System != normevent.SystemJira ||
		event.Transition.Label == nil || event.Transition.Label.Action != "added" ||
		event.Actor.Kind != normevent.ActorHuman ||
		(event.Actor.RoleVerified != nil && !*event.Actor.RoleVerified) {
		return nil, nil
	}
	allowed, refused := harnessdispatch.PartitionAuthorizedHarnessesWith(m.Candidates, event, m.Auth)
	// MatchHarnesses also reports a refused agent's trigger that fails to
	// evaluate, which Match, evaluating only allowed agents, never sees.
	matched, err := harnessdispatch.MatchHarnesses(refused, event)
	if err != nil || len(matched) == 0 {
		return nil, err
	}
	eventMap, err := event.ToMap()
	if err != nil {
		return nil, err
	}
	for _, h := range allowed {
		if _, err := harness.EvaluateTrigger(h.Harness.Trigger, eventMap); err != nil {
			return nil, fmt.Errorf("the trigger of agent %q, which the actor may start, failed to evaluate: %w", h.Name, err)
		}
	}
	var names []string
	for _, h := range matched {
		names = append(names, h.Name)
	}
	return names, nil
}

// EventPipelineDispatcher is the GitLab dispatch surface the record
// dispatcher needs. The deadline bounds preflight reads and the start
// of each attempt. A zero deadline leaves only ctx in effect.
type EventPipelineDispatcher interface {
	DispatchJiraEvent(ctx context.Context, deadline time.Time, stage string, event *normevent.Event) error
}

// GitLabDispatcher is the jirapoll output driver for GitLab targets. It
// recovers the normalized event the CEL matcher embedded in the record's
// event_payload, validates it, and starts the agent pipeline for the
// record's agent.
type GitLabDispatcher struct {
	Poller EventPipelineDispatcher

	// CreationLimitWait is how long to wait after GitLab's pipeline
	// creation limit before trying the record again (default: 1m). The
	// limit counts the pipelines a project creates per minute (25 on
	// GitLab.com), so a minute lets it reset.
	CreationLimitWait time.Duration
}

var _ jirapoll.DeadlineDispatcher = GitLabDispatcher{}

// DefaultCreationLimitWait is GitLabDispatcher's default CreationLimitWait.
const DefaultCreationLimitWait = time.Minute

// Dispatch implements jirapoll.RecordDispatcher. It is DispatchBy with
// ctx's deadline, if any, as the dispatch deadline.
func (d GitLabDispatcher) Dispatch(ctx context.Context, record jirapoll.DispatchRecord) error {
	deadline, _ := ctx.Deadline()
	return d.DispatchBy(ctx, deadline, record)
}

// DispatchBy implements jirapoll.DeadlineDispatcher. Preflight reads, retry
// waits and the start of each create are bounded by deadline (zero for
// none); a create GitLab has already received finishes under ctx and the
// HTTP client's timeout, so its acknowledgement is not lost.
//
// When GitLab refuses the create with its pipeline creation limit (HTTP
// 400, see gitlab.IsPipelineCreationLimit), DispatchBy waits
// CreationLimitWait and tries the same record again, for as long as the
// wait ends before deadline. Otherwise, or without a deadline, it wraps
// jirapoll.ErrStopDispatch, so the poll stops sending for the cycle and the
// issue is sent again from its first record in the next cycle. A 400 that
// is not recognized as the creation limit fails only this record.
func (d GitLabDispatcher) DispatchBy(ctx context.Context, deadline time.Time, record jirapoll.DispatchRecord) error {
	event, err := recordEvent(record)
	if err != nil {
		return err
	}
	wait := d.CreationLimitWait
	if wait <= 0 {
		wait = DefaultCreationLimitWait
	}
	for {
		err = d.Poller.DispatchJiraEvent(ctx, deadline, record.Agent, event)
		if !gitlab.IsPipelineCreationLimit(err) {
			break
		}
		if deadline.IsZero() || !time.Now().Add(wait).Before(deadline) {
			return fmt.Errorf("%w: GitLab's pipeline creation limit would not reset before the dispatch deadline: %w", jirapoll.ErrStopDispatch, err)
		}
		log.Printf("GitLab's pipeline creation limit was reached dispatching %s; waiting %s before trying it again", record.Agent, wait)
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: waiting out GitLab's pipeline creation limit: %w", jirapoll.ErrStopDispatch, ctx.Err())
		}
	}
	if errors.Is(err, dispatch.ErrTransportBudget) {
		return fmt.Errorf("%w: %w", jirapoll.ErrDiscardRecord, err)
	}
	return err
}

// recordEvent recovers the normalized event embedded in record's
// event_payload.
func recordEvent(record jirapoll.DispatchRecord) (*normevent.Event, error) {
	var payload struct {
		NormalizedEvent json.RawMessage `json:"_normalized_event"`
	}
	if err := json.Unmarshal([]byte(record.EventPayload), &payload); err != nil {
		return nil, fmt.Errorf("parse event payload for %s: %w", record.Agent, err)
	}
	if len(payload.NormalizedEvent) == 0 {
		return nil, fmt.Errorf("event payload for %s has no _normalized_event", record.Agent)
	}
	event, err := normevent.ParseJSON(payload.NormalizedEvent)
	if err != nil {
		return nil, fmt.Errorf("event payload for %s: %w", record.Agent, err)
	}
	return event, nil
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
// bytes of the inputs' JSON encoding against it (the record, its signature
// and the JSON around them): text never has fewer bytes than characters.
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

// CheckRecordBudget checks the signed inputs locally, before the poller
// admits the issue's records to the cycle. Dispatch encodes and signs the
// request again at send time.
func (d GitHubDispatcher) CheckRecordBudget(record jirapoll.DispatchRecord) error {
	_, err := d.signedInputs(record)
	return err
}

// Dispatch implements jirapoll.RecordDispatcher. Once the deadline or the
// cycle has passed, a call sends nothing and wraps jirapoll.ErrStopDispatch,
// whatever the record: every later call would fail the same way. A record
// whose inputs exceed GitHub's limit is refused with
// dispatch.ErrTransportBudget. The client retries a rate limit inside the
// deadline, so an issue with more records than one burst can still go out
// whole in one cycle. A limit it gives up on after its retries, or one the
// deadline cuts short, wraps jirapoll.ErrStopDispatch and the poll stops
// sending for the cycle. The issue is then sent again from its first
// record in the next cycle, so an issue that meets such a limit every
// cycle is never committed. The client waits only seconds for a secondary
// limit sent as a 429 without Retry-After, and does not honour a
// Retry-After over five minutes. The client resends after a 5xx or a
// timeout, so one call can start the record's run more than once.
func (d GitHubDispatcher) Dispatch(ctx context.Context, record jirapoll.DispatchRecord) error {
	if d.Secret == "" {
		return errors.New("no dispatch secret: the record's run would reject it unsigned")
	}
	if !d.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d.Deadline)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", jirapoll.ErrStopDispatch, err)
	}
	inputs, err := d.signedInputs(record)
	if err != nil {
		return err
	}
	err = d.Client.DispatchWorkflow(ctx, d.Owner, d.Repo, d.Workflow, d.Ref, inputs)
	if err != nil && (gh.IsRateLimitError(err) || ctx.Err() != nil) {
		return fmt.Errorf("%w: %w", jirapoll.ErrStopDispatch, err)
	}
	return err
}

func (d GitHubDispatcher) signedInputs(record jirapoll.DispatchRecord) (map[string]string, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("encode record: %w", err)
	}
	inputs := map[string]string{
		RecordInput:    string(raw),
		SignatureInput: SignRecord(d.Secret, d.Owner+"/"+d.Repo, time.Now().Add(RecordValidity), raw),
	}
	encoded, _ := json.Marshal(inputs) // a map of strings always encodes
	if len(encoded) > maxDispatchInputs {
		return nil, fmt.Errorf("its inputs take %d bytes, over GitHub's limit of %d: %w", len(encoded), maxDispatchInputs, dispatch.ErrTransportBudget)
	}
	return inputs, nil
}

// RecordValidity is how long a record's signature verifies after the poll
// signs it, so a captured record cannot start a run later than that. GitHub
// cancels a job that has waited 24 hours for a self-hosted runner; the
// extra hour covers the rest of the time from signing to the record's check
// (resends, creating the run, the job's steps before the check), so a
// record's own run is not turned away for waiting in the queue.
const RecordValidity = 25 * time.Hour

// recordSigningDomain starts every signed message, so a record signature
// can never verify a message of another kind signed with the same secret.
const recordSigningDomain = "fullsend-jira-record-v1"

// SignRecord returns the signature of record that verifies until expires:
// the expiry in Unix seconds, a dot, and the hex HMAC-SHA256 under secret of
// the record bound to that expiry and to repo, the owner/repo slug of the
// repository whose workflow runs it. GitHub names are case-insensitive, so
// repo is lower-cased: the poll and the record's run read it from different
// GitHub values.
func SignRecord(secret, repo string, expires time.Time, record []byte) string {
	exp := strconv.FormatInt(expires.Unix(), 10)
	return exp + "." + recordMAC(secret, repo, exp, record)
}

// recordMAC is the hex HMAC-SHA256 SignRecord signs with, over the expiry
// as written in the signature.
func recordMAC(secret, repo, exp string, record []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(recordSigningDomain + "\n" + strings.ToLower(repo) + "\n" + exp + "\n"))
	mac.Write(record)
	return hex.EncodeToString(mac.Sum(nil))
}

// ErrBadRecordSignature is returned by VerifyRecord when the signature
// does not match the record.
var ErrBadRecordSignature = errors.New("the record's signature does not match")

// ErrRecordExpired is returned by VerifyRecord for a record whose signature
// matches but whose expiry has passed.
var ErrRecordExpired = errors.New("the record's signature has expired")

// VerifyRecord checks that signature is SignRecord's for record and repo
// under secret and has not expired at now, and returns the record. The
// record's run calls it with its own repository, so a record signed for
// another repository fails.
func VerifyRecord(secret, repo, record, signature string, now time.Time) (jirapoll.DispatchRecord, error) {
	if secret == "" || repo == "" {
		return jirapoll.DispatchRecord{}, errors.New("verify record: the dispatch secret and the repository are required")
	}
	exp, mac, _ := strings.Cut(signature, ".")
	expires, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || !hmac.Equal([]byte(recordMAC(secret, repo, exp, []byte(record))), []byte(mac)) {
		return jirapoll.DispatchRecord{}, ErrBadRecordSignature
	}
	if at := time.Unix(expires, 0); now.After(at) {
		return jirapoll.DispatchRecord{}, fmt.Errorf("%w (at %s)", ErrRecordExpired, at.UTC().Format(time.RFC3339))
	}
	var r jirapoll.DispatchRecord
	if err := json.Unmarshal([]byte(record), &r); err != nil {
		return jirapoll.DispatchRecord{}, fmt.Errorf("parse signed record: %w", err)
	}
	return r, nil
}
