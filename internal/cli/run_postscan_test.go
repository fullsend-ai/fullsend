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

	require.Error(t, err)
	assert.True(t, downloaded, "sandbox findings must be extracted even when the scan failed")
	assert.Contains(t, err.Error(), "post-agent output scan failed")
	assert.Contains(t, buf.String(), "Security findings extracted")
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

	require.Error(t, err)
	assert.Contains(t, err.Error(), name, "the run error keeps the path for telemetry")
	assert.Equal(t, "post-agent output scan failed: 1 file(s) could not be scanned",
		failureStatusDetail(err, config.ProgressVerbosityQuiet))
	assert.Contains(t, failureStatusDetail(err, ""), name, "full posts the error as before")
}

// TestCollectPostScanSecurityArtifactsAuditChainBranches pins the three branches
// behind the findings.jsonl guard: a valid chain is reported as verified, a
// tampered chain fails the run through chainErr, and a verification error is only
// a warning. The earlier tests use an empty run directory, so os.Stat fails and
// none of these branches runs — a regression that dropped chainErr would pass.
func TestCollectPostScanSecurityArtifactsAuditChainBranches(t *testing.T) {
	download := func(_, _, _ string) error { return errors.New("no sandbox findings") }

	t.Run("valid chain is verified", func(t *testing.T) {
		runDir := t.TempDir()
		writeAuditChain(t, runDir, false)

		var buf bytes.Buffer
		err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", nil, download)
		require.NoError(t, err)
		assert.Contains(t, buf.String(), "Audit log integrity verified (2 entries)")
	})

	t.Run("tampered chain fails the run", func(t *testing.T) {
		runDir := t.TempDir()
		writeAuditChain(t, runDir, true)

		var buf bytes.Buffer
		err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", nil, download)
		require.Error(t, err, "a tampered chain must reach the run error")
		assert.Contains(t, err.Error(), "audit log integrity check failed")
		assert.Contains(t, buf.String(), "Audit log integrity check FAILED")
	})

	t.Run("verification error is a warning only", func(t *testing.T) {
		runDir := t.TempDir()
		// A findings file that is a directory makes VerifyChain fail to open it,
		// which the collector reports as a warning rather than a run failure.
		require.NoError(t, os.MkdirAll(filepath.Join(runDir, "security", "findings.jsonl"), 0o755))

		var buf bytes.Buffer
		err := collectPostScanSecurityArtifacts(runDir, "sandbox", ui.New(&buf), "", nil, download)
		require.NoError(t, err, "a verification error must not fail the run")
		assert.Contains(t, buf.String(), "Audit log verification error")
	})
}

// writeAuditChain stages runDir/security/findings.jsonl. With tamper set, the
// last record's detail is changed after the chain is written, so VerifyChain
// reports a hash mismatch.
func writeAuditChain(t *testing.T, runDir string, tamper bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(runDir, "security"), 0o755))
	path := filepath.Join(runDir, "security", "findings.jsonl")
	for _, detail := range []string{"first", "second"} {
		require.NoError(t, security.AppendFinding(path, security.TracedFinding{
			TraceID: "trace-id",
			Phase:   "host_output",
			Finding: security.Finding{Scanner: "secret_redactor", Name: "test", Severity: "low", Detail: detail},
		}))
	}
	if !tamper {
		return
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	require.Len(t, lines, 2)
	var entry security.TracedFinding
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &entry))
	entry.Detail = "TAMPERED"
	newLine, err := json.Marshal(entry)
	require.NoError(t, err)
	lines[1] = string(newLine)
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}
