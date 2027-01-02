package steps

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/ci"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// fakeBotActorCI serves one workflow run named after the pushed workflow.
type fakeBotActorCI struct {
	ci.Driver

	scm *fakeMintProbeSCM
	run *forge.WorkflowRun
}

func (f *fakeBotActorCI) ListRecentRuns(context.Context, string, string, int) ([]forge.WorkflowRun, error) {
	if f.run == nil {
		return nil, nil
	}
	run := *f.run
	for key := range f.scm.branchFiles {
		if strings.Contains(key, ".github/workflows/bot-actor-") {
			run.Name = strings.TrimSuffix(filepath.Base(key), ".yml")
		}
	}
	return []forge.WorkflowRun{run}, nil
}

// botActorSCM adds the issue calls the e2e bot makes to the branch fake.
type botActorSCM struct {
	*fakeMintProbeSCM

	comments []string
	labels   []string
	reviews  []string
}

func (f *botActorSCM) SubmitPullRequestReview(_ context.Context, _, _ string, number int, event string) error {
	f.reviews = append(f.reviews, fmt.Sprintf("#%d %s", number, event))
	return nil
}

func (f *botActorSCM) AddComment(_ context.Context, _, _ string, _ int, body string) (*forge.IssueComment, error) {
	f.comments = append(f.comments, body)
	return &forge.IssueComment{Body: body}, nil
}

func (f *botActorSCM) AddIssueLabels(_ context.Context, _, _ string, _ int, labels ...string) error {
	f.labels = append(f.labels, labels...)
	return nil
}

func botActorTestWorld(run *forge.WorkflowRun) (*world.World, *botActorSCM) {
	scmDriver := &botActorSCM{fakeMintProbeSCM: newFakeMintProbeSCM()}
	w := mintProbeTestWorld(scmDriver, &fakeBotActorCI{scm: scmDriver.fakeMintProbeSCM, run: run})
	w.IssueNumber = 9
	return w, scmDriver
}

func validBotActorSpec() botActorWorkflowSpec {
	return botActorWorkflowSpec{
		Name:     "bot-actor-0a1b2c3d",
		Branch:   "behaviour/bot-actor-0a1b2c3d",
		Role:     "review",
		Repo:     "halfsend-03/test-repo-07",
		RepoName: "test-repo-07",
		Issue:    9,
		Action:   botActionComment,
		Value:    "/fs-do",
	}
}

