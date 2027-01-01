package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/jiramock"
)

// sharedRequestMatcher routes the addition of a request label to its
// agent, as the shipped triggers do.
type sharedRequestMatcher map[string]string

func (m sharedRequestMatcher) Match(_ context.Context, ev *normevent.Event) ([]jirapoll.DispatchRecord, error) {
	l := ev.Transition.Label
	if l == nil || l.Action != "added" || m[l.Name] == "" {
		return nil, nil
	}
	agent := m[l.Name]
	return []jirapoll.DispatchRecord{{Agent: agent, Role: agent, SourceRepo: ev.Repo, EventType: ev.Source.RawType, StatusRepo: ev.Repo, RunMinutes: 20, EventPayload: json.RawMessage(`{"type":"jira"}`)}}, nil
}

// capturedDispatches records the records a poller sends.
type capturedDispatches struct {
	agents   []string
	payloads []json.RawMessage
}

func (c *capturedDispatches) Dispatch(_ context.Context, r jirapoll.DispatchRecord) error {
	c.agents = append(c.agents, r.Agent)
	c.payloads = append(c.payloads, r.EventPayload)
	return nil
}

// sharedPoller is one repository's poller in a shared Jira project.
type sharedPoller struct {
	poller *jirapoll.Poller
	sent   *capturedDispatches
}

// sharedProject is a Jira project served by jiramock and polled by the
// frontend and backend repositories with shared_jira, under one Jira
// account (ADR 0186).
type sharedProject struct {
	t                 *testing.T
	issueKey          string
	state             *jiramock.State
	url               string
	now               time.Time
	edits             time.Time // when the next edit the pollers or the client send lands
	frontend, backend sharedPoller
	client            *jira.LiveClient // the shared account, as a run uses it
}

func newSharedProject(t *testing.T, issueKey string) *sharedProject {
	t.Helper()
	srv, state := jiramock.NewServer()
	t.Cleanup(srv.Close)
	state.AddIssue(issueKey, []string{"bug"})

	// The poller reads "now" from the wall clock, and Jira history is
	// placed in the past with increasing times, so each cycle's checkpoint
	// covers what came before.
	sp := &sharedProject{t: t, issueKey: issueKey, state: state, url: srv.URL, now: time.Now().Truncate(time.Second)}
	state.SetEditClock(func() time.Time {
		sp.edits = sp.edits.Add(time.Second)
		return sp.edits
	})
	sp.frontend, sp.backend = sp.newPoller("acme/frontend"), sp.newPoller("acme/backend")
	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL), jira.WithHTTPClient(http.DefaultClient))
	require.NoError(t, err)
	sp.client = client
	return sp
}

func (sp *sharedProject) newPoller(repo string) sharedPoller {
	client, err := jira.New("test-token", jira.WithBaseURL(sp.url), jira.WithHTTPClient(http.DefaultClient))
	require.NoError(sp.t, err)
	sent := &capturedDispatches{}
	p := jirapoll.New(client, sharedRequestMatcher{"ready-for-triage": "triage", "ready-to-code": "code"}, jirapoll.Options{
		TargetRepo:              repo,
		JiraBaseURL:             sp.url,
		JiraProjects:            []string{"PROJ"},
		FirstPollBackfillWindow: 24 * time.Hour,
		SharedJira:              true,
		Dispatcher:              sent,
		// Both repositories are private, so either may lead repo-finder.
		RepoVisibility: func(context.Context, string) (jirapoll.Visibility, error) { return jirapoll.VisibilityPrivate, nil },
	})
	return sharedPoller{poller: p, sent: sent}
}

// at is d before the test started.
func (sp *sharedProject) at(d time.Duration) time.Time { return sp.now.Add(-d) }

// cycle runs one poll cycle of each repository, frontend first, with their
// edits landing from editsFrom.
func (sp *sharedProject) cycle(name string, editsFrom time.Time) {
	sp.t.Helper()
	sp.edits = editsFrom
	sp.frontend.sent.agents, sp.backend.sent.agents = nil, nil
	sp.frontend.sent.payloads, sp.backend.sent.payloads = nil, nil
	require.NoError(sp.t, sp.frontend.poller.Run(context.Background()), name+": frontend")
	require.NoError(sp.t, sp.backend.poller.Run(context.Background()), name+": backend")
}

