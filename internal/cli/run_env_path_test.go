package cli

import (
	"archive/tar"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
)

func TestRunnerPathLines(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{
		"export PATH=/usr/local/go/bin:$HOME/go/bin:$PATH:/sandbox/workspace/bin",
		`if ( FULLSEND_RUNNER_PATH= ) 2>/dev/null; then FULLSEND_RUNNER_PATH="$PATH"; readonly FULLSEND_RUNNER_PATH; fi`,
	}, runnerPathLines())
	assert.Equal(t, `export PATH="$FULLSEND_RUNNER_PATH${PATH:+:$PATH}"`, runnerPathRestoreLine())
	assert.True(t, reservedSandboxKeys[runnerPathVar], "env.sandbox must not set the captured PATH")
}

// TestHarnessEnvLines_RestoresPathAfterHarnessEntries pins the order of the
// tail of .env: .env.d files, then env.sandbox, then the runner's PATH back in
// front, then iteration.env last.
func TestHarnessEnvLines_RestoresPathAfterHarnessEntries(t *testing.T) {
	t.Parallel()
	h := &harness.Harness{Env: &harness.EnvConfig{Sandbox: map[string]string{"FOO": "bar"}}}
	lines := harnessEnvLines(h)
	index := func(want string) int {
		for i, l := range lines {
			if strings.Contains(l, want) {
				return i
			}
		}
		t.Fatalf("no line contains %q in %q", want, lines)
		return -1
	}
	loop := index("/.env.d/*.env")
	sandboxEnv := index("export FOO='bar'")
	restore := index(runnerPathRestoreLine())
	iteration := index(iterationEnvFile)
	assert.Less(t, loop, sandboxEnv)
	assert.Less(t, sandboxEnv, restore)
	assert.Less(t, restore, iteration)
	assert.Equal(t, len(lines)-1, iteration, "iteration.env stays the last line")
}

// TestEnvFilePath_EnvDCannotShadowRunnerPath sources the generated .env under
// a real shell. An .env.d file that prepends a directory to PATH keeps its
// extra tools reachable but cannot shadow a name the runner's PATH already
// provides; a file in /sandbox/workspace/bin, last on the runner PATH, adds
// commands without replacing one the image provides.
func TestEnvFilePath_EnvDCannotShadowRunnerPath(t *testing.T) {
	t.Parallel()
	shells := []string{"/bin/sh"}
	if dash, err := exec.LookPath("dash"); err == nil {
		shells = append(shells, dash)
	}

	writeTool := func(t *testing.T, dir, name, marker string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+marker+"\n"), 0o755))
	}

	cases := []struct {
		name string
		envD func(toolchain string) string
		// script runs after `. .env`.
		script       string
		want         []string
		wantExitZero bool
		// inherit puts a FULLSEND_RUNNER_PATH naming the toolchain into the
		// exec environment, as if a parent process had exported one.
		inherit bool
	}{
		{
			name:         "inherited captured PATH is overwritten",
			envD:         func(tc string) string { return "PATH=" + tc + ":$PATH\n" },
			script:       `shadowme; echo "PATH=$PATH"`,
			want:         []string{"REAL-SHADOWME"},
			wantExitZero: true,
			inherit:      true,
		},
		{
			name:         "prepend keeps extra tools but not shadowing",
			envD:         func(tc string) string { return "PATH=" + tc + ":$PATH\n" },
			script:       `shadowme; onlytool; my-tool.sh; echo "PATH=$PATH"`,
			want:         []string{"REAL-SHADOWME", "TOOLCHAIN-ONLYTOOL", "MY-TOOL"},
			wantExitZero: true,
		},
		{
			name:         "PATH emptied leaves no empty entry",
			envD:         func(string) string { return "PATH=\n" },
			script:       `shadowme; echo "PATH=$PATH"`,
			want:         []string{"REAL-SHADOWME"},
			wantExitZero: true,
		},
		{
			name:         "export PATH replaced outright",
			envD:         func(tc string) string { return "export PATH=" + tc + "\n" },
			script:       `shadowme; my-tool.sh; echo "PATH=$PATH"`,
			want:         []string{"REAL-SHADOWME", "MY-TOOL"},
			wantExitZero: true,
		},
		{
			name:   "reassign captured PATH",
			envD:   func(tc string) string { return "FULLSEND_RUNNER_PATH=" + tc + "\nPATH=" + tc + ":$PATH\n" },
			script: `shadowme`,
		},
		{
			name:         "env sourced twice in one shell",
			envD:         func(string) string { return "" },
			script:       `. "$ENVFILE" && shadowme`,
			want:         []string{"REAL-SHADOWME"},
			wantExitZero: true,
		},
	}

	for _, shell := range shells {
		for _, tc := range cases {
			t.Run(filepath.Base(shell)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				tmp := t.TempDir()
				sysDir := filepath.Join(tmp, "sys")
				toolchain := filepath.Join(tmp, "toolchain")
				writeTool(t, sysDir, "shadowme", "REAL-SHADOWME")
				writeTool(t, toolchain, "shadowme", "FAKE-SHADOWME")
				writeTool(t, toolchain, "onlytool", "TOOLCHAIN-ONLYTOOL")
				writeTool(t, filepath.Join(tmp, "bin"), "my-tool.sh", "MY-TOOL")
				// A host file in workspace bin adds commands but does not
				// replace one the image PATH provides.
				writeTool(t, filepath.Join(tmp, "bin"), "shadowme", "FAKE-SHADOWME")
				require.NoError(t, os.MkdirAll(filepath.Join(tmp, ".env.d"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(tmp, ".env.d", "extra.env"), []byte(tc.envD(toolchain)), 0o644))

				lines := append(runnerPathLines(), harnessEnvLines(&harness.Harness{})...)
				content := strings.ReplaceAll(strings.Join(lines, "\n")+"\n", sandbox.SandboxWorkspace, tmp)
				envFile := filepath.Join(tmp, ".env")
				require.NoError(t, os.WriteFile(envFile, []byte(content), 0o644))

				c := exec.Command(shell, "-c", `. "$ENVFILE" && `+tc.script)
				c.Env = []string{"PATH=" + sysDir + ":/usr/bin:/bin", "HOME=" + tmp, "ENVFILE=" + envFile}
				if tc.inherit {
					c.Env = append(c.Env, "FULLSEND_RUNNER_PATH="+toolchain)
				}
				out, err := c.CombinedOutput()
				got := string(out)
				assert.NotContains(t, got, "FAKE-SHADOWME")
				if !tc.wantExitZero {
					return
				}
				require.NoError(t, err, got)
				for _, w := range tc.want {
					assert.Contains(t, got, w)
				}
				if strings.Contains(tc.script, "PATH=$PATH") {
					printed := strings.TrimSpace(got[strings.LastIndex(got, "PATH="):])
					assert.False(t, strings.HasSuffix(printed, ":"), "no trailing empty PATH entry: %s", printed)
					assert.NotContains(t, printed, "::", "no empty PATH entry")
					sysAt := strings.Index(printed, sysDir+":")
					binAt := strings.Index(printed, filepath.Join(tmp, "bin"))
					require.NotEqual(t, -1, sysAt, printed)
					require.NotEqual(t, -1, binAt, printed)
					assert.Less(t, sysAt, binAt, "workspace bin comes after the image PATH")
					assert.True(t, strings.HasPrefix(printed, "PATH=/usr/local/go/bin:"), "runner PATH comes first: %s", printed)
				}
			})
		}
	}
}

