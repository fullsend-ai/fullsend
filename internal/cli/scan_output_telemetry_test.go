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
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, os.MkdirAll(filepath.Dir(nested), 0o755))
	for _, p := range []string{telem, normal, nested} {
		require.NoError(t, os.WriteFile(p, []byte(secret), 0o644))
	}

	err := scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{}))
	require.NoError(t, err)

	got, err := os.ReadFile(telem)
	require.NoError(t, err)
	assert.Equal(t, secret, string(got), "the recorder's own run-telemetry.jsonl must be left untouched")

	got, err = os.ReadFile(normal)
	require.NoError(t, err)
	assert.NotContains(t, string(got), "ghp_FAKEtest", "non-telemetry output must still be sanitized")

	got, err = os.ReadFile(nested)
	require.NoError(t, err)
	assert.NotContains(t, string(got), "ghp_FAKEtest", "an agent file sharing the telemetry name must still be sanitized")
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
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(secret), 0o644))
	}

	require.NoError(t, scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})))

	for _, p := range []string{staged, manifest} {
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, secret, string(got), p)
	}
	for _, p := range []string{nestedManifest, nestedSkills} {
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.NotEqual(t, secret, string(got), p)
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
		require.NoError(t, json.Unmarshal(got, &escapedResult))
		require.Len(t, escapedResult.Findings, 1)
		assert.NotContains(t, escapedResult.Findings[0].Password, "secret_password_1234", "embedded secret must be redacted")
		assert.Equal(t, "secr...", escapedResult.Findings[0].Password, "the value is wholly masked without changing surrounding JSON")
	})
	t.Run("split", func(t *testing.T) {
		_, got := scanJSONFixture(t, `{"auth":"Authorization: Bearer abc\ndefghijkl1234"}`)
		if bytes.Contains(got, []byte("abcdefghijkl1234")) {
			t.Error("fixture value was not redacted")
		}
		var split struct {
			Auth string `json:"auth"`
		}
		require.NoError(t, json.Unmarshal(got, &split))
		assert.NotContains(t, split.Auth, "abc\ndefghijkl1234", "decoded credential must be redacted")
	})
	t.Run("key_and_numbers", func(t *testing.T) {
		_, got := scanJSONFixture(t, `{"ghp_FAKEtesttoken000000000000000000000000": 1, "count": 12345678901234567891, "ratio": 1.0, "html": "<tag>&val</tag>"}`)
		if bytes.Contains(got, []byte("ghp_FAKEtest")) {
			t.Error("fixture value was not redacted")
		}
		assert.Contains(t, string(got), "12345678901234567891", "large integer precision must be preserved")
		assert.Contains(t, string(got), "1.0", "float formatting must be preserved")
		assert.Contains(t, string(got), "<tag>&val</tag>", "HTML characters must not be escaped")
		var keySanitized map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got, &keySanitized))
		for key := range keySanitized {
			assert.NotContains(t, key, "ghp_FAKEtest", "secret must be redacted from JSON object keys")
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
		require.NoError(t, json.Unmarshal(got, &collisionDocument))
		require.NoError(t, json.Unmarshal(got, &collisionResult))
		assert.Len(t, collisionResult.Tokens, 1)
		assert.NotContains(t, collisionResult.Tokens[0], "ghp_FAKEtest", "array token must be redacted and retained")

		var preservedValues []int
		var sanitizedKeys []string
		for key, rawValue := range collisionDocument {
			if key == "tokens" {
				continue
			}
			sanitizedKeys = append(sanitizedKeys, key)
			var value int
			require.NoError(t, json.Unmarshal(rawValue, &value))
			preservedValues = append(preservedValues, value)
		}
		assert.ElementsMatch(t, []int{1, 2}, preservedValues, "both colliding-key values must survive under distinct sanitized keys")
		assert.Len(t, sanitizedKeys, 2, "both colliding keys must be retained")
		sort.Strings(sanitizedKeys)
		assert.NotEqual(t, sanitizedKeys[0], sanitizedKeys[1], "colliding keys must be made distinct")
	})
	t.Run("scribe_secret_backend", func(t *testing.T) {
		path, got := scanJSONFixture(t, `{"body":"Changed SCRIBE_SECRET_BACKEND=environment_backend"}`)
		var scribeResult map[string]string
		require.NoError(t, json.Unmarshal(got, &scribeResult))
		assert.NotContains(t, scribeResult["body"], "SCRIBE_SECRET_BACKEND=environment_backend", "incident-shaped assignment should be redacted")
		assert.Contains(t, scribeResult["body"], "SCRIBE_SECRET_BACKEND=", "assignment context should remain visible")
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
		assert.NotContains(t, string(got), "PRIVATE KEY-----", "both marker members must be masked")
		assertSplitPrivateKeyRemoval(t, got)
	})
	t.Run("private_key_and_password", func(t *testing.T) {
		_, got := scanJSONFixture(t, `["see -----BEGIN RSA`+` PRIVATE KEY----- marker", {"note": "and -----END RSA`+` PRIVATE KEY----- marker", "password": "a-long-sensitive-value"}]`)
		assert.NotContains(t, string(got), "PRIVATE KEY-----",
			"masking a password member must not hide the private-key markers")
		assertSplitPrivateKeyRemoval(t, got)
	})
	t.Run("split_pem_lines", func(t *testing.T) {
		_, got := scanJSONFixture(t, `["-----BEGIN RSA`+` PRIVATE KEY-----","MIIEpAIBAAKCAQEA0000000000000000","-----END RSA`+` PRIVATE KEY-----"]`)
		assert.NotContains(t, string(got), "PRIVATE KEY-----", "split PEM-like material must be masked")
		assert.NotContains(t, string(got), "MIIEpAIBAAKCAQEA", "base64 key material between the markers must be masked")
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
	require.NoError(t, os.WriteFile(dupFile, []byte(content), 0o644))

	dupWithLargeNumFile := filepath.Join(dir, "duplicate_with_large_num.json")
	contentWithLargeNum := fmt.Sprintf(`{"large":1e1000,"a":"x %s","a":"second"}`, secret)
	require.NoError(t, os.WriteFile(dupWithLargeNumFile, []byte(contentWithLargeNum), 0o644))

	var buf bytes.Buffer
	printer := ui.New(&buf)
	require.NoError(t, scanOutputFiles(dir, "trace-id", "", printer))

	got, err := os.ReadFile(dupFile)
	require.NoError(t, err)
	assert.NotContains(t, string(got), secret)
	assert.Contains(t, string(got), "second")

	gotLarge, err := os.ReadFile(dupWithLargeNumFile)
	require.NoError(t, err)
	assert.NotContains(t, string(gotLarge), secret)
	assert.Contains(t, string(gotLarge), "second")
}

// TestScanOutputFiles_SingleRecordJSONL_PreservesLineCount verifies that
// single-record .jsonl files are processed through the line-preserving text scan
// rather than being reformatted into multi-line JSON (#5705).
func TestScanOutputFiles_SingleRecordJSONL_PreservesLineCount(t *testing.T) {
	dir := t.TempDir()
	jsonlFile := filepath.Join(dir, "events.jsonl")
	secret := "ghp_FAKEtesttoken000000000000000000000000"
	content := fmt.Sprintf(`{"action":"comment","body":"%s"}`+"\n", secret)
	require.NoError(t, os.WriteFile(jsonlFile, []byte(content), 0o644))

	var buf bytes.Buffer
	printer := ui.New(&buf)
	require.NoError(t, scanOutputFiles(dir, "trace-id", "", printer))

	got, err := os.ReadFile(jsonlFile)
	require.NoError(t, err)
	assert.NotContains(t, string(got), secret)
	assert.Equal(t, 1, strings.Count(string(got), "\n"), "single-record jsonl must remain exactly 1 line")
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	assert.Len(t, lines, 1)
}

func assertSplitPrivateKeyRemoval(t *testing.T, doc []byte) {
	t.Helper()
	reason, removed := security.OutputRemoval(doc)
	require.True(t, removed)
	assert.Equal(t, security.RemovalReasonSplitPrivateKey, reason)
}

func TestScanOutputFiles_JSONLCrossValuePrivateKeyRemainsValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	content := ` ["-----BEGIN RSA` + ` PRIVATE KEY-----","MIIEpAIBAAKCAQEA0000000000000000","-----END RSA` + ` PRIVATE KEY-----"]` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	require.NoError(t, scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(got), "\n"))
	line := strings.TrimSpace(string(got))
	assert.True(t, json.Valid([]byte(line)), "each JSONL record must remain valid JSON: %s", line)
	assert.NotContains(t, line, "PRIVATE KEY-----", "the members carrying the markers must be masked")
	assert.NotContains(t, line, "MIIEpAIBAAKCAQEA", "base64 key material between the markers must be masked")
	assertSplitPrivateKeyRemoval(t, []byte(line))
}

