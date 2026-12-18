package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// pemBegin and pemEnd are the private-key markers used by the fixtures. They are
// split at definition so a source scan does not read this as key material, and
// defined once so every fixture is testing the same marker shape.
var (
	pemBegin = "-----BEGIN RSA" + " PRIVATE KEY-----"
	pemEnd   = "-----END RSA" + " PRIVATE KEY-----"
)

// scanOutputFilesWithDefaults is the options call most tests
// want: real structural sanitizers and an injected writer. It keeps the
// injection seam a parameter rather than a mutable package global.
func scanOutputFilesWithDefaults(outputDir, traceID, progressVerbosity string, printer *ui.Printer, writeFile func(string, []byte, os.FileMode) error) error {
	return scanOutputFilesWithOptions(outputDir, traceID, progressVerbosity, printer, outputScanOptions{
		write: writeFile, document: security.SanitizeJSONDocument, lines: security.SanitizeJSONLines,
	})
}

// TestScanOutputFiles_SkipsTelemetryArtifacts pins that the host-side output
// redaction scan does NOT rewrite the telemetry JSONL file. It is still held
// open for append during the scan, so an in-place rewrite would truncate it
// under the open handle; and any Level 3 conversation content it carries was
// already redacted at assembly (contentCollector) before reaching a
// span, so the file needs no post-hoc sweep. A normal output file must still
// be sanitized.
func TestScanOutputFiles_SkipsTelemetryArtifacts(t *testing.T) {
	dir := t.TempDir()
	const secret = "Token: ghp_FAKEtesttoken000000000000000000000000\n"

	telem := filepath.Join(dir, telemetry.TelemetryFile)
	normal := filepath.Join(dir, "output.txt")
	// A sandbox agent could write a file that merely shares the telemetry name
	// under its iteration output; that must still be sanitized (it is not the
	// recorder's own artifact).
	nested := filepath.Join(dir, "iteration-1", "output", telemetry.TelemetryFile)
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, p := range []string{telem, normal, nested} {
		if err := os.WriteFile(p, []byte(secret), 0o644); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(telem)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := string(got), secret; got != want {
		t.Errorf("the recorder's own run-telemetry.jsonl must be left untouched: got %v, want %v", got, want)
	}

	got, err = os.ReadFile(normal)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), "ghp_FAKEtest") {
		t.Errorf("non-telemetry output must still be sanitized: %q unexpectedly contains %q", string(got), "ghp_FAKEtest")
	}

	got, err = os.ReadFile(nested)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), "ghp_FAKEtest") {
		t.Errorf("an agent file sharing the telemetry name must still be sanitized: %q unexpectedly contains %q", string(got), "ghp_FAKEtest")
	}
}

// The staged skill trees and personas.json are runner input written before
// the agent runs; the output sweep must not rewrite them (#6158). An agent
// file that only shares a name, below the run dir, is still swept.
func TestScanOutputFiles_SkipsStagedSkillsAndPersonaManifest(t *testing.T) {
	dir := t.TempDir()
	secret := "Token: ghp_FAKEtesttoken" + strings.Repeat("0", 24) + "\n"

	staged := filepath.Join(dir, "skills", "0", "pr-review", "sub-agents", "security.md")
	manifest := filepath.Join(dir, personasFileName)
	nestedManifest := filepath.Join(dir, "iteration-1", "output", personasFileName)
	nestedSkills := filepath.Join(dir, "iteration-1", "output", "skills", "x.md")
	for _, p := range []string{staged, manifest, nestedManifest, nestedSkills} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := os.WriteFile(p, []byte(secret), 0o644); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, p := range []string{staged, manifest} {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, want := string(got), secret; got != want {
			t.Errorf("%v: got %v, want %v", p, got, want)
		}
	}
	for _, p := range []string{nestedManifest, nestedSkills} {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, want := string(got), secret; got == want {
			t.Errorf("%v: got %v, must differ from %v", p, got, want)
		}
	}
}

