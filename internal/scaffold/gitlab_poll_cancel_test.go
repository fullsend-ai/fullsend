package scaffold

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pollCancelAPI serves the identity-pin endpoints plus the queued-jobs list
// and job-cancel endpoints run-poll-job.sh calls to cancel queued poll jobs
// of its own mode (#10178).
type pollCancelAPI struct {
	// pages is the body served for each page of the jobs list, starting
	// at page 1; a page past the end gets "[]".
	pages      []string
	listStatus int
	// cancelStatus is the status every cancel call gets (default 200).
	cancelStatus int

	mu         sync.Mutex
	listCalls  []*http.Request
	cancelled  []string
	cancelAuth []string
}

func (a *pollCancelAPI) start(t *testing.T) *httptest.Server {
	t.Helper()
	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"schedule"}`,
	}
	mux := buildPinAPIMux(st)
	mux.HandleFunc("/api/v4/projects/42/jobs", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.listCalls = append(a.listCalls, r)
		a.mu.Unlock()
		if a.listStatus != 0 {
			w.WriteHeader(a.listStatus)
			return
		}
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			_, _ = fmt.Sscanf(p, "%d", &page)
		}
		body := "[]"
		if page >= 1 && page <= len(a.pages) {
			body = a.pages[page-1]
		}
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/api/v4/projects/42/jobs/", func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v4/projects/42/jobs/"), "/cancel")
		if !ok || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		a.mu.Lock()
		a.cancelled = append(a.cancelled, id)
		a.cancelAuth = append(a.cancelAuth, r.Header.Get("PRIVATE-TOKEN"))
		a.mu.Unlock()
		status := a.cancelStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"id":` + id + `,"status":"canceled"}`))
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (a *pollCancelAPI) cancelledIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := append([]string(nil), a.cancelled...)
	sort.Strings(ids)
	return ids
}

// runPollJobForCancel runs run-poll-job.sh against the API in the given mode
// with a stub `fullsend` that only reports it ran.
func runPollJobForCancel(t *testing.T, api *pollCancelAPI, mode string) (string, error) {
	t.Helper()
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)
	srv := api.start(t)

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte("#!/bin/sh\necho POLL_RAN\n"), 0o755))

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + string(os.PathListSeparator) + noRetryCurlDir(t) + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_POLL_MODE=" + mode,
		// Distinct from the pinned project ID (42): the list and cancel
		// calls must use the pinned ID, which the mock serves only.
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=group/project",
		"CI_SERVER_URL=https://gitlab.example",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// pollJobNamesByMode reads the schedule description each fullsend-poll.yml
