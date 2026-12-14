package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeOpenshellOpenCode installs a fake "openshell" that records every argv
// line to logPath, stores each
// "sandbox upload --no-git-ignore <name> <local> <remote>"
// payload under storeDir keyed by the remote path, and answers
// `opencode --version` execs. Everything else succeeds silently. Mirrors
// fakeOpenshellPi.
func fakeOpenshellOpenCode(t *testing.T, logPath, storeDir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(storeDir, 0o755))
	binDir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + logPath + `'
if [ "$2" = "upload" ]; then
  if [ -n "${FULLSEND_OPENCODE_TEST_FAIL:-}" ]; then
    case "$6" in *"$FULLSEND_OPENCODE_TEST_FAIL"*) exit 41 ;; esac
  fi
  case "$6" in /tmp/fs-upload-*/) cp -- "$5" "$6/"; exit $? ;; esac
  ` + fakeUploadFilesUploadArm + `
  cp "$5" '` + storeDir + `'/"$(printf '%s' "$6" | tr '/' '_')"
  exit 0
fi
if [ "$2" = "exec" ]; then
  for last; do :; done
  if [ -n "${FULLSEND_OPENCODE_TEST_FAIL:-}" ]; then
    case "$last" in *"$FULLSEND_OPENCODE_TEST_FAIL"*) exit 41 ;; esac
  fi
  case "$last" in
    *"--format json"*) exit "${FULLSEND_OPENCODE_TEST_RUN_EXIT:-0}" ;;
    ` + fakeUploadFilesExecArm(storeDir) + `
    "mkdir -m 700 -- /tmp/"*|"mkdir -m 700 -- '/tmp/"*|"rm -f -- '/tmp/fs-upload-"*) sh -c "$last"; exit $? ;;
    "test -f '/tmp/fs-upload-"*)
      sh -c 'mkdir() { :; }; mv() { shift; shift; cp -- "$1" '\''` + storeDir + `/'\''"$(printf "%s" "$2" | tr / _)"; }; '"$last"
      exit $? ;;
    *"debug agent"*) printf '{"name":"triage","mode":"primary","permission":{"bash":"allow","read":"allow"}}'; exit 0 ;;
    *FULLSEND_OPENCODE_BIN*--version*) echo "1.19.1"; exit 0 ;;
    *fullsend-hook-sep*) printf '%s\n' '/usr/bin/python3|fullsend-hook-sep|/usr/bin:/bin'; exit 0 ;;
    *sys.version_info*) echo "3.11"; exit 0 ;;
    "printf '%s' "*HOME*) printf '%s' '/sandbox'; exit 0 ;;
    *FULLSEND_TRACE_ID*) printf '%s' 'trace-id'; exit 0 ;;
    "printf '%s' "*) printf '%s' '/usr/bin:/bin'; exit 0 ;;
    *fullsend-env-sep*) printf '%s' 'probe-canary|fullsend-env-sep|Bash,Read'; exit 0 ;;
    *fullsend-opencode-env-sep*) printf '%s' '{"permission":{"*":"deny","bash":"allow","read":"allow","glob":"allow","grep":"allow","skill":"allow"}}|fullsend-opencode-env-sep|/runner/adc.json'; exit 0 ;;
  esac
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

var openCodeTestSandboxUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// openCodeTestSandbox returns a sandbox name unique to t, so tests never share
// a trusted-env registry entry, and removes that entry when t ends. The hash
// keeps names distinct when sanitizing would merge them.
func openCodeTestSandbox(t *testing.T) string {
	t.Helper()
	sum := sha256.Sum256([]byte(t.Name()))
	name := "sb-" + openCodeTestSandboxUnsafe.ReplaceAllString(t.Name(), "-") + "-" + hex.EncodeToString(sum[:4])
	t.Cleanup(func() { forgetOpenCodeTrustedEnv(name) })
	return name
}

const openCodeTestAgentDef = `---
name: triage
description: Inspect an issue.
tools: Bash(gh,jq),Read,Skill
model: opus
---
You are the triage agent. Use gh.
`

func TestOpenCodeRuntimeBootstrap_WritesAgentDefinition(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	skillDir := filepath.Join(t.TempDir(), "issue-labels")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: issue-labels\n---\n# labels"), 0o644))

	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
		agentName:   "triage",
		skillDirs:   []string{skillDir},
		plugins:     claudePlugins("/tmp/some-plugin"),
	}
	var bootstrapErr error
	warning := captureStderr(t, func() { bootstrapErr = OpenCodeRuntime{}.Bootstrap(in) })
	require.NoError(t, bootstrapErr)
	assert.Contains(t, warning, `Plugin "some-plugin" (claude): skipped`)

	r := OpenCodeRuntime{}
	agentMD := string(storedUpload(t, store, r.openCodeAgentPath("triage")))
	assert.Contains(t, agentMD, `"mode": "primary"`)
	assert.Contains(t, agentMD, `"description": "Inspect an issue."`)
	assert.Contains(t, agentMD, `"model": "opus"`)
	assert.Contains(t, agentMD, `"gh *": "allow"`)
	assert.Contains(t, agentMD, `"read": "allow"`)
	assert.Contains(t, agentMD, `"skill": "allow"`)
	assert.Contains(t, agentMD, "You are the triage agent. Use gh.")

	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	logStr := string(log)
	cfg := r.ConfigDir()
	assert.Contains(t, logStr, "mkdir -p '"+cfg+"/agent' '"+cfg+"/skills' '"+cfg+"/plugins'")
	assert.Contains(t, logStr, openCodePinnedCommand("", " --version"))
	assert.Contains(t, logStr, openCodePinnedCommand("OPENCODE_CONFIG_DIR="+shellQuote(cfg)+" ", " debug agent 'triage' 2>/dev/null"))
	assert.Equal(t, 2, strings.Count(logStr, openCodeBinaryPin(false)), "Bootstrap preflight and agent verification must each pin OpenCode")
	assert.NotContains(t, logStr, "/usr/local/bin/opencode --version")
	// Skills go through the upload/tar path; the archive lands under skills/.
	assert.Contains(t, logStr, cfg+"/skills/")
	trustedEnv, ok := lookupOpenCodeTrustedEnv(sb)
	require.True(t, ok)
	assert.Equal(t, `{"permission":{"*":"deny","bash":"allow","read":"allow","glob":"allow","grep":"allow","skill":"allow"}}`, trustedEnv.ConfigContent)
	assert.Equal(t, "/runner/adc.json", trustedEnv.CredentialsPath)
}

func TestOpenCodeBashPatterns(t *testing.T) {
	t.Parallel()
	assert.JSONEq(t, `{"*":"deny","gh":"allow","gh *":"allow","jq":"allow","jq *":"allow"}`, string(openCodeBashPatterns([]string{"gh", "jq"})))
}

func TestOpenCodeRuntimeBootstrap_RejectsBashPatternsBeforeSandboxSetup(t *testing.T) {
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	fakeOpenshellOpenCode(t, logPath, filepath.Join(work, "store"))
	for _, entry := range []string{"git tag:*", "gh *", "gh:*", "*", "gh?", "[g]h", "/usr/bin/gh", "./gh", "gh;rm"} {
		t.Run(entry, func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			definition := strings.Replace(openCodeTestAgentDef, "Bash(gh,jq)", "Bash("+entry+")", 1)
			err := OpenCodeRuntime{}.Bootstrap(bootstrapInput{
				sandboxName: sb, agentPath: writeAgentFile(t, definition),
			})
			require.ErrorContains(t, err, "unsupported OpenCode Bash allowlist entry")
			assert.Contains(t, err.Error(), "Bash(gh,jq)")
			_, statErr := os.Stat(logPath)
			assert.True(t, os.IsNotExist(statErr), "invalid entries must fail before sandbox commands")
		})
	}
}

func TestOpenCodeRuntimeBootstrap_RejectsUnvettedBashBuiltins(t *testing.T) {
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	fakeOpenshellOpenCode(t, logPath, filepath.Join(work, "store"))
	safeBuiltins := openCodeBashSafeBuiltins()
	for _, entry := range openCodeBashBuiltins() {
		if slices.Contains(safeBuiltins, entry) {
			continue
		}
		t.Run(entry, func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			definition := strings.Replace(openCodeTestAgentDef, "Bash(gh,jq)", "Bash("+entry+")", 1)
			err := OpenCodeRuntime{}.Bootstrap(bootstrapInput{
				sandboxName: sb, agentPath: writeAgentFile(t, definition),
			})
			require.ErrorContains(t, err, "unsupported OpenCode Bash allowlist entry")
			if openCodeBashProgram.MatchString(entry) {
				assert.Contains(t, err.Error(), "Bash builtins and reserved words")
				assert.Contains(t, err.Error(), "use an external program instead")
			}
			_, statErr := os.Stat(logPath)
			assert.True(t, os.IsNotExist(statErr), "unvetted builtins must fail before sandbox commands")
		})
	}
}

func TestValidateAgentDefinition(t *testing.T) {
	pathEntry := strings.Replace(openCodeTestAgentDef, "Bash(gh,jq)", "Bash(gh,/sandbox/workspace/bin/fullsend-check-output)", 1)
	require.NoError(t, ValidateAgentDefinition("opencode", []byte(openCodeTestAgentDef)))
	require.ErrorContains(t, ValidateAgentDefinition("opencode", []byte(pathEntry)), "unsupported OpenCode Bash allowlist entry")
	require.NoError(t, ValidateAgentDefinition("pi", []byte(pathEntry)), "pi accepts allowlist paths as written")
	require.Error(t, ValidateAgentDefinition("pi", []byte("---\nname: [\n---\n")))
}

func TestOpenCodeRuntimeBootstrap_AllowsVettedBashBuiltins(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	fakeOpenshellOpenCode(t, filepath.Join(work, "log"), filepath.Join(work, "store"))
	programs := append(openCodeBashSafeBuiltins(), "gh", "jq")
	definition := strings.Replace(openCodeTestAgentDef, "Bash(gh,jq)", "Bash("+strings.Join(programs, ",")+")", 1)
	err := OpenCodeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: sb, agentPath: writeAgentFile(t, definition),
	})
	require.NoError(t, err)
	env, ok := lookupOpenCodeTrustedEnv(sb)
	require.True(t, ok)
	assert.Equal(t, programs, env.Hooks.BashAllowlist)
	assert.Equal(t, openCodeBashBuiltins(), env.Hooks.BashBuiltins)
	assert.Equal(t, openCodeBashSafeBuiltins(), env.Hooks.BashSafeBuiltins)
}

func TestOpenCodeRuntimeBootstrap_EmptyAgentPath(t *testing.T) {
	sb := openCodeTestSandbox(t)
	err := OpenCodeRuntime{}.Bootstrap(bootstrapInput{sandboxName: sb})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent path is required")
}

func TestOpenCodeRuntimeBootstrap_NilInput(t *testing.T) {
	err := OpenCodeRuntime{}.Bootstrap(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bootstrap input is required")
}

func TestOpenCodeRuntimeBootstrap_AgentNameFallback(t *testing.T) {
	sb := openCodeTestSandbox(t)
	// When agentName is empty but the frontmatter has a name, use the
	// frontmatter name; when both are empty, derive from the file path.
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	// Case 1: agentName empty → falls back to frontmatter name "triage".
	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
	}
	require.NoError(t, OpenCodeRuntime{}.Bootstrap(in))
	r := OpenCodeRuntime{}
	agentMD := string(storedUpload(t, store, r.openCodeAgentPath("triage")))
	assert.Contains(t, agentMD, `"description": "Inspect an issue."`)
}

func TestOpenCodeRuntimeBootstrap_AgentNameFromPath(t *testing.T) {
	sb := openCodeTestSandbox(t)
	// When both agentName and the frontmatter name are empty, the bootstrap
	// derives the agent name from the file path.
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	namelessDef := `---
description: A nameless agent
tools: Read
model: sonnet
---
Do something.
`
	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, namelessDef),
	}
	require.NoError(t, OpenCodeRuntime{}.Bootstrap(in))
	r := OpenCodeRuntime{}
	agentMD := string(storedUpload(t, store, r.openCodeAgentPath("triage")))
	assert.Contains(t, agentMD, "Do something.")
	assert.Contains(t, agentMD, `"read": "allow"`)
}

func TestOpenCodeRuntimeBootstrap_BadAgentFile(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   filepath.Join(t.TempDir(), "noexist.md"),
	}
	err := OpenCodeRuntime{}.Bootstrap(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading agent definition")
}

func TestOpenCodeRuntimeBootstrap_BodyOnlyAgent(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	// parsePiAgent treats a file without frontmatter fences as body-only;
	// the bootstrap should still succeed with the agent name from input.
	bodyOnly := `No frontmatter, just a prompt.`
	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, bodyOnly),
		agentName:   "test",
	}
	require.NoError(t, OpenCodeRuntime{}.Bootstrap(in))
	r := OpenCodeRuntime{}
	agentMD := string(storedUpload(t, store, r.openCodeAgentPath("test")))
	assert.Contains(t, agentMD, "No frontmatter, just a prompt.")
}

func TestOpenCodeRuntimeBootstrap_InvalidTrustedEnvFailsClosed(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	storeDir := filepath.Join(work, "store")
	require.NoError(t, os.MkdirAll(storeDir, 0o755))
	binDir := t.TempDir()
	// Fake openshell that returns an invalid (empty) permission policy.
	script := `#!/bin/sh