func TestScanOutputFiles_JSONLRawMultilinePEMRemainsValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "raw_pem.jsonl")
	begin := pemBegin
	end := pemEnd
	content := fmt.Sprintf("%s\nMIIEpAIBAAKCAQEA0123456789abcdefghijklmnop\n%s\n", begin, end)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	require.NoError(t, scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	require.Len(t, lines, 3)
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each line must be valid JSON: %s", line)
		assert.Contains(t, line, "output removed")
		assert.NotContains(t, line, "MIIEpAIBAAKCAQEA")
	}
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
			require.NoError(t, os.WriteFile(path, []byte(`{"k1":"v1","k2":"v2"}`), 0o644))

			var output bytes.Buffer
			require.NoError(t, scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: &tc.annotation, pipeline: security.NewPipeline(security.NewSecretRedactorWithRuntimeSecrets(secret))}))

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.True(t, json.Valid(got), "a replaced file must still be valid JSON: %s", got)
			assert.NotContains(t, string(got), secret)
			if tc.want == "" {
				assert.NotContains(t, output.String(), "::error::")
				return
			}
			assert.Contains(t, output.String(), tc.want)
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

	dir := t.TempDir()
	path := filepath.Join(dir, "agent-result.json")
	content := append([]byte("\ufeff"), []byte(`{"k1":"v1","k2":"v2"}`)...)
	require.NoError(t, os.WriteFile(path, content, 0o644))

	var output bytes.Buffer
	require.NoError(t, scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: new(true), pipeline: security.NewPipeline(security.NewSecretRedactorWithRuntimeSecrets(secret))}))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(got, []byte("\ufeff")), "the encoding mark must survive: %q", got)
	assert.True(t, json.Valid(bytes.TrimPrefix(got, []byte("\ufeff"))), "a replaced file must still be valid JSON: %s", got)
	assert.NotContains(t, string(got), secret)
	assert.Contains(t, output.String(), "::error::Output file replaced with a fail-closed marker")
}