// TestScanOutputFiles_PreservesJSONStructuralValidity pins that if an output
// file was valid JSON before sanitization, scanOutputFiles structurally sanitizes
// string leaves so that the file on disk remains structurally valid JSON and
// secrets are completely redacted (fail-closed, #5705).
func TestScanOutputFiles_PreservesJSONStructuralValidity(t *testing.T) {
	t.Run("agent-result", func(t *testing.T) {
		_, got := scanJSONFixture(t, `{"action":"comment","body":"Token: ghp_FAKEtesttoken000000000000000000000000\n"}`)
		if bytes.Contains(got, []byte("ghp_FAKEtest")) {
			t.Error("fixture value was not redacted")
		}
	})
	t.Run("escaped", func(t *testing.T) {
		_, got := scanJSONFixture(t, `{"findings":[{"password":"secret_password_1234\"rest"}]}`)
		if bytes.Contains(got, []byte("secret_password_1234")) {
			t.Error("fixture value was not redacted")
		}
		var escapedResult struct {
			Findings []struct {
				Password string `json:"password"`
			} `json:"findings"`
		}
		if err := json.Unmarshal(got, &escapedResult); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, want := len(escapedResult.Findings), 1; got != want {
			t.Fatalf("got %v, want %v", got, want)
		}
		if strings.Contains(escapedResult.Findings[0].Password, "secret_password_1234") {
			t.Errorf("embedded secret must be redacted: %q unexpectedly contains %q", escapedResult.Findings[0].Password, "secret_password_1234")
		}
		if got, want := escapedResult.Findings[0].Password, "secr..."; got != want {
			t.Errorf("the value is wholly masked without changing surrounding JSON: got %v, want %v", got, want)
		}
	})
	t.Run("split", func(t *testing.T) {
		_, got := scanJSONFixture(t, `{"auth":"Authorization: Bearer abc\ndefghijkl1234"}`)
		if bytes.Contains(got, []byte("abcdefghijkl1234")) {
			t.Error("fixture value was not redacted")
		}
		var split struct {
			Auth string `json:"auth"`
		}
		if err := json.Unmarshal(got, &split); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(split.Auth, "abc\ndefghijkl1234") {
			t.Errorf("decoded credential must be redacted: %q unexpectedly contains %q", split.Auth, "abc\ndefghijkl1234")
		}
	})
	t.Run("key_and_numbers", func(t *testing.T) {
		_, got := scanJSONFixture(t, `{"ghp_FAKEtesttoken000000000000000000000000": 1, "count": 12345678901234567891, "ratio": 1.0, "html": "<tag>&val</tag>"}`)
		if bytes.Contains(got, []byte("ghp_FAKEtest")) {
			t.Error("fixture value was not redacted")
		}
		if !strings.Contains(string(got), "12345678901234567891") {
			t.Errorf("large integer precision must be preserved: %q does not contain %q", string(got), "12345678901234567891")
		}
		if !strings.Contains(string(got), "1.0") {
			t.Errorf("float formatting must be preserved: %q does not contain %q", string(got), "1.0")
		}
		if !strings.Contains(string(got), "<tag>&val</tag>") {
			t.Errorf("HTML characters must not be escaped: %q does not contain %q", string(got), "<tag>&val</tag>")
		}
		var keySanitized map[string]json.RawMessage
		if err := json.Unmarshal(got, &keySanitized); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for key := range keySanitized {
			if strings.Contains(key, "ghp_FAKEtest") {
				t.Errorf("secret must be redacted from JSON object keys: %q unexpectedly contains %q", key, "ghp_FAKEtest")
			}
		}
	})
	t.Run("slice_and_collision", func(t *testing.T) {
		_, got := scanJSONFixture(t, `{"tokens":["ghp_FAKEtesttoken000000000000000000000001"],"ghp_FAKEtesttoken000000000000000000000002":1,"ghp_FAKEtesttoken000000000000000000000003":2}`)
		if bytes.Contains(got, []byte("ghp_FAKEtest")) {
			t.Error("fixture value was not redacted")
		}
		var collisionResult struct {
			Tokens []string `json:"tokens"`
		}
		var collisionDocument map[string]json.RawMessage
		if err := json.Unmarshal(got, &collisionDocument); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := json.Unmarshal(got, &collisionResult); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, want := len(collisionResult.Tokens), 1; got != want {
			t.Errorf("got %v, want %v", got, want)
		}
		if strings.Contains(collisionResult.Tokens[0], "ghp_FAKEtest") {
			t.Errorf("array token must be redacted and retained: %q unexpectedly contains %q", collisionResult.Tokens[0], "ghp_FAKEtest")
		}

		var preservedValues []int
		var sanitizedKeys []string
		for key, rawValue := range collisionDocument {
			if key == "tokens" {
				continue
			}
			sanitizedKeys = append(sanitizedKeys, key)
			var value int
			if err := json.Unmarshal(rawValue, &value); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			preservedValues = append(preservedValues, value)
		}
		if slices.Sort(preservedValues); !slices.Equal(preservedValues, []int{1, 2}) {
			t.Errorf("both colliding-key values must survive under distinct sanitized keys: got %v, want %v", preservedValues, []int{1, 2})
		}
		if got, want := len(sanitizedKeys), 2; got != want {
			t.Errorf("both colliding keys must be retained: got %v, want %v", got, want)
		}
		sort.Strings(sanitizedKeys)
		if got, want := sanitizedKeys[1], sanitizedKeys[0]; got == want {
			t.Errorf("colliding keys must be made distinct: got %v, must differ from %v", got, want)
		}
	})
	t.Run("scribe_secret_backend", func(t *testing.T) {
		path, got := scanJSONFixture(t, `{"body":"Changed SCRIBE_SECRET_BACKEND=environment_backend"}`)
		var scribeResult map[string]string
		if err := json.Unmarshal(got, &scribeResult); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(scribeResult["body"], "SCRIBE_SECRET_BACKEND=environment_backend") {
			t.Errorf("incident-shaped assignment should be redacted: %q unexpectedly contains %q", scribeResult["body"], "SCRIBE_SECRET_BACKEND=environment_backend")
		}
		if !strings.Contains(scribeResult["body"], "SCRIBE_SECRET_BACKEND=") {
			t.Errorf("assignment context should remain visible: %q does not contain %q", scribeResult["body"], "SCRIBE_SECRET_BACKEND=")
		}
		t.Run("jq", func(t *testing.T) {
			if testing.Short() {
				t.Skip("optional incident parser check")
			}
			if _, err := exec.LookPath("jq"); err != nil {
				t.Skip("jq not installed")
			}
			if out, err := exec.Command("jq", ".", path).CombinedOutput(); err != nil {
				t.Fatalf("jq could not parse output: %v: %s", err, out)
			}
		})
	})
	t.Run("private_key_markers", func(t *testing.T) {
		_, got := scanJSONFixture(t, `["see -----BEGIN RSA`+` PRIVATE KEY----- marker", {"note": "and -----END RSA`+` PRIVATE KEY----- marker"}]`)
		if strings.Contains(string(got), "PRIVATE KEY-----") {
			t.Errorf("both marker members must be masked: %q unexpectedly contains %q", string(got), "PRIVATE KEY-----")
		}
		assertSplitPrivateKeyRemoval(t, got)
	})
	t.Run("private_key_and_password", func(t *testing.T) {
		_, got := scanJSONFixture(t, `["see -----BEGIN RSA`+` PRIVATE KEY----- marker", {"note": "and -----END RSA`+` PRIVATE KEY----- marker", "password": "a-long-sensitive-value"}]`)
		if strings.Contains(string(got), "PRIVATE KEY-----") {
			t.Errorf("masking a password member must not hide the private-key markers: %q unexpectedly contains %q", string(got), "PRIVATE KEY-----")
		}
		assertSplitPrivateKeyRemoval(t, got)
	})
	t.Run("split_pem_lines", func(t *testing.T) {
		_, got := scanJSONFixture(t, `["-----BEGIN RSA`+` PRIVATE KEY-----","MIIEpAIBAAKCAQEA0000000000000000","-----END RSA`+` PRIVATE KEY-----"]`)
		if strings.Contains(string(got), "PRIVATE KEY-----") {
			t.Errorf("split PEM-like material must be masked: %q unexpectedly contains %q", string(got), "PRIVATE KEY-----")
		}
		if strings.Contains(string(got), "MIIEpAIBAAKCAQEA") {
			t.Errorf("base64 key material between the markers must be masked: %q unexpectedly contains %q", string(got), "MIIEpAIBAAKCAQEA")
		}
		assertSplitPrivateKeyRemoval(t, got)
	})
}