func TestRenderBotActorWorkflow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		action, value, apiPath string
	}{
		{botActionComment, "/fs-do", "comments"},
		{botActionLabel, "do-it", "labels"},
	} {
		spec := validBotActorSpec()
		spec.Action, spec.Value = tc.action, tc.value
		rendered, err := renderBotActorWorkflow(spec)
		require.NoError(t, err, tc.action)

		var doc struct {
			Name string `yaml:"name"`
			On   struct {
				Push struct {
					Branches []string `yaml:"branches"`
				} `yaml:"push"`
			} `yaml:"on"`
			Jobs map[string]struct {
				Permissions map[string]string `yaml:"permissions"`
				Steps       []struct {
					Env map[string]string `yaml:"env"`
					Run string            `yaml:"run"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		require.NoError(t, yaml.Unmarshal(rendered, &doc), tc.action)
		assert.Equal(t, spec.Name, doc.Name)
		assert.Equal(t, []string{spec.Branch}, doc.On.Push.Branches)
		job := doc.Jobs["act"]
		assert.Equal(t, map[string]string{"id-token": "write"}, job.Permissions)
		require.Len(t, job.Steps, 1)
		env := job.Steps[0].Env
		assert.Equal(t, "review", env["ROLE"])
		assert.Equal(t, "halfsend-03/test-repo-07", env["REPO"])
		assert.Equal(t, "test-repo-07", env["REPO_NAME"])
		assert.Equal(t, "9", env["ISSUE"])
		assert.Equal(t, tc.action, env["ACTION"])
		assert.Equal(t, tc.value, env["VALUE"])
		assert.Equal(t, "${{ vars.FULLSEND_MINT_URL }}", env["MINT_URL"])
		assert.Contains(t, job.Steps[0].Run, `${MINT_URL%/}/v1/token`)
		assert.Contains(t, job.Steps[0].Run, "http_code}", "the revoke command keeps its curl format")

		// The OIDC token is only requested for an https mint URL, and the
		// mint call itself is restricted to https.
		guardURL := strings.Index(job.Steps[0].Run, `"${MINT_URL}" != https://*`)
		fetchOIDC := strings.Index(job.Steps[0].Run, `${ACTIONS_ID_TOKEN_REQUEST_URL}`)
		require.GreaterOrEqual(t, guardURL, 0, "no https check on the mint URL")
		assert.Less(t, guardURL, fetchOIDC, "the https check runs before the OIDC token is requested")
		assert.Contains(t, job.Steps[0].Run, `mint_proto='=https'`)
		assert.Contains(t, job.Steps[0].Run, `--proto "${mint_proto}"`)
		assert.Contains(t, job.Steps[0].Run, `"${GITHUB_API_URL}/installation/token"`)
		assert.NotContains(t, job.Steps[0].Run, "api.github.com", "the runner's GitHub API, not github.com's")
		assert.Contains(t, job.Steps[0].Run, tc.apiPath)

		// Each value is checked against the token allowlist before it is
		// masked, so a response cannot inject a workflow command.
		run := job.Steps[0].Run
		assert.Contains(t, run, `token_re='^[A-Za-z0-9._~+/=-]+$'`)
		for _, name := range []string{"oidc_token", "minted"} {
			guard := strings.Index(run, `usable_token "${`+name+`}"`)
			mask := strings.Index(run, `echo "::add-mask::${`+name+`}"`)
			require.GreaterOrEqual(t, guard, 0, "no token guard for %s", name)
			require.GreaterOrEqual(t, mask, 0, "no add-mask for %s", name)
			assert.Less(t, guard, mask, "%s is guarded before it is masked", name)
		}
	}
}

func TestRenderBotActorWorkflow_ScriptSyntax(t *testing.T) {
	t.Parallel()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	rendered, err := renderBotActorWorkflow(validBotActorSpec())
	require.NoError(t, err)
	var doc struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(rendered, &doc))
	cmd := exec.Command(bash, "-n")
	cmd.Stdin = strings.NewReader(doc.Jobs["act"].Steps[0].Run)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// TestRenderBotActorWorkflow_ScriptReportsStepStatus runs the rendered
// step against stub OIDC, mint and GitHub endpoints and checks that the
// output names each request with its HTTP status, so a failed token
// exchange shows whether the OIDC or the mint request failed.
func TestRenderBotActorWorkflow_ScriptReportsStepStatus(t *testing.T) {
	t.Parallel()

	var missing []string
	for _, tool := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if len(missing) > 0 {
		t.Skipf("%v not available", missing)
	}

	spec := validBotActorSpec()
	rendered, err := renderBotActorWorkflow(spec)
	require.NoError(t, err)
	var doc struct {
		Jobs map[string]struct {
			Steps []struct {
				Env map[string]string `yaml:"env"`
				Run string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(rendered, &doc))
	step := doc.Jobs["act"].Steps[0]

	const oidcToken = "oidc.jwt.value"
	run := func(t *testing.T, mintStatus int) (string, *atomic.Int32, error) {
		t.Helper()
		var revoked atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/oidc":
				_, _ = io.WriteString(w, `{"value":"`+oidcToken+`"}`)
			case r.URL.Path == "/v1/token":
				w.WriteHeader(mintStatus)
				if mintStatus == http.StatusOK {
					_, _ = io.WriteString(w, `{"token":"ghs_minted"}`)
				} else {
					_, _ = io.WriteString(w, `{"error":"authentication failed"}`)
				}
			case r.URL.Path == "/installation/token" && r.Method == http.MethodDelete:
				revoked.Add(1)
				w.WriteHeader(http.StatusNoContent)
			case r.URL.Path == "/repos/"+spec.Repo+"/issues/9/comments":
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		t.Cleanup(cancel)
		cmd := exec.CommandContext(ctx, "bash", "-c", step.Run)
		cmd.Dir = t.TempDir()
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"TMPDIR=" + t.TempDir(),
			"MINT_URL=" + srv.URL,
			"ACTIONS_ID_TOKEN_REQUEST_URL=" + srv.URL + "/oidc?api-version=2.0",
			"ACTIONS_ID_TOKEN_REQUEST_TOKEN=request-token",
			"GITHUB_API_URL=" + srv.URL,
		}
		for _, k := range []string{"ROLE", "REPO", "REPO_NAME", "ISSUE", "ACTION", "VALUE"} {
			cmd.Env = append(cmd.Env, k+"="+step.Env[k])
		}
		out, err := cmd.CombinedOutput()
		return string(out), &revoked, err
	}

	t.Run("mint rejects", func(t *testing.T) {
		t.Parallel()
		out, _, err := run(t, http.StatusUnauthorized)
		require.Error(t, err, out)
		assert.Contains(t, out, "OIDC token request: HTTP 200")
		assert.Contains(t, out, "mint token request: HTTP 401")
		assert.Contains(t, out, "mint token request failed (curl exit 22): authentication failed")
		assert.NotContains(t, out, "GitHub comment request")
		assert.Equal(t, 1, strings.Count(out, oidcToken), "the OIDC token appears only in add-mask")
	})

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		out, revoked, err := run(t, http.StatusOK)
		require.NoError(t, err, out)
		assert.Contains(t, out, "OIDC token request: HTTP 200")
		assert.Contains(t, out, "mint token request: HTTP 200")
		assert.Contains(t, out, "GitHub comment request: HTTP 201")
		assert.Equal(t, int32(1), revoked.Load(), "the minted token is revoked")
	})
}

func TestRenderBotActorWorkflow_RejectsUnsafeValues(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(*botActorWorkflowSpec){
		"role":           func(s *botActorWorkflowSpec) { s.Role = "review'; id" },
		"action":         func(s *botActorWorkflowSpec) { s.Action = "delete" },
		"issue":          func(s *botActorWorkflowSpec) { s.Issue = 0 },
		"quote in value": func(s *botActorWorkflowSpec) { s.Value = "x'y" },
		"expression":     func(s *botActorWorkflowSpec) { s.Value = "${{ secrets.X }}" },
		"newline":        func(s *botActorWorkflowSpec) { s.Value = "a\nb" },
		"empty value":    func(s *botActorWorkflowSpec) { s.Value = "" },
		"name":           func(s *botActorWorkflowSpec) { s.Name = "a b" },
		"repo name":      func(s *botActorWorkflowSpec) { s.RepoName = "a/b" },
		"branch":         func(s *botActorWorkflowSpec) { s.Branch = "x'y" },
		"branch form":    func(s *botActorWorkflowSpec) { s.Branch = "behaviour/bot-actor-0a1b2c3d/../x" },
		"branch other":   func(s *botActorWorkflowSpec) { s.Branch = "feature/other" },
		"branch name":    func(s *botActorWorkflowSpec) { s.Branch = "behaviour/bot-actor-ffffffff" },
		"branch glob":    func(s *botActorWorkflowSpec) { s.Branch = "behaviour/bot-actor-*" },
		"repo mismatch":  func(s *botActorWorkflowSpec) { s.Repo = "halfsend-03/other" },
		"repo quote":     func(s *botActorWorkflowSpec) { s.Repo = "halfsend-03' x/test-repo-07" },
		"repo newline":   func(s *botActorWorkflowSpec) { s.Repo = "halfsend-03\nx/test-repo-07" },
		"repo expr":      func(s *botActorWorkflowSpec) { s.Repo = "${{ x }}/test-repo-07" },
		"repo no owner":  func(s *botActorWorkflowSpec) { s.Repo = "test-repo-07" },
		"repo nested":    func(s *botActorWorkflowSpec) { s.Repo = "a/b/test-repo-07" },
	} {
		spec := validBotActorSpec()
		mutate(&spec)
		_, err := renderBotActorWorkflow(spec)
		assert.Error(t, err, name)
	}
}

func TestWhenBotActs_E2EBot(t *testing.T) {
	t.Parallel()

	w, scmDriver := botActorTestWorld(nil)
	before := time.Now().Truncate(time.Second)
	require.NoError(t, whenBotActs(context.Background(), w, actorE2EBot, botActionComment, "/fs-do"))
	require.NoError(t, whenBotActs(context.Background(), w, actorE2EBot, botActionLabel, "do-it"))

	assert.Equal(t, []string{"/fs-do"}, scmDriver.comments)
	assert.Equal(t, []string{"do-it"}, scmDriver.labels)
	assert.Empty(t, scmDriver.branches, "the e2e bot acts directly, without a workflow")
	assert.False(t, w.ScenarioStart.Before(before))

	start := w.ScenarioStart
	require.NoError(t, whenBotActs(context.Background(), w, actorE2EBot, botActionLabel, "again"))
	assert.Equal(t, start, w.ScenarioStart, "a label keeps the start the comment set")

	assert.ErrorContains(t, e2eBotActs(context.Background(), w, "delete", "x"), "unknown bot action")
}

func TestWhenBotActs_Review(t *testing.T) {
	fastMintProbePolls(t)

	t.Run("e2e bot", func(t *testing.T) {
		w, scmDriver := botActorTestWorld(nil)
		w.PRNumber = 5
		before := time.Now().Truncate(time.Second)
		require.NoError(t, whenBotActs(context.Background(), w, actorE2EBot, botActionReview, botReviewBody))

		assert.Equal(t, []string{"#5 COMMENT"}, scmDriver.reviews)
		assert.Empty(t, scmDriver.branches, "the e2e bot acts directly, without a workflow")
		assert.False(t, w.ScenarioStart.Before(before))
	})
	t.Run("role bot", func(t *testing.T) {
		w, scmDriver := botActorTestWorld(&forge.WorkflowRun{ID: 7, Status: "completed", Conclusion: "success"})
		w.PRNumber = 5
		require.NoError(t, whenBotActs(context.Background(), w, actorReviewBot, botActionReview, botReviewBody))

		assert.Empty(t, scmDriver.reviews, "a role bot reviews from its workflow, not through the suite's driver")
		var workflow string
		for key, content := range scmDriver.branchFiles {
			if strings.Contains(key, ".github/workflows/bot-actor-") {
				workflow = string(content)
			}
		}
		require.NotEmpty(t, workflow)
		assert.Contains(t, workflow, "ROLE: 'review'")
		assert.Contains(t, workflow, "ISSUE: '5'", "the pull request number is the target")
		assert.Contains(t, workflow, "ACTION: 'review'")
		assert.Contains(t, workflow, "VALUE: '"+botReviewBody+"'")
		assert.Contains(t, workflow, "/pulls/${ISSUE}/reviews")
	})
	t.Run("no pull request", func(t *testing.T) {
		w, scmDriver := botActorTestWorld(nil)
		assert.ErrorContains(t, whenBotActs(context.Background(), w, actorE2EBot, botActionReview, botReviewBody), "no pull request opened")
		assert.Empty(t, scmDriver.reviews)
	})
}

func TestWhenBotActs_RoleBot(t *testing.T) {
	fastMintProbePolls(t)
	w, scmDriver := botActorTestWorld(&forge.WorkflowRun{ID: 7, Status: "completed", Conclusion: "success"})

	require.NoError(t, whenBotActs(context.Background(), w, actorCoderBot, botActionComment, "/fs-do"))

	require.Len(t, scmDriver.branches, 1)
	assert.Equal(t, scmDriver.branches, w.CreatedBranches, "the workflow branch is cleaned up with the other branches")
	assert.False(t, w.ScenarioStart.IsZero())
	assert.Empty(t, scmDriver.comments, "a role bot comments from its workflow, not through the suite's driver")
	var workflow string
	for key, content := range scmDriver.branchFiles {
		if strings.Contains(key, ".github/workflows/bot-actor-") {
			workflow = string(content)
		}
	}
	require.NotEmpty(t, workflow)
	assert.Contains(t, workflow, "ROLE: 'coder'")
	assert.Contains(t, workflow, "VALUE: '/fs-do'")
}

func TestWhenBotActs_Failures(t *testing.T) {
	fastMintProbePolls(t)

	t.Run("no issue", func(t *testing.T) {
		w, _ := botActorTestWorld(nil)
		w.IssueNumber = 0
		assert.ErrorContains(t, whenBotActs(context.Background(), w, actorE2EBot, botActionComment, "/fs-do"), "no issue created")
	})
	t.Run("unknown bot", func(t *testing.T) {
		w, _ := botActorTestWorld(nil)
		assert.ErrorContains(t, whenBotActs(context.Background(), w, "retro bot", botActionComment, "/fs-do"), "unknown bot actor")
	})
	t.Run("run never starts", func(t *testing.T) {
		w, _ := botActorTestWorld(nil)
		assert.ErrorContains(t, whenBotActs(context.Background(), w, actorReviewBot, botActionLabel, "do-it"), "workflow failure")
	})
	t.Run("run fails", func(t *testing.T) {
		w, _ := botActorTestWorld(&forge.WorkflowRun{ID: 7, Status: "completed", Conclusion: "failure"})
		err := whenBotActs(context.Background(), w, actorReviewBot, botActionLabel, "do-it")
		assert.ErrorContains(t, err, "workflow failure")
		assert.ErrorContains(t, err, `"failure"`)
	})
	t.Run("unsafe value", func(t *testing.T) {
		w, scmDriver := botActorTestWorld(&forge.WorkflowRun{ID: 7, Status: "completed", Conclusion: "success"})
		assert.ErrorContains(t, whenBotActs(context.Background(), w, actorReviewBot, botActionComment, "it's"), "invalid comment value")
		assert.Empty(t, scmDriver.branches, "nothing is pushed for an unsafe value")
	})
	t.Run("CI driver cannot list runs", func(t *testing.T) {
		scmDriver := &botActorSCM{fakeMintProbeSCM: newFakeMintProbeSCM()}
		w := mintProbeTestWorld(scmDriver, &fakeBranchCI{})
		w.IssueNumber = 9
		assert.ErrorContains(t, whenBotActs(context.Background(), w, actorReviewBot, botActionLabel, "do-it"), "ci.RunLister")
	})
	t.Run("no repository", func(t *testing.T) {
		w, _ := botActorTestWorld(nil)
		w.RepoOwner, w.RepoName = "", ""
		assert.ErrorContains(t, whenBotActs(context.Background(), w, actorReviewBot, botActionLabel, "do-it"), "no repo configured")
	})
}

// TestBotActorAuthorizationFeature_RowsMatchSteps expands every Examples
// row of the bot actor features and checks that each of its steps matches a
// step pattern the suite registers, so a typo in the table fails here
// rather than after a lease.
func TestBotActorAuthorizationFeature_RowsMatchSteps(t *testing.T) {
	t.Parallel()

	// scenario is one Scenario or Scenario Outline of the features. A plain
	// scenario has no header or rows and is expanded once as written.
	type scenario struct {
		name   string
		steps  []string
		header []string
		rows   [][]string
	}
	var scenarios []*scenario
	backgroundPattern := regexp.MustCompile(`(?m)^  Background:\n(?:^    [^\n]*\n|^\n)+`)
	var background []byte
	for _, name := range []string{"bot-actor-authorization", "bot-actor-no-role", "bot-actor-reviews"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "e2e", "behaviour", "features", "platform", name+".feature"))
		require.NoError(t, err)
		match := backgroundPattern.Find(data)
		require.NotEmpty(t, match, "%s must have a Background", name)
		if background == nil {
			background = match
		} else {
			require.Equal(t, string(background), string(match), "%s Background differs from bot-actor-authorization", name)
		}

		var current *scenario
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			switch {
			case strings.HasPrefix(line, "Scenario Outline:"), strings.HasPrefix(line, "Scenario:"):
				current = &scenario{name: line}
				scenarios = append(scenarios, current)
			case current != nil && (strings.HasPrefix(line, "Given ") || strings.HasPrefix(line, "When ") ||
				strings.HasPrefix(line, "Then ") || strings.HasPrefix(line, "And ")):
				current.steps = append(current.steps, line[strings.Index(line, " ")+1:])
			case current != nil && strings.HasPrefix(line, "|"):
				var cells []string
				for _, c := range strings.Split(strings.Trim(line, "|"), "|") {
					cells = append(cells, strings.TrimSpace(c))
				}
				if current.header == nil {
					current.header = cells
				} else {
					current.rows = append(current.rows, cells)
				}
			}
		}
		require.NoError(t, scanner.Err(), "%s", name)
	}
	require.Len(t, scenarios, 4, "the registered bot comment outline, the no-bot-role comment outline, the registered bot review outline and the e2e bot review scenario")

	patterns := []*regexp.Regexp{
		regexp.MustCompile(`^the (` + actorAlternation + `) posts "([^"]+)" on the issue$`),
		regexp.MustCompile(`^the (` + actorAlternation + `) labels the issue "([^"]+)"$`),
		regexp.MustCompile(`^the (` + actorAlternation + `) submits a review comment on the pull request$`),
		regexp.MustCompile(`^the (` + botActorAlternation + `) posts "([^"]+)" on the issue$`),
		regexp.MustCompile(`^the (` + botActorAlternation + `) labels the issue "([^"]+)"$`),
		regexp.MustCompile(`^the (` + botActorAlternation + `) submits a review comment on the pull request$`),
		regexp.MustCompile(`^an issue$`),
		regexp.MustCompile(`^a pull request is opened$`),
		regexp.MustCompile(`^the label "([^"]+)" exists$`),
		regexp.MustCompile(`^the harness "([^"]+)" workflow completes successfully$`),
		regexp.MustCompile(`^the harness dispatch completes with an empty matrix$`),
		regexp.MustCompile(`^the harness "([^"]+)" was dispatched exactly (\d+) times?$`),
	}
	requireStepsMatch := func(sc *scenario, values map[string]string) {
		for _, step := range sc.steps {
			expanded := step
			for h, v := range values {
				expanded = strings.ReplaceAll(expanded, "<"+h+">", v)
			}
			assert.NotContains(t, expanded, "<", "unexpanded placeholder in %q", expanded)
			matched := false
			for _, p := range patterns {
				matched = matched || p.MatchString(expanded)
			}
			assert.True(t, matched, "%s: no step matches %q", sc.name, expanded)
		}
	}

	actors := map[string]bool{}
	for _, sc := range scenarios {
		if sc.header == nil {
			requireStepsMatch(sc, nil)
			continue
		}
		require.Contains(t, sc.header, "actor", sc.name)
		require.NotEmpty(t, sc.rows, sc.name)
		for _, row := range sc.rows {
			require.Len(t, row, len(sc.header), sc.name)
			values := map[string]string{}
			for i, h := range sc.header {
				values[h] = row[i]
			}
			actors[values["actor"]] = true
			requireStepsMatch(sc, values)
		}
	}
	// The e2e bot's review is a plain scenario, so its actor is not in a row.
	assert.Contains(t, scenarios[3].steps, "the e2e bot submits a review comment on the pull request")
	actors[actorE2EBot] = true

	require.Equal(t, []string{"actor", "harness", "needs-review-bot", "needs-coder-bot", "needs-triage-bot"}, scenarios[0].header)
	require.Equal(t, []string{"actor"}, scenarios[1].header)
	require.Equal(t, []string{"actor", "harness", "needs-review-bot", "needs-coder-bot", "needs-triage-bot"}, scenarios[2].header)
	// A registered role bot's comment dispatches the harness of its own role.
	require.Len(t, scenarios[0].rows, len(botActorRoles))
	for _, row := range scenarios[0].rows {
		assert.Equal(t, "needs-"+strings.ReplaceAll(row[0], " ", "-"), row[1], "a role bot dispatches the harness of its own role")
	}
	// The write actor and the unregistered e2e bot dispatch no role harness.
	var noRole []string
	for _, row := range scenarios[1].rows {
		noRole = append(noRole, row[0])
	}
	assert.ElementsMatch(t, []string{actorWrite, actorE2EBot}, noRole)
	// The triage bot's token cannot submit a review, so it has no row.
	for _, row := range scenarios[2].rows {
		assert.NotEqual(t, actorTriageBot, row[0], "the triage bot cannot submit a review")
	}
	for actor := range botActorRoles {
		assert.True(t, actors[actor], "no row for %s", actor)
	}
	assert.True(t, actors[actorE2EBot], "no row for the unregistered e2e bot")
}