echo "$@" >> '` + logPath + `'
if [ "$2" = "upload" ]; then
  cp "$5" '` + storeDir + `'/"$(printf '%s' "$6" | tr '/' '_')"
  exit 0
fi
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    *FULLSEND_OPENCODE_BIN*--version*) echo "1.19.1"; exit 0 ;;
    *fullsend-opencode-env-sep*) printf '%s' '{}|fullsend-opencode-env-sep|/runner/adc.json'; exit 0 ;;
  esac
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
		agentName:   "triage",
	}
	err := OpenCodeRuntime{}.Bootstrap(in)
	require.Error(t, err, "Bootstrap must fail with an invalid permission policy")
	assert.Contains(t, err.Error(), "no permission policy")
	// The invalid state must NOT be recorded for Run.
	_, ok := lookupOpenCodeTrustedEnv(sb)
	assert.False(t, ok, "invalid trustedEnv must not be recorded")
}

func TestOpenCodeRuntimeBootstrap_AgentNameSanitizationFailure(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	// An agent name with shell metacharacters will be sanitized differently
	// by openCodeValidatedArg, causing a mismatch.
	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
		agentName:   "agent;rm",
	}
	err := OpenCodeRuntime{}.Bootstrap(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openCodeValidatedArg strips")
}

func TestOpenCodeRuntimeBootstrap_DuplicateSkillName(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	// Two different skill paths that declare the same SKILL.md name land
	// on the same sandbox destination and should fail.
	skillDir1 := filepath.Join(t.TempDir(), "my-skill")
	skillDir2 := filepath.Join(t.TempDir(), "my-skill")
	require.NoError(t, os.MkdirAll(skillDir1, 0o755))
	require.NoError(t, os.MkdirAll(skillDir2, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir1, "SKILL.md"), []byte("---\nname: my-skill\n---\n# a"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir2, "SKILL.md"), []byte("---\nname: my-skill\n---\n# b"), 0o644))

	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
		agentName:   "triage",
		skillDirs:   []string{skillDir1, skillDir2},
	}
	err := OpenCodeRuntime{}.Bootstrap(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "my-skill")
}