func scanJSONFixture(t *testing.T, input string) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.json")
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(got) {
		t.Fatalf("invalid JSON after scan: %s", got)
	}
	return path, got
}

// TestScanOutputFiles_DuplicateJSONKeys verifies that JSON files containing
// duplicate keys (which Go's map[string]any decoding drops) still have secrets
// redacted via the fail-closed fallback scan (#5705).
func TestScanOutputFiles_DuplicateJSONKeys(t *testing.T) {
	dir := t.TempDir()
	dupFile := filepath.Join(dir, "duplicate_keys.json")
	secret := "ghp_FAKEtesttoken000000000000000000000000"
	content := fmt.Sprintf(`{"a":"x %s","a":"second"}`, secret)
	if err := os.WriteFile(dupFile, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	dupWithLargeNumFile := filepath.Join(dir, "duplicate_with_large_num.json")
	contentWithLargeNum := fmt.Sprintf(`{"large":1e1000,"a":"x %s","a":"second"}`, secret)
	if err := os.WriteFile(dupWithLargeNumFile, []byte(contentWithLargeNum), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var buf bytes.Buffer
	printer := ui.New(&buf)
	if err := scanOutputFiles(dir, "trace-id", "", printer); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(dupFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), secret) {
		t.Errorf("%q unexpectedly contains %q", string(got), secret)
	}
	if !strings.Contains(string(got), "second") {
		t.Errorf("%q does not contain %q", string(got), "second")
	}

	gotLarge, err := os.ReadFile(dupWithLargeNumFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(gotLarge), secret) {
		t.Errorf("%q unexpectedly contains %q", string(gotLarge), secret)
	}
	if !strings.Contains(string(gotLarge), "second") {
		t.Errorf("%q does not contain %q", string(gotLarge), "second")
	}
}

// TestScanOutputFiles_SingleRecordJSONL_PreservesLineCount verifies that
// single-record .jsonl files are processed through the line-preserving text scan
// rather than being reformatted into multi-line JSON (#5705).
func TestScanOutputFiles_SingleRecordJSONL_PreservesLineCount(t *testing.T) {
	dir := t.TempDir()
	jsonlFile := filepath.Join(dir, "events.jsonl")
	secret := "ghp_FAKEtesttoken000000000000000000000000"
	content := fmt.Sprintf(`{"action":"comment","body":"%s"}`+"\n", secret)
	if err := os.WriteFile(jsonlFile, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var buf bytes.Buffer
	printer := ui.New(&buf)
	if err := scanOutputFiles(dir, "trace-id", "", printer); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(jsonlFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), secret) {
		t.Errorf("%q unexpectedly contains %q", string(got), secret)
	}
	if got, want := strings.Count(string(got), "\n"), 1; got != want {
		t.Errorf("single-record jsonl must remain exactly 1 line: got %v, want %v", got, want)
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if got, want := len(lines), 1; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func assertSplitPrivateKeyRemoval(t *testing.T, doc []byte) {
	t.Helper()
	reason, removed := security.OutputRemoval(doc)
	if !(removed) {
		t.Fatal("expected True: removed")
	}
	if got, want := reason, security.RemovalReasonSplitPrivateKey; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestScanOutputFiles_JSONLCrossValuePrivateKeyRemainsValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	content := ` ["-----BEGIN RSA` + ` PRIVATE KEY-----","MIIEpAIBAAKCAQEA0000000000000000","-----END RSA` + ` PRIVATE KEY-----"]` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := strings.Count(string(got), "\n"), 1; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	line := strings.TrimSpace(string(got))
	if !(json.Valid([]byte(line))) {
		t.Errorf("each JSONL record must remain valid JSON: %s: expected True: json.Valid([]byte(line))", line)
	}
	if strings.Contains(line, "PRIVATE KEY-----") {
		t.Errorf("the members carrying the markers must be masked: %q unexpectedly contains %q", line, "PRIVATE KEY-----")
	}
	if strings.Contains(line, "MIIEpAIBAAKCAQEA") {
		t.Errorf("base64 key material between the markers must be masked: %q unexpectedly contains %q", line, "MIIEpAIBAAKCAQEA")
	}
	assertSplitPrivateKeyRemoval(t, []byte(line))
}

func TestScanOutputFiles_JSONLRawMultilinePEMRemainsValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "raw_pem.jsonl")
	begin := pemBegin
	end := pemEnd
	content := fmt.Sprintf("%s\nMIIEpAIBAAKCAQEA0123456789abcdefghijklmnop\n%s\n", begin, end)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if got, want := len(lines), 3; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, line := range lines {
		if !(json.Valid([]byte(line))) {
			t.Errorf("each line must be valid JSON: %s: expected True: json.Valid([]byte(line))", line)
		}
		if !strings.Contains(line, "output removed") {
			t.Errorf("%q does not contain %q", line, "output removed")
		}
		if strings.Contains(line, "MIIEpAIBAAKCAQEA") {
			t.Errorf("%q unexpectedly contains %q", line, "MIIEpAIBAAKCAQEA")
		}
	}
}

// registerScanTestSecret runs the current top-level test in a subprocess. Only
// the child registers the fixture and continues, so no sibling test sees it.
func registerScanTestSecret(t *testing.T, value string) bool {
	t.Helper()
	const childEnv = "FULLSEND_TEST_SCAN_RUNTIME_SECRET_CHILD"
	if os.Getenv(childEnv) == t.Name() {
		if !security.RegisterRuntimeSecret(value) {
			t.Fatal("could not register runtime secret fixture")
		}
		return true
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run", "^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), childEnv+"="+t.Name())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated runtime secret test: %v\n%s", err, out)
	}
	return false
}

