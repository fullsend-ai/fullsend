package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type installReuseEnv struct {
	runnerTemp, workspace, bin string
	jobEnv                     []string
	extraPath                  string
}

func newInstallReuseEnv(t *testing.T) *installReuseEnv {
	t.Helper()
	for _, tool := range []string{"bash", "jq", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to run the install steps", tool)
		}
	}
	root := t.TempDir()
	e := &installReuseEnv{runnerTemp: filepath.Join(root, "tmp"), workspace: filepath.Join(root, "ws")}
	require.NoError(t, os.MkdirAll(filepath.Join(e.runnerTemp, "fullsend"), 0o700))
	require.NoError(t, os.MkdirAll(e.workspace, 0o700))
	e.bin = filepath.Join(e.runnerTemp, "fullsend", "fullsend")
	require.NoError(t, os.WriteFile(e.bin, []byte("#!/bin/sh\necho fake\n"), 0o700))
	e.jobEnv = []string{
		"RUNNER_TEMP=" + e.runnerTemp, "GITHUB_WORKSPACE=" + e.workspace,
		"API_URL=https://github.example.test/api/v3",
		"GITHUB_ACTION_PATH=/work/.defaults", "GITHUB_RUN_ID=100", "GITHUB_RUN_ATTEMPT=1", "GITHUB_JOB=fix",
	}
	return e
}

// run executes one action step script and returns its outputs, the PATH
// additions it requested, and the network requests the fake curl saw.
func (e *installReuseEnv) run(t *testing.T, script string, env ...string) (outputs, pathAdds, curlCalls string) {
	t.Helper()
	dir := t.TempDir()
	curlLog := filepath.Join(dir, "curl.log")
	fakeCurl := "#!/bin/sh\necho \"$*\" >> \"$CURL_LOG\"\nprintf 200\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "curl"), []byte(fakeCurl), 0o700))
	outFile, pathFile := filepath.Join(dir, "output"), filepath.Join(dir, "path")
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(append(os.Environ(), e.jobEnv...), "PATH="+dir+string(os.PathListSeparator)+e.extraPath+os.Getenv("PATH"),
		"GITHUB_OUTPUT="+outFile, "GITHUB_PATH="+pathFile, "CURL_LOG="+curlLog)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	return read(outFile), read(pathFile), read(curlLog)
}

func (e *installReuseEnv) detect(t *testing.T, version string, env ...string) (string, string, string) {
	t.Helper()
	return e.run(t, loadRootActionSteps(t)["Detect install method"].Run, append([]string{"VERSION=" + version, "GH_TOKEN=x"}, env...)...)
}

func (e *installReuseEnv) record(t *testing.T, version string, env ...string) {
	t.Helper()
	e.run(t, loadRootActionSteps(t)["Record trusted installation"].Run, append([]string{"REQUESTED_VERSION=" + version}, env...)...)
}

func TestActionReusesOnlyRecordedInstallation(t *testing.T) {
	if testing.Short() {
		t.Skip("executes install fixtures")
	}
	steps := loadRootActionSteps(t)
	assert.Contains(t, steps["Record trusted installation"].If, "== 'release'")
	assert.Contains(t, steps["Record trusted installation"].If, "== 'source'")
	assert.NotContains(t, steps["Record trusted installation"].If, "vendored")

	t.Run("same job and version reuses without network", func(t *testing.T) {
		e := newInstallReuseEnv(t)
		e.record(t, "v1.2.3")
		outputs, pathAdds, curl := e.detect(t, " v1.2.3 ")
		assert.Contains(t, outputs, "install-method=reused\n")
		assert.Contains(t, pathAdds, filepath.Join(e.runnerTemp, "fullsend"))
		assert.Empty(t, curl, "a reused installation must not contact the network")
	})

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, e *installReuseEnv)
		env    []string
		reuse  string
	}{
		{name: "different version", reuse: "v1.2.4"},
		{name: "different run attempt", env: []string{"GITHUB_RUN_ATTEMPT=2"}},
		{name: "different run", env: []string{"GITHUB_RUN_ID=101"}},
		{name: "different action checkout", env: []string{"GITHUB_ACTION_PATH=/other/action"}},
		{name: "binary replaced after install", mutate: func(t *testing.T, e *installReuseEnv) {
			require.NoError(t, os.WriteFile(e.bin, []byte("#!/bin/sh\necho evil\n"), 0o700))
		}},
		{name: "binary is a symlink", mutate: func(t *testing.T, e *installReuseEnv) {
			target := filepath.Join(e.runnerTemp, "other")
			require.NoError(t, os.Rename(e.bin, target))
			require.NoError(t, os.Symlink(target, e.bin))
		}},
		{name: "record removed", mutate: func(t *testing.T, e *installReuseEnv) {
			require.NoError(t, os.Remove(filepath.Join(e.runnerTemp, "fullsend", ".install-record.json")))
		}},
		{name: "record without digest", mutate: func(t *testing.T, e *installReuseEnv) {
			require.NoError(t, os.WriteFile(filepath.Join(e.runnerTemp, "fullsend", ".install-record.json"),
				[]byte(`{"version":"v1.2.3"}`), 0o600))
		}},
	} {
		t.Run(tc.name+" installs normally", func(t *testing.T) {
			e := newInstallReuseEnv(t)
			e.record(t, "v1.2.3")
			if tc.mutate != nil {
				tc.mutate(t, e)
			}
			version := tc.reuse
			if version == "" {
				version = "v1.2.3"
			}
			outputs, _, curl := e.detect(t, version, tc.env...)
			assert.NotContains(t, outputs, "reused")
			assert.Contains(t, outputs, "install-method=release\n")
			assert.NotEmpty(t, curl)
		})
	}

	t.Run("a fullsend on PATH without a record is never reused", func(t *testing.T) {
		e := newInstallReuseEnv(t)
		pathDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(pathDir, "fullsend"), []byte("#!/bin/sh\n"), 0o700))
		e.extraPath = pathDir + string(os.PathListSeparator)
		outputs, _, curl := e.detect(t, "v1.2.3")
		assert.Contains(t, outputs, "install-method=release\n")
		assert.NotEmpty(t, curl)
	})

	t.Run("vendored binary keeps precedence over a recorded install", func(t *testing.T) {
		e := newInstallReuseEnv(t)
		e.record(t, "v1.2.3")
		vendored := filepath.Join(e.workspace, ".fullsend", "bin")
		require.NoError(t, os.MkdirAll(vendored, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(vendored, "fullsend"), []byte("#!/bin/sh\n"), 0o700))
		outputs, _, curl := e.detect(t, "v1.2.3")
		assert.Contains(t, outputs, "install-method=vendored\n")
		assert.False(t, strings.Contains(outputs, "reused"))
		assert.Empty(t, curl)
	})
}
