package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestScanClearanceOutcome(t *testing.T) {
	contained := &outputScanError{err: os.ErrPermission, files: 1}
	uncontained := &outputScanError{err: errUncontainedOutput, files: 1}
	chain := errors.New("invalid audit chain")
	for _, tc := range []struct {
		name        string
		scan, audit error
		want        bool
	}{
		{"clean", nil, nil, true},
		{"failure contained", contained, nil, true},
		{"output not contained", uncontained, nil, false},
		{"audit failed", nil, chain, false},
		{"audit and scan failed", contained, chain, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scanPermitsFullArtifact(postScanArtifactsOutcome(tc.scan, tc.audit)); got != tc.want {
				t.Errorf("scanPermitsFullArtifact = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestArtifactSnapshotDenial(t *testing.T) {
	for _, tc := range []struct {
		name       string
		outcome    error
		writeFails bool
	}{
		{name: "uncontained scan", outcome: postScanArtifactsOutcome(&outputScanError{err: errUncontainedOutput, files: 1}, nil)},
		{name: "audit failure", outcome: postScanArtifactsOutcome(nil, errors.New("invalid audit chain"))},
		{name: "missing snapshot directory", writeFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, dest := t.TempDir(), t.TempDir()
			runDir := filepath.Join(out, "fs-cod-123abc")
			if err := os.Mkdir(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestFiles(t, runDir, map[string]string{"notes.txt": "fixture output"})
			writeTestFiles(t, dest, map[string]string{"stale.txt": "previous job"})
			snapshot := newSnapshotTestDir(t)
			if tc.writeFails {
				snapshot = filepath.Join(snapshot, "missing")
			} else {
				require.NoError(t, artifacts.RecordSnapshotRun(snapshot, runDir))
			}
			var log bytes.Buffer
			captureArtifactScanSnapshot(snapshot, runDir, tc.outcome, ui.New(&log))
			assert.Equal(t, tc.writeFails, strings.Contains(log.String(), "Could not capture the post-scan artifact snapshot"))
			require.ErrorIs(t, artifacts.PrepareScanSnapshot(out, dest, snapshot), artifacts.ErrMissingScanSnapshot)
			staged, err := os.ReadDir(dest)
			if err != nil || len(staged) != 0 {
				t.Errorf("denied staging left %v, err = %v; want empty directory", staged, err)
			}
		})
	}
	// Manual invocations need neither a snapshot path nor a warning.
	var log bytes.Buffer
	captureArtifactScanSnapshot("", t.TempDir(), nil, ui.New(&log))
	if log.Len() != 0 {
		t.Errorf("without a snapshot path, got log %q, want no output", log.String())
	}
}

func TestArtifactSnapshotEnvIsReserved(t *testing.T) {
	key := artifacts.ScanSnapshotEnv
	t.Setenv(key, t.TempDir())
	if got := harnessEnvExpand(key); got != "" {
		t.Error("harness expansion exposed the artifact handoff")
	}
	if !isReservedSandboxKey(key) {
		t.Error("sandbox must reserve the artifact handoff key")
	}
	h := &harness.Harness{RunnerEnv: map[string]string{key: "fixture"}}
	for name, env := range map[string][]string{
		"inherited": inheritedScriptEnv(),
		"pre":       childScriptEnv(h.RunnerEnv, ""),
		"post":      postScriptEnv(h, ""),
		"validate":  validationScriptEnv(h, "", ""),
	} {
		for _, entry := range env {
			if strings.HasPrefix(entry, key+"=") {
				t.Errorf("%s script environment exposed the artifact handoff", name)
			}
		}
	}
}

func TestPostScriptGateSecondaryResultVeto(t *testing.T) {
	marker, ok := security.OutputRemovalDocument(security.RemovalReasonUnwritable)
	if !ok {
		t.Fatal("missing unwritable output marker")
	}
	const intact = `{"ok":true}`
	for _, tc := range []struct {
		name, secondary, veto string
		scanFailed            bool
	}{
		{name: "intact", secondary: intact},
		{name: "secondary was removed", secondary: string(marker), veto: "the output scan removed the result file"},
		{name: "secondary scan failed", secondary: intact, scanFailed: true, veto: "the output scan could not redact the result file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFiles(t, dir, map[string]string{"agent-result.json": intact, "result.json": tc.secondary})
			var runErr error
			if tc.scanFailed {
				scan := &outputScanError{err: os.ErrPermission, files: 1, failed: []string{filepath.Join(dir, "result.json")}}
				runErr = postScanRunError(nil, postScanArtifactsOutcome(scan, nil))
			}
			got := postScriptGate(&harness.Harness{}, false, false, runErr, dir)
			if got.run != (tc.veto == "") || (tc.veto != "" && !strings.Contains(got.message, tc.veto)) {
				t.Errorf("gate run = %t, message = %q; want run = %t, veto = %q", got.run, got.message, tc.veto == "", tc.veto)
			}
		})
	}
}

func TestPostScriptGate_RemovedResultFailsRun(t *testing.T) {
	for _, validation := range []bool{false, true} {
		for _, candidate := range []string{"report.json", "result.json"} {
			for _, reason := range []string{
				security.RemovalReasonInvalidJSON, security.RemovalReasonCrossRecord,
				security.RemovalReasonUnwritable, security.RemovalReasonSplitPrivateKey,
			} {
				t.Run(fmt.Sprintf("validation=%t/%s/%s", validation, candidate, reason), func(t *testing.T) {
					dir := t.TempDir()
					marker, ok := security.OutputRemovalDocument(reason)
					if !ok {
						t.Fatalf("missing marker for %q", reason)
					}
					files := map[string]string{"report.json": `{"ok":true}`, "result.json": `{"ok":true}`}
					files[candidate] = string(marker)
					writeTestFiles(t, dir, files)
					h := &harness.Harness{RunnerEnv: map[string]string{"FULLSEND_OUTPUT_FILE": "report.json"}}
					if validation {
						h.ValidationLoop = &harness.ValidationLoop{}
					}
					gate := postScriptGate(h, validation, false, nil, dir)
					if gate.run || gate.failure == nil || gate.failure.Error() != "the output scan removed the result file" {
						t.Errorf("gate = %+v, want posting blocked with a path-free failure", gate)
					}
				})
			}
		}
	}
}

func TestAgentResultFileContract(t *testing.T) {
	for _, tc := range []struct {
		name, body, reason string
		want               bool
	}{
		{name: "object", body: `{"ok":true}`, want: true},
		{name: "array", body: `[]`},
		{name: "null", body: `null`},
		{name: "malformed", body: `{`},
		{name: "unwritable", reason: security.RemovalReasonUnwritable},
		{name: "invalid JSON", reason: security.RemovalReasonInvalidJSON},
		{name: "cross-record removal", reason: security.RemovalReasonCrossRecord},
		{name: "cross-field removal", reason: security.RemovalReasonSplitPrivateKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data := []byte(tc.body)
			if tc.reason != "" {
				var ok bool
				data, ok = security.OutputRemovalDocument(tc.reason)
				if !ok {
					t.Fatalf("missing marker for %q", tc.reason)
				}
			}
			path := filepath.Join(dir, "report.json")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			h := &harness.Harness{RunnerEnv: map[string]string{"FULLSEND_OUTPUT_FILE": "report.json"}}
			got, ok := agentResultFile(h, dir)
			wantPath := ""
			if tc.want {
				wantPath = path
			}
			if got != wantPath || ok != tc.want {
				t.Errorf("agentResultFile = (%q, %t), want (%q, %t)", got, ok, wantPath, tc.want)
			}
		})
	}
}

func TestPostScriptGateTranscriptOverride(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{"agent-result.json": `{"ok":true}`})
	scan := &outputScanError{err: os.ErrPermission, files: 1, failed: []string{filepath.Join(dir, "notes.txt")}}
	artifacts := postScanArtifactsOutcome(scan, nil)
	ok := postScriptGate(&harness.Harness{}, false, false, postScanRunError(nil, artifacts), dir)
	if !ok.run || !ok.scanOnly {
		t.Errorf("gate = %+v, want a permitted scan-only failure", ok)
	}
	terminal := &agentFailedError{exitCode: 1}
	blocked := postScriptGate(&harness.Harness{}, false, true, postScanRunError(terminal, artifacts), dir)
	if blocked.run || !strings.Contains(blocked.message, "transcript") {
		t.Errorf("gate = %+v, want a transcript-error veto", blocked)
	}
}

func TestPostScanQuietCombinedStatus(t *testing.T) {
	const name = "example-filename.txt"
	scan := &outputScanError{err: errors.New(name), files: 2}
	audit := errors.New("audit detail: " + name)
	timeout := errors.New("agent timed out after 1s")
	combined := postScanRunError(timeout, postScanArtifactsOutcome(scan, audit))
	quiet := failureStatusDetail(combined, config.ProgressVerbosityQuiet)
	assert.Contains(t, quiet, "agent timed out")
	assert.Contains(t, quiet, "2 file(s) could not be scanned")
	assert.Contains(t, quiet, "audit log")
	assert.NotContains(t, quiet, name)
	assert.ErrorIs(t, combined, scan)
	assert.ErrorIs(t, combined, audit)
	assert.ErrorIs(t, combined, timeout)
}

func TestPostScanEmptyErrors(t *testing.T) {
	if err := postScanRunError(nil, nil); err != nil {
		t.Fatalf("expected no error without causes, got %v", err)
	}
	for _, err := range []error{&postScanError{}, &postScanArtifactsError{}} {
		if got := err.Error(); got != "" {
			t.Errorf("empty %T formatted as %q", err, got)
		}
	}
}

func TestScanOutputSkipsNonRegularEntries(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "fixture.txt")
	require.NoError(t, os.WriteFile(target, []byte("fixture"), 0o600))
	link := filepath.Join(dir, "notes.txt")
	require.NoError(t, os.Symlink(target, link))
	err := scanOutputFilesWithOptions(dir, "trace", "quiet", ui.New(&bytes.Buffer{}), outputScanOptions{
		read: func(string, int64) ([]byte, error) {
			t.Fatal("the scanner must not read non-regular entries")
			return nil, nil
		},
	})
	var scan *outputScanError
	require.ErrorAs(t, err, &scan)
	assert.True(t, scan.failedOn(link))
	_, err = os.Lstat(link)
	assert.ErrorIs(t, err, os.ErrNotExist)
	contents, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "fixture", string(contents))
}