// write adds (or, with remove, removes) label as the shared account at t,
// as a run does.
func (sp *sharedProject) write(label string, t time.Time, remove bool) {
	sp.t.Helper()
	sp.edits = t.Add(-time.Second)
	write := sp.client.AddIssueLabel
	if remove {
		write = sp.client.RemoveIssueLabel
	}
	require.NoError(sp.t, write(context.Background(), sp.issueKey, label))
}

func (sp *sharedProject) labels() []string { return sp.state.Labels(sp.issueKey) }

// coordination returns the issue's candidate:, lead: and target: labels.
func (sp *sharedProject) coordination() []string {
	return slices.DeleteFunc(slices.Clone(sp.labels()), func(l string) bool {
		return !strings.HasPrefix(l, "candidate:") && !strings.HasPrefix(l, "lead:") && !strings.HasPrefix(l, "target:")
	})
}

// TestSharedJira_TwoPollers runs two repositories' pollers, with
// shared_jira, over one Jira project served by jiramock, with one Jira
// account (ADR 0186). A triage request is triaged once, in the lead; a code
// request with no target waits; once a person names a target, code runs
// only there, and both repositories end with no coordination labels.
func TestSharedJira_TwoPollers(t *testing.T) {
	const issueKey = "PROJ-1"
	sp := newSharedProject(t, issueKey)
	state, at, cycle, labels, coordination := sp.state, sp.at, sp.cycle, sp.labels, sp.coordination
	frontend, backend := sp.frontend, sp.backend

	// A person asks for triage an hour ago. Both repositories register.
	state.AddLabelChangeAt(issueKey, "ready-for-triage", at(60*time.Minute))
	cycle("register", at(59*time.Minute))
	assert.Empty(t, frontend.sent.agents)
	assert.Empty(t, backend.sent.agents)
	assert.ElementsMatch(t, []string{"candidate:github.com/acme/frontend", "candidate:github.com/acme/backend"}, coordination())

	// Registration has closed: the first repository to look takes the
	// lead, and the other sees a live lease.
	cycle("take the lead", at(10*time.Minute))
	assert.Contains(t, labels(), "lead:github.com/acme/frontend")
	assert.NotContains(t, labels(), "lead:github.com/acme/backend")

	// The lead runs triage, once.
	cycle("lead", at(9*time.Minute))
	assert.Equal(t, []string{"triage"}, frontend.sent.agents)
	assert.Empty(t, backend.sent.agents, "only the lead triages")
	// The run names its lead turn, which it confirms before it writes.
	if assert.Len(t, frontend.sent.payloads, 1) {
		turn, ok := jirapoll.ParseRunTurn(frontend.sent.payloads[0], "triage")
		assert.True(t, ok && !turn.LeadAt.IsZero() && turn.Request.Equal(at(60*time.Minute)), "turn = %+v", turn)
	}
	cycle("lease live", at(9*time.Minute))
	assert.Empty(t, frontend.sent.agents, "the turn's run is not dispatched again")

	// The triage run releases its lease (as fullsend run does after its
	// post-script), and a person asks for code with no target.
	sp.write("lead:github.com/acme/frontend", at(8*time.Minute), true)
	state.AddLabelChangeAt(issueKey, "ready-to-code", at(7*time.Minute))
	cycle("code waits", at(6*time.Minute))
	assert.Empty(t, frontend.sent.agents, "code waits for a target")
	assert.Empty(t, backend.sent.agents, "code waits for a target")

	// A person names the backend as the target: code runs there only, and
	// both repositories leave.
	state.AddLabelChangeAt(issueKey, "force-target:github.com/acme/backend", at(5*time.Minute))
	cycle("target set", at(4*time.Minute))
	assert.Empty(t, frontend.sent.agents)
	assert.Equal(t, []string{"code"}, backend.sent.agents)
	assert.Empty(t, coordination(), "both repositories removed their coordination labels")

	cycle("done", at(3*time.Minute))
	assert.Empty(t, frontend.sent.agents)
	assert.Empty(t, backend.sent.agents, "nothing is dispatched again")
}

