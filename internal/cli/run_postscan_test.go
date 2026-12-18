package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// TestCollectPostScanSecurityArtifactsRunsOnScanFailure pins that a failed host
// output scan still extracts the sandbox audit trail and still reports the scan
// failure.
func TestCollectPostScanSecurityArtifactsRunsOnScanFailure(t *testing.T) {
	runDir := t.TempDir()
	var downloaded bool
	download := func(_, _, _ string) error {
		downloaded = true
		return nil
	}

	var buf bytes.Buffer
	scanErr := errors.New("could not write sanitized output file")
	err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", scanErr, download)

	if !downloaded {
		t.Error("sandbox findings must be extracted even when the scan failed")
	}
	var outcome *postScanArtifactsError
	if !errors.As(err, &outcome) || !errors.Is(outcome.scan, scanErr) || outcome.chain != nil {
		t.Errorf("error = %v, want original scan failure and no chain failure", err)
	}
	if !strings.Contains(buf.String(), "Security findings extracted") {
		t.Errorf("%q does not contain %q", buf.String(), "Security findings extracted")
	}
}

// TestCollectPostScanSecurityArtifactsKeepsQuietStatusDetail pins that the wrap
// collectPostScanSecurityArtifacts adds around the scan error keeps the scan's
// fixed quiet wording reachable, so the completion comment can post a count of
// files instead of the agent-chosen names (ADR 0163).
func TestCollectPostScanSecurityArtifactsKeepsQuietStatusDetail(t *testing.T) {
	runDir := t.TempDir()
	download := func(_, _, _ string) error { return errors.New("no findings") }

	const name = "@org/team-secret.json"
	scanErr := &outputScanError{err: fmt.Errorf("could not read %s: denied", name), files: 1}
	var buf bytes.Buffer
	err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), config.ProgressVerbosityQuiet, scanErr, download)

	var gotScan *outputScanError
	if !errors.As(err, &gotScan) || gotScan != scanErr {
		t.Fatalf("error = %v, want original output scan failure", err)
	}
	if !strings.Contains(err.Error(), name) {
		t.Errorf("the run error keeps the path for telemetry: %q does not contain %q", err.Error(), name)
	}
	if got, want := failureStatusDetail(err, config.ProgressVerbosityQuiet), "post-agent output scan failed: 1 file(s) could not be scanned"; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if !strings.Contains(failureStatusDetail(err, ""), name) {
		t.Errorf("full posts the error as before: %q does not contain %q", failureStatusDetail(err, ""), name)
	}
}

// TestCollectPostScanSecurityArtifactsAuditChainBranches pins the three branches
// behind the findings.jsonl guard: a valid chain is reported as verified, a
// tampered chain and a verification error both fail the run through chainErr.
// It also covers the guard that rejects a non-regular findings file.
func TestCollectPostScanSecurityArtifactsAuditChainBranches(t *testing.T) {
	download := func(_, _, _ string) error { return errors.New("no sandbox findings") }

	t.Run("valid chain is verified", func(t *testing.T) {
		runDir := t.TempDir()
		writeAuditChain(t, runDir, false)

		var buf bytes.Buffer
		err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", nil, download)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(buf.String(), "Audit log integrity verified (2 entries)") {
			t.Errorf("%q does not contain %q", buf.String(), "Audit log integrity verified (2 entries)")
		}
	})

	t.Run("tampered chain fails the run", func(t *testing.T) {
		runDir := t.TempDir()
		writeAuditChain(t, runDir, true)

		var buf bytes.Buffer
		err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", nil, download)
		var outcome *postScanArtifactsError
		if !errors.As(err, &outcome) || outcome.chain == nil || outcome.scan != nil {
			t.Errorf("error = %v, want a chain failure and no scan failure", err)
		}
		if !strings.Contains(buf.String(), "Audit log integrity check FAILED") {
			t.Errorf("%q does not contain %q", buf.String(), "Audit log integrity check FAILED")
		}
	})

	t.Run("non-regular audit log fails closed", func(t *testing.T) {
		runDir := t.TempDir()
		// The collector refuses to open a non-regular findings file.
		if err := os.MkdirAll(filepath.Join(runDir, "security", "findings.jsonl"), 0o755); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var buf bytes.Buffer
		err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", nil, download)
		if err == nil {
			t.Fatal("expected an error")
		}
		if !strings.Contains(buf.String(), "Audit log verification error") {
			t.Errorf("%q does not contain %q", buf.String(), "Audit log verification error")
		}
	})

	t.Run("verification read error fails the run", func(t *testing.T) {
		runDir := t.TempDir()
		// A regular log with a line over VerifyChain's scanner limit passes
		// the file-type check but produces a verification read error.
		securityDir := filepath.Join(runDir, "security")
		if err := os.Mkdir(securityDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(securityDir, "findings.jsonl"), bytes.Repeat([]byte(" "), bufio.MaxScanTokenSize+1), 0o600); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", nil, download)
		var outcome *postScanArtifactsError
		if !errors.As(err, &outcome) || outcome.chain == nil || outcome.scan != nil {
			t.Fatalf("error = %v, want a verification error and no scan failure", err)
		}
		if !strings.Contains(buf.String(), "Audit log verification error") {
			t.Errorf("missing verification diagnostic in %q", buf.String())
		}
	})
}

// writeAuditChain stages runDir/security/findings.jsonl. With tamper set, the
// last record's detail is changed after the chain is written, so VerifyChain
// reports a hash mismatch.
func writeAuditChain(t *testing.T, runDir string, tamper bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(runDir, "security"), 0o755); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	path := filepath.Join(runDir, "security", "findings.jsonl")
	for _, detail := range []string{"first", "second"} {
		if err := security.AppendFinding(path, security.TracedFinding{
			TraceID: "trace-id",
			Phase:   "host_output",
			Finding: security.Finding{Scanner: "secret_redactor", Name: "test", Severity: "low", Detail: detail},
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if !tamper {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if got, want := len(lines), 2; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	var entry security.TracedFinding
	if err := json.Unmarshal([]byte(lines[1]), &entry); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	entry.Detail = "TAMPERED"
	newLine, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lines[1] = string(newLine)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCollectPostScanSecurityArtifactsFindingsDirFailure(t *testing.T) {
	runDir := t.TempDir()
	writeTestFiles(t, runDir, map[string]string{"security": "not a directory"})
	var buf bytes.Buffer
	scanErr := &outputScanError{err: os.ErrPermission, files: 1}
	outcome := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), config.ProgressVerbosityQuiet,
		scanErr, func(_, _, _ string) error {
			t.Fatal("must not download when the findings directory could not be created")
			return nil
		})
	var audit *postScanArtifactsError
	var mkdir *os.PathError
	if !errors.As(outcome, &audit) || !errors.As(audit.chain, &mkdir) || mkdir.Op != "mkdir" || !errors.Is(outcome, scanErr) {
		t.Fatalf("outcome = %v; want both scan and mkdir failures", outcome)
	}
	if scanPermitsFullArtifact(outcome) {
		t.Error("findings directory failure must prevent full snapshot staging")
	}
	if log := buf.String(); !strings.Contains(log, "Could not create the sandbox security findings directory") || strings.Contains(log, runDir) {
		t.Errorf("want a path-free directory failure warning; got %q", log)
	}
}
