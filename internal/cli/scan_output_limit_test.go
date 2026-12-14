package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestReadBoundedOutput(t *testing.T) {
	r := strings.NewReader("data")
	if got, err := readBoundedOutput(r, 4); string(got) != "data" || err != nil {
		t.Fatalf("at limit: got %q, %v", got, err)
	}
	r.Reset("data too long")
	if got, err := readBoundedOutput(r, 4); got != nil || !errors.Is(err, artifacts.ErrOutputFileTooLarge) || r.Len() != len("data too long")-5 {
		t.Fatalf("over limit: got %q, %v, %d bytes left", got, err, r.Len())
	}
	if got, err := readBoundedOutput(iotest.ErrReader(os.ErrPermission), 4); got != nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read error: got %q, %v", got, err)
	}
}

func TestScanOutputFiles_Oversized(t *testing.T) {
	dir := t.TempDir()
	oversized := filepath.Join(dir, "a-large.json")
	// A sparse fixture exercises the production limit without a large buffer.
	if err := os.WriteFile(oversized, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(oversized, artifacts.MaxOutputFileBytes+1); err != nil {
		t.Fatal(err)
	}
	const original = `{"password":"example-opaque-value"}`
	sibling := filepath.Join(dir, "z-result.json")
	if err := os.WriteFile(sibling, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{}))
	var scan *outputScanError
	if !errors.Is(err, artifacts.ErrOutputFileTooLarge) || !errors.As(err, &scan) || scan.files != 1 || !scan.failedOn(oversized) || errors.Is(err, errUncontainedOversizedOutput) {
		t.Fatalf("expected one contained oversized file, got %v", err)
	}
	got, err := os.ReadFile(oversized)
	if err != nil {
		t.Fatal(err)
	}
	if reason, removed := security.OutputRemoval(got); !removed || reason != security.RemovalReasonUnwritable {
		t.Fatalf("quarantine: got %d bytes with removal reason %q", len(got), reason)
	}
	if got, err := os.ReadFile(sibling); err != nil || strings.Contains(string(got), "example-opaque-value") || !strings.Contains(string(got), "password") {
		t.Fatalf("sibling should be redacted: got %q, %v", got, err)
	}
	// A contained sibling still permits posting the redacted result.
	if decision := postScriptGate(&harness.Harness{RunnerEnv: map[string]string{"FULLSEND_OUTPUT_FILE": "z-result.json"}}, true, false, scan, dir); !decision.run {
		t.Fatalf("expected posting to remain eligible: %s", decision.message)
	}
}

func TestPostScriptOversizedQuarantine(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agent-result.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Inject an unavailable quarantine without relying on runner permissions.
	const rel = "missing/oversized.json"
	path := filepath.Join(dir, rel)
	failure := containOutputFailure(path, artifacts.ErrOutputFileTooLarge, func(string) error { return os.ErrPermission })
	scan := &outputScanError{err: failure, files: 1, failed: failedOutputPaths([]error{failure})}
	if !errors.Is(scan, errUncontainedOversizedOutput) {
		t.Fatalf("expected containment failure, got %v", scan)
	}
	if decision := postScriptGate(&harness.Harness{}, true, false, scan, dir); decision.run || !strings.Contains(decision.message, "oversized file") {
		t.Fatalf("expected oversize veto despite valid result: %+v", decision)
	}
}