// TestScanOutputFiles_EmitsAnnotationWhenOutputIsRemoved pins that a whole-file
// fail-closed replacement is announced as a workflow command. A review lost to
// redaction must not pass silently: the run still exits 0, so the line is the
// only signal an operator gets (#5705). Forgejo Actions runners also set
// GITHUB_ACTIONS=true, so the same ::error:: line is written there, which is why
// the check is the variable and not the forge. GitHub Actions renders that line
// as an error annotation; Forgejo has no annotation view, so its runner prints
// the line in the step log and the exit status stays 0.
func TestScanOutputFiles_EmitsAnnotationWhenOutputIsRemoved(t *testing.T) {
	const secret = `"v1","k2"`
	if !registerScanTestSecret(t, secret) {
		return
	}

	for name, tc := range map[string]struct {
		annotation bool
		want       string
	}{
		"github actions": {
			annotation: true,
			want:       "::error::Output file replaced with a fail-closed marker: redaction would invalidate JSON",
		},
		"local run": {},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "agent-result.json")
			// The secret spans the closing quote, comma and next key, so it
			// cannot be redacted in place without breaking the document.
			if err := os.WriteFile(path, []byte(`{"k1":"v1","k2":"v2"}`), 0o644); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var output bytes.Buffer
			if err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: &tc.annotation}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !(json.Valid(got)) {
				t.Errorf("a replaced file must still be valid JSON: %s: expected True: json.Valid(got)", got)
			}
			if strings.Contains(string(got), secret) {
				t.Errorf("%q unexpectedly contains %q", string(got), secret)
			}
			if tc.want == "" {
				if strings.Contains(output.String(), "::error::") {
					t.Errorf("%q unexpectedly contains %q", output.String(), "::error::")
				}
				return
			}
			if !strings.Contains(output.String(), tc.want) {
				t.Errorf("%q does not contain %q", output.String(), tc.want)
			}
		})
	}
}

// TestScanOutputFiles_EmitsAnnotationForBOMPrefixedRemoval pins that the UTF-8
// BOM a replaced file keeps does not hide the loss. The mark is framing, not
// content, so a BOM-prefixed document that was replaced whole is still announced;
// before this the marker read as ordinary content and the run stayed silent
// (#5705).
func TestScanOutputFiles_EmitsAnnotationForBOMPrefixedRemoval(t *testing.T) {
	const secret = `"v1","k2"`
	if !registerScanTestSecret(t, secret) {
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "agent-result.json")
	content := append([]byte("\ufeff"), []byte(`{"k1":"v1","k2":"v2"}`)...)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var output bytes.Buffer
	if err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: new(true)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !(bytes.HasPrefix(got, []byte("\ufeff"))) {
		t.Errorf("the encoding mark must survive: %q: expected True: bytes.HasPrefix(got, []byte(\"\\ufeff\"))", got)
	}
	if !(json.Valid(bytes.TrimPrefix(got, []byte("\ufeff")))) {
		t.Errorf("a replaced file must still be valid JSON: %s: expected True: json.Valid(bytes.TrimPrefix(got, []byte(\"\\ufeff\")))", got)
	}
	if strings.Contains(string(got), secret) {
		t.Errorf("%q unexpectedly contains %q", string(got), secret)
	}
	if !strings.Contains(output.String(), "::error::Output file replaced with a fail-closed marker") {
		t.Errorf("%q does not contain %q", output.String(), "::error::Output file replaced with a fail-closed marker")
	}
}