func TestOpenCodeRuntimeBootstrap_SkillEmptyPath(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	// An empty skill path should be skipped (not cause an error).
	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
		agentName:   "triage",
		skillDirs:   []string{""},
	}
	require.NoError(t, OpenCodeRuntime{}.Bootstrap(in))
}

func TestOpenCodePreflightVersionFailure(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	binDir := t.TempDir()
	// A fake openshell whose `opencode --version` exec exits non-zero.
	script := `#!/bin/sh
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    *FULLSEND_OPENCODE_BIN*--version*) echo "boom" >&2; exit 1 ;;
  esac
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
		agentName:   "triage",
	}
	err := OpenCodeRuntime{}.Bootstrap(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "opencode preflight")
	_ = work
}

func TestOpenCodeExtractTranscripts_NoneFound(t *testing.T) {
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	// The fake's default exec returns empty stdout for the `test -f ... && echo
	// found` probe, so no transcript is reported and the call is a clean no-op.
	fakeOpenshellOpenCode(t, logPath, store)

	outDir := filepath.Join(work, "out")
	err := OpenCodeRuntime{}.ExtractTranscripts("sb", "triage", outDir, "")
	require.NoError(t, err)
	// The output dir is created even when nothing is downloaded.
	_, statErr := os.Stat(outDir)
	require.NoError(t, statErr)
	entries, _ := os.ReadDir(outDir)
	assert.Empty(t, entries, "no transcript files when none are found")
}

