package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestReviewControlAuthorization(t *testing.T) {
	requireBash4(t)
	for _, tc := range []struct{ name, actor, kind, role, isPR, command, control, stage string }{
		{"writer stop", "other", "User", "write", "true", "stop", "stop", ""},
		{"author stop", "author", "User", "read", "true", "stop", "stop", ""},
		{"author resume", "author", "User", "read", "true", "resume", "resume", ""},
		{"triager author resume", "author", "User", "triage", "true", "resume", "resume", "review"},
		{"writer resume", "other", "User", "write", "true", "resume", "resume", "review"},
		{"non-author triager", "other", "User", "triage", "true", "resume", "", ""},
		{"bot author", "author", "Bot", "admin", "true", "stop", "", ""},
		{"unknown account kind", "author", "", "admin", "true", "resume", "", ""},
		{"issue", "author", "User", "write", "false", "stop", "", ""},
		{"extra text", "author", "User", "write", "true", "resume now", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created", "COMMENT_BODY": "/fs-review-" + tc.command,
				"COMMENT_USER_LOGIN": tc.actor, "COMMENT_USER_TYPE": tc.kind, "ISSUE_USER_LOGIN": "author",
				"ISSUE_IS_PR": tc.isPR, "GITHUB_REPOSITORY": "team/repo",
			}
			files := map[string]string{"bin/gh": "#!/usr/bin/env bash\necho " + tc.role + "\n"}
			out := runRouteStep(t, "Determine stage", env, files).outputs
			require.Equal(t, tc.control, out["review_control"])
			require.Equal(t, tc.stage, out["stage"])
			require.Equal(t, "false", runRouteStep(t, "Detect CEL route opt-in", env, files).outputs["opt_in"])
		})
	}
}

