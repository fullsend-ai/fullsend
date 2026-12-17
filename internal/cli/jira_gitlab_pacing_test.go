package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/jiradispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/poll"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// One label on one issue starts 30 distinct pipelines. Exercise the real
// dispatcher and GitLab client, including the HTTP 400 response that used
// to cause the first 25 pipelines to be created again on every poll.
func TestJiraGitLabPipelinePacing_CheckpointsOnlyCompleteIssues(t *testing.T) {
	const lastCheck = "fullsend.poll.gitlab.gitlab%2Eexample%2Ecom.group/sub.project.lastCheck"
	wrapper, err := scaffold.GitLabPerRepoFile(".gitlab/ci/fullsend-pipeline.yml")
	require.NoError(t, err)
	content := base64.StdEncoding.EncodeToString(wrapper)
	for _, tc := range []struct {
		name, token string
		wait        time.Duration
		stop        bool
	}{
		{"API retries only record 26 and creates all 30 pipelines once", "", time.Millisecond, false},
		{"job token retries only record 26 and creates all 30 pipelines once", "job-token", time.Millisecond, false},
		{"reset beyond deadline stops dispatch without advancing the checkpoint", "", time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newJiraLifecycle(t, jirapoll.TargetForgeGitLab)
			l.label(lifecycleDeveloper, "Test Commenter", "ready-to-code")
			l.matcher.Candidates = nil
			var want []string
			for i := range 30 {
				name := fmt.Sprintf("agent-%02d", i+1)
				want = append(want, name)
				l.matcher.Candidates = append(l.matcher.Candidates, harnessdispatch.TriggeredHarness{
					Name: name, Harness: &harness.Harness{Role: "coder", Trigger: lifecycleCodeTrigger},
				})
			}

			var mu sync.Mutex
			var attempts, created []string
			var reset time.Time
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					assert.Equal(t, "/api/v4/projects/"+lifecycleGitLabRepo+"/repository/files/.gitlab/ci/fullsend-pipeline.yml", r.URL.Path)
					assert.Equal(t, "main", r.URL.Query().Get("ref"))
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"encoding": "base64", "content": content}))
					return
				}
				assert.Equal(t, http.MethodPost, r.Method)
				path := "/api/v4/projects/" + lifecycleGitLabRepo
				if tc.token != "" {
					path += "/trigger"
				}
				assert.Equal(t, path+"/pipeline", r.URL.Path)
				var body struct{ Inputs struct{ Stage string } }
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				attempts = append(attempts, body.Inputs.Stage)
				// Start the simulated reset timer at the refusal, so scheduler
				// delays during the first 25 creates cannot skip the limit.
				if len(created) == 25 && reset.IsZero() {
					reset = time.Now().Add(tc.wait)
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"message":{"base":["Too many pipelines created in the last minute. Try again later."]}}`)
					return
				}
				assert.False(t, time.Now().Before(reset), "pipeline retried before the window reset")
				created = append(created, body.Inputs.Stage)
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{"id":%d}`, len(created))
			}))
			defer srv.Close()
			client, err := gitlab.New("test-token", gitlab.WithBaseURL(srv.URL))
			require.NoError(t, err)
			driver := poll.New(gitlab.NewPollClient(client), nil, l.repo, poll.Options{
				PipelineRef: "main", DispatchSecret: "test-secret", ChildDispatchJobToken: tc.token,
			})
			opts := l.options()
			opts.Dispatcher = jiradispatch.GitLabDispatcher{Poller: driver, CreationLimitWait: tc.wait}
			// Bound the test even if a regression sleeps through the one-hour window.
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run := func() error { return jirapoll.New(l.client, l.matcher, opts).Run(ctx) }
			require.NoError(t, l.client.SetEntityProperty(ctx, lifecycleIssueKey, lastCheck, l.base.Format(time.RFC3339Nano)))
			runErr := run()
			raw, readErr := l.client.GetEntityProperty(ctx, lifecycleIssueKey, lastCheck)
			require.NoError(t, readErr)
			var checkpoint time.Time
			require.NoError(t, json.Unmarshal(raw, &checkpoint))
			if tc.stop {
				require.ErrorIs(t, runErr, jirapoll.ErrStopDispatch)
				require.NoError(t, ctx.Err(), "the dispatch budget should stop the retry before caller cancellation")
				assert.True(t, checkpoint.Equal(l.base), "incomplete issue advanced")
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, want[:26], attempts)
				assert.Equal(t, want[:25], created)
				return
			}
			require.NoError(t, runErr)
			require.True(t, checkpoint.After(l.base), "completed issue did not advance")
			mu.Lock()
			assert.Equal(t, want, created, "the issue must finish on the first poll")
			assert.Len(t, attempts, 31)
			mu.Unlock()
			require.NoError(t, run(), "next poll")
			mu.Lock()
			defer mu.Unlock()
			wantAttempts := slices.Insert(slices.Clone(want), 26, want[25])
			assert.Equal(t, wantAttempts, attempts, "only record 26 should be retried")
			assert.Equal(t, want, created, "each pipeline created once across both polls")
		})
	}
}