func TestOpenCodeExtractTranscripts_DownloadsTeedStream(t *testing.T) {
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	binDir := t.TempDir()
	// The `test -f <transcript> && echo found` probe reports the sandbox tee'd
	// transcript exists; download writes an ndjson stream into the requested
	// destination dir (openshell sandbox download always treats the last arg as
	// a directory), which DownloadFile renames to the requested local name.
	script := `#!/bin/sh
echo "$@" >> '` + logPath + `'
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    *"echo found"*) echo found; exit 0 ;;
  esac
  exit 0
fi
if [ "$2" = "download" ]; then
  printf '{"type":"step_finish","timestamp":1,"sessionID":"s1","part":{"reason":"stop","cost":0,"tokens":{"input":1,"output":1,"reasoning":0,"cache":{"read":0,"write":0}}}}\n' > "$5/$(basename "$4")"
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	out := filepath.Join(work, "transcripts")
	require.NoError(t, OpenCodeRuntime{}.ExtractTranscripts("sb", "triage", out, ""))

	// The tee'd transcript is downloaded as <agentLabel>-output.jsonl.
	saved := filepath.Join(out, "triage-"+openCodeOutputFile)
	data, err := os.ReadFile(saved)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"type":"step_finish"`)

	// The probe and download targeted the sandbox tee path Run writes to.
	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(log), openCodeSandboxTranscriptPath())

	// A clean (non-error) stream produces no error annotations.
	assert.Empty(t, OpenCodeRuntime{}.ParseTranscriptErrors(out))
}

func TestOpenCodePathHelpers(t *testing.T) {
	t.Parallel()
	r := OpenCodeRuntime{}
	assert.Equal(t, sandbox.SandboxOpenCodeConfig+"/agent/triage.md", r.openCodeAgentPath("triage"))
	assert.Equal(t, sandbox.SandboxOpenCodeConfig+"/skills", r.openCodeSkillsPath())
	assert.True(t, strings.HasPrefix(r.openCodeHooksExtensionPath(), r.ConfigDir()+"/plugins/"))
}

// fakeOpenshellOpenCodeStream installs a fake openshell that streams
// streamFixture for the `opencode run` command and otherwise succeeds.
func fakeOpenshellOpenCodeStream(t *testing.T, streamFixture string) string {
	t.Helper()
	sb := openCodeTestSandbox(t)
	recordOpenCodeTrustedEnv(sb, openCodeTrustedEnv{
		ConfigContent:   `{"permission":{"*":"deny"}}`,
		CredentialsPath: "/runner/adc.json",
		Hooks:           openCodeHookPolicy(OpenCodeRuntime{}.ConfigDir()+"/hooks", "/sandbox/workspace", &piAgentDef{}, nil),
	})
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    *"--format json"*) ` + fakeAgentStderrArm + `cat '` + streamFixture + `'; exit 0 ;;
  esac
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return sb
}