// Exercise the actual workflow scripts. Only the GitHub API is simulated.
func runReviewScript(t *testing.T, script string, env ...string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	const gh = `#!/usr/bin/env bash
set -eu
echo "$*" >> requests
case "$*" in
 "label create "*|*"/comments "*) ;;
 *"--method POST "*"/statuses/"*)
   # The queue commit has a separate status history from its members.
   [[ "$*" == *"/statuses/$HEAD "* ]] || exit 0
   case "$*" in
    *"state=success"*) echo success > result ;;
    *) echo failure > result ;;
   esac ;;
 *"--method POST "*"/labels "*) [[ "$DENY" != true ]] && touch paused ;;
 *"--method DELETE "*"/labels/"*)
   if [[ "$DELETE_CODE" != 403 ]]; then rm -f paused; fi
   if [[ "$DELETE_CODE" != 200 ]]; then echo "HTTP $DELETE_CODE" >&2; exit 1; fi ;;
 "api graphql "*) echo "$QUEUE" ;;
 *"/reviews?"*) jq -cn '[[{user:{type:"Bot",login:env.AUTHOR},state:env.VERDICT,commit_id:env.COMMIT}]]' ;;
 *"/statuses?"*)
   if [[ -e result ]]; then RESULT=$(cat result); export RESULT; fi
   jq -cn '[[{context:"fullsend / review-gate",creator:{login:env.CREATOR},state:env.RESULT,description:env.DESCRIPTION}]]' ;;
 "api repos/team/repo/pulls/"*)
   labels='[]'
   if [[ -e paused || "$2" == */"$PAUSED" ]]; then labels='[{"name":"fs:review:pause"}]'; fi
   jq -cn --argjson labels "$labels" '{state:"open",head:{sha:env.HEAD},labels:$labels}' ;;
 *) echo "unexpected gh invocation: $*" >&2; exit 2 ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o755))
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "REPO=team/repo", "PR_NUMBER=7",
		"HEAD=" + gateHead, "EVENT_HEAD=" + gateHead, "REVIEWED_SHA=" + gateHead, "COMMIT=" + gateHead,
		"DISPATCH_RESULT=success", "ORG_NAME=team", "FULLSEND_APP_SET=custom", "AUTHOR=fullsend-ai-review[bot]",
		"DELETE_CODE=200", "DESCRIPTION=Review completed for #7",
		"VERDICT=COMMENTED", "CREATOR=github-actions[bot]", "RESULT=success", "GROUP_SHA=", "BASE_REF=refs/heads/main",
		"GITHUB_SERVER_URL=https://github.com", "GITHUB_RUN_ID=53", "PAUSED=", "DENY=false", "STAGE=review",
	}, env...)
	out, err := cmd.CombinedOutput()
	t.Logf("workflow output: %s", out)
	req, readErr := os.ReadFile(filepath.Join(dir, "requests"))
	require.NoError(t, readErr)
	return string(req), err
}

func TestReviewControlUpdatesLabel(t *testing.T) {
	script := extractReusableDispatchStepScript(t, "review-control", "Update review pause")
	log, err := runReviewScript(t, script, "CONTROL=stop")
	require.NoError(t, err)
	require.Contains(t, log, "labels[]=fs:review:pause")
	require.Contains(t, log, "Automatic reviews paused")
	log, err = runReviewScript(t, "touch paused\n"+script, "CONTROL=resume", "STAGE=")
	require.NoError(t, err)
	require.Contains(t, log, "DELETE repos/team/repo/issues/7/labels/fs%3Areview%3Apause")
	require.Contains(t, log, "Ask a reviewer")
	log, err = runReviewScript(t, "touch paused\n"+script, "CONTROL=resume", "DELETE_CODE=404")
	require.NoError(t, err)
	require.Contains(t, log, "Requesting review")
	log, err = runReviewScript(t, "touch paused\n"+script, "CONTROL=resume", "DELETE_CODE=403")
	require.Error(t, err)
	require.NotContains(t, log, "/comments")
	log, err = runReviewScript(t, script, "CONTROL=stop", "DENY=true")
	require.Error(t, err)
	require.NotContains(t, log, "/comments")
}

const gateHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestReviewGate(t *testing.T) {
	script := ""
	for _, file := range []string{"../../.github/workflows/fullsend.yaml", "fullsend-repo/templates/shim-per-repo.yaml"} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		var workflow struct {
			Jobs map[string]struct{ Steps []struct{ Run string } }
		}
		require.NoError(t, yaml.Unmarshal(src, &workflow))
		steps := workflow.Jobs["publish-review-gate"].Steps
		require.Len(t, steps, 1)
		if script != "" {
			require.Equal(t, script, steps[0].Run)
		}
		script = steps[0].Run
		require.NotEmpty(t, script)
	}
	for _, tc := range []struct {
		name, want string
		env        []string
	}{
		{"shared bot", "success", nil},
		{"org bot", "success", []string{"AUTHOR=team-review[bot]"}},
		{"app set bot", "success", []string{"AUTHOR=custom-review[bot]"}},
		{"fork pause after success", "failure", []string{"REVIEWED_SHA=", "PAUSED=7"}},
		{"delayed removal", "", []string{"REVIEWED_SHA="}},
		{"other PR", "failure", []string{"REVIEWED_SHA=", "DESCRIPTION=Review completed for #8"}},
		{"untrusted publisher", "failure", []string{"REVIEWED_SHA=", "CREATOR=someone"}},
		{"missing bot evidence", "failure", []string{"REVIEWED_SHA=", "AUTHOR=another[bot]"}},
		{"separate verdict policy", "success", []string{"VERDICT=CHANGES_REQUESTED"}},
		{"one-off while paused", "failure", []string{"PAUSED=7"}},
		{"no review", "failure", []string{"REVIEWED_SHA=", "RESULT="}},
		{"failed run", "failure", []string{"DISPATCH_RESULT=failure", "RESULT=failure"}},
		{"cancelled run", "failure", []string{"DISPATCH_RESULT=cancelled", "RESULT="}},
		{"different bot", "failure", []string{"AUTHOR=another[bot]"}},
		{"stale review", "failure", []string{"COMMIT=old"}},
		{"dismissed", "failure", []string{"VERDICT=DISMISSED"}},
		{"stale run", "", []string{"EVENT_HEAD=old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, err := runReviewScript(t, script, tc.env...)
			require.NoError(t, err)
			if tc.want == "" {
				require.NotContains(t, log, "--method POST")
				return
			}
			require.Contains(t, log, "statuses/"+gateHead+" -f context=fullsend / review-gate -f state="+tc.want)
		})
	}
	for _, outcome := range []string{"cancelled", "failure"} {
		t.Run("superseded "+outcome, func(t *testing.T) {
			// Publish a successful review, then let the older run finish last.
			twoRuns := "set -e\n(\n" + script + "\n)\nexport DISPATCH_RESULT=" + outcome + " REVIEWED_SHA=\n" + script
			log, err := runReviewScript(t, twoRuns, "RESULT=failure")
			require.NoError(t, err)
			require.Contains(t, log, "state=success")
			require.Contains(t, log, "/statuses?per_page")
			require.NotContains(t, log, "state=failure")
		})
	}
	const queue = `{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[
 {"position":1,"headCommit":{"oid":"group"},"pullRequest":{"number":7,"headRefOid":"` + gateHead + `"}},
 {"position":2,"headCommit":{"oid":"later"},"pullRequest":{"number":8,"headRefOid":"` + gateHead + `"}}
 ]}}}}}`
	for _, tc := range []struct {
		name, group, extra string
		ok                 bool
	}{
		{"current group", "group", "PAUSED=8", true},
		{"paused earlier entry", "later", "PAUSED=7", false},
		{"missing group", "unknown", "", false},
		{"untrusted status", "group", "CREATOR=someone", false},
		{"latest status red", "group", "RESULT=failure", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, err := runReviewScript(t, script, "QUEUE="+queue, "GROUP_SHA="+tc.group, tc.extra)
			require.Contains(t, log, "statuses/"+tc.group)
			require.Contains(t, log, "state=pending")
			if tc.ok {
				require.NoError(t, err)
				require.Contains(t, log, "state=success")
			} else {
				require.Error(t, err)
				require.Contains(t, log, "state=failure")
				require.NotContains(t, log, "state=success")
			}
		})
	}
}