// TestSharedJira_TargetsCommitOnRelease runs repo-finder's lead over two
// repositories (ADR 0186 item 5). A code request with no target opens the
// repo-finder step; its lead writes one target: label, a poll runs before
// the next, and neither repository acts on the partial choice or drops the
// request. Once the lead releases, code runs in both targets from the
// original request, and the targets stay for later requests.
func TestSharedJira_TargetsCommitOnRelease(t *testing.T) {
	sp := newSharedProject(t, "PROJ-1")
	at := sp.at

	sp.state.AddLabelChangeAt(sp.issueKey, "ready-to-code", at(40*time.Minute))
	sp.cycle("register", at(39*time.Minute))
	assert.ElementsMatch(t, []string{"candidate:github.com/acme/frontend", "candidate:github.com/acme/backend"}, sp.coordination())

	sp.cycle("take the lead", at(20*time.Minute))
	require.Contains(t, sp.labels(), "lead:github.com/acme/frontend")

	sp.cycle("lead", at(19*time.Minute))
	assert.Equal(t, []string{"repo-finder"}, sp.frontend.sent.agents)
	assert.Empty(t, sp.backend.sent.agents, "only the lead runs repo-finder")

	// repo-finder's apply writes its first target, and both poll.
	sp.write("target:github.com/acme/backend", at(15*time.Minute), false)
	sp.cycle("between target writes", at(14*time.Minute))
	assert.Empty(t, sp.frontend.sent.agents, "a target: written under a live lease does not count yet")
	assert.Empty(t, sp.backend.sent.agents, "a target: written under a live lease does not count yet")
	assert.ElementsMatch(t, []string{"candidate:github.com/acme/frontend", "candidate:github.com/acme/backend",
		"lead:github.com/acme/frontend", "target:github.com/acme/backend"}, sp.coordination(), "both keep the request")

	// It writes the second target, and the run releases the lead.
	sp.write("target:github.com/acme/frontend", at(12*time.Minute), false)
	sp.write("lead:github.com/acme/frontend", at(11*time.Minute), true)
	sp.cycle("released", at(10*time.Minute))
	assert.Equal(t, []string{"code"}, sp.frontend.sent.agents)
	assert.Equal(t, []string{"code"}, sp.backend.sent.agents)
	assert.ElementsMatch(t, []string{"target:github.com/acme/frontend", "target:github.com/acme/backend"}, sp.coordination(),
		"the candidates leave; the targets stay")

	sp.cycle("done", at(9*time.Minute))
	assert.Empty(t, sp.frontend.sent.agents)
	assert.Empty(t, sp.backend.sent.agents, "nothing is dispatched again")
}

// TestSharedJira_StepsOpenInRequestOrder polls two repositories in
// different phases over a code request with no target followed by a
// triage request (ADR 0186 item 2). The frontend sees the code request
// alone, the backend sees both in one cycle; both open the repo-finder step
// first, so both read the same lead: label as the same step.
func TestSharedJira_StepsOpenInRequestOrder(t *testing.T) {
	sp := newSharedProject(t, "PROJ-1")
	at := sp.at

	sp.state.AddLabelChangeAt(sp.issueKey, "ready-to-code", at(45*time.Minute))
	sp.edits = at(44 * time.Minute)
	require.NoError(t, sp.frontend.poller.Run(context.Background()), "frontend alone")
	sp.state.AddLabelChangeAt(sp.issueKey, "ready-for-triage", at(43*time.Minute))
	sp.cycle("register", at(42*time.Minute))
	for _, repo := range []string{"frontend", "backend"} {
		raw, err := sp.client.GetEntityProperty(context.Background(), sp.issueKey, "fullsend.poll.acme."+repo+".holds")
		require.NoError(t, err, repo)
		var holds map[string]string
		require.NoError(t, json.Unmarshal(raw, &holds), repo)
		assert.Equal(t, holds["code"], holds["repo-finder"], "%s: the repo-finder step opens at the code request; holds %v", repo, holds)
		assert.NotEmpty(t, holds["repo-finder"], "%s: holds %v", repo, holds)
	}

	sp.cycle("take the lead", at(20*time.Minute))
	sp.cycle("lead", at(19*time.Minute))
	assert.Equal(t, []string{"repo-finder"}, sp.frontend.sent.agents, "the earlier request's step runs first")
	assert.Empty(t, sp.backend.sent.agents)
}
