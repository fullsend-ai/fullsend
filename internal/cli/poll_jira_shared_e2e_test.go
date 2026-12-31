package cli

import (
	"context"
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
	return []jirapoll.DispatchRecord{{Agent: agent, Role: agent, SourceRepo: ev.Repo, EventType: ev.Source.RawType, StatusRepo: ev.Repo, RunMinutes: 20}}, nil
}

// capturedDispatches records the records a poller sends.
type capturedDispatches struct{ agents []string }

func (c *capturedDispatches) Dispatch(_ context.Context, r jirapoll.DispatchRecord) error {
	c.agents = append(c.agents, r.Agent)
	return nil
}

// sharedPoller is one repository's poller in a shared Jira project.
type sharedPoller struct {
	poller *jirapoll.Poller
	sent   *capturedDispatches
}

// TestSharedJira_TwoPollers runs two repositories' pollers, with
// shared_jira, over one Jira project served by jiramock, with one Jira
// account (ADR 0186). A triage request is triaged once, in the lead; a code
// request with no target waits; once a person names a target, code runs
// only there, and both repositories end with no coordination labels.
func TestSharedJira_TwoPollers(t *testing.T) {
	const issueKey = "PROJ-1"
	srv, state := jiramock.NewServer()
	t.Cleanup(srv.Close)
	state.AddIssue(issueKey, []string{"bug"})

	// The poller reads "now" from the wall clock, and Jira history is
	// placed in the past with increasing times, so each cycle's checkpoint
	// covers what came before. edits is when the next edit the pollers send
	// lands.
	now := time.Now().Truncate(time.Second)
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	var edits time.Time
	state.SetEditClock(func() time.Time {
		edits = edits.Add(time.Second)
		return edits
	})

	newPoller := func(repo string) sharedPoller {
		client, err := jira.New("test-token", jira.WithBaseURL(srv.URL), jira.WithHTTPClient(http.DefaultClient))
		require.NoError(t, err)
		sent := &capturedDispatches{}
		p := jirapoll.New(client, sharedRequestMatcher{"ready-for-triage": "triage", "ready-to-code": "code"}, jirapoll.Options{
			TargetRepo:              repo,
			JiraBaseURL:             srv.URL,
			JiraProjects:            []string{"PROJ"},
			FirstPollBackfillWindow: 24 * time.Hour,
			SharedJira:              true,
			Dispatcher:              sent,
		})
		return sharedPoller{poller: p, sent: sent}
	}
	frontend, backend := newPoller("acme/frontend"), newPoller("acme/backend")
	cycle := func(name string, editsFrom time.Time) {
		t.Helper()
		edits = editsFrom
		frontend.sent.agents, backend.sent.agents = nil, nil
		require.NoError(t, frontend.poller.Run(context.Background()), name+": frontend")
		require.NoError(t, backend.poller.Run(context.Background()), name+": backend")
	}
	labels := func() []string { return state.Labels(issueKey) }
	coordination := func() []string {
		return slices.DeleteFunc(slices.Clone(labels()), func(l string) bool {
			return !strings.HasPrefix(l, "candidate:") && !strings.HasPrefix(l, "lead:") && !strings.HasPrefix(l, "target:")
		})
	}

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
	cycle("lease live", at(9*time.Minute))
	assert.Empty(t, frontend.sent.agents, "the turn's run is not dispatched again")

	// The triage run releases its lease (as fullsend run does after its
	// post-script), and a person asks for code with no target.
	edits = at(8 * time.Minute)
	frontendClient, err := jira.New("test-token", jira.WithBaseURL(srv.URL), jira.WithHTTPClient(http.DefaultClient))
	require.NoError(t, err)
	require.NoError(t, frontendClient.RemoveIssueLabel(context.Background(), issueKey, "lead:github.com/acme/frontend"))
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