func TestOpenCodeRuntimeRun_HappyPath(t *testing.T) {
	t.Setenv(openCodeProviderEnv, "")
	work := t.TempDir()
	fixture := filepath.Join(work, "stream.jsonl")
	stream := strings.Join([]string{
		`{"type":"tool_use","timestamp":1,"sessionID":"s1","part":{"tool":"bash","state":{"status":"completed","title":"ls"}}}`,
		`{"type":"text","timestamp":2,"sessionID":"s1","part":{"text":"all done"}}`,
		`{"type":"step_finish","timestamp":3,"sessionID":"s1","part":{"reason":"stop","cost":0.02,"tokens":{"input":100,"output":50,"reasoning":0,"cache":{"read":0,"write":0}}}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(fixture, []byte(stream), 0o644))
	sb := fakeOpenshellOpenCodeStream(t, fixture)

	var events []AgentEvent
	printer := ui.New(&strings.Builder{})
	metrics := &RunMetrics{}
	params := RunParams{
		SandboxName:   sb,
		AgentBaseName: "triage",
		Model:         "opus",
		RepoDir:       "/sandbox/workspace/repo",
		Timeout:       30 * time.Second,
		OnEvent:       func(e AgentEvent) { events = append(events, e) },
	}
	exit, err := OpenCodeRuntime{}.Run(context.Background(), params, printer, time.Now(), metrics)
	require.NoError(t, err)
	assert.Equal(t, 0, exit)

	// InitEvent emitted from RunParams.Model (bare id), since the wire carries
	// no model metadata.
	require.NotEmpty(t, events)
	init, ok := events[0].(InitEvent)
	require.True(t, ok, "first event should be InitEvent")
	assert.Equal(t, "claude-opus-5-5@default", init.Model)
	assert.Equal(t, "claude-opus-5-5@default", metrics.Model)

	// Metrics captured from the stream.
	assert.Equal(t, 1, metrics.NumTurns)
	assert.InDelta(t, 0.02, metrics.TotalCostUSD, 1e-9)
	assert.Equal(t, 100, metrics.InputTokens)
	assert.Equal(t, 50, metrics.OutputTokens)
	assert.EqualValues(t, 1, metrics.ToolCalls.Load())
}

// TestOpenCodeRuntimeRun_SilentStreamFailsAsStalled is the opencode twin of
// TestClaudeRuntime_Run_StallSweepsTheSandboxOnce: the fake writes one stream
// line and goes silent, and Run must sweep the sandbox once and return
// ErrStalled. TestStreamingRuntimesArmTheWatchdog only pins that the watchdog
// calls are in the source; this pins that Run reads the verdict after the
// stream ends and that it wins over what Wait reports for the killed client.
func TestOpenCodeRuntimeRun_SilentStreamFailsAsStalled(t *testing.T) {
	sb := openCodeTestSandbox(t)
	t.Setenv(openCodeProviderEnv, "")
	recordOpenCodeTrustedEnv(sb, openCodeTrustedEnv{
		ConfigContent:   `{"permission":{"*":"deny"}}`,
		CredentialsPath: "/runner/adc.json",
		Hooks:           openCodeHookPolicy(OpenCodeRuntime{}.ConfigDir()+"/hooks", "/sandbox/workspace", &piAgentDef{}, nil),
	})
	binDir := t.TempDir()
	sweepLog := filepath.Join(binDir, "sweeps.log")
	script := `#!/bin/sh
for last; do :; done
case "$last" in
  *'stray processes killed'*) echo sweep >> '` + sweepLog + `'; echo 'stray processes killed: 1'; exit 0 ;;
  *"--format json"*) printf '%s\n' '{"type":"step_start","sessionID":"s1"}'; exec sleep 60 ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := OpenCodeRuntime{}.Run(context.Background(), RunParams{
		SandboxName:   sb,
		AgentBaseName: "triage",
		Model:         "opus",
		RepoDir:       "/sandbox/workspace/repo",
		Timeout:       60 * time.Second,
		StallTimeout:  300 * time.Millisecond,
		OnEvent:       func(AgentEvent) {},
	}, ui.New(&strings.Builder{}), time.Now(), &RunMetrics{})

	require.ErrorIs(t, err, ErrStalled, "a stream that goes silent must fail as stalled, not as a plain exit")
	logged, readErr := os.ReadFile(sweepLog)
	require.NoError(t, readErr, "the stall kill must have swept the sandbox")
	assert.Equal(t, 1, countLines(string(logged), "sweep"), "the sandbox must be swept exactly once")
}

// Each iteration clears agent overrides, re-uploads and re-verifies the agent
// file Bootstrap wrote, and a run where OpenCode reports falling back to its
// default agent fails.
func TestOpenCodeRuntimeRun_RestoresAgentAndRejectsFallback(t *testing.T) {
	sb := openCodeTestSandbox(t)
	t.Setenv(openCodeProviderEnv, "")
	agentPath := OpenCodeRuntime{}.openCodeAgentPath("triage")
	recordOpenCodeTrustedEnv(sb, openCodeTrustedEnv{
		ConfigContent:   `{"permission":{"*":"deny"}}`,
		CredentialsPath: "/runner/adc.json",
		AgentPath:       agentPath,
		AgentDefinition: "---\n{\"mode\":\"primary\"}\n---\n",
		Hooks:           openCodeHookPolicy(OpenCodeRuntime{}.ConfigDir()+"/hooks", "/sandbox/workspace", &piAgentDef{}, nil),
	})
	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "calls.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + logPath + `'
for last; do :; done
case "$last" in
  *"debug agent"*) printf '{"mode": "primary"}\n' ;;
  *"--format json"*)
    printf '! agent "triage" not found. Falling back to default agent\n' >&2
    printf '%s\n' '{"type":"step_finish","timestamp":1,"sessionID":"s1","part":{"reason":"stop","tokens":{"input":1,"output":1}}}' ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	params := RunParams{SandboxName: sb, AgentBaseName: "triage", Model: "opus", Timeout: 30 * time.Second, OnEvent: func(AgentEvent) {}}
	_, err := OpenCodeRuntime{}.Run(context.Background(), params, ui.New(&strings.Builder{}), time.Now(), &RunMetrics{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default agent")

	calls, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(calls), "refusing to run unhooked", "adapter checked before debug verification")
	env, ok := lookupOpenCodeTrustedEnv(sb)
	require.True(t, ok)
	assert.Contains(t, string(calls), openCodeHookGuardCommand(env.Hooks), "adapter guard pins its utilities before restore")
	assert.Contains(t, string(calls), agentPath, "agent file re-uploaded before the run")
	assert.Contains(t, string(calls), "debug agent", "agent re-verified before the run")
}