func TestScanOutputFiles_QuietJSONFallbackDoesNotPrintPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-chosen-secret-name.json")
	content := `{"token":"ghp_FAKEtesttoken000000000000000000000000","token":"second"}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var output bytes.Buffer
	if err := scanOutputFiles(dir, "trace-id", "quiet", ui.New(&output)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(output.String(), "agent-chosen-secret-name.json") {
		t.Errorf("%q unexpectedly contains %q", output.String(), "agent-chosen-secret-name.json")
	}
}

func TestScanOutputFiles_ReturnsErrorWhenSanitizedWriteFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(path, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err := scanOutputFilesWithDefaults(dir, "trace-id", "", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return os.ErrPermission
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "could not write sanitized secret.txt") {
		t.Errorf("%q does not contain %q", err.Error(), "could not write sanitized secret.txt")
	}
}

// TestScanOutputFiles_ReportsFailedQuarantine pins that a quarantine that cannot
// replace or remove the file is reported: the unredacted bytes are still on disk
// and the run's failure must say so, instead of looking like a plain write error
// (#5705).
func TestScanOutputFiles_ReportsFailedQuarantine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(path, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o444); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&bytes.Buffer{}), outputScanOptions{
		write:      func(string, []byte, os.FileMode) error { return os.ErrPermission },
		quarantine: func(string) error { return errors.New("unredacted output file could not be replaced or removed") },
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "could not write sanitized secret.txt") {
		t.Errorf("%q does not contain %q", err.Error(), "could not write sanitized secret.txt")
	}
	if !strings.Contains(err.Error(), "unredacted output file could not be replaced or removed") {
		t.Errorf("a failed quarantine must reach the joined error: %q does not contain %q", err.Error(), "unredacted output file could not be replaced or removed")
	}

	var scanErr *outputScanError
	if !errors.As(err, &scanErr) {
		t.Fatalf("error = %v; want As %v", err, &scanErr)
	}
	if !(scanErr.failedOn(path)) {
		t.Error("the file whose write and quarantine both failed must be recorded, so the gate cannot post its unredacted bytes: expected True: scanErr.failedOn(path)")
	}
	if scanErr.failedOn(filepath.Join(dir, "other.json")) {
		t.Error("a file the scan handled is not recorded: expected False: scanErr.failedOn(filepath.Join(dir, \"other.json\"))")
	}
}

// TestScanOutputFiles_SanitizerErrorContainsFileAndContinues pins that a
// sanitizer error is contained the way a write failure is: the file it could not
// sanitize is replaced with the marker, the walk continues to the remaining
// files, and the run still fails closed. The sanitizers only fail on a decoder
// limit, so the failure is injected.
func TestScanOutputFiles_SanitizerErrorContainsFileAndContinues(t *testing.T) {
	failingSanitizer := func([]byte, *security.Pipeline) ([]byte, []security.Finding, error) {
		return nil, nil, errors.New("decoder limit")
	}

	dir := t.TempDir()
	failing := filepath.Join(dir, "a-result.json")
	if err := os.WriteFile(failing, []byte(`{"body":"ghp_FAKEtesttoken000000000000000000000000"}`), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	later := filepath.Join(dir, "b-notes.txt")
	if err := os.WriteFile(later, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&bytes.Buffer{}), outputScanOptions{
		write: os.WriteFile, document: failingSanitizer, lines: security.SanitizeJSONLines,
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "could not sanitize a-result.json") {
		t.Errorf("%q does not contain %q", err.Error(), "could not sanitize a-result.json")
	}

	got, readErr := os.ReadFile(failing)
	if err := readErr; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	reason, removed := security.OutputRemoval(got)
	if !(removed) {
		t.Error("an unsanitizable file must be contained: expected True: removed")
	}
	if got, want := reason, security.RemovalReasonUnwritable; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if strings.Contains(string(got), "ghp_FAKEtesttoken") {
		t.Errorf("%q unexpectedly contains %q", string(got), "ghp_FAKEtesttoken")
	}

	got, readErr = os.ReadFile(later)
	if err := readErr; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), "ghp_FAKEtesttoken") {
		t.Errorf("the walk must continue past a sanitizer error and redact the remaining files: %q unexpectedly contains %q", string(got), "ghp_FAKEtesttoken")
	}
}

// TestScanOutputFiles_EmitsAnnotationForJSONLRecordRemoval pins that a replaced
// JSONL record is announced too. The file keeps its record framing, so it is
// never a whole-file marker, and without the annotation a lost record would only
// show up as one scan line (#5705).
func TestScanOutputFiles_EmitsAnnotationForJSONLRecordRemoval(t *testing.T) {
	begin := pemBegin
	end := pemEnd
	content := "{\"event\":\"start\",\"text\":\"" + begin + "\"}\n" +
		"{\"event\":\"body\",\"text\":\"MIIEpAIBAAKCAQEA0123456789abcdef\"}\n" +
		"{\"event\":\"end\",\"text\":\"" + end + "\"}\n"

	for name, tc := range map[string]struct {
		annotation bool
		want       string
	}{
		"github actions": {
			annotation: true,
			want:       "::error::Output record replaced with a fail-closed marker: a secret spanned multiple records",
		},
		"local run": {},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "transcript.jsonl")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var output bytes.Buffer
			if err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: &tc.annotation}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Contains(string(got), "MIIEpAIBAAKCAQEA") {
				t.Errorf("%q unexpectedly contains %q", string(got), "MIIEpAIBAAKCAQEA")
			}
			if tc.want == "" {
				if strings.Contains(output.String(), "::error::") {
					t.Errorf("%q unexpectedly contains %q", output.String(), "::error::")
				}
				return
			}
			if !strings.Contains(output.String(), tc.want) {
				t.Errorf("%q does not contain %q", output.String(), tc.want)
			}
		})
	}
}

// TestScanOutputFiles_HandlesJSONLAndNDJSON drives the record-scanning route over
// both extensions: .ndjson is accepted alongside .jsonl, but every other JSONL
// fixture names a .jsonl file. A multi-record .ndjson file that fell to the plain
// text scan could still have its record syntax broken by an in-place redaction,
// which is the corruption class #5705 set out to eliminate.
func TestScanOutputFiles_HandlesJSONLAndNDJSON(t *testing.T) {
	content := "{\"event\":\"start\",\"text\":\"" + pemBegin + "\"}\n" +
		"{\"event\":\"body\",\"text\":\"MIIEpAIBAAKCAQEA0123456789abcdef\"}\n" +
		"{\"event\":\"end\",\"text\":\"" + pemEnd + "\"}\n"

	for _, ext := range []string{".jsonl", ".ndjson", ".json"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "transcript"+ext)
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Contains(string(got), "MIIEpAIBAAKCAQEA") {
				t.Errorf("the body must not survive in %s: %q unexpectedly contains %q", ext, string(got), "MIIEpAIBAAKCAQEA")
			}
			lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
			if got, want := len(lines), 3; got != want {
				t.Fatalf("record count must not change in %s: got %v, want %v", ext, got, want)
			}
			for _, line := range lines {
				if !(json.Valid([]byte(line))) {
					t.Errorf("each record must stay valid JSON in %s: %s: expected True: json.Valid([]byte(line))", ext, line)
				}
			}
		})
	}
}

// TestScanOutputFiles_WritesWhenBytesModifiedEvenWithZeroFindings pins that
// any byte change produced by the structural sanitizer is written to disk,
// even if findings slice is empty, preventing silent data drops (#5705).
func TestScanOutputFiles_WritesWhenBytesModifiedEvenWithZeroFindings(t *testing.T) {
	dir := t.TempDir()
	docPath := filepath.Join(dir, "doc.json")
	if err := os.WriteFile(docPath, []byte(`{"a": 1}`), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stubDoc := func(in []byte, p *security.Pipeline) ([]byte, []security.Finding, error) {
		return []byte(`{"a": 2}`), nil, nil
	}
	if err := scanOutputFilesWithOptions(dir, "trace", "", ui.New(&bytes.Buffer{}), outputScanOptions{
		write: os.WriteFile, document: stubDoc, lines: security.SanitizeJSONLines,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := string(got), `{"a": 2}`; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestScanOutputFiles_NoAnnotationForPreexistingMarkerLine pins that a clean
// JSONL file that already holds a marker-equal line raises no error annotation:
// this pass removed nothing, so an operator should not be told a record was lost.
// Such a line is a re-scanned artifact, a fixture, or a line the agent wrote on
// purpose (#5705).
func TestScanOutputFiles_NoAnnotationForPreexistingMarkerLine(t *testing.T) {
	marker, ok := security.OutputRemovalDocument(security.RemovalReasonCrossRecord)
	if !(ok) {
		t.Fatal("expected True: ok")
	}
	content := string(marker) + "\n" +
		`{"event":"done"}` + "\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var output bytes.Buffer
	if err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: new(true)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if strings.Contains(output.String(), "::error::") {
		t.Errorf("a clean stream must not raise an annotation: %q unexpectedly contains %q", output.String(), "::error::")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := string(got), content; got != want {
		t.Errorf("a clean stream must be written back unchanged: got %v, want %v", got, want)
	}
}

// TestScanOutputFiles_QuietWriteFailureKeepsPathAndCause pins that a quiet run
// still reports what failed in the error it returns: the file and the wrapped
// write error reach telemetry and the root span, and only the printed line is
// trimmed (failureLine, quietRunError) under ADR 0163.
func TestScanOutputFiles_QuietWriteFailureKeepsPathAndCause(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.json")
	if err := os.WriteFile(path, []byte(`{"token":"ghp_FAKEtesttoken000000000000000000000000"}`), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	writeErr := errors.New("no space left on device")
	err := scanOutputFilesWithDefaults(dir, "trace-id", "quiet", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return writeErr
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "could not write sanitized secret.json") {
		t.Errorf("the run error keeps the path at quiet, so telemetry can name it: %q does not contain %q", err.Error(), "could not write sanitized secret.json")
	}
	if !errors.Is(err, writeErr) {
		t.Errorf("the run error keeps the wrapped cause at quiet: error = %v; want Is %v", err, writeErr)
	}
}

// TestScanOutputFiles_ContinuesRedactingAfterWriteFailure pins that one
// unwritable file does not stop the walk: every other file is still redacted,
// and the run fails closed with the collected error afterwards.
func TestScanOutputFiles_ContinuesRedactingAfterWriteFailure(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "a-secret.txt")
	second := filepath.Join(dir, "b-secret.txt")
	const secret = "ghp_FAKEtesttoken000000000000000000000000"
	if err := os.WriteFile(first, []byte("Token: "+secret), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := os.WriteFile(second, []byte("Token: "+secret), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err := scanOutputFilesWithDefaults(dir, "trace-id", "", ui.New(&bytes.Buffer{}), func(path string, data []byte, mode os.FileMode) error {
		if path == first {
			return os.ErrPermission
		}
		return os.WriteFile(path, data, mode)
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "could not write sanitized a-secret.txt") {
		t.Errorf("%q does not contain %q", err.Error(), "could not write sanitized a-secret.txt")
	}

	got, readErr := os.ReadFile(second)
	if err := readErr; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), secret) {
		t.Errorf("files after a write failure must still be redacted: %q unexpectedly contains %q", string(got), secret)
	}
}

func TestScanOutputFiles_BackstopDoesNotRemaskExistingMask(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-result.json")
	content := "{\n  \"body\": \"Guard against null values with token_usage = metrics.get(\\\"token_usage\\\") or {}\"\n}"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var output bytes.Buffer
	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&output)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(first), "metr...") {
		t.Errorf("the first redaction should retain its informative prefix: %q does not contain %q", string(first), "metr...")
	}
	if strings.Contains(output.String(), "(backstop)") {
		t.Errorf("the structural mask should not be redacted again: %q unexpectedly contains %q", output.String(), "(backstop)")
	}

	if got, want := strings.Count(output.String(), "Sanitized [env_assignment]"), 1; got != want {
		t.Errorf("one secret should create one finding: got %v, want %v", got, want)
	}

	// Rescanning the already-sanitized document must be idempotent.
	var secondOutput bytes.Buffer
	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&secondOutput)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(second, first) {
		t.Errorf("got %v, want %v", second, first)
	}
}

// TestScanOutputFiles_CleanJSON verifies that clean JSON files with no findings
// remain completely untouched byte-for-byte.
func TestScanOutputFiles_CleanJSON(t *testing.T) {
	dir := t.TempDir()
	cleanFile := filepath.Join(dir, "clean.json")
	content := `{"count": 42, "status": "ok"}`
	if err := os.WriteFile(cleanFile, []byte(content), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var buf bytes.Buffer
	printer := ui.New(&buf)
	if err := scanOutputFiles(dir, "trace-id", "", printer); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(cleanFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := string(got), content; got != want {
		t.Errorf("clean JSON should remain byte-for-byte identical: got %v, want %v", got, want)
	}
}

func TestScanOutputFiles_NumericRuntimeSecretRedacted(t *testing.T) {
	const secretNum = "9617284530196743"
	if !registerScanTestSecret(t, secretNum) {
		return
	}

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "numeric.json")
	if err := os.WriteFile(jsonPath, []byte(fmt.Sprintf(`{"id":%s}`, secretNum)), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	jsonlPath := filepath.Join(dir, "numeric.jsonl")
	if err := os.WriteFile(jsonlPath, []byte(fmt.Sprintf(`{"id":%s}`+"\n", secretNum)), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var output bytes.Buffer
	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&output)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	gotJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(gotJSON), secretNum) {
		t.Errorf("%q unexpectedly contains %q", string(gotJSON), secretNum)
	}
	if !(json.Valid(gotJSON)) {
		t.Error("expected True: json.Valid(gotJSON)")
	}

	gotJSONL, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(gotJSONL), secretNum) {
		t.Errorf("%q unexpectedly contains %q", string(gotJSONL), secretNum)
	}
	lines := strings.Split(strings.TrimSpace(string(gotJSONL)), "\n")
	if got, want := len(lines), 1; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !(json.Valid([]byte(lines[0]))) {
		t.Error("expected True: json.Valid([]byte(lines[0]))")
	}
}

// TestScanOutputFiles_WriteFailureRemovesUnredactedBytes pins that a file whose
// sanitized content cannot be written is replaced with a fail-closed marker, so
// the unredacted bytes cannot reach the uploaded artifact.
func TestScanOutputFiles_WriteFailureRemovesUnredactedBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	const secret = "ghp_FAKEtesttoken000000000000000000000000"
	if err := os.WriteFile(path, []byte("Token: "+secret), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err := scanOutputFilesWithDefaults(dir, "trace-id", "", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return os.ErrPermission
	})
	if err == nil {
		t.Fatal("expected an error")
	}

	got, readErr := os.ReadFile(path)
	if err := readErr; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), secret) {
		t.Errorf("the unredacted bytes must not survive a write failure: %q unexpectedly contains %q", string(got), secret)
	}
	if reason, ok := security.OutputRemoval(got); !ok || reason != security.RemovalReasonUnwritable {
		t.Errorf("want an unwritable removal marker; got %q", got)
	}
}

// TestScanOutputFiles_UnreadableFileFailsClosed pins that a file the scan cannot
// read does not reach the artifact unredacted. Its bytes were never scanned, so
// the file is contained with the fail-closed marker, the rest of the walk still
// runs, and the run fails closed (#5705). Before this, the file was only named in
// a warning and shipped.
func TestScanOutputFiles_UnreadableFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	unreadable := filepath.Join(dir, "a-unreadable.txt")
	const secret = "ghp_FAKEtesttoken000000000000000000000000"
	if err := os.WriteFile(unreadable, []byte("Token: "+secret), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	later := filepath.Join(dir, "b-notes.txt")
	if err := os.WriteFile(later, []byte("Token: "+secret), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&bytes.Buffer{}), outputScanOptions{read: func(candidate string, limit int64) ([]byte, error) {
		if candidate == unreadable {
			return nil, os.ErrPermission
		}
		return readOutputFile(candidate, limit)
	}})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "could not read a-unreadable.txt") {
		t.Errorf("%q does not contain %q", err.Error(), "could not read a-unreadable.txt")
	}

	// The walk continued to the file after the unreadable one.
	got, readErr := os.ReadFile(later)
	if err := readErr; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(got), secret) {
		t.Errorf("a later file must still be redacted: %q unexpectedly contains %q", string(got), secret)
	}

	// The unreadable file is contained: its unredacted bytes are gone, either
	// replaced by the marker or removed when it cannot be written.
	contained, readErr := os.ReadFile(unreadable)
	if readErr == nil {
		if strings.Contains(string(contained), secret) {
			t.Errorf("the unredacted bytes must not survive: %q unexpectedly contains %q", string(contained), secret)
		}
		if reason, ok := security.OutputRemoval(contained); !ok || reason != security.RemovalReasonUnwritable {
			t.Errorf("want an unwritable removal marker; got %q", contained)
		}
	} else {
		if !(os.IsNotExist(readErr)) {
			t.Errorf("an unreadable file that cannot be replaced must be removed: %v: expected True: os.IsNotExist(readErr)", readErr)
		}
	}
}

// TestScanOutputFiles_UnreadableDirectoryFailsClosed pins that a directory the
// walk cannot open fails the run: nothing under it was scanned, so its bytes
// would otherwise reach the artifact unredacted (#5705).
func TestScanOutputFiles_UnreadableDirectoryFailsClosed(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "agent-dir")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "notes.txt"), []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&bytes.Buffer{}), outputScanOptions{
		walk: func(root string, visit fs.WalkDirFunc) error {
			return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if path == blocked {
					if err := visit(path, d, os.ErrPermission); err != nil {
						return err
					}
					return filepath.SkipDir
				}
				return visit(path, d, err)
			})
		},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "could not read agent-dir") {
		t.Errorf("%q does not contain %q", err.Error(), "could not read agent-dir")
	}
	if !errors.Is(err, errUncontainedOutput) {
		t.Errorf("error = %v; want Is %v", err, errUncontainedOutput)
	}
	if scanPermitsFullArtifact(postScanArtifactsOutcome(err, nil)) {
		t.Error("expected False: scanPermitsFullArtifact(postScanArtifactsOutcome(err, nil))")
	}
}

// TestScanOutputFiles_QuietReadFailureKeepsPathInErrorOnly pins the quiet
// contract for a read failure: the file name — which can be agent-chosen
// (ADR 0163) — stays out of the printed log but stays in the run error, so
// telemetry records which file could not be scanned.
func TestScanOutputFiles_QuietReadFailureKeepsPathInErrorOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-chosen-secret-name.txt")
	if err := os.WriteFile(path, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var output bytes.Buffer
	err := scanOutputFilesWithOptions(dir, "trace-id", "quiet", ui.New(&output), outputScanOptions{read: func(candidate string, limit int64) ([]byte, error) {
		if candidate == path {
			return nil, os.ErrPermission
		}
		return readOutputFile(candidate, limit)
	}})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "agent-chosen-secret-name.txt") {
		t.Errorf("the run error keeps the path at quiet, so telemetry can name it: %q does not contain %q", err.Error(), "agent-chosen-secret-name.txt")
	}
	if strings.Contains(output.String(), "agent-chosen-secret-name.txt") {
		t.Errorf("the printed log must not name an agent-chosen file at quiet: %q unexpectedly contains %q", output.String(), "agent-chosen-secret-name.txt")
	}
}

// TestScanOutputFiles_QuietScanFailureStatusDetailOmitsAgentName pins the
// completion-comment channel at quiet: the run error keeps the agent-chosen
// output file name for telemetry, while the detail the comment posts carries
// the count alone. Actions log masking does not apply to a comment, and the
// name is the agent's to choose (#5705, ADR 0163).
func TestScanOutputFiles_QuietScanFailureStatusDetailOmitsAgentName(t *testing.T) {
	dir := t.TempDir()
	const name = "@org/team-secret.json"
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"token":"ghp_FAKEtesttoken000000000000000000000000"}`), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	writeErr := errors.New("no space left on device")

	err := scanOutputFilesWithDefaults(dir, "trace-id", "quiet", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return writeErr
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), name) {
		t.Errorf("the run error keeps the path for telemetry: %q does not contain %q", err.Error(), name)
	}
	if !errors.Is(err, writeErr) {
		t.Errorf("the run error keeps the wrapped cause for telemetry: error = %v; want Is %v", err, writeErr)
	}

	detail := failureStatusDetail(err, "quiet")
	if strings.Contains(detail, name) {
		t.Errorf("the completion comment must not post an agent-chosen name: %q unexpectedly contains %q", detail, name)
	}
	if strings.Contains(detail, "no space left on device") {
		t.Errorf("%q unexpectedly contains %q", detail, "no space left on device")
	}
	if got, want := detail, "post-agent output scan failed: 1 file(s) could not be scanned"; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	if !strings.Contains(failureStatusDetail(err, ""), name) {
		t.Errorf("full posts the error as before: %q does not contain %q", failureStatusDetail(err, ""), name)
	}
}