func TestScanOutputFiles_QuietJSONFallbackDoesNotPrintPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-chosen-secret-name.json")
	content := `{"token":"ghp_FAKEtesttoken000000000000000000000000","token":"second"}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	var output bytes.Buffer
	require.NoError(t, scanOutputFiles(dir, "trace-id", "quiet", ui.New(&output)))
	assert.NotContains(t, output.String(), "agent-chosen-secret-name.json")
}

func TestScanOutputFiles_ReturnsErrorWhenSanitizedWriteFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	require.NoError(t, os.WriteFile(path, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644))

	err := scanOutputFilesWithDefaults(dir, "trace-id", "", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return os.ErrPermission
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not write sanitized secret.txt")
}

// TestScanOutputFiles_ReportsFailedQuarantine pins that a quarantine that cannot
// replace or remove the file is reported: the unredacted bytes are still on disk
// and the run's failure must say so, instead of looking like a plain write error
// (#5705).
func TestScanOutputFiles_ReportsFailedQuarantine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	require.NoError(t, os.WriteFile(path, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o444))

	err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&bytes.Buffer{}), outputScanOptions{
		write:      func(string, []byte, os.FileMode) error { return os.ErrPermission },
		quarantine: func(string) error { return errors.New("unredacted output file could not be replaced or removed") },
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not write sanitized secret.txt")
	assert.Contains(t, err.Error(), "unredacted output file could not be replaced or removed",
		"a failed quarantine must reach the joined error")

	var scanErr *outputScanError
	require.ErrorAs(t, err, &scanErr)
	assert.True(t, scanErr.failedOn(path),
		"the file whose write and quarantine both failed must be recorded, so the gate cannot post its unredacted bytes")
	assert.False(t, scanErr.failedOn(filepath.Join(dir, "other.json")), "a file the scan handled is not recorded")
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
	require.NoError(t, os.WriteFile(failing, []byte(`{"body":"ghp_FAKEtesttoken000000000000000000000000"}`), 0o644))
	later := filepath.Join(dir, "b-notes.txt")
	require.NoError(t, os.WriteFile(later, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644))

	err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&bytes.Buffer{}), outputScanOptions{
		write: os.WriteFile, document: failingSanitizer, lines: security.SanitizeJSONLines,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not sanitize a-result.json")

	got, readErr := os.ReadFile(failing)
	require.NoError(t, readErr)
	reason, removed := security.OutputRemoval(got)
	assert.True(t, removed, "an unsanitizable file must be contained")
	assert.Equal(t, security.RemovalReasonUnwritable, reason)
	assert.NotContains(t, string(got), "ghp_FAKEtesttoken")

	got, readErr = os.ReadFile(later)
	require.NoError(t, readErr)
	assert.NotContains(t, string(got), "ghp_FAKEtesttoken",
		"the walk must continue past a sanitizer error and redact the remaining files")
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
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

			var output bytes.Buffer
			require.NoError(t, scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: &tc.annotation}))

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(got), "MIIEpAIBAAKCAQEA")
			if tc.want == "" {
				assert.NotContains(t, output.String(), "::error::")
				return
			}
			assert.Contains(t, output.String(), tc.want)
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
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

			require.NoError(t, scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})))

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(got), "MIIEpAIBAAKCAQEA", "the body must not survive in %s", ext)
			lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
			require.Len(t, lines, 3, "record count must not change in %s", ext)
			for _, line := range lines {
				assert.True(t, json.Valid([]byte(line)), "each record must stay valid JSON in %s: %s", ext, line)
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
	require.NoError(t, os.WriteFile(docPath, []byte(`{"a": 1}`), 0o644))

	stubDoc := func(in []byte, p *security.Pipeline) ([]byte, []security.Finding, error) {
		return []byte(`{"a": 2}`), nil, nil
	}
	require.NoError(t, scanOutputFilesWithOptions(dir, "trace", "", ui.New(&bytes.Buffer{}), outputScanOptions{
		write: os.WriteFile, document: stubDoc, lines: security.SanitizeJSONLines,
	}))
	got, err := os.ReadFile(docPath)
	require.NoError(t, err)
	assert.Equal(t, `{"a": 2}`, string(got))
}

// TestScanOutputFiles_NoAnnotationForPreexistingMarkerLine pins that a clean
// JSONL file that already holds a marker-equal line raises no error annotation:
// this pass removed nothing, so an operator should not be told a record was lost.
// Such a line is a re-scanned artifact, a fixture, or a line the agent wrote on
// purpose (#5705).
func TestScanOutputFiles_NoAnnotationForPreexistingMarkerLine(t *testing.T) {
	marker, ok := security.OutputRemovalDocument(security.RemovalReasonCrossRecord)
	require.True(t, ok)
	content := string(marker) + "\n" +
		`{"event":"done"}` + "\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	var output bytes.Buffer
	require.NoError(t, scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{annotation: new(true)}))

	assert.NotContains(t, output.String(), "::error::", "a clean stream must not raise an annotation")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, content, string(got), "a clean stream must be written back unchanged")
}

// TestScanOutputFiles_QuietWriteFailureKeepsPathAndCause pins that a quiet run
// still reports what failed in the error it returns: the file and the wrapped
// write error reach telemetry and the root span, and only the printed line is
// trimmed (failureLine, quietRunError) under ADR 0163.
func TestScanOutputFiles_QuietWriteFailureKeepsPathAndCause(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"token":"ghp_FAKEtesttoken000000000000000000000000"}`), 0o644))
	writeErr := errors.New("no space left on device")
	err := scanOutputFilesWithDefaults(dir, "trace-id", "quiet", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return writeErr
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not write sanitized secret.json",
		"the run error keeps the path at quiet, so telemetry can name it")
	assert.ErrorIs(t, err, writeErr, "the run error keeps the wrapped cause at quiet")
}