func TestOpenCodeRuntimeRun_RestoreFailurePreventsLaunch(t *testing.T) {
	for _, tt := range []struct {
		name    string
		failure string
		want    string
	}{
		{"hook integrity", "refusing to run unhooked", "verifying OpenCode hooks before agent restore"},
		{"override cleanup", "rm -rf -- '/sandbox/opencode-config/agent'", "clearing OpenCode agent overrides"},
		{"SDK cache", "OpenCode plugin SDK missing", "restoring OpenCode plugin SDK cache"},
		{"agent upload", "test -f '/tmp/fs-upload-", "restoring agent definition"},
		{"agent verification", "debug agent", "opencode debug agent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			work := t.TempDir()
			logPath := filepath.Join(work, "calls.log")
			fakeOpenshellOpenCode(t, logPath, filepath.Join(work, "store"))
			in := hooksBootstrapInput{bootstrapInput: bootstrapInput{
				sandboxName: sb, agentName: "triage", agentPath: writeAgentFile(t, openCodeTestAgentDef),
			}}
			require.NoError(t, OpenCodeRuntime{}.Bootstrap(in))
			t.Setenv("FULLSEND_OPENCODE_TEST_FAIL", tt.failure)
			params := RunParams{SandboxName: sb, AgentBaseName: "triage", HooksSettingsPath: "enabled"}
			exit, err := OpenCodeRuntime{}.Run(t.Context(), params, ui.New(&strings.Builder{}), time.Now(), &RunMetrics{})
			require.ErrorContains(t, err, tt.want)
			assert.Equal(t, -1, exit)
			calls, err := os.ReadFile(logPath)
			require.NoError(t, err)
			assert.NotContains(t, string(calls), "--format json", "restore failure must prevent model invocation")
		})
	}
}

func TestOpenCodeRuntimeRun_UploadsRetryPrompt(t *testing.T) {
	for _, failUpload := range []bool{false, true} {
		t.Run(fmt.Sprintf("upload_failure=%t", failUpload), func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			work := t.TempDir()
			logPath, store := filepath.Join(work, "calls.log"), filepath.Join(work, "store")
			fakeOpenshellOpenCode(t, logPath, store)
			recordOpenCodeTrustedEnv(sb, openCodeTrustedEnv{
				ConfigContent: `{"permission":{"*":"deny"}}`,
				Hooks:         openCodeHookPolicy(OpenCodeRuntime{}.ConfigDir()+"/hooks", sandbox.SandboxWorkspace, &piAgentDef{}, nil),
			})
			if failUpload {
				t.Setenv("FULLSEND_OPENCODE_TEST_FAIL", openCodePromptFile)
			}
			prompt := "Previous attempt failed: '$HOME' $(touch marker)\n\n"
			params := RunParams{SandboxName: sb, AgentBaseName: "fix", RepoDir: "/repo", Prompt: prompt, Timeout: 30 * time.Second, OnEvent: func(AgentEvent) {}}
			_, err := OpenCodeRuntime{}.Run(t.Context(), params, ui.New(&strings.Builder{}), time.Now(), &RunMetrics{})
			calls, readErr := os.ReadFile(logPath)
			require.NoError(t, readErr)
			if failUpload {
				require.ErrorContains(t, err, "uploading retry prompt")
				assert.NotContains(t, string(calls), "--format json", "upload failure must prevent model invocation")
			} else {
				require.NoError(t, err)
				promptPath := sandbox.SandboxWorkspace + "/" + openCodePromptFile
				assert.Equal(t, prompt, string(storedUpload(t, store, promptPath)))
				assert.Contains(t, string(calls), "<"+shellQuote(promptPath))
				assert.NotContains(t, string(calls), prompt, "feedback must not be in an exec argument")
			}
		})
	}
}

func TestOpenCodeRuntimeRun_StartsBehindBarrier(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "calls.log")
	fakeOpenshellOpenCode(t, logPath, filepath.Join(work, "store"))
	trusted := `{"permission":{"*":"allow"},"enabled_providers":["google-vertex-anthropic"]}`
	recordOpenCodeTrustedEnv(sb, openCodeTrustedEnv{
		ConfigContent: trusted,
		Hooks:         openCodeHookPolicy(OpenCodeRuntime{}.ConfigDir()+"/hooks", sandbox.SandboxWorkspace, &piAgentDef{}, nil),
	})
	params := RunParams{SandboxName: sb, AgentBaseName: "fix", RepoDir: "/repo", Timeout: 30 * time.Second, OnEvent: func(AgentEvent) {}}
	_, err := OpenCodeRuntime{}.Run(t.Context(), params, ui.New(&strings.Builder{}), time.Now(), &RunMetrics{})
	require.NoError(t, err)
	calls, err := os.ReadFile(logPath)
	require.NoError(t, err)
	// The launch command spans several log lines; it is the only call that
	// pins the config or exports the hook config.
	launch := string(calls)
	require.Contains(t, launch, "--format json", "the run must launch OpenCode")

	pinned := regexp.MustCompile(openCodeConfigContentPinVar + `='([^']*)'`).FindStringSubmatch(launch)
	require.NotNil(t, pinned, "%s", launch)
	assert.JSONEq(t, `{"permission":{"*":"deny"},"enabled_providers":["`+openCodeBarrierProvider+`"]}`, pinned[1])
	assert.NotContains(t, launch, openCodeConfigContentPinVar+"="+shellQuote(trusted), "a hooked run must not start with the trusted config")

	hookEnv := regexp.MustCompile(openCodeHookConfigEnv + `='([^']*)'`).FindStringSubmatch(launch)
	require.NotNil(t, hookEnv, "%s", launch)
	var cfg struct {
		Restore map[string]json.RawMessage `json:"restore"`
	}
	require.NoError(t, json.Unmarshal([]byte(hookEnv[1]), &cfg))
	assert.JSONEq(t, `{"*":"allow"}`, string(cfg.Restore["permission"]))
	assert.JSONEq(t, `["google-vertex-anthropic"]`, string(cfg.Restore["enabled_providers"]))
}

