package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/stretchr/testify/require"
)

func TestPRRelay(t *testing.T) {
	const repo = "acme/demo"
	const key = repo + "/7"
	sha := strings.Repeat("a", 40)
	trusted := relayRepository{ID: 7, FullName: repo}
	r := prRelayRun{
		CreatedAt: "2026-12-20T09:04:30Z", Event: "pull_request", Path: ".github/workflows/fullsend-fork-pr.yaml", Conclusion: "success",
		HeadRepo: trusted, HeadSHA: sha, HeadBranch: "feature", PullRequests: []relayPullRequest{{Number: 7}},
	}
	r.Actor.Login = "review[bot]"
	r.Actor.Type = "Bot"
	c := forge.NewFakeClient()
	pr := forge.PullRequestInfo{
		Number: 7, State: "open", AuthorID: "author", HTMLURL: "https://github.com/acme/demo/pull/7",
		BaseRepo: repo, HeadRepo: repo, BaseRef: "release", BaseSHA: strings.Repeat("b", 40), HeadRef: "feature", HeadSHA: sha,
		Labels: []string{"ready-for-review"}, Assignees: []string{"dev"},
	}
	c.PullRequestInfos = map[string]forge.PullRequestInfo{key: pr}
	added := forge.IssueLabelEvent{LabelName: "ready-for-review", ActorLogin: r.Actor.Login, CreatedAt: "2026-12-20T09:04:28Z"}
	c.IssueLabelEvents = map[string][]forge.IssueLabelEvent{key: {added}}
	review := forge.PullRequestReview{ID: 22, CommitID: sha, User: r.Actor.Login, State: "CHANGES_REQUESTED"}
	c.PRReviews = map[string][]forge.PullRequestReview{key: {review}}
	run := func(meta prRelayRun, raw string) (string, error) {
		envelope, err := json.Marshal(map[string]any{"repository": trusted, "workflow_run": meta})
		require.NoError(t, err)
		var out bytes.Buffer
		err = resolvePRRelay(t.Context(), c, repo, bytes.NewReader(envelope), strings.NewReader(raw), &out)
		return out.String(), err
	}
	const syncHint = `{"number":7,"action":"synchronize","sender":{"login":"admin"},"labels":["forged"],"head_sha":"wrong"}`
	for _, action := range []string{"opened", "synchronize", "ready_for_review", "labeled", "unlabeled", "closed", "submitted"} {
		t.Run(action, func(t *testing.T) {
			meta := r
			info := pr
			hint := prRelayHint{Action: action, Number: 7}
			switch action {
			case "labeled":
				hint.Label = "ready-for-review"
			case "unlabeled":
				hint.Label = "removed"
			case "closed":
				info.State = "closed"
				info.Merged = true
				meta.PullRequests = nil
			case "submitted":
				meta.Event = "pull_request_review"
				hint.ReviewID = 22
			}
			c.PullRequestInfos[key] = info
			raw, err := json.Marshal(hint)
			require.NoError(t, err)
			got, err := run(meta, string(raw))
			require.NoError(t, err)
			var ev struct {
				Action        string
				Sender, Label map[string]string
				Review        struct {
					State string
					User  map[string]string
				}
				PR struct {
					Number            int
					Head              struct{ SHA string }
					User              map[string]string
					Labels, Assignees []map[string]string
					Merged            bool
				} `json:"pull_request"`
			}
			require.NoError(t, json.Unmarshal([]byte(got), &ev))
			require.Equal(t, action, ev.Action)
			require.Equal(t, r.Actor.Login, ev.Sender["login"])
			require.Equal(t, sha, ev.PR.Head.SHA)
			require.Equal(t, "author", ev.PR.User["login"])
			require.Equal(t, "ready-for-review", ev.PR.Labels[0]["name"])
			require.Equal(t, "dev", ev.PR.Assignees[0]["login"])
			require.Equal(t, hint.Label, ev.Label["name"])
			require.Equal(t, info.Merged, ev.PR.Merged)
			if action == "submitted" {
				require.Equal(t, "changes_requested", ev.Review.State)
				require.Equal(t, r.Actor.Login, ev.Review.User["login"])
			}
		})
	}
	for _, change := range []func(*forge.IssueLabelEvent){
		func(e *forge.IssueLabelEvent) { e.ActorLogin = "someone-else" },
		func(e *forge.IssueLabelEvent) { e.CreatedAt = "2026-12-20T09:00:00Z" },
		func(e *forge.IssueLabelEvent) { e.CreatedAt = "2026-12-20T09:04:31Z" },
		func(e *forge.IssueLabelEvent) { e.CreatedAt = "invalid" },
	} {
		event := added
		change(&event)
		c.IssueLabelEvents[key] = []forge.IssueLabelEvent{event}
		got, err := run(r, `{"number":7,"action":"labeled","label":"ready-for-review"}`)
		require.NoError(t, err)
		require.Empty(t, got)
	}
	got, err := run(r, syncHint)
	require.NoError(t, err)
	require.NotContains(t, got, "forged")
	require.NotContains(t, got, "admin")
	require.Contains(t, got, sha)
	require.Contains(t, got, pr.BaseSHA)
	for name, alter := range map[string]func(*prRelayRun){
		"fork":              func(x *prRelayRun) { x.HeadRepo.ID++ },
		"path":              func(x *prRelayRun) { x.Path = "other" },
		"failed":            func(x *prRelayRun) { x.Conclusion = "failure" },
		"unrelated event":   func(x *prRelayRun) { x.Event = "push" },
		"missing actor":     func(x *prRelayRun) { x.Actor.Login = "" },
		"wrong association": func(x *prRelayRun) { x.PullRequests = []relayPullRequest{{Number: 9}} },
		"wrong kind":        func(x *prRelayRun) { x.Event = "pull_request_review" },
	} {
		t.Run(name, func(t *testing.T) {
			x := r
			alter(&x)
			value, err := run(x, syncHint)
			require.Error(t, err)
			require.Empty(t, value)
		})
	}
	for _, bad := range []string{"{", strings.Repeat(" ", 1025) + syncHint, `{"number":7,"action":"edited"}`, `{"number":-1,"action":"opened"}`} {
		s, err := run(r, bad)
		require.Error(t, err)
		require.Empty(t, s)
	}
	for _, stale := range []string{`{"number":7,"action":"labeled","label":"missing"}`, `{"number":7,"action":"unlabeled","label":"ready-for-review"}`, `{"number":7,"action":"closed"}`} {
		s, err := run(r, stale)
		require.NoError(t, err)
		require.Empty(t, s)
	}
	for _, alter := range []func(*prRelayRun){
		func(x *prRelayRun) { x.Actor.Login = "dependabot[bot]" },
		func(x *prRelayRun) { x.HeadBranch = "fullsend/scaffold-install" },
		func(x *prRelayRun) { x.HeadSHA = strings.Repeat("b", 40) },
		func(x *prRelayRun) { x.HeadBranch = "moved" },
	} {
		x := r
		alter(&x)
		value, err := run(x, syncHint)
		require.NoError(t, err)
		require.Empty(t, value)
	}
	meta := r
	meta.Event = "pull_request_review"
	const submitted = `{"number":7,"action":"submitted","review_id":22}`
	for _, alter := range []func(*forge.PullRequestReview){
		func(x *forge.PullRequestReview) { x.User = "other" },
		func(x *forge.PullRequestReview) { x.ID++ },
		func(x *forge.PullRequestReview) { x.CommitID = "other" },
		func(x *forge.PullRequestReview) { x.State = "DISMISSED" },
	} {
		x := review
		alter(&x)
		c.PRReviews[key] = []forge.PullRequestReview{x}
		value, err := run(meta, submitted)
		require.NoError(t, err)
		require.Empty(t, value)
	}
	c.Errors["ListPullRequestReviews"] = os.ErrPermission
	_, err = run(meta, submitted)
	require.ErrorIs(t, err, os.ErrPermission)
	c.Errors["GetPullRequestInfo"] = os.ErrPermission
	_, err = run(r, syncHint)
	require.ErrorIs(t, err, os.ErrPermission)
}

func TestPRRelayCommandRejectsBadEnvelope(t *testing.T) {
	file := filepath.Join(t.TempDir(), "event.json")
	require.NoError(t, os.WriteFile(file, []byte("{"), 0600))
	t.Setenv("GH_TOKEN", "test-token")
	t.Setenv("GITHUB_EVENT_PATH", file)
	cmd := newResolvePRRelayCmd()
	cmd.SetArgs([]string{})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	require.ErrorContains(t, cmd.Execute(), "read workflow run")
}