// TestScanOutputFiles_ContinuesRedactingAfterWriteFailure pins that one
// unwritable file does not stop the walk: every other file is still redacted,
// and the run fails closed with the collected error afterwards.
func TestScanOutputFiles_ContinuesRedactingAfterWriteFailure(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "a-secret.txt")
	second := filepath.Join(dir, "b-secret.txt")
	const secret = "ghp_FAKEtesttoken000000000000000000000000"
	require.NoError(t, os.WriteFile(first, []byte("Token: "+secret), 0o644))
	require.NoError(t, os.WriteFile(second, []byte("Token: "+secret), 0o644))

	err := scanOutputFilesWithDefaults(dir, "trace-id", "", ui.New(&bytes.Buffer{}), func(path string, data []byte, mode os.FileMode) error {
		if path == first {
			return os.ErrPermission
		}
		return os.WriteFile(path, data, mode)
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not write sanitized a-secret.txt")

	got, readErr := os.ReadFile(second)
	require.NoError(t, readErr)
	assert.NotContains(t, string(got), secret, "files after a write failure must still be redacted")
}

func TestScanOutputFiles_BackstopDoesNotRemaskExistingMask(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-result.json")
	content := "{\n  \"body\": \"Guard against null values with token_usage = metrics.get(\\\"token_usage\\\") or {}\"\n}"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	var output bytes.Buffer
	require.NoError(t, scanOutputFiles(dir, "trace-id", "", ui.New(&output)))
	first, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(first), "metr...", "the first redaction should retain its informative prefix")
	assert.NotContains(t, output.String(), "(backstop)", "the structural mask should not be redacted again")

	assert.Equal(t, 1, strings.Count(output.String(), "Sanitized [env_assignment]"), "one secret should create one finding")

	// Rescanning the already-sanitized document must be idempotent.
	var secondOutput bytes.Buffer
	require.NoError(t, scanOutputFiles(dir, "trace-id", "", ui.New(&secondOutput)))
	second, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

// TestScanOutputFiles_CleanJSON verifies that clean JSON files with no findings
// remain completely untouched byte-for-byte.
func TestScanOutputFiles_CleanJSON(t *testing.T) {
	dir := t.TempDir()
	cleanFile := filepath.Join(dir, "clean.json")
	content := `{"count": 42, "status": "ok"}`
	require.NoError(t, os.WriteFile(cleanFile, []byte(content), 0o644))

	var buf bytes.Buffer
	printer := ui.New(&buf)
	require.NoError(t, scanOutputFiles(dir, "trace-id", "", printer))

	got, err := os.ReadFile(cleanFile)
	require.NoError(t, err)
	assert.Equal(t, content, string(got), "clean JSON should remain byte-for-byte identical")
}

func TestScanOutputFiles_NumericRuntimeSecretRedacted(t *testing.T) {
	const secretNum = "9617284530196743"

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "numeric.json")
	require.NoError(t, os.WriteFile(jsonPath, []byte(fmt.Sprintf(`{"id":%s}`, secretNum)), 0o644))

	jsonlPath := filepath.Join(dir, "numeric.jsonl")
	require.NoError(t, os.WriteFile(jsonlPath, []byte(fmt.Sprintf(`{"id":%s}`+"\n", secretNum)), 0o644))

	var output bytes.Buffer
	require.NoError(t, scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&output), outputScanOptions{pipeline: security.NewPipeline(security.NewSecretRedactorWithRuntimeSecrets(secretNum))}))

	gotJSON, err := os.ReadFile(jsonPath)
	require.NoError(t, err)
	assert.NotContains(t, string(gotJSON), secretNum)
	assert.True(t, json.Valid(gotJSON))

	gotJSONL, err := os.ReadFile(jsonlPath)
	require.NoError(t, err)
	assert.NotContains(t, string(gotJSONL), secretNum)
	lines := strings.Split(strings.TrimSpace(string(gotJSONL)), "\n")
	require.Len(t, lines, 1)
	assert.True(t, json.Valid([]byte(lines[0])))
}

