package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
				if err := artifacts.RecordSnapshotRun(snapshot, runDir); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			var log bytes.Buffer
			captureArtifactScanSnapshot(snapshot, runDir, tc.outcome, ui.New(&log))
			if got, want := strings.Contains(log.String(), "Could not capture the post-scan artifact snapshot"), tc.writeFails; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			if !errors.Is(artifacts.PrepareScanSnapshot(out, dest, snapshot), artifacts.ErrMissingScanSnapshot) {
				t.Fatalf("error = %v; want Is %v", artifacts.PrepareScanSnapshot(out, dest, snapshot), artifacts.ErrMissingScanSnapshot)
			}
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
	if !isReservedSandboxKey(strings.ToLower(key)) {
		t.Error("sandbox must reserve the lowercase artifact handoff key")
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
					if gate.run || gate.scanOnly || gate.agentExitCode != 0 || !errors.Is(gate.failure, errOutputScanRemovedResult) {
						t.Errorf("gate = %+v, want posting blocked with a path-free failure", gate)
					}
				})
			}
		}
	}
}

func TestScanOutputNonDirectoryRoot(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{"output": "not a directory"})
	root := filepath.Join(dir, "output")
	if err := scanOutputFiles(root, "trace", "", ui.New(io.Discard)); !errors.Is(err, errUncontainedOutput) {
		t.Fatalf("scan returned %v, want %v", err, errUncontainedOutput)
	}
	if got, err := os.ReadFile(root); err != nil || string(got) != "not a directory" {
		t.Fatalf("scan changed the output root: %q, %v", got, err)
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
	for _, tc := range []struct {
		name, result, contents, link string
	}{
		{name: "nested path", result: filepath.Join("nested", "report.json"), contents: `{}`},
		{name: "over size cap", result: "report.json", contents: `{}` + strings.Repeat(" ", agentResultMaxBytes-1)},
		{name: "symlink", result: "report.json", link: "target.json", contents: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.link == "" {
				writeTestFiles(t, dir, map[string]string{tc.result: tc.contents})
			} else {
				writeTestFiles(t, dir, map[string]string{tc.link: tc.contents})
				if err := os.Symlink(tc.link, filepath.Join(dir, tc.result)); err != nil {
					t.Fatal(err)
				}
			}
			h := &harness.Harness{RunnerEnv: map[string]string{"FULLSEND_OUTPUT_FILE": tc.result}}
			if got, ok := agentResultFile(h, dir); got != "" || ok {
				t.Errorf("agentResultFile = (%q, %t), want an ineligible result", got, ok)
			}
		})
	}
}

func TestPostScriptGateUncontainedOutput(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{"agent-result.json": `{}`})
	for _, cause := range []error{errUncontainedOutput, errors.Join(errUncontainedOutput, errUncontainedOversizedOutput)} {
		scan := &outputScanError{err: cause, files: 1}
		runErr := postScanRunError(nil, postScanArtifactsOutcome(scan, nil))
		if got := postScriptGate(&harness.Harness{}, false, false, runErr, dir); got.run || got.scanOnly || got.failure != nil {
			t.Errorf("gate for %v = %+v, want no posting despite an intact result", cause, got)
		}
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

func TestPostScanErrorClassification(t *testing.T) {
	scan := &outputScanError{err: os.ErrPermission, files: 1}
	agent := &agentFailedError{exitCode: 42}
	audit := errors.New("audit failure")
	timeout := errors.New("timeout")
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{"agent-result.json": `{}`})
	for _, tc := range []struct {
		name                   string
		terminal, scan, audit  error
		override, only, blocks bool
		run, scanOnly          bool
		exit                   int
	}{
		{name: "scan only", scan: scan, only: true, run: true, scanOnly: true},
		{name: "scan and agent", terminal: agent, scan: scan, only: true, run: true, exit: 42},
		{name: "transcript with scan", terminal: agent, scan: scan, override: true, only: true},
		{name: "transcript without scan", terminal: agent, override: true, run: true, exit: 42},
		{name: "audit with scan", terminal: agent, scan: scan, audit: audit, blocks: true},
		{name: "audit without scan", terminal: agent, audit: audit, blocks: true},
		{name: "timeout with scan", terminal: timeout, scan: scan, blocks: true},
		{name: "uncontained output", scan: &outputScanError{err: errUncontainedOutput}, only: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome := postScanRunError(tc.terminal, postScanArtifactsOutcome(tc.scan, tc.audit))
			for _, cause := range []error{tc.terminal, tc.scan, tc.audit} {
				if cause != nil && !errors.Is(outcome, cause) {
					t.Errorf("outcome %v lost cause %v", outcome, cause)
				}
			}
			if tc.scan != nil {
				if got := scanOnlyRunError(outcome); got != tc.only {
					t.Errorf("scanOnlyRunError = %t, want %t", got, tc.only)
				}
			}
			if got := postScanBlocksAgentFailure(outcome); got != tc.blocks {
				t.Errorf("postScanBlocksAgentFailure = %t, want %t", got, tc.blocks)
			}
			got := postScriptGate(&harness.Harness{}, false, tc.override, outcome, dir)
			if got.run != tc.run || got.scanOnly != tc.scanOnly || got.agentExitCode != tc.exit || got.failure != nil {
				t.Errorf("gate = %+v, want run=%t scanOnly=%t exit=%d with no new failure", got, tc.run, tc.scanOnly, tc.exit)
			}
		})
	}
}