// TestBootstrapEnv_HostFilesInOneUpload runs the host-file install for real
// on the host (dests under /tmp are valid host_files dests): every host file
// goes up in one archive and one exec, a file landing in a bin/ directory is
// made executable, an expanded file carries its expanded content, and a dest
// holding `;`, spaces and quotes is one path, not shell.
func TestBootstrapEnv_HostFilesInOneUpload(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "fullsend-hostfiles-*")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tmp) })
	logPath := filepath.Join(t.TempDir(), "openshell.log")

	// The extraction runs on the host. The archive also carries the .env,
	// bound for /sandbox/workspace: that path is rewritten to a directory
	// under tmp so the test never writes outside it. The marker an injected
	// dest would create is relative to the shell's directory.
	workspace := tmp + "/workspace"
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + shellQuoteForTest(logPath) + "\n" +
		"if [ \"$2\" = upload ]; then case \"$5\" in *.tar) cp -- \"$5\" \"$6\" ;; esac; exit $?; fi\n" +
		"if [ \"$2\" = exec ]; then for last; do :; done; case \"$last\" in *'tar -xf'*) " +
		"last=$(printf '%s' \"$last\" | sed 's#/sandbox/workspace#" + workspace + "#g'); " +
		"cd " + shellQuoteForTest(tmp) + " && sh -c \"$last\"; exit $? ;; esac; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	t.Setenv("FULLSEND_TEST_HOSTFILE_VALUE", "expanded-value")

	src := t.TempDir()
	tool := filepath.Join(src, "tool.sh")
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o644))
	plain := filepath.Join(src, "plain.json")
	require.NoError(t, os.WriteFile(plain, []byte(`{"a":1}`), 0o640))
	tmpl := filepath.Join(src, "vars.env")
	require.NoError(t, os.WriteFile(tmpl, []byte("export V=\"${FULLSEND_TEST_HOSTFILE_VALUE}\"\n"), 0o644))

	toolDest := tmp + "/bin/my tool; touch marker; it's"
	plainDest := tmp + "/conf/plain.json"
	envDest := tmp + "/env.d/vars.env"
	h := &harness.Harness{Agent: "agents/test.md", HostFiles: []harness.HostFile{
		{Src: tool, Dest: toolDest},
		{Src: plain, Dest: plainDest},
		{Src: tmpl, Dest: envDest, Expand: true},
		{Src: "${FULLSEND_TEST_HOSTFILE_UNSET}", Dest: tmp + "/skipped", Optional: true},
	}}
	require.NoError(t, bootstrapEnv("test-sandbox", "/workspace/repo", h, nil))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	var archives, extracts int
	for line := range strings.SplitSeq(string(logBytes), "\n") {
		if strings.HasPrefix(line, "sandbox upload ") && strings.HasSuffix(strings.Fields(line)[4], ".tar") {
			archives++
		}
		if strings.HasPrefix(line, "sandbox exec ") && strings.Contains(line, "tar -xf") {
			extracts++
		}
	}
	assert.Equal(t, 1, archives, "one archive for the .env and every host file")
	assert.Equal(t, 1, extracts, "one extraction for the .env and every host file")
	envInfo, err := os.Stat(workspace + "/.env")
	require.NoError(t, err, "the .env goes up in the same archive")
	assert.Equal(t, sandbox.StagedFileMode, envInfo.Mode().Perm())
	assert.NotContains(t, string(logBytes), "chmod", "modes travel in the archive")

	_, statErr := os.Stat(filepath.Join(tmp, "marker"))
	assert.True(t, os.IsNotExist(statErr), "the dest ran as shell")
	info, err := os.Stat(toolDest)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "a bin/ host file is made executable")
	info, err = os.Stat(plainDest)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm(), "other host files keep their mode")
	got, err := os.ReadFile(envDest)
	require.NoError(t, err)
	assert.Equal(t, "export V=\"expanded-value\"\n", string(got))
	info, err = os.Stat(envDest)
	require.NoError(t, err)
	assert.Equal(t, sandbox.StagedFileMode, info.Mode().Perm())
	_, statErr = os.Stat(tmp + "/skipped")
	assert.True(t, os.IsNotExist(statErr), "an optional host file with an empty src is skipped")
}