// TestScanOutputFiles_WriteFailureRemovesUnredactedBytes pins that a file whose
// sanitized content cannot be written is replaced with a fail-closed marker, so
// the unredacted bytes cannot reach the uploaded artifact.
func TestScanOutputFiles_WriteFailureRemovesUnredactedBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	const secret = "ghp_FAKEtesttoken000000000000000000000000"
	require.NoError(t, os.WriteFile(path, []byte("Token: "+secret), 0o644))

	err := scanOutputFilesWithDefaults(dir, "trace-id", "", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return os.ErrPermission
	})
	require.Error(t, err)

	got, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.NotContains(t, string(got), secret, "the unredacted bytes must not survive a write failure")
	assert.JSONEq(t, `{"error":"output removed because it could not be redacted"}`, string(got))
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
	require.NoError(t, os.WriteFile(unreadable, []byte("Token: "+secret), 0o644))
	later := filepath.Join(dir, "b-notes.txt")
	require.NoError(t, os.WriteFile(later, []byte("Token: "+secret), 0o644))

	err := scanOutputFilesWithOptions(dir, "trace-id", "", ui.New(&bytes.Buffer{}), outputScanOptions{read: func(candidate string, limit int64) ([]byte, error) {
		if candidate == unreadable {
			return nil, os.ErrPermission
		}
		return readOutputFile(candidate, limit)
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not read a-unreadable.txt")

	// The walk continued to the file after the unreadable one.
	got, readErr := os.ReadFile(later)
	require.NoError(t, readErr)
	assert.NotContains(t, string(got), secret, "a later file must still be redacted")

	// The unreadable file is contained: its unredacted bytes are gone, either
	// replaced by the marker or removed when it cannot be written.
	contained, readErr := os.ReadFile(unreadable)
	if readErr == nil {
		assert.NotContains(t, string(contained), secret, "the unredacted bytes must not survive")
		assert.JSONEq(t, `{"error":"output removed because it could not be redacted"}`, string(contained))
	} else {
		assert.True(t, os.IsNotExist(readErr), "an unreadable file that cannot be replaced must be removed: %v", readErr)
	}
}

// TestScanOutputFiles_UnreadableDirectoryFailsClosed pins that a directory the
// walk cannot open fails the run: nothing under it was scanned, so its bytes
// would otherwise reach the artifact unredacted (#5705).
func TestScanOutputFiles_UnreadableDirectoryFailsClosed(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "agent-dir")
	require.NoError(t, os.MkdirAll(blocked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(blocked, "notes.txt"), []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644))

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
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not read agent-dir")
	assert.ErrorIs(t, err, errUncontainedOutput)
	assert.False(t, scanPermitsFullArtifact(postScanArtifactsOutcome(err, nil)))
}

// TestScanOutputFiles_QuietReadFailureKeepsPathInErrorOnly pins the quiet
// contract for a read failure: the file name — which can be agent-chosen
// (ADR 0163) — stays out of the printed log but stays in the run error, so
// telemetry records which file could not be scanned.
func TestScanOutputFiles_QuietReadFailureKeepsPathInErrorOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-chosen-secret-name.txt")
	require.NoError(t, os.WriteFile(path, []byte("Token: ghp_FAKEtesttoken000000000000000000000000"), 0o644))

	var output bytes.Buffer
	err := scanOutputFilesWithOptions(dir, "trace-id", "quiet", ui.New(&output), outputScanOptions{read: func(candidate string, limit int64) ([]byte, error) {
		if candidate == path {
			return nil, os.ErrPermission
		}
		return readOutputFile(candidate, limit)
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent-chosen-secret-name.txt",
		"the run error keeps the path at quiet, so telemetry can name it")
	assert.NotContains(t, output.String(), "agent-chosen-secret-name.txt",
		"the printed log must not name an agent-chosen file at quiet")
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
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"token":"ghp_FAKEtesttoken000000000000000000000000"}`), 0o644))
	writeErr := errors.New("no space left on device")

	err := scanOutputFilesWithDefaults(dir, "trace-id", "quiet", ui.New(&bytes.Buffer{}), func(string, []byte, os.FileMode) error {
		return writeErr
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), name, "the run error keeps the path for telemetry")
	assert.ErrorIs(t, err, writeErr, "the run error keeps the wrapped cause for telemetry")

	detail := failureStatusDetail(err, "quiet")
	assert.NotContains(t, detail, name, "the completion comment must not post an agent-chosen name")
	assert.NotContains(t, detail, "no space left on device")
	assert.Equal(t, "post-agent output scan failed: 1 file(s) could not be scanned", detail)

	assert.Contains(t, failureStatusDetail(err, ""), name, "full posts the error as before")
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
	require.NoError(t, os.WriteFile(path, append([]byte("\ufeff"), doc...), 0o644))

	require.NoError(t, scanOutputFiles(dir, "trace-id", "", ui.New(&bytes.Buffer{})))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	bom := []byte("\ufeff")
	require.True(t, bytes.HasPrefix(got, bom), "a BOM-prefixed file keeps its encoding mark: %q", got)
	body := bytes.TrimPrefix(got, bom)
	assert.True(t, json.Valid(body), "the sanitized document must stay valid JSON: %s", body)
	assert.NotContains(t, string(body), "BEGIN RSA")
	assert.NotContains(t, string(body), "MIIEpAIBAAKCAQEA")
	assertSplitPrivateKeyRemoval(t, body)
}