// rule maps to a FULLSEND_POLL_MODE. The poll job is named after that
// description, so it is the job name run-poll-job.sh must match.
func pollJobNamesByMode(t *testing.T) map[string]string {
	t.Helper()
	var jobs map[string]struct {
		Rules []struct {
			If        string            `yaml:"if"`
			Variables map[string]string `yaml:"variables"`
		} `yaml:"rules"`
	}
	gitlabLastYAMLDocument(t, ".gitlab/ci/fullsend-poll.yml", &jobs)
	job, ok := jobs["$[[ inputs.schedule_name | expand_vars ]]"]
	require.True(t, ok, "the scheduled poll job must exist")
	descRE := regexp.MustCompile(`\$CI_PIPELINE_SCHEDULE_DESCRIPTION == "([^"]+)"`)
	names := map[string]string{}
	for _, rule := range job.Rules {
		mode := rule.Variables["FULLSEND_POLL_MODE"]
		if mode == "" {
			continue
		}
		m := descRE.FindStringSubmatch(rule.If)
		require.Len(t, m, 2, "rule for mode %q must select a schedule description: %s", mode, rule.If)
		names[mode] = m[1]
	}
	require.ElementsMatch(t, []string{"slash", "events", "jira"}, keysOf(names))
	return names
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func queuedJob(id int, name, status, ref, source string, pipelineID int) string {
	return fmt.Sprintf(`{"id":%d,"name":%q,"status":%q,"ref":%q,"pipeline":{"id":%d,"project_id":42,"ref":%q,"source":%q}}`,
		id, name, status, ref, pipelineID, ref, source)
}

func TestRunPollJobScript_CancelsQueuedSameModePollJobs(t *testing.T) {
	names := pollJobNamesByMode(t)
	for mode, name := range names {
		t.Run(mode, func(t *testing.T) {
			var other string
			for m, n := range names {
				if m != mode {
					other = n
					break
				}
			}
			jobs := []string{
				queuedJob(201, name, "waiting_for_resource", "main", "schedule", 90),                // older, queued
				queuedJob(202, name, "created", "main", "schedule", 110),                            // newer, queued
				queuedJob(203, name, "pending", "main", "schedule", 120),                            // newer, waiting for a runner
				queuedJob(204, name, "running", "main", "schedule", 80),                             // running: never cancelled
				queuedJob(205, other, "waiting_for_resource", "main", "schedule", 95),               // different mode
				queuedJob(206, name, "created", "main", "api", 96),                                  // not a schedule pipeline
				queuedJob(207, name, "created", "feature", "schedule", 97),                          // different ref
				queuedJob(208, name, "created", "main", "schedule", 100),                            // this pipeline
				queuedJob(209, "agent", "created", "main", "api", 98),                               // agent job
				`{"id":210,"name":` + fmt.Sprintf("%q", name) + `,"status":"created","ref":"main"}`, // no pipeline
			}
			api := &pollCancelAPI{pages: []string{"[" + strings.Join(jobs, ",") + "]"}}
			out, err := runPollJobForCancel(t, api, mode)
			require.NoError(t, err, "stdout/stderr: %s", out)

			assert.Equal(t, []string{"201", "202", "203"}, api.cancelledIDs())
			for _, auth := range api.cancelAuth {
				assert.Equal(t, "poller-pat", auth, "cancels use the Poller credential")
			}
			assert.Contains(t, out, "Cancelled queued "+mode+" poll job 201 (pipeline 90): superseded by pipeline 100")
			assert.Contains(t, out, "Cancelled 3 queued "+mode+" poll job(s); running this poll")
			assert.Contains(t, out, "POLL_RAN", "the poll still runs after cancelling queued polls")

			require.Len(t, api.listCalls, 1)
			q := api.listCalls[0].URL.Query()
			assert.ElementsMatch(t, []string{"created", "waiting_for_resource", "pending"}, q["scope[]"])
			assert.Equal(t, "poller-pat", api.listCalls[0].Header.Get("PRIVATE-TOKEN"))
		})
	}
}

func TestRunPollJobScript_CancelQueuedPollJobsPaginates(t *testing.T) {
	name := pollJobNamesByMode(t)["slash"]
	page1 := make([]string, 0, 100)
	page1 = append(page1, queuedJob(301, name, "waiting_for_resource", "main", "schedule", 91))
	for i := 1; i < 100; i++ {
		page1 = append(page1, queuedJob(1000+i, "agent", "created", "main", "api", 2000+i))
	}
	page2 := []string{queuedJob(302, name, "created", "main", "schedule", 92)}
	api := &pollCancelAPI{pages: []string{
		"[" + strings.Join(page1, ",") + "]",
		"[" + strings.Join(page2, ",") + "]",
	}}
	out, err := runPollJobForCancel(t, api, "slash")
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.Equal(t, []string{"301", "302"}, api.cancelledIDs())
	assert.Len(t, api.listCalls, 2, "a short second page ends the listing")
	assert.Contains(t, out, "POLL_RAN")
}

func TestRunPollJobScript_CancelQueuedPollJobsFailsOpen(t *testing.T) {
	name := pollJobNamesByMode(t)["events"]
	queued := "[" + queuedJob(401, name, "waiting_for_resource", "main", "schedule", 91) + "," +
		queuedJob(402, name, "created", "main", "schedule", 92) + "]"
	cases := map[string]struct {
		api           *pollCancelAPI
		wantCancelled []string
		wantLog       string
	}{
		"list forbidden": {
			api:     &pollCancelAPI{listStatus: http.StatusForbidden},
			wantLog: "WARNING: could not list queued jobs",
		},
		"malformed list": {
			api:     &pollCancelAPI{pages: []string{"not json"}},
			wantLog: "WARNING: unexpected queued-jobs response",
		},
		"list is not an array": {
			api:     &pollCancelAPI{pages: []string{`{"message":"ok"}`}},
			wantLog: "WARNING: unexpected queued-jobs response",
		},
		"cancel forbidden": {
			api: &pollCancelAPI{pages: []string{queued}, cancelStatus: http.StatusForbidden},
			// The first refusal stops further attempts.
			wantCancelled: []string{"401"},
			wantLog:       "WARNING: could not cancel queued events poll job 401 (pipeline 91); leaving queued polls in place",
		},
	}
	for label, tc := range cases {
		t.Run(label, func(t *testing.T) {
			out, err := runPollJobForCancel(t, tc.api, "events")
			require.NoError(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, out, tc.wantLog)
			assert.Contains(t, out, "POLL_RAN", "the poll runs when cancelling queued polls fails")
			assert.NotContains(t, out, "Cancelled ")
			if tc.wantCancelled == nil {
				assert.Empty(t, tc.api.cancelledIDs())
			} else {
				assert.Equal(t, tc.wantCancelled, tc.api.cancelledIDs())
			}
		})
	}
}