// TestScanOutputFiles_SanitizesBOMPrefixedJSONStructurally pins that a JSON
// document that starts with a UTF-8 BOM still takes the structural path. The BOM
// is not JSON whitespace, so before this it fell through to the plain-text scan,
// which cannot guarantee the document keeps valid JSON syntax (#5705).
func TestScanOutputFiles_SanitizesBOMPrefixedJSONStructurally(t *testing.T) {
	begin := pemBegin
	end := pemEnd
	doc := `{"z_begin":"` + begin + `","m_body":"MIIEpAIBAAKCAQEA0123456789abcdef","a_end":"` + end + `","verdict":"approve"}`

	dir := t.TempDir()
	path := filepath.Join(dir, "agent-result.json")
	if err := os.WriteFile(path, append([]byte("\ufeff"), doc...), 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bom := []byte("\ufeff")
	if !(bytes.HasPrefix(got, bom)) {
		t.Fatalf("a BOM-prefixed file keeps its encoding mark: %q: expected True: bytes.HasPrefix(got, bom)", got)
	}
	body := bytes.TrimPrefix(got, bom)
	if !(json.Valid(body)) {
		t.Errorf("the sanitized document must stay valid JSON: %s: expected True: json.Valid(body)", body)
	}
	if strings.Contains(string(body), "BEGIN RSA") {
		t.Errorf("%q unexpectedly contains %q", string(body), "BEGIN RSA")
	}
	if strings.Contains(string(body), "MIIEpAIBAAKCAQEA") {
		t.Errorf("%q unexpectedly contains %q", string(body), "MIIEpAIBAAKCAQEA")
	}
	assertSplitPrivateKeyRemoval(t, body)
}