func TestScanReadContainment(t *testing.T) {
	for _, tc := range []struct {
		name       string
		quarantine func(string) error
		contained  bool
	}{
		{"marker written", nil, true},
		{"quarantine unavailable", func(string) error { return os.ErrPermission }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "example.txt")
			require.NoError(t, os.WriteFile(path, []byte("a harmless fixture"), 0o600))
			var log bytes.Buffer
			err := scanOutputFilesWithOptions(dir, "trace", config.ProgressVerbosityQuiet, ui.New(&log), outputScanOptions{
				write: os.WriteFile, document: security.SanitizeJSONDocument, lines: security.SanitizeJSONLines,
				read: func(string, int64) ([]byte, error) { return nil, os.ErrPermission }, quarantine: tc.quarantine,
			})
			var scan *outputScanError
			require.ErrorAs(t, err, &scan)
			assert.True(t, scan.failedOn(path))
			assert.Equal(t, tc.contained, scanPermitsFullArtifact(postScanArtifactsOutcome(err, nil)))
			assert.Contains(t, log.String(), "Could not read 1 output file(s)")
			assert.NotContains(t, log.String(), "Output files clean")
			assert.NotContains(t, log.String(), "example.txt")
			if tc.contained {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				reason, removed := security.OutputRemoval(data)
				assert.True(t, removed)
				assert.Equal(t, security.RemovalReasonUnwritable, reason)
			} else {
				assert.ErrorIs(t, err, errUncontainedOutput)
			}
		})
	}
}

func TestScanFormatDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
	}{
		{"pretty.jsonl", "{\n  \"status\": \"ok\"\n}\n", "document"},
		{"stream.json", "{}\n{}\n", "lines"},
		{"single.ndjson", "{}\r\n", "lines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.content), 0o600))
			var calls []string
			probe := func(name string) func([]byte, *security.Pipeline) ([]byte, []security.Finding, error) {
				return func(data []byte, _ *security.Pipeline) ([]byte, []security.Finding, error) {
					calls = append(calls, name)
					assert.Equal(t, tc.content, string(data))
					return data, nil, nil
				}
			}
			require.NoError(t, scanOutputFilesWithOptions(dir, "trace", "", ui.New(&bytes.Buffer{}), outputScanOptions{
				write: os.WriteFile, document: probe("document"), lines: probe("lines"),
			}))
			assert.Equal(t, []string{tc.want}, calls)
		})
	}
}

func TestScanHostFindingAppend(t *testing.T) {
	for _, state := range []string{"fresh", "existing chain", "blocked"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			findingsDir := filepath.Join(dir, "security")
			findings := filepath.Join(findingsDir, "findings.jsonl")
			if state == "existing chain" {
				writeAuditChain(t, dir, false)
			} else if state == "blocked" {
				require.NoError(t, os.WriteFile(findingsDir, nil, 0o600))
			}
			path := filepath.Join(dir, "example.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"status":"before"}`), 0o600))
			const sanitized = `{"status":"after"}`
			scan := scanOutputFilesWithOptions(dir, "trace", "", ui.New(&bytes.Buffer{}), outputScanOptions{
				write: os.WriteFile, lines: security.SanitizeJSONLines,
				document: func([]byte, *security.Pipeline) ([]byte, []security.Finding, error) {
					return []byte(sanitized), []security.Finding{{Name: "test-finding"}}, nil
				},
			})
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, sanitized, string(data), "audit errors must not stop sanitization")
			if state == "blocked" {
				var audit *postScanArtifactsError
				require.ErrorAs(t, scan, &audit)
				assert.Error(t, audit.chain)
				assert.False(t, scanPermitsFullArtifact(postScanArtifactsOutcome(scan, nil)))
				return
			}
			require.NoError(t, scan)
			chain, err := security.VerifyChain(findings)
			require.NoError(t, err)
			assert.True(t, chain.Valid)
			want := 1
			if state == "existing chain" {
				want = 3
			}
			require.Equal(t, want, chain.Entries)
			lines := readLines(t, findings)
			var last security.TracedFinding
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &last))
			assert.Equal(t, "host_output", last.Phase)
			assert.Equal(t, "test-finding", last.Name)
		})
	}
}