func TestPostScanQuietCombinedStatus(t *testing.T) {
	const name = "example-filename.txt"
	scan := &outputScanError{err: errors.New(name), files: 2}
	audit := errors.New("audit detail: " + name)
	timeout := errors.New("agent timed out after 1s")
	combined := postScanRunError(timeout, postScanArtifactsOutcome(scan, audit))
	quiet := failureStatusDetail(combined, config.ProgressVerbosityQuiet)
	if !strings.Contains(quiet, "agent timed out") {
		t.Errorf("%q does not contain %q", quiet, "agent timed out")
	}
	if !strings.Contains(quiet, "2 file(s) could not be scanned") {
		t.Errorf("%q does not contain %q", quiet, "2 file(s) could not be scanned")
	}
	if !strings.Contains(quiet, "audit log") {
		t.Errorf("%q does not contain %q", quiet, "audit log")
	}
	if strings.Contains(quiet, name) {
		t.Errorf("%q unexpectedly contains %q", quiet, name)
	}
	if !errors.Is(combined, scan) {
		t.Errorf("error = %v; want Is %v", combined, scan)
	}
	if !errors.Is(combined, audit) {
		t.Errorf("error = %v; want Is %v", combined, audit)
	}
	if !errors.Is(combined, timeout) {
		t.Errorf("error = %v; want Is %v", combined, timeout)
	}
}

func TestPostScanFinalRunError(t *testing.T) {
	const summary = "post-agent output scan failed: 2 file(s) could not be scanned"
	scan := &outputScanError{err: errors.New("private-fixture-filename.txt"), files: 2}
	audit := errors.New("private audit detail")
	timeout := runTerminalError(false, false, true, 0, "", 1, 7*time.Second, 10*time.Second)
	validation := runTerminalError(true, false, false, 0, "", 3, 0, 0)
	const timeoutMessage = "agent timed out after 7s without completing (timeout: 10s)"
	for _, tc := range []struct {
		name      string
		verbosity string
		terminal  error
		artifacts error
		want      string
	}{
		{name: "default timeout", terminal: timeout, artifacts: scan, want: timeoutMessage + "; " + summary},
		{name: "full timeout", verbosity: config.ProgressVerbosityFull, terminal: timeout, artifacts: scan, want: timeoutMessage + "; " + summary},
		{name: "tools validation", verbosity: config.ProgressVerbosityTools, terminal: validation, artifacts: scan, want: "validation failed after 3 iteration(s); " + summary},
		{name: "scan only", artifacts: scan, want: summary},
		{name: "scan and audit", artifacts: postScanArtifactsOutcome(scan, audit), want: summary + "; audit log collection or integrity check failed"},
		{name: "untyped scan", artifacts: scan.err, want: postAgentScanFailurePrefix},
		{name: "quiet", verbosity: config.ProgressVerbosityQuiet, terminal: timeout, artifacts: scan, want: quietRunErrorMessage},
		{name: "unknown verbosity", verbosity: "unknown", terminal: timeout, artifacts: scan, want: quietRunErrorMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := postScanRunError(tc.terminal, tc.artifacts)
			got := finalRunError(original, true, tc.verbosity)
			if got == nil || got.Error() != tc.want {
				t.Errorf("final error = %v, want %q", got, tc.want)
			}
			for _, cause := range []error{original, tc.terminal, scan, scan.err, audit} {
				if cause != nil && errors.Is(original, cause) && !errors.Is(got, cause) {
					t.Errorf("final error no longer wraps %v", cause)
				}
			}
		})
	}
	if got := finalRunError(validation, true, ""); got != validation {
		t.Errorf("final error without scan = %v, want unchanged %v", got, validation)
	}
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