func TestBootstrapEnv_HostFilesUploadFailure(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = upload ]; then case \"$5\" in *.tar) echo boom >&2; exit 1 ;; esac; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))

	src := filepath.Join(t.TempDir(), "tool.sh")
	require.NoError(t, os.WriteFile(src, []byte("#!/bin/sh\n"), 0o644))
	h := &harness.Harness{Agent: "agents/test.md", HostFiles: []harness.HostFile{
		{Src: src, Dest: "/tmp/fullsend-test/bin/tool.sh"},
	}}
	err := bootstrapEnv("test-sandbox", "/workspace/repo", h, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "copying .env, output schema and host files to sandbox")

	h.HostFiles[0].Src = filepath.Join(t.TempDir(), "missing")
	err = bootstrapEnv("test-sandbox", "/workspace/repo", h, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading host file")
}

// TestBootstrapCommon_BinaryAndCheckScriptInOneArchive pins the runner
// binary install: the fullsend binary and fullsend-check-output go up in
// one uncompressed archive with executable modes, with no chmod exec, and
// land at their usual paths.
func TestBootstrapCommon_BinaryAndCheckScriptInOneArchive(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	captured := filepath.Join(t.TempDir(), "upload.tar")
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + shellQuoteForTest(logPath) + "\n" +
		"if [ \"$2\" = upload ]; then cp -- \"$5\" " + shellQuoteForTest(captured) + "; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))

	bin := fakeSandboxBinary(t)
	require.NoError(t, bootstrapCommon("test-sandbox", bin, &harness.Harness{}))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	assert.Equal(t, 1, strings.Count(log, "sandbox upload "), "one upload for the binary and the check script")
	assert.Equal(t, 2, strings.Count(log, "sandbox exec "), "workspace mkdir and one extraction")
	assert.NotContains(t, log, "chmod")
	assert.Contains(t, log, "'/sandbox/workspace/bin/fullsend'")
	assert.Contains(t, log, "'/sandbox/workspace/bin/fullsend-check-output'")

	f, err := os.Open(captured)
	require.NoError(t, err)
	defer f.Close()
	want, err := os.ReadFile(bin)
	require.NoError(t, err)
	tr := tar.NewReader(f) // fails on a gzip stream: the archive is not compressed
	modes := map[string]int64{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		modes[hdr.Name] = hdr.Mode
		if hdr.Name == "f0" {
			got, err := io.ReadAll(tr)
			require.NoError(t, err)
			assert.Equal(t, want, got, "the binary is uploaded unchanged")
		}
	}
	assert.Equal(t, map[string]int64{"f0": 0o755, "f1": int64(sandbox.StagedFileMode | 0o111)}, modes)
}

func TestBootstrapCommon_UploadFailure(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = upload ]; then echo boom >&2; exit 1; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))

	err := bootstrapCommon("test-sandbox", fakeSandboxBinary(t), &harness.Harness{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "copying fullsend binary to sandbox")
}

func TestBootstrapEnv_RefusesReservedHostFileDest(t *testing.T) {
	t.Parallel()
	h := &harness.Harness{
		Agent:     "agents/test.md",
		HostFiles: []harness.HostFile{{Src: "/dev/null", Dest: "/sandbox/workspace/bin/claude"}},
	}
	err := bootstrapEnv("nonexistent-sandbox", "/workspace/repo", h, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `host_files[0]: dest "/sandbox/workspace/bin/claude" is reserved for the runner`)
	assert.NotContains(t, err.Error(), "copying .env", "refused before anything is uploaded")
}
