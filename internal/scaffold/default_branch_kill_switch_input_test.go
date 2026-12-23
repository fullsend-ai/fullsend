package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestActionRunFullsendRejectsOtherKillSwitchInputs runs action.yml's "Run
// fullsend" step with check-default-branch-kill-switch values other than
// 'true', 'false' and empty (#10393). Each fails the step with one error
// before fullsend starts, so a typo cannot turn the default-branch read off.
func TestActionRunFullsendRejectsOtherKillSwitchInputs(t *testing.T) {
	step := compositeActionStepNamed(t, "action.yml", "Run fullsend")
	for _, input := range []string{"True", "TRUE", "yes", "1", "on", "False", "0", " true", "true\n", "flase"} {
		t.Run("input "+strconv.Quote(input), func(t *testing.T) {
			workspace := t.TempDir()
			bin := t.TempDir()
			record := filepath.Join(t.TempDir(), "record")
			fake := "#!/usr/bin/env bash\n" +
				"if [[ \"${1:-}\" == run && \"${2:-}\" == --help ]]; then\n" +
				"  printf '%s\\n' '--artifact-policy-file'\n" +
				"  exit 0\n" +
				"fi\n" +
				"touch \"$RECORD_FILE\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(fake), 0o755))

			env := map[string]string{}
			for key := range step.Env {
				env[key] = ""
			}
			env["AGENT"] = "code"
			env["FULLSEND_DIR"] = ".fullsend"
			env[defaultBranchKillSwitchEnv] = input
			env["GITHUB_WORKSPACE"] = workspace
			env["PATH"] = bin + string(os.PathListSeparator) + os.Getenv("PATH")
			env["RECORD_FILE"] = record
			cmd := exec.Command("bash", "-c", step.Run)
			cmd.Dir = workspace
			for key, value := range env {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			out, err := cmd.CombinedOutput()

			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "output: %s", out)
			assert.Equal(t, 1, exitErr.ExitCode(), "output: %s", out)
			assert.Equal(t, 1, strings.Count(string(out), "::error::"), "output: %s", out)
			assert.Contains(t, string(out), "::error::"+defaultBranchKillSwitchInput+" must be 'true' or 'false'")
			assert.NoFileExists(t, record, "fullsend must not start")
		})
	}
}