func TestScanOutputContainsNonRegularEntries(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "fixture.txt")
	if err := os.WriteFile(target, []byte("fixture"), 0o600); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	link := filepath.Join(dir, "notes.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	err := scanOutputFilesWithOptions(dir, "trace", "quiet", ui.New(&bytes.Buffer{}), outputScanOptions{
		read: func(string, int64) ([]byte, error) {
			t.Fatal("the scanner must not read non-regular entries")
			return nil, nil
		},
	})
	var scan *outputScanError
	if !errors.As(err, &scan) {
		t.Fatalf("error = %v; want As %v", err, &scan)
	}
	if !scan.failedOn(link) {
		t.Error("scan did not record the quarantined symlink")
	}
	_, err = os.Lstat(link)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("error = %v; want Is %v", err, os.ErrNotExist)
	}
	contents, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := string(contents), "fixture"; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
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
			if err := os.WriteFile(path, []byte("a harmless fixture"), 0o600); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var log bytes.Buffer
			err := scanOutputFilesWithOptions(dir, "trace", config.ProgressVerbosityQuiet, ui.New(&log), outputScanOptions{
				write: os.WriteFile, document: security.SanitizeJSONDocument, lines: security.SanitizeJSONLines,
				read: func(string, int64) ([]byte, error) { return nil, os.ErrPermission }, quarantine: tc.quarantine,
			})
			var scan *outputScanError
			if !errors.As(err, &scan) {
				t.Fatalf("error = %v; want As %v", err, &scan)
			}
			if !scan.failedOn(path) {
				t.Error("scan did not record the failed path")
			}
			if got, want := scanPermitsFullArtifact(postScanArtifactsOutcome(err, nil)), tc.contained; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			if !strings.Contains(log.String(), "Could not read 1 output file(s)") {
				t.Errorf("%q does not contain %q", log.String(), "Could not read 1 output file(s)")
			}
			if strings.Contains(log.String(), "Output files clean") {
				t.Errorf("%q unexpectedly contains %q", log.String(), "Output files clean")
			}
			if strings.Contains(log.String(), "example.txt") {
				t.Errorf("%q unexpectedly contains %q", log.String(), "example.txt")
			}
			if tc.contained {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				reason, removed := security.OutputRemoval(data)
				if !removed {
					t.Error("quarantine did not remove the entry")
				}
				if got, want := reason, security.RemovalReasonUnwritable; got != want {
					t.Errorf("got %v, want %v", got, want)
				}
			} else {
				if !errors.Is(err, errUncontainedOutput) {
					t.Errorf("error = %v; want Is %v", err, errUncontainedOutput)
				}
			}
		})
	}
}

func TestRemovalAnnotationContract(t *testing.T) {
	var records [][]byte
	var wantRecords strings.Builder
	for _, tc := range []struct{ reason, want string }{
		{security.RemovalReasonInvalidJSON, "redaction would invalidate JSON"},
		{security.RemovalReasonCrossRecord, "a secret spanned multiple records"},
		{security.RemovalReasonUnwritable, "it could not be redacted"},
		{security.RemovalReasonSplitPrivateKey, "a private key spanned JSON fields"},
	} {
		marker, ok := security.OutputRemovalDocument(tc.reason)
		if !ok {
			t.Fatalf("no removal marker for %q", tc.reason)
		}
		var log bytes.Buffer
		alertOnOutputRemoval(ui.New(&log), marker)
		if want := "::error::Output file replaced with a fail-closed marker: " + tc.want + "\n"; log.String() != want {
			t.Errorf("file annotation = %q; want %q", log.String(), want)
		}
		records = append(records, marker, marker)
		fmt.Fprintf(&wantRecords, "::error::Output record replaced with a fail-closed marker: %s\n", tc.want)
	}
	var log bytes.Buffer
	printer := ui.New(&log)
	ordinary := []byte(`{"message":"ordinary synthetic content"}`)
	alertOnOutputRemoval(printer, ordinary)
	alertOnRecordRemoval(printer, bytes.Join(append(records, ordinary), []byte("\n")))
	if want := wantRecords.String(); log.String() != want {
		t.Errorf("record annotations = %q; want %q", log.String(), want)
	}
}