func TestOpenCodeRuntimeRun_IntegrityFailureDiagnostic(t *testing.T) {
	for _, tt := range []struct {
		name string
		exit int
		want string
	}{
		{"prompt", openCodePromptModifiedExit, "opencode prompt " + sandbox.SandboxWorkspace + "/" + openCodePromptFile + " missing or modified; refusing to run"},
		{"agent", openCodeAgentModifiedExit, "opencode agent file /trusted/agent.md changed after .env was read; refusing to run"},
		{"hooks", openCodeHooksMissingExit, "opencode hook adapter missing or modified in " + OpenCodeRuntime{}.ConfigDir() +
			"; refusing to run unhooked (was Bootstrap run, or did the agent change it?)"},
		{"activation", openCodeHookActivationMissingExit, "opencode hook plugin did not activate for this iteration; detected an unhooked iteration"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			work := t.TempDir()
			fakeOpenshellOpenCode(t, filepath.Join(work, "calls.log"), filepath.Join(work, "store"))
			t.Setenv("FULLSEND_OPENCODE_TEST_RUN_EXIT", fmt.Sprint(tt.exit))
			recordOpenCodeTrustedEnv(sb, openCodeTrustedEnv{
				ConfigContent: `{"permission":{"*":"deny"}}`,
				AgentPath:     "/trusted/agent.md",
				Hooks:         openCodeHookPolicy(OpenCodeRuntime{}.ConfigDir()+"/hooks", sandbox.SandboxWorkspace, &piAgentDef{}, nil),
			})
			params := RunParams{
				SandboxName: sb, AgentBaseName: "fix", RepoDir: "/repo",
				Prompt: "Retry the previous attempt", Timeout: 30 * time.Second, OnEvent: func(AgentEvent) {},
			}
			exit, err := OpenCodeRuntime{}.Run(t.Context(), params, ui.New(&strings.Builder{}), time.Now(), &RunMetrics{})
			require.EqualError(t, err, tt.want)
			assert.Equal(t, tt.exit, exit)
		})
	}
}

func TestOpenCodeRuntimeRun_TeesToOutputPath(t *testing.T) {
	t.Setenv(openCodeProviderEnv, "")
	work := t.TempDir()
	fixture := filepath.Join(work, "stream.jsonl")
	stream := `{"type":"step_finish","timestamp":1,"sessionID":"s1","part":{"reason":"stop","cost":0,"tokens":{"input":1,"output":1,"reasoning":0,"cache":{"read":0,"write":0}}}}` + "\n"
	require.NoError(t, os.WriteFile(fixture, []byte(stream), 0o644))
	sb := fakeOpenshellOpenCodeStream(t, fixture)

	out := filepath.Join(work, "output.jsonl")
	printer := ui.New(&strings.Builder{})
	params := RunParams{
		SandboxName:   sb,
		AgentBaseName: "triage",
		RepoDir:       "/repo",
		Timeout:       30 * time.Second,
		OutputPath:    out,
		OnEvent:       func(AgentEvent) {},
	}
	exit, err := OpenCodeRuntime{}.Run(context.Background(), params, printer, time.Now(), &RunMetrics{})
	require.NoError(t, err)
	assert.Equal(t, 0, exit)
	// The stream was tee'd to OutputPath.
	data, readErr := os.ReadFile(out)
	require.NoError(t, readErr)
	assert.Contains(t, string(data), `"type":"step_finish"`)
}

func TestOpenCodeRuntimeClearIterationArtifacts(t *testing.T) {
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, logPath, store)

	err := OpenCodeRuntime{}.ClearIterationArtifacts("sb")
	require.NoError(t, err)
	log, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(log), "rm -rf")
	assert.Contains(t, string(log), openCodeRunnerSubdir)
	assert.Contains(t, string(log), openCodeDebugLogFile)
}

func TestOpenCodeRuntimeClearIterationArtifactsReportsExitFailure(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\necho 'rm failed' >&2\nexit 4\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := (OpenCodeRuntime{}).ClearIterationArtifacts("sb")
	require.ErrorContains(t, err, "exited 4")
	assert.Contains(t, err.Error(), "rm failed")
}

