package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitLabFixJiraOriginCredentialGate(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required for the Jira gate fixture")
	}
	if testing.Short() {
		t.Skip("executes CLI fixtures")
	}
	content, err := GitLabPerRepoFile(".gitlab/ci/scripts/run-agent-job.sh")
	if err != nil {
		t.Fatalf("%v", err)
	}
	body := string(content)
	start := strings.Index(body, "# Protected Jira variables are inherited")
	if start <= 0 {
		t.Fatalf("start = %d, want greater than %d", start, 0)
	}
	end := strings.Index(body[start:], "\nfullsend run \"${STAGE}\"")
	if end <= 0 {
		t.Fatalf("end = %d, want greater than %d", end, 0)
	}
	gate := body[start : start+end]
	for _, status := range []string{"available", "no_origin", "invalid_origin", "unavailable", "malformed", "failed", "two_results", "space", "uppercase", "non_string", "control_chars", "trailing_newline"} {
		t.Run(status, func(t *testing.T) {
			bin := t.TempDir()
			mock := `#!/bin/sh
if [ -n "${FULLSEND_JIRA_TOKEN+x}${FULLSEND_JIRA_EMAIL+x}${FULLSEND_JIRA_CLIENT_ID+x}${FULLSEND_JIRA_CLIENT_SECRET+x}${JIRA_TOKEN+x}${JIRA_USER_EMAIL+x}" ]; then
  echo 'origin lookup received Jira credentials' >&2
  exit 99
fi
case "$*" in
  'resolve-fix-jira-origin --help') exit 0 ;;
  'resolve-fix-jira-origin --forge gitlab --base-url https://gitlab.example --repo org/repo --pr 42 --fullsend-dir .fullsend') ;;
  *) echo 'unexpected origin target' >&2; exit 98 ;;
esac
case "$ORIGIN_STATUS" in
  failed) exit 1 ;;
  malformed) echo 'not JSON' ;;
  two_results) printf '{"status":"unavailable"}\n{"status":"available"}\n' ;;
  space) printf '{"status":"avail able"}\n' ;;
  uppercase) printf '{"status":"Available"}\n' ;;
  non_string) printf '{"status":["available"]}\n' ;;
  trailing_newline) printf '{"status":"available\\n"}\n' ;;
  control_chars) printf '{"status":"avail\\nable"}\n' ;;
  *) printf '{"status":"%s"}\n' "$ORIGIN_STATUS" ;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "fullsend"), []byte(mock), 0o755); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			cmd := exec.Command("bash", "-eu", "-c", gate+`
printf 'token=%s client=%s alias=%s\n' "${FULLSEND_JIRA_TOKEN-unset}" "${FULLSEND_JIRA_CLIENT_SECRET-unset}" "${JIRA_TOKEN-unset}"
`)
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STAGE=fix", "ORIGIN_STATUS="+status, "MR_NUMBER=42",
				"FULLSEND_PINNED_GITLAB_URL=https://gitlab.example", "FULLSEND_PINNED_PROJECT_PATH=org/repo",
				"FULLSEND_JIRA_TOKEN=fixture-token", "FULLSEND_JIRA_EMAIL=fixture@example.com",
				"FULLSEND_JIRA_CLIENT_ID=fixture-client", "FULLSEND_JIRA_CLIENT_SECRET=fixture-secret",
				"JIRA_TOKEN=fixture-alias", "JIRA_USER_EMAIL=alias@example.com")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, string(out))
			}
			if got, part := string(out), "origin lookup received Jira credentials"; strings.Contains(got, part) {
				t.Errorf("unexpected %q in %q", part, got)
			}
			if status == "available" {
				if got, part := string(out), "token=fixture-token client=fixture-secret alias=fixture-alias"; !strings.Contains(got, part) {
					t.Errorf("missing %q in %q", part, got)
				}
			} else {
				if got, part := string(out), "token=unset client=unset alias=unset"; !strings.Contains(got, part) {
					t.Errorf("missing %q in %q", part, got)
				}
			}
		})
	}
}