func TestScanOutputJSONReviewBody(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{"reported assignment", "Changed SCRIBE_SECRET_BACKEND=env", "Changed SCRIBE_SECRET_BACKEND=env"},
		{"redacted assignment", `Changed API_KEY=fixturevalue123 and kept "quoted text" with ${ENV_VAR}`, `Changed API_KEY=fixt... and kept "quoted text" with ${ENV_VAR}`},
		{"value inside escaped quotes", `Changed API_KEY="fixturevalue123" and kept ${ENV_VAR}`, `Changed API_KEY="fixt..." and kept ${ENV_VAR}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const name = "agent-result.json"
			type review struct {
				Body    string `json:"body"`
				Verdict string `json:"verdict"`
			}
			input, err := json.Marshal(review{Body: tc.input, Verdict: "approve"})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			writeTestFiles(t, dir, map[string]string{name: string(input)})
			if err := scanOutputFiles(dir, "trace", "", ui.New(io.Discard)); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			var got review
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("scanned agent result is not valid JSON: %v", err)
			}
			if want := (review{Body: tc.want, Verdict: "approve"}); got != want {
				t.Errorf("scanned review = %+v, want %+v", got, want)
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
			if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var calls []string
			probe := func(name string) func([]byte, *security.Pipeline) ([]byte, []security.Finding, error) {
				return func(data []byte, _ *security.Pipeline) ([]byte, []security.Finding, error) {
					calls = append(calls, name)
					if got, want := string(data), tc.content; got != want {
						t.Errorf("got %v, want %v", got, want)
					}
					return data, nil, nil
				}
			}
			if err := scanOutputFilesWithOptions(dir, "trace", "", ui.New(&bytes.Buffer{}), outputScanOptions{
				write: os.WriteFile, document: probe("document"), lines: probe("lines"),
			}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(calls, []string{tc.want}) {
				t.Errorf("got %v, want %v", calls, []string{tc.want})
			}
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
				if err := os.WriteFile(findingsDir, nil, 0o600); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			path := filepath.Join(dir, "example.json")
			if err := os.WriteFile(path, []byte(`{"status":"before"}`), 0o600); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			const sanitized = `{"status":"after"}`
			scan := scanOutputFilesWithOptions(dir, "trace", "", ui.New(&bytes.Buffer{}), outputScanOptions{
				write: os.WriteFile, lines: security.SanitizeJSONLines,
				document: func([]byte, *security.Pipeline) ([]byte, []security.Finding, error) {
					return []byte(sanitized), []security.Finding{{Name: "test-finding"}}, nil
				},
			})
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got, want := string(data), sanitized; got != want {
				t.Errorf("audit errors must not stop sanitization: got %v, want %v", got, want)
			}
			if state == "blocked" {
				var audit *postScanArtifactsError
				if !errors.As(scan, &audit) {
					t.Fatalf("error = %v; want As %v", scan, &audit)
				}
				if audit.chain == nil {
					t.Error("expected an error")
				}
				if scanPermitsFullArtifact(postScanArtifactsOutcome(scan, nil)) {
					t.Error("expected False: scanPermitsFullArtifact(postScanArtifactsOutcome(scan, nil))")
				}
				return
			}
			if err := scan; err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			chain, err := security.VerifyChain(findings)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !chain.Valid {
				t.Error("findings audit chain did not verify")
			}
			want := 1
			if state == "existing chain" {
				want = 3
			}
			if got, want := chain.Entries, want; got != want {
				t.Fatalf("got %v, want %v", got, want)
			}
			lines := readLines(t, findings)
			var last security.TracedFinding
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got, want := last.Phase, "host_output"; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			if got, want := last.Name, "test-finding"; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}