func TestOpenCodeRuntimeRun_RequiresAgentBaseName(t *testing.T) {
	printer := ui.New(&strings.Builder{})
	_, err := OpenCodeRuntime{}.Run(context.Background(), RunParams{}, printer, time.Now(), &RunMetrics{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent base name is required")
}

func TestOpenCodeRuntimeRun_StreamErrorOverridesExit(t *testing.T) {
	t.Setenv(openCodeProviderEnv, "")
	work := t.TempDir()
	fixture := filepath.Join(work, "err.jsonl")
	stream := `{"type":"error","timestamp":1,"sessionID":"s1","error":{"name":"ProviderError","data":{"message":"quota exhausted"}}}` + "\n"
	require.NoError(t, os.WriteFile(fixture, []byte(stream), 0o644))
	sb := fakeOpenshellOpenCodeStream(t, fixture)

	printer := ui.New(&strings.Builder{})
	params := RunParams{
		SandboxName:   sb,
		AgentBaseName: "triage",
		RepoDir:       "/repo",
		Timeout:       30 * time.Second,
		OnEvent:       func(AgentEvent) {},
	}
	// opencode exits 0 but the stream reports an error → Run returns 1.
	exit, err := OpenCodeRuntime{}.Run(context.Background(), params, printer, time.Now(), &RunMetrics{})
	require.NoError(t, err)
	assert.Equal(t, 1, exit)
}

func TestOpenCodeRuntimeRun_FallbackModelsWarning(t *testing.T) {
	t.Setenv(openCodeProviderEnv, "")
	work := t.TempDir()
	fixture := filepath.Join(work, "stream.jsonl")
	stream := `{"type":"step_finish","timestamp":1,"sessionID":"s1","part":{"reason":"stop","cost":0,"tokens":{"input":1,"output":1,"reasoning":0,"cache":{"read":0,"write":0}}}}` + "\n"
	require.NoError(t, os.WriteFile(fixture, []byte(stream), 0o644))
	sb := fakeOpenshellOpenCodeStream(t, fixture)

	var buf strings.Builder
	printer := ui.New(&buf)
	params := RunParams{
		SandboxName:    sb,
		AgentBaseName:  "triage",
		RepoDir:        "/repo",
		Timeout:        30 * time.Second,
		FallbackModels: []string{"sonnet", "haiku"},
		OnEvent:        func(AgentEvent) {},
	}
	exit, err := OpenCodeRuntime{}.Run(context.Background(), params, printer, time.Now(), &RunMetrics{})
	require.NoError(t, err)
	assert.Equal(t, 0, exit)
	// The printer output should contain a warning about unsupported fallbacks.
	assert.Contains(t, buf.String(), "fallback models")
}

func TestOpenCodeRuntimeRun_DefaultHandler(t *testing.T) {
	// When OnEvent is nil, Run creates a default EventRenderer handler.
	t.Setenv(openCodeProviderEnv, "")
	work := t.TempDir()
	fixture := filepath.Join(work, "stream.jsonl")
	stream := `{"type":"step_finish","timestamp":1,"sessionID":"s1","part":{"reason":"stop","cost":0,"tokens":{"input":1,"output":1,"reasoning":0,"cache":{"read":0,"write":0}}}}` + "\n"
	require.NoError(t, os.WriteFile(fixture, []byte(stream), 0o644))
	sb := fakeOpenshellOpenCodeStream(t, fixture)

	printer := ui.New(&strings.Builder{})
	params := RunParams{
		SandboxName:   sb,
		AgentBaseName: "triage",
		RepoDir:       "/repo",
		Timeout:       30 * time.Second,
		// OnEvent intentionally nil — tests default handler creation.
	}
	exit, err := OpenCodeRuntime{}.Run(context.Background(), params, printer, time.Now(), &RunMetrics{})
	require.NoError(t, err)
	assert.Equal(t, 0, exit)
}

func TestOpenCodeRuntimeRun_ErrorSubtypeEmptyMessage(t *testing.T) {
	// When the stream reports an error with an empty ErrorMessage, the
	// warning should include the subtype instead.
	t.Setenv(openCodeProviderEnv, "")
	work := t.TempDir()
	fixture := filepath.Join(work, "err.jsonl")
	stream := `{"type":"error","timestamp":1,"sessionID":"s1","error":{"name":"UnknownError","data":{}}}` + "\n"
	require.NoError(t, os.WriteFile(fixture, []byte(stream), 0o644))
	sb := fakeOpenshellOpenCodeStream(t, fixture)

	var buf strings.Builder
	printer := ui.New(&buf)
	params := RunParams{
		SandboxName:   sb,
		AgentBaseName: "triage",
		RepoDir:       "/repo",
		Timeout:       30 * time.Second,
		OnEvent:       func(AgentEvent) {},
	}
	exit, err := OpenCodeRuntime{}.Run(context.Background(), params, printer, time.Now(), &RunMetrics{})
	require.NoError(t, err)
	assert.Equal(t, 1, exit)
	assert.Contains(t, buf.String(), "subtype")
}

func TestOpenCodeVerifyAgent_FallbackDetected(t *testing.T) {
	sb := openCodeTestSandbox(t)
	binDir := t.TempDir()
	// Fake openshell that reports a non-primary agent.
	script := `#!/bin/sh
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    *"debug agent"*) printf '{"name":"default","mode":"agent","permission":{"*":"allow"}}'; exit 0 ;;
    *FULLSEND_OPENCODE_BIN*--version*) echo "1.19.1"; exit 0 ;;
    *fullsend-opencode-env-sep*) printf '%s' '{"permission":{"*":"deny","bash":"allow"}}|fullsend-opencode-env-sep|/runner/adc.json'; exit 0 ;;
    "printf '%s' "*HOME*) printf '%s' '/sandbox'; exit 0 ;;
  esac
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	in := bootstrapInput{
		sandboxName: sb,
		agentPath:   writeAgentFile(t, openCodeTestAgentDef),
		agentName:   "triage",
	}
	err := OpenCodeRuntime{}.Bootstrap(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not load as mode:primary")
}
