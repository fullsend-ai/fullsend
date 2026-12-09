package security

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pemBegin and pemEnd are the marker strings under test. They are split at
// definition so a source scan of the test files does not treat this as key
// material, and defined once so a marker-shape change cannot leave one fixture
// testing a different shape than the others.
var (
	pemBegin = "-----BEGIN RSA" + " PRIVATE KEY-----"
	pemEnd   = "-----END RSA" + " PRIVATE KEY-----"
)

// Tests that need registered runtime secrets come through
// registerTestRuntimeSecrets (redactor_runtime_test.go), which asserts the
// registry starts empty and restores it when the test ends. That is safe only
// because no test in this package calls t.Parallel; adding parallelism later
// would leak registrations between tests, so any parallel test must not touch
// this registry without its own seam.

// TestSanitizeJSONDocument_DuplicateKeyEarlierOccurrenceRedacted pins that a
// secret in an earlier, overwritten duplicate-key occurrence is still found.
// Map decoding drops that occurrence, so only a token-preserving walk sees it.
func TestSanitizeJSONDocument_DuplicateKeyEarlierOccurrenceRedacted(t *testing.T) {
	p := OutputPipeline()
	// \u0067 decodes to "g"; the raw text never contains "ghp_".
	escapedSecret := `\u0067hp_FAKEtesttoken000000000000000000000000`
	doc := []byte(`{"note":"` + escapedSecret + `","note":"clean"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized duplicate-key JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
	assert.NotContains(t, string(out), `\u0067hp_`)
	assert.Contains(t, string(out), `"note":"clean"`, "the surviving duplicate value must be preserved")
}

// TestSanitizeJSONDocument_DuplicateKeysSurviveRewrite pins that the
// token-preserving walk keeps duplicate keys and their order when another
// member forces a rewrite.
func TestSanitizeJSONDocument_DuplicateKeysSurviveRewrite(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":1,"a":2,"token":"ghp_FAKEtesttoken000000000000000000000000"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.Contains(t, string(out), `"a":1,"a":2`, "duplicate members must keep their order")
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
}

// TestSanitizeJSONDocument_ShortBodyChunksFailsClosed pins what this commit can
// do with a private key whose body is split across array members into short
// chunks: no single leaf holds a complete block, so the leaf walk cannot join
// the members and the whole-value backstop only sees the rebuilt document, which
// has no literal marker block either. The document therefore fails closed, and
// no chunk of the body and no marker survives (#5705).
//
// Masking such a block member by member needs the decoded-view-before-rewrite
// walk that #10084 adds; that PR turns this case into per-member masking and
// replaces this test. The assertions below pin the fail-closed marker so the
// test cannot pass by accident on a document that was merely rejected.
func TestSanitizeJSONDocument_ShortBodyChunksFailsClosed(t *testing.T) {
	p := OutputPipeline()
	chunks := []string{"MII", "Eow", "IB", "AAK", "CAQ", "EA"}
	quoted := []string{`"` + pemBegin + `"`}
	for _, chunk := range chunks {
		quoted = append(quoted, `"`+chunk+`"`)
	}
	quoted = append(quoted, `"`+pemEnd+`"`)
	doc := []byte(`{"lines":[` + strings.Join(quoted, ",") + `]}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	for _, chunk := range chunks {
		assert.NotContains(t, string(out), chunk, "a short body chunk must not survive")
	}
	assert.NotContains(t, string(out), "PRIVATE KEY-----")
	reason, removed := OutputRemoval(out)
	assert.True(t, removed, "an unjoinable block must fail closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
}

// TestSanitizeJSONDocument_ChunkedBodyBetweenMarkersFailsClosed pins the
// regression a reviewer found: a body split across members into chunks that are
// each short, digit-free, or hex-looking was written back after the boundary
// markers were masked, where the written-bytes rescan can no longer see the
// block. At this commit nothing joins the members, so the document fails closed
// instead of writing the chunks back (#5705). #10084 reconstructs the body from
// consecutive values and masks every chunk; that PR replaces this test.
func TestSanitizeJSONDocument_ChunkedBodyBetweenMarkersFailsClosed(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	cases := map[string][]string{
		"short chunks":         {"MIIEowIB", "AAKCAQEA", "x9Kq2Lm"},
		"digit-free chunk":     {"MIIEowIBAAKCAQEA"},
		"hex chunk in the run": {"MIIEowIBAAKCAQEA", "abcdef0123456789", "short+chunk"},
	}
	for name, chunks := range cases {
		t.Run(name, func(t *testing.T) {
			quoted := make([]string, 0, len(chunks)+2)
			quoted = append(quoted, `"`+begin+`"`)
			for _, chunk := range chunks {
				quoted = append(quoted, `"`+chunk+`"`)
			}
			quoted = append(quoted, `"`+end+`"`)
			doc := []byte(`{"lines":[` + strings.Join(quoted, ",") + `]}`)

			out, findings, err := SanitizeJSONDocument(doc, p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			assert.NotContains(t, string(out), "PRIVATE KEY-----")
			for _, chunk := range chunks {
				assert.NotContains(t, string(out), chunk, "a body chunk must not survive")
			}
			_, removed := OutputRemoval(out)
			assert.True(t, removed, "an unjoinable block must fail closed: %s", out)
		})
	}
}

// TestSanitizeJSONDocument_BodyLineAsKeyBetweenMarkersFailsClosed pins that a
// body line used as an object key between BEGIN and END keys does not survive.
// At this commit the decoded-view join that would mask the key as key material
// arrives with #10084, so the document fails closed instead (#5705). The
// assertions below pin that marker and the absence of the material, so the test
// cannot pass on a document that was merely rejected.
func TestSanitizeJSONDocument_BodyLineAsKeyBetweenMarkersFailsClosed(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	const body = "MIIEowIBAAKCAQEAx7Qz9restOfTheBodyWq1Ez"
	doc := []byte(`{"` + begin + `":1,"` + body + `":2,"` + end + `":3}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), body, "a body line in a key name is key material")
	assert.NotContains(t, string(out), "BEGIN RSA")
	assert.NotContains(t, string(out), "END RSA")
	_, removed := OutputRemoval(out)
	assert.True(t, removed, "an unjoinable block must fail closed: %s", out)
}

// TestSanitizeJSONDocument_EscapedMarkersSplitAcrossLeavesFailsClosed pins that
// a private-key block whose markers are JSON-escaped and split across array
// elements is still detected. No single leaf holds a complete block, so the leaf
// walk reports nothing; the whole-value backstop has to scan the decoded form of
// the document rather than the original escaped bytes, where the marker never
// matches (#5705, #10082).
func TestSanitizeJSONDocument_EscapedMarkersSplitAcrossLeavesFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const body = "MIIEowIBAAKCAQEAx7Qz9restOfTheBodyWq1Ez"
	// Assembled in pieces so the markers are not a literal PEM header in the
	// source: the leading dash of the BEGIN marker is JSON-escaped, which is the
	// point of the test.
	begin := `\u002d----BEGIN RSA` + ` PRIVATE KEY-----`
	end := `-----END RSA` + ` PRIVATE KEY-----`
	doc := []byte(`{"lines":["` + begin + `","` + body + `","` + end + `"]}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings, "an escaped block split across leaves must produce a finding")
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), body, "key material must not survive")
	reason, removed := OutputRemoval(out)
	assert.True(t, removed, "an unlocalizable block must fail closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
}

// TestSanitizeJSONLines_EscapedMarkersSplitAcrossLeavesFailsClosed is the JSONL
// counterpart: the escaped markers live in one record, so that record is
// replaced with a valid fail-closed marker and the neighbouring record survives.
func TestSanitizeJSONLines_EscapedMarkersSplitAcrossLeavesFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const body = "MIIEowIBAAKCAQEAx7Qz9restOfTheBodyWq1Ez"
	begin := `\u002d----BEGIN RSA` + ` PRIVATE KEY-----`
	end := `-----END RSA` + ` PRIVATE KEY-----`
	record := `{"lines":["` + begin + `","` + body + `","` + end + `"]}`
	content := []byte(record + "\n" + `{"status":"ok"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), body, "key material must not survive")
	assert.Contains(t, string(out), `{"status":"ok"}`, "a clean record must survive")
	assert.Equal(t, []string{RemovalReasonSplitPrivateKey}, OutputRecordRemovals(out))
	for _, line := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		assert.True(t, json.Valid(line), "every record must stay valid JSON: %s", line)
	}
}

// TestSanitizeJSONDocument_FramingSecretInCleanDocumentFailsClosed pins that a
// runtime secret that only exists across JSON framing is still reported and
// removed, and that the bytes written back are valid JSON (#5705).
func TestSanitizeJSONDocument_FramingSecretInCleanDocumentFailsClosed(t *testing.T) {
	const secret = `","field2":"`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	doc := []byte(`{"field1":"foo","field2":"bar"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings, "a framing-spanning secret must produce a finding")
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), secret)
}

// TestSanitizeJSONDocument_FramingSecretAcrossWhitespaceFailsClosed pins that a
// registered runtime value that spans JSON framing plus whitespace in the
// original document is still removed. The rebuilt form compacts whitespace, so
// the value exists only in the bytes a clean document writes back, and the
// backstop has to scan those too (#10082).
func TestSanitizeJSONDocument_FramingSecretAcrossWhitespaceFailsClosed(t *testing.T) {
	const secret = `foo", "b":"bar`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	doc := []byte(`{"a":"foo", "b":"bar"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings, "a framing-spanning secret must produce a finding")
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), secret, "the value spanning whitespace must not survive")
}

// TestSanitizeJSONDocument_DuplicateKeySanitizedKeyCollision pins that a key a
// redaction rewrote is disambiguated when its new name collides with a clean key:
// the clean key keeps its value, the sanitized one moves to "<key>_1", and
// intentional duplicate keys survive the rewrite (#5705).
func TestSanitizeJSONDocument_DuplicateKeySanitizedKeyCollision(t *testing.T) {
	const secret = "abcdefghijk"
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	doc := []byte(`{"` + secret + `":1,"***":2,"d":0,"d":1}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), secret)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(out, &decoded))
	assert.Equal(t, float64(2), decoded["***"], "the clean key must keep its own value")
	assert.Equal(t, float64(1), decoded["***_1"], "the sanitized key must be disambiguated")
	assert.Equal(t, 2, strings.Count(string(out), `"d":`), "intentional duplicate keys must survive")
}

// TestSanitizeJSONLines_CrossRecordRuntimeSecretFailsClosed pins that a
// runtime secret spanning two individually valid records is not discarded.
func TestSanitizeJSONLines_CrossRecordRuntimeSecretFailsClosed(t *testing.T) {
	const secret = `one"}` + "\n" + `{"key`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	content := []byte("{\"key_one\":\"one\"}\n{\"key_two\":\"two\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), secret, "the cross-record secret must not survive")

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 2, "record count must not change")
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each record must stay valid JSON: %s", line)
		assert.Contains(t, line, "output removed")
	}
}

// TestSanitizeJSONLines_RedactedAssignmentBeforeEscapedNewlineKeepsRecord pins
// that the whole-stream rescan cannot re-match a value the per-record pass
// already redacted. In encoded JSON a \n escape is two non-space bytes, so
// running env_assignment over the rebuilt stream matched the placeholder plus
// the next word, and the correctly redacted record was replaced with a
// cross-record marker — a false alarm that dropped real content from
// transcripts/*.jsonl and output.jsonl (#5705).
func TestSanitizeJSONLines_RedactedAssignmentBeforeEscapedNewlineKeepsRecord(t *testing.T) {
	p := OutputPipeline()
	content := []byte(`{"type":"assistant","text":"run: API_KEY=supersecretvalue123\nnext line"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.Len(t, findings, 1, "one secret must be reported once, not recounted by the stream rescan: %+v", findings)
	assert.Equal(t, "env_assignment", findings[0].Name)

	line := strings.TrimSpace(string(out))
	assert.True(t, json.Valid([]byte(line)), "the record must stay valid JSON: %s", line)
	assert.NotContains(t, line, "output removed", "a redacted record must not be replaced")
	assert.NotContains(t, line, "supersecretvalue123")
	assert.Contains(t, line, "next line", "the text after the escaped newline must survive")
}

// TestSanitizeJSONLines_BenignEscapedAssignmentKeepsRecord pins the benign half
// of the same regression: a shell command with an escaped newline contains no
// secret at all, and the per-record pass leaves it alone (#5705).
func TestSanitizeJSONLines_BenignEscapedAssignmentKeepsRecord(t *testing.T) {
	p := OutputPipeline()
	content := []byte(`{"text":"export GITHUB_TOKEN=$TOKEN\nnext line"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "no secret is present, so nothing may be reported")
	assert.Equal(t, string(content), string(out), "a benign record must be written back unchanged")
}

// TestSanitizeJSONLines_DisjointCrossRecordMatchesKeepCleanRecord pins that only
// the records a cross-record match touches are replaced. A single first-to-last
// changed region used to swallow every record between two disjoint matches.
func TestSanitizeJSONLines_DisjointCrossRecordMatchesKeepCleanRecord(t *testing.T) {
	const first = `one"}` + "\n" + `{"b`
	const second = `three"}` + "\n" + `{"d`
	registerTestRuntimeSecrets(t, first, second)

	p := OutputPipeline()
	content := []byte(
		"{\"a\":\"one\"}\n" +
			"{\"b\":\"two\"}\n" +
			"{\"clean\":\"middle\"}\n" +
			"{\"c\":\"three\"}\n" +
			"{\"d\":\"four\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), first)
	assert.NotContains(t, string(out), second)

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 5, "record count must not change")
	assert.Equal(t, `{"clean":"middle"}`, lines[2], "the clean record between two matches must survive")
	for _, i := range []int{0, 1, 3, 4} {
		assert.True(t, json.Valid([]byte(lines[i])), "each replaced record must stay valid JSON: %s", lines[i])
		assert.Contains(t, lines[i], "output removed")
	}
}

// TestSanitizeJSONLines_DisjointCrossRecordMatchesKeepTrailingCleanRecords pins
// that a clean record between two disjoint cross-record matches survives even
// when the stream ends with a longer run of clean records. affectedRecords used
// to anchor on the longest surviving run anywhere after the cursor and treat the
// whole skipped prefix as affected, so the longer tail swallowed the clean middle
// record (review finding on #10082).
func TestSanitizeJSONLines_DisjointCrossRecordMatchesKeepTrailingCleanRecords(t *testing.T) {
	const first = `one"}` + "\n" + `{"b`
	const second = `three"}` + "\n" + `{"d`
	registerTestRuntimeSecrets(t, first, second)

	p := OutputPipeline()
	content := []byte(
		"{\"a\":\"one\"}\n" +
			"{\"b\":\"two\"}\n" +
			"{\"clean\":\"middle\"}\n" +
			"{\"c\":\"three\"}\n" +
			"{\"d\":\"four\"}\n" +
			"{\"clean\":\"tail1\"}\n" +
			"{\"clean\":\"tail2\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), first)
	assert.NotContains(t, string(out), second)

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 7, "record count must not change")
	assert.Equal(t, `{"clean":"middle"}`, lines[2], "the clean record between two matches must survive")
	assert.Equal(t, `{"clean":"tail1"}`, lines[5], "clean records after the second match must survive")
	assert.Equal(t, `{"clean":"tail2"}`, lines[6], "clean records after the second match must survive")
	for _, i := range []int{0, 1, 3, 4} {
		assert.True(t, json.Valid([]byte(lines[i])), "each replaced record must stay valid JSON: %s", lines[i])
		assert.Contains(t, lines[i], "output removed")
	}
}

// TestSanitizeJSONLines_DisjointCrossRecordMatchesKeepCleanDuplicateRecords
// pins that clean records repeated inside the span of two disjoint cross-record
// matches are kept. A single first-to-last changed region treated everything
// between the matches as affected, so an untouched duplicate was replaced with a
// marker although its bytes were still in the redacted stream.
func TestSanitizeJSONLines_DisjointCrossRecordMatchesKeepCleanDuplicateRecords(t *testing.T) {
	const first = `one"}` + "\n" + `{"b`
	const second = `three"}` + "\n" + `{"d`
	registerTestRuntimeSecrets(t, first, second)

	p := OutputPipeline()
	content := []byte(
		"{\"a\":\"one\"}\n" +
			"{\"b\":\"two\"}\n" +
			"{\"clean\":\"middle\"}\n" +
			"{\"clean\":\"middle\"}\n" +
			"{\"c\":\"three\"}\n" +
			"{\"d\":\"four\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), first)
	assert.NotContains(t, string(out), second)

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 6, "record count must not change")
	assert.Equal(t, `{"clean":"middle"}`, lines[2], "a clean duplicate between two matches must survive")
	assert.Equal(t, `{"clean":"middle"}`, lines[3], "every clean duplicate between two matches must survive")
	for _, i := range []int{0, 1, 4, 5} {
		assert.True(t, json.Valid([]byte(lines[i])), "each replaced record must stay valid JSON: %s", lines[i])
		assert.Contains(t, lines[i], "output removed")
	}
}

// TestSanitizeJSONLines_RepeatedRecordCoveredByMatchFailsClosed pins that a
// replacement which covers one copy of a repeated record still removes the
// spanning secret from the stream and keeps the record count, even though the
// copies cannot be told apart.
func TestSanitizeJSONLines_RepeatedRecordCoveredByMatchFailsClosed(t *testing.T) {
	const secret = `{"rep":"same"}` + "\n" + `{"s`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	content := []byte(
		"{\"rep\":\"same\"}\n" +
			"{\"rep\":\"same\"}\n" +
			"{\"s\":\"tail\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), secret)
	assert.Len(t, strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"), 3,
		"record count must not change")
}

// TestSanitizeJSONLines_TiedDuplicateKeepsLaterCleanCopy pins that a tied
// alignment does not pair a covered record with an identical clean copy further
// down the stream. nextAnchor used to prefer the earliest original record, so
// the record a cross-record match covered was written back verbatim while the
// clean later duplicate was replaced with a marker (review finding on #10082).
func TestSanitizeJSONLines_TiedDuplicateKeepsLaterCleanCopy(t *testing.T) {
	const secret = `aaa"}` + "\n" + `{"v":"bbb`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	content := []byte("{\"v\":\"aaa\"}\n{\"v\":\"bbb\"}\n{\"v\":\"aaa\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), secret, "the cross-record secret must not survive")

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3, "record count must not change")
	for _, i := range []int{0, 1} {
		assert.True(t, json.Valid([]byte(lines[i])), "each replaced record must stay valid JSON: %s", lines[i])
		assert.Contains(t, lines[i], "output removed", "a covered record must be replaced: %s", lines[i])
	}
	assert.Equal(t, `{"v":"aaa"}`, lines[2], "the clean later duplicate must survive")
}

// TestSanitizeJSONDocument_BackstopKeepsEarlierMask pins that the
// serialized-bytes backstop never masks a redaction placeholder a second time.
// The leaf pass masked part of an escaped sequence, so re-encoding left the
// placeholder followed by doubled backslashes. A value pattern captured that
// tail, found no complete mask, and masked again — dropping the informative
// prefix and a non-secret backslash, and logging a duplicate finding (#5705).
func TestSanitizeJSONDocument_BackstopKeepsEarlierMask(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"body":"x token_usage = metrics.get(\\\"token_usage\\\") or {}"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.Len(t, findings, 1, "only the leaf match may be reported: %+v", findings)
	assert.Equal(t, "env_assignment", findings[0].Name)

	var decoded struct {
		Body string `json:"body"`
	}
	require.NoError(t, json.Unmarshal(out, &decoded))
	assert.Equal(t, `x token_usage = metr...\"token_usage\") or {}`, decoded.Body,
		"the earlier mask and the non-secret backslashes must survive")
}

// TestSanitizeJSONDocument_BackstopRedactsSecondRuntimeSecret pins that a
// runtime secret exposed only by serializing the parsed document is still
// handled when another runtime secret was already found in a leaf.
func TestSanitizeJSONDocument_BackstopRedactsSecondRuntimeSecret(t *testing.T) {
	const leafSecret = "leafonlysecretvalue"
	const serializedSecret = `","field2":"`
	registerTestRuntimeSecrets(t, leafSecret, serializedSecret)

	p := OutputPipeline()
	doc := []byte(`{"field1":"leafonlysecretvalue","field2":"bar"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), leafSecret)
	assert.NotContains(t, string(out), serializedSecret)
}

// TestSanitizeJSONDocument_KeyRemovedEntirelyIsReplaced pins that a JSON key
// made only of removable characters never survives sanitization.
func TestSanitizeJSONDocument_KeyRemovedEntirelyIsReplaced(t *testing.T) {
	p := OutputPipeline()
	for name, key := range map[string]string{
		"null byte":     "\x00",
		"bidi override": "\u202e",
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := json.Marshal(map[string]string{key: "value"})
			require.NoError(t, err)

			out, findings, err := SanitizeJSONDocument(doc, p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			assert.NotContains(t, string(out), `\u0000`)
			assert.NotContains(t, string(out), `\u202e`)

			var decoded map[string]string
			require.NoError(t, json.Unmarshal(out, &decoded))
			assert.Equal(t, "value", decoded[redactedJSONKey])
		})
	}
}

// TestSanitizeJSONLines_SingleRecordPEMKeepsCleanRecords pins that a private
// key confined to one record is redacted in place instead of replacing every
// record in the file.
func TestSanitizeJSONLines_SingleRecordPEMKeepsCleanRecords(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	content := []byte(
		"{\"event\":\"clean-before\"}\n" +
			"{\"tool\":\"read\",\"text\":\"" + begin + "\\nMIIEpAIBAAKCAQEA0123456789abcdef\\n" + end + "\"}\n" +
			"{\"event\":\"clean-after\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3, "record count must not change")
	assert.Equal(t, `{"event":"clean-before"}`, lines[0], "clean records must be untouched")
	assert.Equal(t, `{"event":"clean-after"}`, lines[2], "clean records must be untouched")
	assert.True(t, json.Valid([]byte(lines[1])))
	assert.NotContains(t, lines[1], "BEGIN RSA")
	assert.NotContains(t, lines[1], "MIIEpAIBAAKCAQEA")
}

// TestOutputRemoval pins the markers recognized as a whole-file replacement and
// the reason reported for the operator alert.
func TestOutputRemoval(t *testing.T) {
	for name, tc := range map[string]struct {
		input   string
		reason  string
		removed bool
	}{
		"invalid json":  {failClosedInvalidJSON + "\n", "redaction would invalidate JSON", true},
		"cross-record":  {failClosedCrossRecordJSON, "a secret spanned multiple records", true},
		"unwritable":    {failClosedUnwritableJSON, "it could not be redacted", true},
		"split pem":     {failClosedSplitPEMJSON, RemovalReasonSplitPrivateKey, true},
		"bom prefixed":  {"\ufeff" + failClosedCrossRecordJSON, "a secret spanned multiple records", true},
		"bom and space": {"\ufeff " + failClosedInvalidJSON + "\r\n", "redaction would invalidate JSON", true},
		"ordinary doc":  {`{"error":"not a removal marker"}`, "", false},
		"not json":      {"plain prose", "", false},
		"empty":         {"", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			reason, removed := OutputRemoval([]byte(tc.input))
			assert.Equal(t, tc.removed, removed)
			assert.Equal(t, tc.reason, reason)
		})
	}
}

// TestOutputRemovalDocument pins that the writer and recognizer agree: every
// reason a caller can write round-trips through OutputRemoval, including the
// unwritable marker no sanitizer produces itself, and an unknown reason writes
// nothing (#10082).
func TestOutputRemovalDocument(t *testing.T) {
	for _, reason := range []string{RemovalReasonInvalidJSON, RemovalReasonCrossRecord, RemovalReasonUnwritable, RemovalReasonSplitPrivateKey} {
		doc, ok := OutputRemovalDocument(reason)
		require.True(t, ok, "reason %q must write a marker", reason)
		got, removed := OutputRemoval(doc)
		require.True(t, removed, "the written marker must be recognized: %s", doc)
		assert.Equal(t, reason, got, "the recognized reason must match the written one")
	}
	_, ok := OutputRemovalDocument("not a removal reason")
	assert.False(t, ok, "an unknown reason must not write a marker")
}

// TestOutputRecordRemovals pins that a JSONL stream whose records were replaced
// reports each distinct reason once. A replaced record keeps the file's framing,
// so the file never equals a whole-file marker, and this is how its loss reaches
// an operator (#5705).
func TestOutputRecordRemovals(t *testing.T) {
	stream := []byte(
		`{"event":"clean"}` + "\n" +
			failClosedCrossRecordJSON + "\r\n" +
			failClosedInvalidJSON + "\n" +
			failClosedCrossRecordJSON + "\n")
	assert.Equal(t,
		[]string{"a secret spanned multiple records", "redaction would invalidate JSON"},
		OutputRecordRemovals(stream))
	assert.Empty(t, OutputRecordRemovals([]byte(`{"event":"clean"}`+"\n")))
}

// TestOutputRecordRemovals_BOMFirstRecord pins that a replaced first record keeps
// the BOM its line carried, and that the mark does not hide the loss: the record
// is still reported, so the operator alert is not skipped (#5705).
func TestOutputRecordRemovals_BOMFirstRecord(t *testing.T) {
	stream := []byte("\ufeff" + failClosedCrossRecordJSON + "\n" + `{"event":"clean"}` + "\n")
	assert.Equal(t,
		[]string{"a secret spanned multiple records"},
		OutputRecordRemovals(stream))
}

// TestSanitizeJSONDocument_AlreadyMaskedValueNotRemasked pins that sanitizing a
// document twice changes nothing the second time: a redaction placeholder the
// first pass wrote is not taken for a new secret (#5705).
func TestSanitizeJSONDocument_AlreadyMaskedValueNotRemasked(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"body":"Guard against null values with token_usage = metrics.get(\"token_usage\") or {}"}`)

	first, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.Len(t, findings, 1, "one secret must produce one finding")
	assert.Contains(t, string(first), "metr...", "the informative prefix must be retained")

	second, findings, err := SanitizeJSONDocument(first, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "rescanning a sanitized document must be idempotent")
	assert.Equal(t, first, second)
}

// TestSanitizeJSONDocument_DuplicateKeyNestedContainers covers the
// token-preserving walk across nested objects, arrays, every scalar type, and
// an escaped duplicate key whose value is a container.
func TestSanitizeJSONDocument_DuplicateKeyNestedContainers(t *testing.T) {
	p := OutputPipeline()
	escapedSecret := `\u0067hp_FAKEtesttoken000000000000000000000000`
	doc := []byte(`{"outer":[{"id":1,"id":2,"opts":{"flag":true,"none":null,"ratio":1.5}},` +
		`{"token":"` + escapedSecret + `","token":["clean"]}],"tail":false}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")

	var decoded any
	require.NoError(t, json.Unmarshal(out, &decoded))
	outer := decoded.(map[string]any)["outer"].([]any)
	second := outer[1].(map[string]any)
	// The duplicate-key walk keeps the later occurrence, which is the array.
	assert.Equal(t, []any{"clean"}, second["token"])
	assert.Equal(t, false, decoded.(map[string]any)["tail"])
}

// TestSanitizeJSONDocument_ScalarAndContainerCoverage exercises every scalar
// branch and nested collection of the walker.
func TestSanitizeJSONDocument_ScalarAndContainerCoverage(t *testing.T) {
	const numericSecret = "123456789012"
	registerTestRuntimeSecrets(t, numericSecret)

	p := OutputPipeline()
	doc := []byte(`{"list":["plain",42,` + numericSecret + `,true,null],` +
		`"nested":{"deep":[{"value":"plain"}]},"counter":7}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), numericSecret)
	assert.Contains(t, string(out), "42", "clean numbers must keep their precision")
	assert.Contains(t, string(out), `"counter":7`)
}

// TestSanitizeJSONDocument_RewritePreservesNumberLiteralsAndMarkup pins the three
// encoding guarantees the token walk relies on, on the rewritten path (not the
// clean path, which returns the original bytes): exact number literals via
// dec.UseNumber, float formatting such as 1.0, and unescaped HTML via
// enc.SetEscapeHTML(false). Each assertion fails on a decoding regression that
// re-encodes through float64 or re-enables HTML escaping, even though the
// precision checks in TestSanitizeJSONDocument_ScalarAndContainerCoverage would
// survive a float64 round trip.
func TestSanitizeJSONDocument_RewritePreservesNumberLiteralsAndMarkup(t *testing.T) {
	p := OutputPipeline()
	const bigInt = "123456789012345678901234567890"
	doc := []byte(`{"token":"ghp_FAKEtesttoken000000000000000000000000","id":` + bigInt +
		`,"ratio":1.0,"markup":"<a href=\"x\">&</a>"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings, "the token must force the rewritten path")
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.Contains(t, string(out), `"id":`+bigInt, "a big integer must not round-trip through float64")
	assert.Contains(t, string(out), `"ratio":1.0`, "float formatting must be preserved")
	assert.Contains(t, string(out), `"<a href=\"x\">&</a>"`, "HTML characters must not be escaped")
	assert.NotContains(t, string(out), `\u003c`, "SetEscapeHTML(false) must stay in effect")
}

// TestSanitizeJSONDocument_SensitiveKeyMasksArrayElements pins that an array
// under a sensitive member keeps that member's name for its elements. Passing an
// empty key to each element meant a value that matched no pattern of its own was
// written back in clear text: {"tokens": ["supersecretvalue"]} survived intact
// (review finding on #10082).
func TestSanitizeJSONDocument_SensitiveKeyMasksArrayElements(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"flat array":   `{"tokens":["supersecretvalue"]}`,
		"nested array": `{"api_key":[["supersecretvalue"]]}`,
		"mixed array":  `{"credentials":["short","supersecretvalue"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			assert.NotContains(t, string(out), "supersecretvalue", "an element of a sensitive member must be masked")
			for _, f := range findings {
				assert.Equal(t, "json_field", f.Name)
			}
		})
	}

	// A short element stays, exactly as a short scalar value does.
	out, _, err := SanitizeJSONDocument([]byte(`{"credentials":["short","supersecretvalue"]}`), p)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"short"`, "an element below the json_field minimum must not be masked")

	// An object under a sensitive member keeps its own members' names: the
	// values there are governed by their own keys, so a timestamp or id is not
	// masked just because the object sits under "credentials".
	out, findings, err := SanitizeJSONDocument([]byte(`{"credentials":{"expires_at":"2026-01-01T00:00:00Z"}}`), p)
	require.NoError(t, err)
	assert.Empty(t, findings, "a nested member is governed by its own name, not its parent's")
	assert.Equal(t, `{"credentials":{"expires_at":"2026-01-01T00:00:00Z"}}`, string(out))
}

// TestSanitizeJSONDocument_NumericValueUnderSensitiveKeyIsMasked pins that
// the sensitive-key rule reaches numeric member values. No value pattern
// matches a bare number, so a numeric member under a sensitive key passed
// through unchanged where the quoted form was masked, and numeric elements of
// a sensitive member's array did too (review finding on #10082). The masked
// value is written as a JSON string, the same way a redacted number literal
// from a pattern match is, so the document stays valid.
func TestSanitizeJSONDocument_NumericValueUnderSensitiveKeyIsMasked(t *testing.T) {
	p := OutputPipeline()

	// A numeric password is masked like the quoted form.
	out, findings, err := SanitizeJSONDocument([]byte(`{"password":123456789012}`), p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, `{"password":"1234..."}`, string(out))
	assert.True(t, json.Valid(out), "masking a number must keep the document valid")
	assert.Equal(t, "json_field", findings[0].Name)

	// Numeric elements of a sensitive member's array obey the member's name.
	out, findings, err = SanitizeJSONDocument([]byte(`{"tokens":[123456789012,987654321012]}`), p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, `{"tokens":["1234...","9876..."]}`, string(out))

	// A numeric value under an ordinary member stays a number.
	out, findings, err = SanitizeJSONDocument([]byte(`{"note":123456789012}`), p)
	require.NoError(t, err)
	assert.Empty(t, findings)
	assert.Equal(t, `{"note":123456789012}`, string(out))

	// The minimum-length gate the string leaf honors bounds this too: a
	// four-digit PIN under "password" is left alone, like a 7-byte string.
	out, findings, err = SanitizeJSONDocument([]byte(`{"password":1234}`), p)
	require.NoError(t, err)
	assert.Empty(t, findings)
	assert.Equal(t, `{"password":1234}`, string(out))
}

// TestSanitizeJSONDocument_CleanKeyWinsSanitizedCollision pins that a secret key
// whose mask collides with an existing clean member never steals that member's
// name or value.
func TestSanitizeJSONDocument_CleanKeyWinsSanitizedCollision(t *testing.T) {
	const secret = "ghp_FAKEtesttoken000000000000000000000000"
	const masked = "ghp_..."
	p := OutputPipeline()
	doc := []byte(`{"` + secret + `":"secretkeyval","` + masked + `":"plainval"}`)

	// Repeat so a map-iteration-order-dependent bug in name resolution cannot
	// hide behind a single lucky ordering.
	for range 20 {
		out, findings, err := SanitizeJSONDocument(doc, p)
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)

		var decoded map[string]string
		require.NoError(t, json.Unmarshal(out, &decoded))
		assert.Equal(t, "plainval", decoded[masked], "clean key must retain its name and value")
		assert.Len(t, decoded, 2)
		assert.NotContains(t, string(out), secret)
	}
}

// TestAffectedRecords_BudgetExhaustionFailsClosed pins that running out of the
// anchor comparison budget marks the remaining records affected instead of
// returning a false negative. A regression flipping the direction, or dropping
// the budget check, would keep a covered record alive and leak its bytes; the
// repeated-record fixtures never spend enough comparisons to reach the branch.
func TestAffectedRecords_BudgetExhaustionFailsClosed(t *testing.T) {
	original := []string{`{"a":1}`, `{"b":2}`, `{"c":3}`}
	redacted := []string{`{"a":1}`, `{"b":"rewritten"}`, `{"c":3}`}

	// Plenty of budget: only the rewritten middle record is affected, so the
	// clean record after the break survives.
	assert.Equal(t, []bool{false, true, false}, affectedRecords(original, redacted))

	// Zero budget: the leading record still pairs at the front, then the search
	// gives up and the rest are treated as affected (fail-closed).
	assert.Equal(t, []bool{false, true, true}, affectedRecordsWithBudget(original, redacted, 0))
}

// TestAffectedRecords_LargeStreamKeepsCleanRecords pins the budget's scaling.
// The comparison budget used to be a fixed 1<<16 shared by the whole
// alignment, and nextAnchor charges it once per comparison while every
// candidate in the clean tail walks that tail to its end — about n²/2 for
// distinct records — so a single-match stream of roughly four hundred records
// exhausted it, the best anchor already found was discarded, and every clean
// record after the break was replaced. The budget now scales with the stream
// and an exhausted search returns the anchor it already measured (review
// finding on #10082).
func TestAffectedRecords_LargeStreamKeepsCleanRecords(t *testing.T) {
	const n = 5000
	original := make([]string, n)
	for i := range original {
		original[i] = fmt.Sprintf(`{"v":%d}`, i)
	}
	// One cross-record match covers the first two records; the rest survive.
	redacted := append([]string{`{"v":"rewritten"}`}, original[2:]...)

	affected := affectedRecords(original, redacted)
	require.Len(t, affected, n)
	for i, want := range affected {
		assert.Equal(t, i < 2, want, "record %d", i)
	}
}

// TestAffectedRecords_TiedAnchorKeepsCleanRecordBetweenMatches pins the tie
// a duplicate after the second break creates. Both disjoint matches collapse
// a pair of records and the clean record between them has a duplicate later,
// so the early copy matches two originals with runs of the same length. The
// later duplicate used to win the tie, and its prefix reached over the second
// match: the clean record was marked affected and replaced, and the markers
// its suffix could not explain were the tell. nextAnchor now prefers the
// anchor whose suffix explains every redacted record, so only the records the
// matches cover are lost (review finding on #10082).
func TestAffectedRecords_TiedAnchorKeepsCleanRecordBetweenMatches(t *testing.T) {
	original := []string{"a0", "a1", "A", "b0", "b1", "A"}
	redacted := []string{"X", "A", "Y", "A"}
	assert.Equal(t, []bool{true, true, false, true, true, false}, affectedRecords(original, redacted))

	// The same shape without the trailing duplicate: nothing competes with the
	// clean record's copy, and it survives as before.
	original = []string{"a0", "a1", "A", "b0", "b1", "B"}
	redacted = []string{"X", "A", "Y", "B"}
	assert.Equal(t, []bool{true, true, false, true, true, false}, affectedRecords(original, redacted))

	// A third match repeats the shape: each clean record keeps its own copy
	// through the recursive prefix alignment.
	original = []string{"a0", "a1", "A", "b0", "b1", "A", "c0", "c1", "A"}
	redacted = []string{"X", "A", "Y", "A", "Z", "A"}
	assert.Equal(t, []bool{true, true, false, true, true, false, true, true, false},
		affectedRecords(original, redacted))
}

// TestAffectedRecords_TiePrefersTheSmallestMergedPrefix pins the duplicate
// tie the A,B,A,A,B shape creates: two spanning matches each collapse an A,B
// pair and the middle clean record pairs with a later copy, so candidates
// (k=2) and (k=3) tie on run and on surplus. The later original used to win
// the tie, and its prefix claimed the clean record merged into the first match
// while the covered record's copy was kept: the clean record was replaced with
// a marker and the covered one wrote its bytes back out (review finding on
// #10082). The anchor whose prefix absorbed the smaller merge wins now, so the
// copy is paired with the clean record and only the covered pairs are lost.
func TestAffectedRecords_TiePrefersTheSmallestMergedPrefix(t *testing.T) {
	original := []string{`{"v":"aaa"}`, `{"v":"bbb"}`, `{"v":"aaa"}`, `{"v":"aaa"}`, `{"v":"bbb"}`}
	redacted := []string{`{"v":"***"}`, `{"v":"aaa"}`, `{"v":"***"}`}
	assert.Equal(t, []bool{true, true, false, true, true}, affectedRecords(original, redacted))

	// The same shape without duplicates has nothing to mispair, and every
	// covered record is still lost.
	original = []string{`{"v":"aaa"}`, `{"v":"bbb"}`, `{"v":"ccc"}`, `{"v":"aaa"}`, `{"v":"bbb"}`}
	redacted = []string{`{"v":"***"}`, `{"v":"ccc"}`, `{"v":"***"}`}
	assert.Equal(t, []bool{true, true, false, true, true}, affectedRecords(original, redacted))
}

// match is not localized by a substring search a repeated record can fool. A
// later untouched copy must never stand in for a covered record: keeping the
// original bytes would write the spanning secret back out. Duplicates outside
// the changed region are still preserved.
func TestSanitizeJSONLines_RepeatedRecordsFailsClosed(t *testing.T) {
	const secret = `aaa"}` + "\n" + `{"v":"bbb`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	content := []byte(
		"{\"v\":\"aaa\"}\n" + // first half of the match
			"{\"v\":\"bbb\"}\n" + // second half of the match
			"{\"v\":\"aaa\"}\n" + // untouched duplicate of record 1
			"{\"v\":\"ccc\"}\n" +
			"{\"v\":\"bbb\"}\n") // untouched duplicate of record 2

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), secret, "the spanning secret must not be reassembled")

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 5, "record count must not change")
	for _, line := range lines[:2] {
		assert.True(t, json.Valid([]byte(line)), "each replaced record must stay valid JSON: %s", line)
		assert.Contains(t, line, "output removed")
	}
	assert.Equal(t, `{"v":"aaa"}`, lines[2], "an untouched duplicate outside the change must survive")
	assert.Equal(t, `{"v":"ccc"}`, lines[3])
	assert.Equal(t, `{"v":"bbb"}`, lines[4], "an untouched duplicate outside the change must survive")
}

// TestSanitizeJSONLines_BodySplitAcrossRecordsCovered pins that a key body split
// over several records is neutralized in every record without changing the
// record count, so each surviving line is still valid JSON (#5705).
func TestSanitizeJSONLines_BodySplitAcrossRecordsCovered(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	content := []byte(
		"[\"" + begin + "\"]\n" +
			"[\"dfghjk\"]\n" +
			"[\"QWERTYuiop\"]\n" +
			"[\"" + end + "\"]\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), "dfghjkQWERTYuiop")

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 4, "record count must not change")
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each replaced record must stay valid JSON: %s", line)
		assert.Contains(t, line, "output removed")
	}
}

// TestSanitizeJSONLines_CleanDuplicateKeyRecordPreserved pins that a record with
// intentional duplicate keys is written back unchanged when it carries no
// secret, even though a later record in the stream is redacted (#5705).
func TestSanitizeJSONLines_CleanDuplicateKeyRecordPreserved(t *testing.T) {
	p := OutputPipeline()
	content := []byte("{\"a\":1,\"a\":2}\n{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	assert.NotEmpty(t, findings)
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.Equal(t, `{"a":1,"a":2}`, lines[0], "clean duplicate-key record must remain unchanged")
	assert.True(t, json.Valid([]byte(lines[1])))
	assert.NotContains(t, lines[1], "ghp_FAKEtesttoken")
}

// TestSanitizeJSONLines_PrivateKeyAcrossRecordsFailsClosed pins that a PEM
// block split over three records replaces all three.
func TestSanitizeJSONLines_PrivateKeyAcrossRecordsFailsClosed(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	content := []byte(fmt.Sprintf("[%q]\n[%q]\n[%q]\n", begin, "MIIEpAIBAAKCAQEA0123456789abcdefghijklmnop", end))

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, "private_key", findings[0].Name)
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3)
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)))
		assert.Contains(t, line, "output removed")
	}
}

// TestSanitizeJSONLines_RawMultilinePEMFailsClosed pins the same for a PEM
// block written as raw lines rather than JSON values.
func TestSanitizeJSONLines_RawMultilinePEMFailsClosed(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	content := []byte(fmt.Sprintf("%s\nMIIEpAIBAAKCAQEA0123456789abcdefghijklmnop\n%s\n", begin, end))

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, "private_key", findings[0].Name)
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3)
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)))
		assert.Contains(t, line, "output removed")
		assert.NotContains(t, line, "MIIEpAIBAAKCAQEA")
	}
}

// TestSanitizeJSONLines_DuplicateKeyEscapedSecretRedacted pins that an escaped
// secret in a record with duplicate keys is found by the token walk.
func TestSanitizeJSONLines_DuplicateKeyEscapedSecretRedacted(t *testing.T) {
	p := OutputPipeline()
	content := []byte("{\"a\":\"first\",\"a\":\"second\",\"password\":\"\\u0073\\u0065\\u0063\\u0072\\u0065\\u0074_password_1234\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	assert.NotEmpty(t, findings)
	line := strings.TrimSpace(string(out))
	assert.True(t, json.Valid([]byte(line)))
	assert.NotContains(t, line, "password_1234")
	assert.Contains(t, line, `"a":"first"`, "an earlier duplicate value must survive redaction")
	assert.Contains(t, line, `"a":"second"`, "the second duplicate value must survive redaction")
}

// TestSanitizeJSONLines_FramingSecretPreservesLineCount pins that a secret
// spanning one record's own framing is redacted without adding or removing
// lines.
func TestSanitizeJSONLines_FramingSecretPreservesLineCount(t *testing.T) {
	const secret = `","field2":"`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	content := []byte("{\"field1\":\"foo\",\"field2\":\"bar\"}\n{\"field3\":\"second record\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, 2, strings.Count(string(out), "\n"), "line count must remain exactly 2")
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.True(t, json.Valid([]byte(lines[0])))
	assert.True(t, json.Valid([]byte(lines[1])))
	assert.NotContains(t, lines[0], secret)
}

// TestSanitizeJSONLines_SingleRecordPrivateKeyRedactedInPlace pins that a key
// confined to one record is redacted rather than failed closed.
func TestSanitizeJSONLines_SingleRecordPrivateKeyRedactedInPlace(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	content := []byte(fmt.Sprintf("{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\",\"pem\":\"%s\\n%s\"}\n", begin, end))

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	assert.NotEmpty(t, findings)
	line := strings.TrimSpace(string(out))
	assert.True(t, json.Valid([]byte(line)))
	assert.Equal(t, 1, strings.Count(string(out), "\n"), "one record must stay one record")
	assert.NotContains(t, line, "ghp_FAKEtesttoken")
	assert.NotContains(t, line, "PRIVATE KEY-----")
	assert.Contains(t, line, "[REDACTED PRIVATE KEY]", "a key confined to one record is redacted in place")
}

// TestJSONLRecords pins the record identity used to decide whether a surviving
// record copy was rewritten: CRLF framing is stripped, blank lines are not
// records, and indentation is part of the record.
func TestJSONLRecords(t *testing.T) {
	data := []byte("a\nbb\r\n  indented \n\nlast")
	assert.Equal(t, []string{"a", "bb", "  indented ", "last"}, jsonlRecords(data))
	assert.Empty(t, jsonlRecords([]byte("\n\r\n  \n")))
}

// TestSanitizeJSONLines_CleanBOMRecordPreserved pins that a BOM-prefixed clean
// record is written back as it was while a later record in the same stream is
// redacted, and that the BOM itself survives (#5705).
func TestSanitizeJSONLines_CleanBOMRecordPreserved(t *testing.T) {
	p := OutputPipeline()
	bom := []byte("\ufeff")
	content := append(append([]byte{}, bom...), []byte(`{"event":"clean"}`+"\n")...)
	content = append(content, []byte("{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\n")...)

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, bytes.HasPrefix(out, bom), "the BOM must survive: %q", out)
	assert.Contains(t, string(out), `{"event":"clean"}`, "a clean BOM-prefixed record must be unchanged")
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
}

// TestSanitizeJSONDocument_CRLFNoStrayCarriageReturn pins that trailing CRLF
// framing is reproduced exactly, without a duplicated carriage return, on the
// unchanged and rewritten paths.
func TestSanitizeJSONDocument_CRLFNoStrayCarriageReturn(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"clean":  "{\"a\":\"x\"}\r\n",
		"secret": "{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, _, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			assert.NotContains(t, string(out), "\r\r", "no stray carriage return")
			assert.True(t, strings.HasSuffix(string(out), "}\r\n"), "CRLF framing must be preserved: %q", out)
		})
	}
}

// TestSanitizeJSONDocument_NormalizedMarkersAcrossMembersMasked pins that a block
// spanning members is detected even when no single marker is matched by a leaf
// pattern: the BEGIN marker carries an invisible character that normalization
// strips, and the body must not survive (#5705).
func TestSanitizeJSONDocument_NormalizedMarkersAcrossMembersMasked(t *testing.T) {
	p := OutputPipeline()
	end := pemEnd
	// U+200B inside the BEGIN marker: not a PEM block in any single form.
	doc := []byte(`{"begin":"-----\u200bBEGIN RSA` + " PRIVATE KEY-----\"" +
		`,"payload":"MIIEspanningkeymaterial0","end":"` + end + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), "MIIEspanningkeymaterial0")
}

// TestRewriteJSONTokens_RejectsUnusableInput pins that the token walk reports an
// error instead of returning partial bytes when it cannot tokenize the document
// or finds content after the top-level value. SanitizeJSONDocument turns that into
// a fail-closed error rather than writing unscanned bytes (#5705).
func TestRewriteJSONTokens_RejectsUnusableInput(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"truncated":       `{"a":`,
		"trailing value":  `{"a":1} {"b":2}`,
		"trailing token":  `{"a":1} 1`,
		"bad object head": `{1:2}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := rewriteJSONTokens([]byte(doc), p)
			require.Error(t, err, "rewriteJSONTokens must not accept %q", doc)
			assert.Nil(t, out)
			assert.Empty(t, findings)
		})
	}
}

// TestSanitizeJSONDocument_LeavesUnsupportedInputAlone pins that content the
// structural path cannot treat as one JSON document — invalid JSON, plain prose,
// empty input, several documents in a row — is returned unchanged with no
// findings, so the caller falls back to a text scan (#5705).
func TestSanitizeJSONDocument_LeavesUnsupportedInputAlone(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"not json":       `{"unterminated": `,
		"plain text":     "just prose",
		"empty":          "",
		"trailing value": `{"a":1}{"b":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			assert.Empty(t, findings)
			assert.Equal(t, doc, string(out), "an unsupported document must be returned unchanged")
		})
	}
}

// TestIsJSONLines pins multi-document detection.
func TestIsJSONLines(t *testing.T) {
	assert.True(t, IsJSONLines([]byte("{\"a\":1}\n{\"b\":2}\n")))
	assert.True(t, IsJSONLines([]byte("\ufeff{\"a\":1}\r\n{\"b\":2}\r\n")))
	assert.False(t, IsJSONLines([]byte("{\"a\":1}\n")), "single record is not a multi-document stream")
	assert.False(t, IsJSONLines([]byte("{\"a\":1}")), "single record without newline is not a stream")
	assert.False(t, IsJSONLines([]byte("{\"a\":1}\nnot json\n")), "stream with non-JSON line is rejected")
	assert.False(t, IsJSONLines([]byte("")), "empty content is not a stream")
}

// TestSanitizeJSONLines_NonJSONRecordsRedacted pins the text fallback for
// records that are not valid JSON.
func TestSanitizeJSONLines_NonJSONRecordsRedacted(t *testing.T) {
	p := OutputPipeline()
	content := []byte("plain Token: ghp_FAKEtesttoken000000000000000000000000\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
	assert.Equal(t, 1, strings.Count(string(out), "\n"), "line framing must be preserved")
}

// TestSanitizeJSONLines_PreservesBlankAndCleanRecords pins that blank lines and
// clean non-JSON records survive a stream that also contains a secret.
func TestSanitizeJSONLines_PreservesBlankAndCleanRecords(t *testing.T) {
	p := OutputPipeline()
	content := []byte("plain prose without secrets\n" +
		"\n" +
		"{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3, "blank lines and record count must be preserved")
	assert.Equal(t, "plain prose without secrets", lines[0])
	assert.Empty(t, lines[1])
	assert.NotContains(t, lines[2], "ghp_FAKEtesttoken")
}

// TestSanitizeJSONDocument_TextRedactionThatBreaksJSONFailsClosed pins that a
// framing-spanning secret whose in-place redaction would leave invalid JSON is
// replaced with a valid marker instead of corrupted syntax.
func TestSanitizeJSONDocument_TextRedactionThatBreaksJSONFailsClosed(t *testing.T) {
	// Spans the closing quote, comma and next key, so masking it breaks the
	// document.
	const secret = `"v1","k2"`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	doc := []byte(`{"k1":"v1","k2":"v2"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), secret)
	assert.Contains(t, string(out), "output removed")
}

// TestSanitizeJSONDocument_TopLevelScalars pins that scalar documents are
// handled without inventing structure.
func TestSanitizeJSONDocument_TopLevelScalars(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"number": "42",
		"true":   "true",
		"null":   "null",
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			assert.Empty(t, findings)
			assert.Equal(t, doc, string(out))
		})
	}
}

// TestSanitizeJSONLines_LastRecordWithoutNewline pins that a final record
// without a trailing newline is still sanitized and keeps its framing.
func TestSanitizeJSONLines_LastRecordWithoutNewline(t *testing.T) {
	p := OutputPipeline()
	content := []byte(`{"token":"ghp_FAKEtesttoken000000000000000000000000"}`)

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
	assert.False(t, strings.HasSuffix(string(out), "\n"), "no newline must be invented")
	assert.True(t, json.Valid(out), "the record must stay valid JSON: %s", out)
}

// TestSanitizeJSONLines_PreservesCRLFFraming pins that CRLF records keep their
// carriage returns across a rewrite.
func TestSanitizeJSONLines_PreservesCRLFFraming(t *testing.T) {
	p := OutputPipeline()
	content := []byte("{\"event\":\"clean\"}\r\n{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\r\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, 2, strings.Count(string(out), "\r\n"), "CRLF framing must be preserved")
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
}

// TestSanitizeJSONDocument_TrailingNewlinePreserved pins that a rewritten
// document keeps the file's own line framing.
func TestSanitizeJSONDocument_TrailingNewlinePreserved(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"lf":    "{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\n",
		"lf lf": "{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\n\n",
		"crlf":  "{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}\r\n",
		"none":  "{\"token\":\"ghp_FAKEtesttoken000000000000000000000000\"}",
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.NotContains(t, string(out), "ghp_FAKEtesttoken")

			want := map[string]string{"lf": "\n", "lf lf": "\n\n", "crlf": "\r\n", "none": ""}[name]
			assert.True(t, strings.HasSuffix(string(out), "}"+want), "trailing framing must be preserved: %q", out)
			assert.Equal(t, strings.Count(doc, "\n"), strings.Count(string(out), "\n"))
		})
	}
}

// TestSanitizeJSONDocument_CleanDuplicateKeyDocumentUnchanged pins that a
// duplicate-key document with nothing to redact is left byte-for-byte intact.
func TestSanitizeJSONDocument_CleanDuplicateKeyDocumentUnchanged(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a": 1, "a": 2}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	assert.Empty(t, findings)
	assert.Equal(t, string(doc), string(out), "a clean duplicate-key document must not be reformatted")
}

// TestSanitizeJSONDocument_DuplicateKeySensitiveLeafMasked pins that a value
// under a sensitive key is masked by the leaf walk even when the document also
// carries duplicate keys, and that the rewritten document stays valid. The value
// does not match a secret pattern, so the mask comes from the key, not from the
// rebuilt-document scan (which only runs whole-value patterns): this is the
// key-based leaf path, not the serialized-form raw-text path.
func TestSanitizeJSONDocument_DuplicateKeySensitiveLeafMasked(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"password": "secretvalue123", "dup": 1, "dup": 2}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, "json_field", findings[0].Name, "the mask must come from the sensitive key, not a value pattern")
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), "secretvalue123")
}

// TestSanitizeJSONDocument_DuplicateKeyWithSecretKey covers a duplicate-key
// document whose keys themselves carry a secret.
func TestSanitizeJSONDocument_DuplicateKeyWithSecretKey(t *testing.T) {
	p := OutputPipeline()
	const secret = "ghp_FAKEtesttoken000000000000000000000000"
	doc := []byte(`{"` + secret + `": 1, "` + secret + `": 2}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), secret)
}

// reviewResultSchemaPath is a pinned copy of the schema authored in
// fullsend-ai/agents (schemas/review-result.schema.json). Vendoring it ties these
// tests to the real constraints sanitization can break — the enums and patterns
// of the structural fields, additionalProperties false, and the required members
// — instead of a hand-maintained mirror that silently drifts when the upstream
// enum changes. The upstream repo, commit and path are recorded in
// testdata/review-result.schema.pin; re-vendor the schema together with that pin.
const reviewResultSchemaPath = "testdata/review-result.schema.json"

// reviewResultSchemaPinPath records the upstream revision and digest the
// vendored schema at reviewResultSchemaPath came from.
const reviewResultSchemaPinPath = "testdata/review-result.schema.pin"

// reviewResultSchema is the subset of the vendored schema the checks below use.
type reviewResultSchema struct {
	topLevel       map[string]bool
	findingMembers map[string]bool
	actions        []string
	severities     []string
	categories     []string
	repoPattern    string
	headSHAPattern string
	// actionRequirements maps each action to the members its allOf branch
	// requires, loaded from the schema rather than restated here.
	actionRequirements map[string][]string
}

// TestReviewResultSchemaPinMatchesVendoredSchema pins the vendored schema to the
// digest recorded in its pin file. The pin records upstream provenance by hand;
// without the digest nothing tied the vendored bytes to it, so a schema edited
// without re-vendoring — or a pin refreshed without the schema — kept passing
// with a fixture nobody meant to change. The digest makes the pair consistent:
// touching either file is now a deliberate two-file change (review finding on
// #10082).
func TestReviewResultSchemaPinMatchesVendoredSchema(t *testing.T) {
	raw, err := os.ReadFile(reviewResultSchemaPath)
	require.NoError(t, err, "the vendored review-result schema must be readable")
	pinRaw, err := os.ReadFile(reviewResultSchemaPinPath)
	require.NoError(t, err, "the review-result schema pin must be readable")

	var digest string
	for _, line := range strings.Split(string(pinRaw), "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "sha256="); ok {
			digest = after
		}
	}
	require.NotEmpty(t, digest, "the pin must record a sha256= digest of the vendored schema")
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), digest,
		"the vendored schema does not match its pin; re-vendor deliberately and refresh both files")
}

// loadReviewResultSchema reads the pinned schema and extracts the constraints
// from it, so the test cannot accept a category or member the real harness would
// reject.
func loadReviewResultSchema(t *testing.T) reviewResultSchema {
	t.Helper()
	raw, err := os.ReadFile(reviewResultSchemaPath)
	require.NoError(t, err, "the pinned review-result schema must be readable")

	var doc struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Defs       struct {
			Finding struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"finding"`
		} `json:"$defs"`
		AllOf []struct {
			If struct {
				Properties map[string]struct {
					Const string `json:"const"`
				} `json:"properties"`
			} `json:"if"`
			Then struct {
				Required []string `json:"required"`
			} `json:"then"`
		} `json:"allOf"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc), "the pinned review-result schema must decode")

	schema := reviewResultSchema{
		topLevel:           map[string]bool{},
		findingMembers:     map[string]bool{},
		actionRequirements: map[string][]string{},
	}
	for key := range doc.Properties {
		schema.topLevel[key] = true
	}
	for key := range doc.Defs.Finding.Properties {
		schema.findingMembers[key] = true
	}
	// The per-action requirements come from the schema's own allOf branches —
	// the same reasoning as the patterns below: a re-vendor that changes which
	// members an action needs, or adds an action, is followed here instead of
	// leaving a restated list validating the stale shape (review finding on
	// #10082). A branch keyed on something other than a single action const is
	// not an action requirement and is skipped.
	for _, branch := range doc.AllOf {
		if len(branch.If.Properties) != 1 {
			continue
		}
		for _, action := range branch.If.Properties {
			if action.Const == "" {
				continue
			}
			schema.actionRequirements[action.Const] = append(schema.actionRequirements[action.Const], branch.Then.Required...)
		}
	}
	require.NotEmpty(t, schema.actionRequirements, "the schema must state per-action requirements in its allOf branches; without them the action checks below would silently stop running")

	var action struct {
		Enum []string `json:"enum"`
	}
	require.NoError(t, json.Unmarshal(doc.Properties["action"], &action))
	schema.actions = action.Enum

	// Load the repo and head_sha patterns from the schema rather than restating
	// them here: a re-vendor that tightens a pattern would otherwise leave these
	// assertions validating the stale shape the vendoring comment exists to avoid.
	var repo, headSHA struct {
		Pattern string `json:"pattern"`
	}
	require.NoError(t, json.Unmarshal(doc.Properties["repo"], &repo))
	require.NoError(t, json.Unmarshal(doc.Properties["head_sha"], &headSHA))
	require.NotEmpty(t, repo.Pattern, "repo pattern must be present in the schema")
	require.NotEmpty(t, headSHA.Pattern, "head_sha pattern must be present in the schema")
	schema.repoPattern = repo.Pattern
	schema.headSHAPattern = headSHA.Pattern

	findingProps := doc.Defs.Finding.Properties
	schema.severities = findingProps["severity"].Enum
	schema.categories = findingProps["category"].Enum
	require.NotEmpty(t, schema.actions, "action enum must be present in the schema")
	require.NotEmpty(t, schema.severities, "severity enum must be present in the schema")
	require.NotEmpty(t, schema.categories, "category enum must be present in the schema")
	return schema
}

// assertReviewResultSchemaValid checks doc against the review-result schema
// constraints sanitization can break. A review the harness rejects is not posted,
// which is the #5705 outcome, so a fixture that survives sanitization has to still
// satisfy these.
func assertReviewResultSchemaValid(t *testing.T, doc []byte) {
	t.Helper()
	schema := loadReviewResultSchema(t)

	var result map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(doc, &result), "sanitized review must decode: %s", doc)

	for key := range result {
		assert.True(t, schema.topLevel[key], "unexpected top-level member %q", key)
	}

	var action string
	require.NoError(t, json.Unmarshal(result["action"], &action), "action is required")
	assert.Contains(t, schema.actions, action, "action must be one of the schema enums")

	var repo string
	require.NoError(t, json.Unmarshal(result["repo"], &repo), "repo is required")
	assert.Regexp(t, schema.repoPattern, repo, "repo must match the schema pattern")

	var prNumber int
	require.NoError(t, json.Unmarshal(result["pr_number"], &prNumber), "pr_number is required")
	assert.Positive(t, prNumber, "pr_number must be at least 1")

	// Every member the schema's allOf branch requires for this action must be
	// present and a string; findings is validated as a structure below. The
	// requirements are loaded from the schema, so a re-vendor that adds or drops
	// one is followed rather than silently missed (review finding on #10082).
	requirements := schema.actionRequirements[action]
	for _, member := range requirements {
		if member == "findings" {
			continue
		}
		raw, ok := result[member]
		require.True(t, ok, "%s requires %s", action, member)
		var value string
		require.NoError(t, json.Unmarshal(raw, &value), "%s requires %s to be a string", action, member)
		switch member {
		case "body":
			assert.NotEmpty(t, value, "body must be at least one character")
		case "head_sha":
			assert.Regexp(t, schema.headSHAPattern, value, "head_sha must match the schema pattern")
		case "reason":
			assert.NotEmpty(t, value, "reason must be at least one character")
		}
	}

	rawFindings, hasFindings := result["findings"]
	if !hasFindings {
		assert.NotContains(t, requirements, "findings", "%s requires findings", action)
		return
	}
	var findings []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rawFindings, &findings), "findings must be an array of objects")
	require.NotEmpty(t, findings, "findings must not be empty")

	for i, finding := range findings {
		for key := range finding {
			assert.True(t, schema.findingMembers[key], "finding %d has unexpected member %q", i, key)
		}
		var severity, category, file, description string
		require.NoError(t, json.Unmarshal(finding["severity"], &severity), "finding %d requires severity", i)
		require.NoError(t, json.Unmarshal(finding["category"], &category), "finding %d requires category", i)
		require.NoError(t, json.Unmarshal(finding["file"], &file), "finding %d requires file", i)
		require.NoError(t, json.Unmarshal(finding["description"], &description), "finding %d requires description", i)
		assert.Contains(t, schema.severities, severity, "finding %d severity must be one of the schema enums", i)
		assert.Contains(t, schema.categories, category, "finding %d category must be one of the schema enums", i)
		assert.NotEmpty(t, file, "finding %d file must be at least one character", i)
		assert.NotEmpty(t, description, "finding %d description must be at least one character", i)
	}
}

// TestSanitizeJSONDocument_ReviewResultStaysSchemaValid pins that a review
// result survives the structural rewrite with the shape the harness validates: a
// redaction must never rename a member, drop a required one, or rewrite an
// enum-valued field, or the harness rejects the result and the review is never
// posted (#5705).
func TestSanitizeJSONDocument_ReviewResultStaysSchemaValid(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{
		"action": "request-changes",
		"pr_number": 9699,
		"repo": "fullsend-ai/fullsend",
		"head_sha": "a7bfefc244c85ad55517f073cfe7af15d483c2b1",
		"body": "Two findings.",
		"findings": [
			{
				"severity": "high",
				"category": "secret-exposure",
				"file": "internal/cli/run.go",
				"line": 42,
				"description": "The token ghp_FAKEtesttoken000000000000000000000000 is written back."
			},
			{
				"severity": "low",
				"category": "doc-style",
				"file": "docs/guides/user/run-artifacts-and-private-data.md",
				"description": "The guide does not mention the marker."
			}
		]
	}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings, "the token must be reported")
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
	assertReviewResultSchemaValid(t, out)
}

// TestSanitizeJSONDocument_KeepsBOM pins that a document carrying a UTF-8 BOM is
// sanitized structurally and keeps its encoding mark. The BOM is not JSON
// whitespace, so without this the document falls through to the plain-text scan,
// which is the scan that cannot guarantee JSON syntax stays intact (#5705).
func TestSanitizeJSONDocument_KeepsBOM(t *testing.T) {
	p := OutputPipeline()
	bom := []byte("\ufeff")

	clean := append(append([]byte{}, bom...), []byte(`{"verdict":"approve"}`)...)
	out, findings, err := SanitizeJSONDocument(clean, p)
	require.NoError(t, err)
	assert.Empty(t, findings)
	assert.Equal(t, clean, out, "a clean BOM-prefixed document must be returned unchanged")

	dirty := append(append([]byte{}, bom...), []byte(`{"token":"ghp_FAKEtesttoken000000000000000000000000"}`)...)
	out, findings, err = SanitizeJSONDocument(dirty, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, bytes.HasPrefix(out, bom), "the BOM must survive the rewrite: %q", out)
	assert.True(t, json.Valid(bytes.TrimPrefix(out, bom)), "sanitized document must stay valid JSON: %s", out)
	assert.NotContains(t, string(out), "ghp_FAKEtesttoken")
}

// TestOutputRemoval_NoPlainTextReason pins that the plain-text marker the CLI no
// longer writes is not a recognized reason. A document that parses as JSON takes
// the structural path, so every remaining fail-closed reason is structural.
func TestOutputRemoval_NoPlainTextReason(t *testing.T) {
	reason, removed := OutputRemoval([]byte(`{"error":"output removed because text redaction would invalidate JSON"}`))
	assert.False(t, removed, "the removed plain-text marker must not be recognized")
	assert.Empty(t, reason)
}

// TestSanitizeJSONDocument_NormalizedSensitiveKeyMasksValue pins that a
// sensitive key obfuscated with a zero-width or fullwidth character is still
// recognized after sanitizeJSONKey writes its normalized spelling. Deciding
// sensitivity on the original key produced an explicit "password" field with an
// untouched opaque value, and the whole-value rescan does not apply json_field
// (#5705).
func TestSanitizeJSONDocument_NormalizedSensitiveKeyMasksValue(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"pass\u200bword":"opaque-value-12345","ｐａｓｓｗｏｒｄ":"another-opaque-1"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), "opaque-value-12345", "a normalized sensitive key must mask its value")
	assert.NotContains(t, string(out), "another-opaque-1", "a compatibility-obfuscated sensitive key must mask its value")
	assert.Contains(t, string(out), `"password":`, "the normalized key is written")
}

// TestSanitizeJSONLines_NormalizedSensitiveKeyMasksValue is the JSONL half: a
// record whose sensitive key is obfuscated must still mask its value.
func TestSanitizeJSONLines_NormalizedSensitiveKeyMasksValue(t *testing.T) {
	p := OutputPipeline()
	content := []byte("{\"pass\\u200bword\":\"opaque-value-12345\"}\n" +
		"{\"event\":\"clean\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), "opaque-value-12345")
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 2, "record count must not change")
	assert.Equal(t, `{"event":"clean"}`, lines[1], "a clean record must survive")
}

// TestSanitizeJSONDocument_AuthorPathExemption pins that the structural path
// honours the #9944 exemption the text scan applies: an "author" member holding a
// codex agent path is not a credential, even though "author" contains "auth".
func TestSanitizeJSONDocument_AuthorPathExemption(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"author":"/root/agent_one/child","messages":[{"author":"/root/agent_one/child"}]}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "a codex agent path under author is exempt")
	assert.Equal(t, string(doc), string(out), "an exempt document must be returned unchanged")
}

// TestSanitizeJSONLines_AuthorPathExemption is the JSONL half of the #9944
// exemption: a codex transcript record is a JSON document and takes the
// structural path.
func TestSanitizeJSONLines_AuthorPathExemption(t *testing.T) {
	p := OutputPipeline()
	content := []byte("{\"author\":\"/root/agent_one/child\"}\n" +
		"{\"author\":\"/root/agent_two/child\"}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "codex agent paths under author are exempt")
	assert.Equal(t, string(content), string(out), "an exempt stream must be returned unchanged")
}

// TestSanitizeJSONDocument_MaskShapedRealSecretStillMasked pins that a real short
// credential that happens to look like a mask placeholder is still masked when it
// is the original value. isAlreadyMasked is only trusted for a value this scan
// rewrote; otherwise an eight-character password ending in "..." and a backslash
// was written back unchanged (#5705).
func TestSanitizeJSONDocument_MaskShapedRealSecretStillMasked(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"password":"abcd...\\"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), "abcd...", "a real secret shaped like a placeholder must still be masked")
}

// TestSanitizeJSONDocument_SpaceDicedBodyFailsClosed pins that a PEM body diced
// into space-separated groups does not read as prose. The groups never form an
// eight-character run and the line carrying them has interior whitespace, so
// pemBodyHasKeyMaterial used to skip the line whole and the span kept its
// markers and recoverable material (review finding on #10082). A
// whitespace-carrying line is now judged by its stripped material first, so the
// document fails closed with or without a prose member beside the dicing.
func TestSanitizeJSONDocument_SpaceDicedBodyFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const body = "MIIE pAIB AAKC AQEA 0123 4567 89ab cdef ghij klmn"
	for name, doc := range map[string][]byte{
		"diced line":                     []byte(`{"a":"` + pemBegin + `","b":"` + body + `","c":"` + pemEnd + `"}`),
		"prose member beside the dicing": []byte(`{"a":"` + pemBegin + `","note":"this is fine here","b":"` + body + `","c":"` + pemEnd + `"}`),
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument(doc, p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			reason, removed := OutputRemoval(out)
			require.True(t, removed, "a space-diced body must fail the document closed: %s", out)
			assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
			assert.NotContains(t, string(out), "pAIB", "a diced group must not survive: %s", out)
			assert.NotContains(t, string(out), "89ab", "a diced group must not survive: %s", out)
		})
	}
}

// TestSanitizeJSONDocument_ProsePaddedChunksFailsClosed pins the padded form of
// the dicing: every body leaf carries a prose word beside its chunk, so the
// line's stripped material is half prose and no group reaches the run minimum
// (review finding on #10082). The short majority-non-lowercase fragments of a
// whitespace-carrying line now pool, so the document fails closed.
func TestSanitizeJSONDocument_ProsePaddedChunksFailsClosed(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `","note":"this is fine here",` +
		`"p1":"part: MIIE","p2":"part: owIB","p3":"part: AAKC","p4":"part: AQEA","z":"` + pemEnd + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a prose-padded dicing must fail the document closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	for _, chunk := range []string{"MIIE", "owIB", "AAKC", "AQEA"} {
		assert.NotContains(t, string(out), chunk, "a padded chunk must not survive: %s", out)
	}
}

// TestSanitizeJSONDocument_DilutedChunkPoolFailsClosed pins that padding a
// diced body with a list of short lowercase words — one word to a line, so
// every padding line is solid and short — cannot dilute the pool: those lines
// used to enter the pool unconditionally, and with enough of them the pool's
// majority flipped to lowercase, pooledShape rejected the chunks, and the block
// read as prose and came back with every chunk intact (review finding on
// #10082). The pool now takes only chunk-shaped material, so the chunks alone
// decide its majority. The chunks are digit-free and the padding words long
// enough that the positional join cannot decide the span in either direction.
func TestSanitizeJSONDocument_DilutedChunkPoolFailsClosed(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `","note":"this note splits runs",` +
		`"c":["MII","padding","IBA","padding","AAK","padding","CAQ","padding",` +
		`"AMI","padding","BQI","padding"],"z":"` + pemEnd + `"}`)

	out, _, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a diluted dicing must fail the document closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	for _, chunk := range []string{"MII", "IBA", "AAK", "CAQ", "AMI", "BQI"} {
		assert.NotContains(t, string(out), chunk, "a chunk must not survive: %s", out)
	}
}

// TestSanitizeJSONDocument_HexDicedBesideRealChunksFailsClosed pins the
// hexadecimal half of the pool's reach: hex characters are valid base64, so a
// dicing whose bulk spells hex after short non-hex prefix chunks passed neither
// shape test before — the hex gate kept every hex fragment out of the pool, the
// non-hex prefixes alone stayed under sixteen characters, and the block was
// exempted as prose with its recoverable material (review finding on #10082).
// Chunk-shaped hex now counts toward the pool's bound, and any real chunk
// pooling beside it fails the span closed.
func TestSanitizeJSONDocument_HexDicedBesideRealChunksFailsClosed(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `","note":"this is fine here",` +
		`"p1":"part: MII","p2":"part: DE05","p3":"part: A31E","p4":"part: 9F7C",` +
		`"p5":"part: 4B6D","p6":"part: 8E12","p7":"part: 0C5A","p8":"part: F3B9",` +
		`"z":"` + pemEnd + `"}`)

	out, _, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a hex-shaped dicing beside real chunks must fail closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	for _, chunk := range []string{"MII", "DE05", "A31E", "9F7C", "4B6D", "8E12", "0C5A", "F3B9"} {
		assert.NotContains(t, string(out), chunk, "a hex-shaped chunk must not survive: %s", out)
	}

	// The quoted-hash faces of the exemption hold: a sentence carrying short
	// uppercase hex words, with nothing chunk-shaped pooling beside them,
	// still reads as prose, and lowercase hex never counts at all.
	clean := []byte(`{"a":"` + pemBegin + `",` +
		`"note":"the ids CA FE BE EF cafe babe keep the pids straight here",` +
		`"z":"` + pemEnd + `"}`)
	out, findings, err := SanitizeJSONDocument(clean, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "a sentence quoting hex words is not a split key")
	assert.JSONEq(t, string(clean), string(out))
}

// TestSanitizeJSONDocument_ThreeCharPaddedChunksFailsClosed pins that the
// padded dicing cannot shrink its chunks out of the fragment pool: the pool's
// gate used to admit fragments of four through seven characters, so a body
// diced into three-character chunks never reached the pool however much of it
// there was — beyond the sub-bound residue the exemption declares, which is
// about pooled material staying under sixteen characters, not about material
// the pool never sees (review finding on #10082). The gate now carries the
// chunk shape alone — two non-lowercase characters — so the chunks pool past
// the bound and the document fails closed.
// TestSanitizeJSONDocument_HexEncodedBodyFailsClosed pins the whole-hex half of
// the split-PEM pre-check: hex characters are valid base64, so a body
// hex-encoded across leaves reads as nothing but hashes to the line tests, each
// long hex line skipped as an ID — and with one prose sentence arming the
// exemption, the document held a complete recoverable key and came back intact
// (review finding on #10082, regression vs main on the text path). The
// whole-hex rule re-weighs a hex mass at a body's scale as encoded material, so
// the document fails closed; the quoted-hash face of the exemption keeps a
// prose SHA mention intact, because one hash is far below a body's mass and
// sits as a minority of the span's material.
func TestSanitizeJSONDocument_HexEncodedBodyFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const hexline = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	doc := []byte(`{"a":"` + pemBegin + `","note":"this is the key we found",` +
		`"h1":"` + hexline + `","h2":"` + hexline + `","z":"` + pemEnd + `"}`)

	out, _, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a hex-encoded body across leaves must fail the document closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	assert.NotContains(t, string(out), hexline, "the encoded body must not survive: %s", out)

	// A prose mention quoting one commit SHA stays byte for byte: the hash is
	// below a body's whole-hex mass and sits among the sentence's words.
	sha := "abc123def456abc123def456abc123def456abc12"
	clean := []byte(`{"a":"` + pemBegin + `",` +
		`"note":"the commit abc123 is ` + sha + ` in this line","z":"` + pemEnd + `"}`)
	out, findings, err := SanitizeJSONDocument(clean, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "a mention quoting one SHA is not key material")
	assert.Equal(t, string(clean), string(out), "the mention must come back byte for byte")
}

// TestSanitizeJSONDocument_PaddedHexBodyFailsClosed pins the whole-hex rule
// against dilution: the share bound once compared the hex mass against every
// material byte the markers bracketed, so padding a hex-encoded body with
// roughly half as much lowercase prose pushed the share below the threshold
// and exempted the body (review finding on #10082). The share is now taken
// over the material the chunk gates admitted — the pool and the counted hex —
// never the prose the pool gate exists to ignore, so padding cannot rescue a
// body-scale hex mass; a prose line quoting one SHA stays intact, because
// forty hex characters never reach minHexBodyChars.
func TestSanitizeJSONDocument_PaddedHexBodyFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const hexline = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	doc := []byte(`{"a":"` + pemBegin + `",` +
		`"n1":"this is one padding line of prose",` +
		`"n2":"and here is some more padding friends",` +
		`"c1":"` + hexline + `","c2":"` + hexline + `",` +
		`"n3":"enough lowercase words to try diluting the share",` +
		`"z":"` + pemEnd + `"}`)

	out, _, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a padded hex body must fail the document closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	assert.NotContains(t, string(out), hexline, "the encoded body must not survive: %s", out)
}

func TestSanitizeJSONDocument_ThreeCharPaddedChunksFailsClosed(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `","note":"this is fine here",` +
		`"p1":"part: MII","p2":"part: Eow","p3":"part: IBA","p4":"part: AAK",` +
		`"p5":"part: CAQ","p6":"part: AwJ","p7":"part: DAQ","p8":"part: ABE","z":"` + pemEnd + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a three-character padded dicing must fail the document closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	for _, chunk := range []string{"MII", "Eow", "IBA", "AAK", "CAQ", "AwJ", "DAQ", "ABE"} {
		assert.NotContains(t, string(out), chunk, "a three-character chunk must not survive: %s", out)
	}
}

// TestSanitizeJSONDocument_BodyChunksSplitAcrossObjectKeysFailsClosed pins the
// regression a reviewer found: a PEM body split into short chunks stored in
// separate object members lost its markers but kept every chunk, because each
// intervening key flushed the joined-run test. Object keys are structure and never
// join the run, but they must not break it either (#5705).
//
// At this commit the document is not joined member by member: the failed join
// leaves a private-key block the backstop cannot mask in place, so the whole
// document fails closed and no chunk survives. #10084's decoded-view-before-rewrite
// walk turns this into per-member masking and replaces this test with the
// per-member assertions.
func TestSanitizeJSONDocument_BodyChunksSplitAcrossObjectKeysFailsClosed(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	doc := []byte(`{"` + begin + `":"MIIEowIB","k1":"AAKCAQEA","k2":"x9Kq2Lm","` + end + `":"tail"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "the document must fail closed at this commit: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	for _, chunk := range []string{"MIIEowIB", "AAKCAQEA", "x9Kq2Lm"} {
		assert.NotContains(t, string(out), chunk, "a body chunk must not survive")
	}
	assert.NotContains(t, string(out), "BEGIN RSA")
	assert.NotContains(t, string(out), "END RSA")
}

// TestSanitizeJSONDocument_SplitPEMUnderSensitiveKeyFailsClosed pins that a
// split private-key block is caught even when one of its markers sits under a
// sensitive-named key. The leaf walk masks that marker, so the rebuilt-document
// backstop that runs after the walk saw only the body and the surviving marker
// and returned the recoverable key material in clear text (review finding on
// #10082). The pre-walk check on the raw bytes fails the document closed.
func TestSanitizeJSONDocument_SplitPEMUnderSensitiveKeyFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const body = "MIIEowIBAAKCAQEA"
	for name, doc := range map[string]string{
		"begin under sensitive key": `{"password":"` + pemBegin + `","b":"` + body + `","c":"` + pemEnd + `"}`,
		"end under sensitive key":   `{"a":"` + pemBegin + `","b":"` + body + `","password":"` + pemEnd + `"}`,
		"both under sensitive keys": `{"password":"` + pemBegin + `","body":"` + body + `","token":"` + pemEnd + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			_, removed := OutputRemoval(out)
			require.True(t, removed, "the document must fail closed: %s", out)
			assert.NotContains(t, string(out), body, "key material must not survive")
		})
	}
}

// TestSanitizeJSONDocument_MarkersMentionedInSeparateFindingsStayIntact pins
// that the split-PEM pre-check does not drop a document whose fields only quote
// the BEGIN and END markers as prose. A review of PEM-handling code routinely
// names both markers in two findings; joining the decoded leaves put a match
// across them, and the pre-check failed the whole document closed even though it
// held no key material, losing the review once the sanitizer is wired in (review
// finding on #10082).
func TestSanitizeJSONDocument_MarkersMentionedInSeparateFindingsStayIntact(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"findings":[{"body":"The parser checks for the ` + pemBegin +
		` header."},{"body":"It never checks for the ` + pemEnd +
		` footer, so truncated files pass."}],"summary":"ok"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "prose that names the markers is not key material")
	assert.Equal(t, string(doc), string(out), "a clean document must come back byte for byte")
	_, removed := OutputRemoval(out)
	assert.False(t, removed, "prose mentioning the markers must not fail the document closed: %s", out)
}

// TestSanitizeJSONDocument_ProseMentionUnderSensitiveKeyStaysIntact pins that
// a review quoting both PEM markers around a sensitive-named member keeps its
// markers and raises no private_key finding. The pre-walk view classifies the
// span as prose, but the leaf walk masks the prose under the sensitive key, so
// the rebuilt-document backstop saw a marker-to-marker span with no prose left
// and failed the whole document closed — while the same document with the
// middle member named "note" came back byte for byte, because nothing masked
// its prose (review finding on #10082). The prose decision from the pre-walk
// view is now carried to the backstop: a rebuilt match covering the same
// leaves as a prose-classified view match is the mention reshaped by masking,
// so its markers are held out of the whole-value scan instead.
func TestSanitizeJSONDocument_ProseMentionUnderSensitiveKeyStaysIntact(t *testing.T) {
	p := OutputPipeline()
	for name, tc := range map[string]struct{ doc, want string }{
		"marker leaves": {
			doc:  `{"a":"` + pemBegin + `","password":"some prose here","z":"` + pemEnd + `"}`,
			want: `{"a":"` + pemBegin + `","password":"some...","z":"` + pemEnd + `"}`,
		},
		"markers quoted in prose": {
			doc:  `{"a":"quote ` + pemBegin + ` here","password":"some prose here","c":"quote ` + pemEnd + ` there"}`,
			want: `{"a":"quote ` + pemBegin + ` here","password":"some...","c":"quote ` + pemEnd + ` there"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(tc.doc), p)
			require.NoError(t, err)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			assert.Equal(t, tc.want, string(out), "the mention must survive with only the sensitive value masked")
			require.Len(t, findings, 1, "only the sensitive value is a finding")
			assert.Equal(t, "json_field", findings[0].Name, "a prose mention is not key material")
			_, removed := OutputRemoval(out)
			assert.False(t, removed, "a prose mention must not fail the document closed: %s", out)
		})
	}
	// The same document with a non-sensitive middle member always came back
	// byte for byte, because nothing masked the prose: the contrast that made
	// the fail-closed path a false positive.
	doc := `{"a":"` + pemBegin + `","note":"some prose here","z":"` + pemEnd + `"}`
	out, findings, err := SanitizeJSONDocument([]byte(doc), p)
	require.NoError(t, err)
	assert.Empty(t, findings, "prose that names the markers is not key material")
	assert.Equal(t, doc, string(out), "a clean document must come back byte for byte")
}

// TestSanitizeJSONDocument_RuntimeSecretOverlappingProseMentionIsMasked pins
// the order of the document backstop's passes: registered runtime values are
// masked against the unmodified bytes, and only what they leave runs under the
// prose-mention guard. The guard holds a mentioned block out of the
// private-key scan by replacing its leading marker with a sentinel, so a
// registered value that spans JSON framing and overlaps that marker could no
// longer be found in the guarded bytes — both whole-value scans reported
// nothing, the document was called clean, and it came back byte for byte with
// the secret in it (review finding on #10082). Masking first still leaves the
// guard exactly as wide for content that is not a secret, which the
// prose-mention tests above and the unrelated-secret test below pin.
func TestSanitizeJSONDocument_RuntimeSecretOverlappingProseMentionIsMasked(t *testing.T) {
	secret := pemBegin + `","note":"never put`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `",` +
		`"note":"never put secrets in prose between markers friend",` +
		`"z":"` + pemEnd + ` nothing to see"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings, "a registered runtime value must produce a finding")
	assert.True(t, json.Valid(out), "the masked document must stay valid: %s", out)
	assert.NotContains(t, string(out), secret, "the runtime secret must be masked: %s", out)
	assert.Contains(t, string(out), "***", "the mask replaces the secret: %s", out)
	assert.NotContains(t, string(out), "never put secrets",
		"the tail the mask swallowed the framing of must not survive: %s", out)
}

// TestSanitizeJSONDocument_ProseMentionWithUnrelatedRuntimeSecretStaysIntact
// pins that moving the runtime pass ahead of the prose guard did not narrow
// the guard: with a registered value the mention does not carry, the whole
// document is still exempt and comes back exactly as received.
func TestSanitizeJSONDocument_ProseMentionWithUnrelatedRuntimeSecretStaysIntact(t *testing.T) {
	registerTestRuntimeSecrets(t, "not-in-this-document-at-all-42")

	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `",` +
		`"note":"never put a key like this at home friend",` +
		`"z":"` + pemEnd + ` mentioned once"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "a mention with no secret is not key material")
	assert.Equal(t, string(doc), string(out), "the mention must come back byte for byte")
}

// TestSanitizeJSONDocument_EscapedProseSeparatorsStayIntact pins that a
// mention whose prose separators are JSON escapes is not read as a key by the
// rebuilt-document backstop. The leaf value decodes to tab- and
// newline-separated words, which the pre-walk view and the leaf scan both read
// as prose; the rebuilt document re-encodes them as \t and \n escapes, where
// they no longer match the word rule, so the backstop used to fail the
// document closed for a mention that holds no key (review finding on #10082).
// The carried prose decision — the view classified the span, a single leaf
// here, as prose — exempts the rebuilt match too, and the document comes back
// byte for byte.
func TestSanitizeJSONDocument_EscapedProseSeparatorsStayIntact(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `\nsome\tprose\there\n` + pemEnd + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "escaped prose separators are not key material")
	assert.Equal(t, string(doc), string(out), "a clean document must come back byte for byte")
	_, removed := OutputRemoval(out)
	assert.False(t, removed, "a mention with escaped separators must not fail the document closed: %s", out)
}

// TestSanitizeJSONDocument_RebuiltPEMSpanPastMaskedMarkerFailsClosed pins the
// other face of the carried prose decision, and the reason the post-walk
// private-key branch reports. The first mention's END marker sits under a
// sensitive-named key, so the walk masks it and the rebuilt scan pairs the
// mention's BEGIN with a later END, spanning a body chunk the pre-walk view
// never classified — its own match ended at the masked marker. Exempting that
// rebuilt match would return the chunk in clear text, so the leaf-range
// mismatch leaves it to the scan, and the document fails closed naming the
// split key rather than the generic invalid-JSON marker the branch used to
// return (review finding on #10082).
func TestSanitizeJSONDocument_RebuiltPEMSpanPastMaskedMarkerFailsClosed(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `","password":"some prose here","token":"` + pemEnd +
		`","body":"MIIEowIBAAKCAQEA","z":"` + pemEnd + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "a removal marker must stay valid JSON: %s", out)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a rebuilt pairing the view never judged must fail closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	assert.NotContains(t, string(out), "MIIEowIBAAKCAQEA", "a body chunk between mentions must not survive")
	assert.NotContains(t, string(out), "PRIVATE KEY-----", "the markers must not survive a fail-closed document")
}

// TestSanitizeJSONDocument_RedactedNumberDisablesProseExemption pins that the
// carried prose decision only exempts a rebuilt match while the rebuilt
// document's string tokens still correspond to the pre-walk view's leaves one
// for one. A redacted number is rewritten as a string, which adds a leaf and
// shifts every later index, so the exemption is disabled and the mention
// fails closed rather than exempting a span a shifted range could misidentify
// (review finding on #10082). The document is a false positive either way;
// failing it closed is the price of not exempting key material that a shift
// could land on a prose-classified range.
func TestSanitizeJSONDocument_RedactedNumberDisablesProseExemption(t *testing.T) {
	registerTestRuntimeSecrets(t, "12345678")
	p := OutputPipeline()
	doc := []byte(`{"n":12345678,"a":"` + pemBegin + `","password":"some prose here","z":"` + pemEnd + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a mention whose leaf correspondence is broken must fail closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	assert.NotContains(t, string(out), "PRIVATE KEY-----", "the markers must not survive a fail-closed document")
}

// TestSanitizeJSONDocument_ShortBodyChunksUnderMultiwordKeysFailsClosed pins
// that a two-word object key or leaf between the markers does not make a span of
// real body chunks read as prose. The prose exemption requires three alphabetic
// words, so "part one" is a field name rather than a sentence, and the chunks of
// a split key still fail the document closed (review finding on #10082).
func TestSanitizeJSONDocument_ShortBodyChunksUnderMultiwordKeysFailsClosed(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"multiword keys": `{"a":"` + pemBegin + `","part one":"MIIEowIB","part two":"AAKCAQEA","z":"` + pemEnd + `"}`,
		"prose leaf":     `{"lines":["` + pemBegin + `","some prose","MIIEowIB","AAKCAQEA","` + pemEnd + `"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			_, removed := OutputRemoval(out)
			require.True(t, removed, "a split key must fail the document closed: %s", out)
			for _, chunk := range []string{"MIIEowIB", "AAKCAQEA"} {
				assert.NotContains(t, string(out), chunk, "a body chunk must not survive")
			}
		})
	}
}

// TestSanitizeJSONDocument_ShortBodyChunksBesideThreeWordProseFailsClosed pins
// that the prose exemption does not apply just because a three-word sentence sits
// between the markers. Three words is the word rule's threshold, so the span does
// read as prose, but the exemption also requires that no material in the span is
// key-shaped: "MIIEowIB" is majority uppercase like the "MII…" prefix every DER
// key body starts with, and a lowercase chunk that mixes letters and digits —
// hex excluded, since a hex run is a hash rather than base64, see
// TestSanitizeJSONDocument_CommitSHABetweenProseMarkersStaysIntact — carries the
// other shape, so chunks beside real prose still fail the document closed and no
// chunk survives (review finding on #10082).
func TestSanitizeJSONDocument_ShortBodyChunksBesideThreeWordProseFailsClosed(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"three-word key":  `{"a":"` + pemBegin + `","part one and two":"MIIEowIB","also chunk two":"AAKCAQEA","z":"` + pemEnd + `"}`,
		"three-word leaf": `{"lines":["` + pemBegin + `","some prose here","MIIEowIB","AAKCAQEA","` + pemEnd + `"]}`,
		"mixed chunk":     `{"lines":["` + pemBegin + `","some prose here","ow1b2c3d4e5f6g7h","` + pemEnd + `"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			reason, removed := OutputRemoval(out)
			require.True(t, removed, "a split key must fail the document closed: %s", out)
			assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
			for _, chunk := range []string{"MIIEowIB", "AAKCAQEA", "ow1b2c3d4e5f6g7h"} {
				assert.NotContains(t, string(out), chunk, "a body chunk must not survive")
			}
		})
	}
}

// TestSanitizeJSONDocument_ShortDicedChunksBesideProseFailsClosed pins that a
// body diced across leaves into chunks too short for the single-run test does
// not read as prose just because a three-word sentence sits beside it. The
// chunks reassemble when the short materials of consecutive solid lines are
// joined, and the join is shape-tested as one piece: four four-character chunks
// spell "MIIEowIBAAKCAQEA" (review finding on #10082). A slash-bearing body
// line whose '/'-separated segments are each below the run minimum is the same
// shape at line level: its material is judged whole rather than fragmented at
// each '/' the run class excludes (review finding on #10082).
func TestSanitizeJSONDocument_ShortDicedChunksBesideProseFailsClosed(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"four-character chunks":  `{"lines":["` + pemBegin + `","some prose here","MIIE","owIB","AAKC","AQEA","` + pemEnd + `"]}`,
		"three-character chunks": `{"lines":["` + pemBegin + `","some prose here","MII","Eow","IB","AAK","CAQ","EA1","` + pemEnd + `"]}`,
		"slash-bearing line":     `{"lines":["` + pemBegin + `","some prose here","MIIEow+/AKCAQEA","` + pemEnd + `"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			reason, removed := OutputRemoval(out)
			require.True(t, removed, "diced key material must fail the document closed: %s", out)
			assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
			for _, chunk := range []string{"MIIE", "owIB", "AAKC", "AQEA", "MII", "Eow", "AKCAQEA", "MIIEow"} {
				assert.NotContains(t, string(out), chunk, "a diced body chunk must not survive")
			}
		})
	}
}

// TestSanitizeJSONDocument_NonRSABodiesAreNotProse pins the prose exemption
// against key types whose bodies do not begin with the RSA-shaped "MII…"
// prefix: the comments on the shape tests once justified the majority
// non-lowercase test with "every DER-encoded key body begins with MII", which
// holds only for RSA-sized DER — EC SEC1 keys open "MHcC", Ed25519 PKCS#8 keys
// "MC4C", and OpenSSH bodies are not DER at all. The load-bearing property is
// that base64 of random bytes is about 59% non-lowercase for every key type,
// and these bodies must read as key material through it: solid full bodies
// fail the document closed when split across leaves beside a prose arm, and a
// body diced into prose-padded chunks pools past the bound the way RSA chunks
// do (review finding on #10082).
func TestSanitizeJSONDocument_NonRSABodiesAreNotProse(t *testing.T) {
	p := OutputPipeline()
	ed25519 := "MC4CAQAwBQYDK2VwBCIEIK" + "x2Z0hVwkpXu1Sbwko5mLIihFpCMD"
	ecSec1 := "MHcCAQEEI" + "Gf7gk8mLpXq1Sbwko5mLIihFpYz9n4R3VTEST"
	openssh := "b3BlbnNzaC1rZXktdjEAAAAI" + "b3BlbnNzaC1rZXktdjEtAbCdEf9n4R3V"
	for name, body := range map[string]string{
		"ed25519 pkcs8": ed25519,
		"ec sec1":       ecSec1,
		"openssh":       openssh,
	} {
		t.Run(name, func(t *testing.T) {
			doc := []byte(`{"a":"` + pemBegin + `","note":"this is fine here",` +
				`"k":"` + body + `","z":"` + pemEnd + `"}`)
			out, _, err := SanitizeJSONDocument(doc, p)
			require.NoError(t, err)
			reason, removed := OutputRemoval(out)
			assert.True(t, removed, "a non-RSA body beside prose must fail closed: %s", out)
			assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
			assert.NotContains(t, string(out), body, "the body must not survive: %s", out)
		})
	}

	// A diced Ed25519 body, each chunk prose-padded, pools past the bound: the
	// chunks carry the majority-non-lowercase shape whatever the prefix.
	t.Run("ed25519 diced into padded chunks", func(t *testing.T) {
		doc := []byte(`{"a":"` + pemBegin + `","note":"this is fine here",` +
			`"p1":"part: MC4C","p2":"part: AQAw","p3":"part: BQYD","p4":"part: K2Vw",` +
			`"p5":"part: BCIE","z":"` + pemEnd + `"}`)
		out, _, err := SanitizeJSONDocument(doc, p)
		require.NoError(t, err)
		reason, removed := OutputRemoval(out)
		assert.True(t, removed, "a diced non-RSA body must fail closed: %s", out)
		assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
		for _, chunk := range []string{"MC4C", "AQAw", "BQYD", "K2Vw", "BCIE"} {
			assert.NotContains(t, string(out), chunk, "a chunk must not survive: %s", out)
		}
	})
}

// TestSanitizeJSONDocument_DicedChunkJoinBoundary pins where the joined-chunk
// test stops: sixteen joined characters of diced material beside three-word
// prose fail the document closed, fifteen do not. The bound is the same
// sixteen-character threshold the single-run letters-and-digits branch uses, and
// below it a handful of short chunks is indistinguishable from a list of short
// object keys — "MII", "Eow" and friends are not more telling than "body",
// "path", "note" until enough of them join to carry the shape of a body line.
// The residue is documented on pemBodyHasKeyMaterial: #10084 masks a split body
// member by member instead of trusting any join bound (review finding on
// #10082).
func TestSanitizeJSONDocument_DicedChunkJoinBoundary(t *testing.T) {
	p := OutputPipeline()
	fifteen := []string{"MII", "Eow", "IBA", "AAK", "CAQ"}
	require.Equal(t, 15, len(strings.Join(fifteen, "")))
	sixteen := []string{"MIIE", "owIB", "AAKC", "AQEA"}
	require.Equal(t, 16, len(strings.Join(sixteen, "")))
	quote := func(parts []string) string {
		quoted := []string{`"` + pemBegin + `"`, `"some prose here"`}
		for _, part := range parts {
			quoted = append(quoted, `"`+part+`"`)
		}
		return `{"lines":[` + strings.Join(quoted, ",") + `,"` + pemEnd + `"]}`
	}

	out, findings, err := SanitizeJSONDocument([]byte(quote(fifteen)), p)
	require.NoError(t, err)
	assert.Empty(t, findings, "fifteen joined characters are below the bound and read as prose")
	assert.Equal(t, quote(fifteen), string(out), "a clean document must come back byte for byte")

	out, findings, err = SanitizeJSONDocument([]byte(quote(sixteen)), p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "sixteen joined characters must fail the document closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	for _, chunk := range sixteen {
		assert.NotContains(t, string(out), chunk, "a diced body chunk must not survive")
	}
}

// TestSanitizeJSONDocument_InterleavedProseDicingFailsClosed pins that padding
// every chunk group with a three-word note does not keep each prose-reset join
// under the bound and thereby buy the prose exemption. The short materials are
// also pooled across the whole span, and the pool is tested with the
// conservative shape alone — majority non-lowercase and not hex — so an
// unmodified body carries its majority however it is diced, while a pooled list
// of ordinary lowercase keys does not (review finding on #10082).
func TestSanitizeJSONDocument_InterleavedProseDicingFailsClosed(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"lines":["` + pemBegin + `",` +
		`"some prose here","MIIE",` +
		`"more prose words","owIB",` +
		`"extra prose here","AAKC",` +
		`"final prose line","AQEA",` +
		`"` + pemEnd + `"]}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "a body diced around prose members must fail the document closed: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	for _, chunk := range []string{"MIIE", "owIB", "AAKC", "AQEA"} {
		assert.NotContains(t, string(out), chunk, "a diced body chunk must not survive")
	}
}

// TestSanitizeJSONDocument_PooledLowercaseKeysBetweenProseMarkersStayIntact is
// the other face of the pooled test: review output whose findings carry short
// lowercase field names and values between two prose mentions of the markers
// pools well past sixteen characters, yet the pool is majority lowercase and
// stays exempt, so the document comes back byte for byte (review finding on
// #10082).
func TestSanitizeJSONDocument_PooledLowercaseKeysBetweenProseMarkersStayIntact(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"findings":[{"d":"the ` + pemBegin + ` is checked here"},` +
		`{"d":"x","file":"a","line":"b","note":"c"},` +
		`{"d":"y","path":"e","type":"f","name":"g"},` +
		`{"d":"the ` + pemEnd + ` is checked there"}]}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "pooled lowercase keys are not key material")
	assert.Equal(t, string(doc), string(out), "a clean document must come back byte for byte")
	_, removed := OutputRemoval(out)
	assert.False(t, removed, "a review with ordinary keys must not fail the document closed: %s", out)
}

// TestSanitizeJSONDocument_CommitSHABetweenProseMarkersStaysIntact pins that a
// commit SHA quoted between two prose mentions of the markers does not fail the
// document closed. A full SHA is hexadecimal, and hexadecimal is not base64 key
// material: a hash is hex by construction while real key material draws from the
// whole base64 alphabet, so the SHA is skipped whether it sits inside a sentence
// or on a line of its own (review finding on #10082).
func TestSanitizeJSONDocument_CommitSHABetweenProseMarkersStaysIntact(t *testing.T) {
	p := OutputPipeline()
	const sha = "9f2c1a4e7b8d3c5a6e0f1a2b3c4d5e6f7a8b9c0d"
	for name, doc := range map[string]string{
		"sha inside prose": `{"findings":[{"body":"The ` + pemBegin + ` header is checked here"},` +
			`{"body":"Introduced in commit ` + sha + `, which regrouped the marker checks"},` +
			`{"body":"The ` + pemEnd + ` footer is checked there"}],"summary":"ok"}`,
		"sha on its own line": `{"lines":["` + pemBegin + `","some prose here","` + sha + `","` + pemEnd + `"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			assert.Empty(t, findings, "a commit SHA is not key material")
			assert.Equal(t, doc, string(out), "a clean document must come back byte for byte")
			_, removed := OutputRemoval(out)
			assert.False(t, removed, "a review that quotes a SHA must not fail the document closed: %s", out)
		})
	}
}

// TestSanitizeJSONDocument_PathOrIdentifierBetweenProseMarkersStaysIntact pins
// that a file path or a long Go identifier between two prose mentions of the
// markers is not mistaken for key material. Review output routinely carries
// either between findings, and neither is a PEM body: a path is broken by '/'
// and '.', and an identifier is shorter than a body line (review finding on
// #10082).
func TestSanitizeJSONDocument_PathOrIdentifierBetweenProseMarkersStaysIntact(t *testing.T) {
	p := OutputPipeline()
	for name, doc := range map[string]string{
		"file path": `{"findings":[{"d":"` + pemBegin + ` is checked here"},` +
			`{"file":"internal/security/jsonsanitize.go","d":"` + pemEnd + ` too"}]}`,
		"identifier": `{"findings":[{"d":"` + pemBegin + ` is checked here"},` +
			`{"d":"validatePrivateKeyPEMHeader","note":"` + pemEnd + ` too"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			assert.Empty(t, findings, "a path or identifier is not key material")
			assert.Equal(t, string(doc), string(out), "a clean document must come back byte for byte")
			_, removed := OutputRemoval(out)
			assert.False(t, removed, "a prose mention must not be removed: %s", out)
		})
	}
}

// TestSanitizeJSONDocument_LongPathBetweenProseMarkersStaysIntact pins that a
// path with no '.' or '_' is still not key material however long it is. The
// body-run class excludes '/', so a path is broken into its segments and only
// the segments are shape-tested; when the previous class still carried '/', a
// slash-joined path longer than the body-run bound read as one giant body line
// and failed the whole document closed (review finding on #10082).
func TestSanitizeJSONDocument_LongPathBetweenProseMarkersStaysIntact(t *testing.T) {
	p := OutputPipeline()
	// 47 characters of path with no '.', '_' or uppercase segment: long enough
	// to clear any whole-path body-run bound, while every segment stays short,
	// lowercase and digit-free.
	const longPath = "/home/agent/workspaces/sources/vendor/gopath/src"
	require.Greater(t, len(longPath), 40)
	for name, doc := range map[string]string{
		"dotless long path": `{"findings":[{"d":"` + pemBegin + ` is checked here"},` +
			`{"file":"` + longPath + `","d":"` + pemEnd + ` too"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			assert.Empty(t, findings, "a path is not key material however long")
			assert.Equal(t, string(doc), string(out), "a clean document must come back byte for byte")
			_, removed := OutputRemoval(out)
			assert.False(t, removed, "a prose mention must not be removed: %s", out)
		})
	}
}

// TestSanitizeJSONDocument_ProseMarkerBlockDoesNotUndoRuntimeSecret pins that
// the prose exemption cannot put a redacted runtime value back. The framing-
// spanning runtime value is masked by the whole-value scan; the private-key block
// that brackets readable prose is skipped rather than restored from the original
// bytes, so the masked value is not written back in clear text (review finding on
// #10082).
func TestSanitizeJSONDocument_ProseMarkerBlockDoesNotUndoRuntimeSecret(t *testing.T) {
	const secret = `header.","b":"It`
	registerTestRuntimeSecrets(t, secret)

	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + ` header.","b":"It mentions the whole ` + pemEnd + ` too"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings, "a framing-spanning runtime value must be reported")
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	assert.NotContains(t, string(out), secret, "the runtime value must not be written back")
	assert.Contains(t, string(out), "***", "the runtime value must stay masked")
}

// TestSanitizeJSONLines_MarkerProseInSeparateRecordsKept is the JSONL half of
// the prose-mention case: records that each quote one marker are left alone,
// while the same strings inside one document are already kept. Agent transcripts
// are JSONL, so failing the stream closed here would drop every record between
// two ordinary mentions of PEM headers once the sanitizer is wired in (review
// finding on #10082).
func TestSanitizeJSONLines_MarkerProseInSeparateRecordsKept(t *testing.T) {
	p := OutputPipeline()
	content := []byte(
		`{"d":"the header ` + pemBegin + ` is quoted here"}` + "\n" +
			`{"d":"and the footer ` + pemEnd + ` too"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	assert.Empty(t, findings, "prose that names the markers is not key material")
	assert.Equal(t, string(content), string(out), "clean records must come back byte for byte")
	assert.Empty(t, OutputRecordRemovals(out), "no record may be replaced for a prose mention")
}

// TestSanitizeJSONDocument_CompletePEMInOneLeafStaysLeafMasked pins that the
// pre-walk split check does not fire for a block that lives inside a single
// string: that document is rewritten leaf by leaf instead of failing closed.
func TestSanitizeJSONDocument_CompletePEMInOneLeafStaysLeafMasked(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"private_key":"` + pemBegin + `\nMIIEowIBAAKCAQEA\n` + pemEnd + `","clean":"keep"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	_, removed := OutputRemoval(out)
	assert.False(t, removed, "a block inside one leaf must be masked in place: %s", out)
	assert.NotContains(t, string(out), "MIIEowIBAAKCAQEA")
	assert.Contains(t, string(out), "keep")
}

// TestSanitizeJSONDocument_EscapedSplitPEMUnderSensitiveKeyFailsClosed pins that
// the pre-walk split check works on the decoded document, not the encoded bytes.
// A BEGIN marker written with a JSON escape (\u002d for its leading dash) is a
// literal marker once decoded but never appears as one in the raw bytes, so a
// check on the raw document missed it: the leaf walk then masked the sensitive
// value, destroying the marker, and the body survived (review finding on #10082).
func TestSanitizeJSONDocument_EscapedSplitPEMUnderSensitiveKeyFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const body = "MIIEowIBAAKCAQEA"
	// `\u002d` is the escaped leading dash of the marker; the marker text itself
	// stays split so the source carries no literal PEM header.
	const escapedBegin = `\u002d` + "----BEGIN RSA" + " PRIVATE KEY-----"
	const escapedEnd = `\u002d` + "----END RSA" + " PRIVATE KEY-----"
	for name, doc := range map[string]string{
		"escaped begin under sensitive key": `{"password":"` + escapedBegin + `","b":"` + body + `","c":"` + pemEnd + `"}`,
		"escaped end under sensitive key":   `{"a":"` + pemBegin + `","b":"` + body + `","password":"` + escapedEnd + `"}`,
		"both escaped under sensitive keys": `{"password":"` + escapedBegin + `","body":"` + body + `","token":"` + escapedEnd + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			_, removed := OutputRemoval(out)
			require.True(t, removed, "the document must fail closed: %s", out)
			assert.NotContains(t, string(out), body, "key material must not survive")
		})
	}
}

// TestSanitizeJSONDocument_ObfuscatedSplitPEMUnderSensitiveKeyFailsClosed pins
// that the pre-walk split check normalizes the decoded leaves the same way the
// leaf walk does. The walk strips invisible characters and folds compatibility
// forms before matching, so a BEGIN marker spelled with a zero-width space or a
// fullwidth dash is a literal marker to it: the walk masked the sensitive-named
// value carrying the marker, destroying it, and the body survived the
// rebuilt-document backstop because no BEGIN marker remained to match (review
// finding on #10082). The pre-walk check normalizes each leaf, so it sees the
// marker the walk would and fails the document closed.
func TestSanitizeJSONDocument_ObfuscatedSplitPEMUnderSensitiveKeyFailsClosed(t *testing.T) {
	p := OutputPipeline()
	const body = "MIIEowIBAAKCAQEA"
	// The obfuscated markers are assembled at run time so the source carries no
	// literal PEM header, and the zero-width space / fullwidth dash are written as
	// escapes so the break is visible.
	zeroWidthBegin := "-----\u200bBEGIN RSA" + " PRIVATE KEY-----"
	fullwidthBegin := "－－－－－BEGIN RSA" + " PRIVATE KEY-----"
	for name, doc := range map[string]string{
		"zero-width begin under sensitive key": `{"password":"` + zeroWidthBegin + `","b":"` + body + `","c":"` + pemEnd + `"}`,
		"fullwidth begin under sensitive key":  `{"password":"` + fullwidthBegin + `","b":"` + body + `","c":"` + pemEnd + `"}`,
		"zero-width end under sensitive key":   `{"a":"` + pemBegin + `","b":"` + body + `","password":"` + "-----\u200bEND RSA" + " PRIVATE KEY-----" + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, findings, err := SanitizeJSONDocument([]byte(doc), p)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
			_, removed := OutputRemoval(out)
			require.True(t, removed, "the document must fail closed: %s", out)
			assert.NotContains(t, string(out), body, "key material must not survive")
		})
	}
}

// TestSanitizeJSONDocument_CompleteEscapedPEMInOneLeafStaysLeafMasked pins that
// the decoded check does not fail a document closed when the whole block,
// escaped marker included, lives inside a single string: the walk masks it in
// place as before.
func TestSanitizeJSONDocument_CompleteEscapedPEMInOneLeafStaysLeafMasked(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"private_key":"` + `\u002d` + "----BEGIN RSA" + " PRIVATE KEY-----" + `\nMIIEowIBAAKCAQEA\n` + pemEnd + `","clean":"keep"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	_, removed := OutputRemoval(out)
	assert.False(t, removed, "a block inside one leaf must be masked in place: %s", out)
	assert.NotContains(t, string(out), "MIIEowIBAAKCAQEA")
	assert.Contains(t, string(out), "keep")
}

// TestSanitizeJSONDocument_ShortFragmentAfterBodyLineFailsClosed pins that a
// short final fragment beside a recognized body line does not survive, whether it
// is masked with the run or the document fails closed. At this commit the join
// leaves an unmaskable block and the document fails closed; #10084 restores
// per-member masking (#5705).
func TestSanitizeJSONDocument_ShortFragmentAfterBodyLineFailsClosed(t *testing.T) {
	p := OutputPipeline()
	longLine := "MIIEowIBAAKCAQEAx7Qz9restOfTheBodyWq1Ez"
	doc := []byte(`{"a":"` + pemBegin + `","b":"` + longLine + `","c":"AQAB","d":"` + pemEnd + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "the document must fail closed at this commit: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	assert.NotContains(t, string(out), longLine)
	assert.NotContains(t, string(out), "AQAB", "a short fragment beside a body line must not survive")
}

// TestSanitizeJSONDocument_PrefixedBodyFragmentsFailsClosed pins that body
// fragments embedded in surrounding text do not survive. The "part:" prefix and
// the whitespace used to break the run, so each 8-character fragment stayed below
// the material floor and survived after the markers were masked (#5705). At this
// commit the document fails closed; #10084 restores per-member masking.
func TestSanitizeJSONDocument_PrefixedBodyFragmentsFailsClosed(t *testing.T) {
	p := OutputPipeline()
	doc := []byte(`{"a":"` + pemBegin + `","b":"part: MIIEowIB","c":"part: AAKCAQEA","d":"` + pemEnd + `"}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "the document must fail closed at this commit: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	assert.NotContains(t, string(out), "MIIEowIB", "a prefixed body fragment must not survive")
	assert.NotContains(t, string(out), "AAKCAQEA", "a prefixed body fragment must not survive")
}

// TestSanitizeJSONDocument_BodyChunksWithLineFramingFailsClosed pins that a body
// split into short chunks that each carry the newline that ended the line does not
// survive. The whitespace is line framing, not body: it must not break the joined
// run, where each chunk on its own is below the material floor (#5705). At this
// commit the document fails closed; #10084 restores per-member masking.
func TestSanitizeJSONDocument_BodyChunksWithLineFramingFailsClosed(t *testing.T) {
	p := OutputPipeline()
	chunks := []string{`MIIEowIB\n`, `AAKCAQEA\n`, `x9Kq2Lm0\n`}
	quoted := []string{`"` + pemBegin + `"`}
	for _, chunk := range chunks {
		quoted = append(quoted, `"`+chunk+`"`)
	}
	quoted = append(quoted, `"`+pemEnd+`"`)
	doc := []byte(`{"lines":[` + strings.Join(quoted, ",") + `]}`)

	out, findings, err := SanitizeJSONDocument(doc, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.True(t, json.Valid(out), "sanitized JSON must stay valid: %s", out)
	reason, removed := OutputRemoval(out)
	require.True(t, removed, "the document must fail closed at this commit: %s", out)
	assert.Equal(t, RemovalReasonSplitPrivateKey, reason)
	assert.NotContains(t, string(out), "PRIVATE KEY-----")
	for _, chunk := range []string{"MIIEowIB", "AAKCAQEA", "x9Kq2Lm0"} {
		assert.NotContains(t, string(out), chunk, "a body chunk must not survive")
	}
}

// TestSanitizeJSONLines_ShortBodyChunksCovered is the record-level half of the
// short-chunk rule: a body stored one short chunk per array element between
// records carrying the markers loses every chunk, and the record count is kept
// (#5705).
func TestSanitizeJSONLines_ShortBodyChunksCovered(t *testing.T) {
	p := OutputPipeline()
	content := []byte(
		`{"note":"` + pemBegin + `"}` + "\n" +
			`["MII","Eow","IB","AAK","CAQ","EA"]` + "\n" +
			`{"note":"` + pemEnd + `"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	for _, chunk := range []string{"MII", "Eow", "IB", "AAK", "CAQ", "EA"} {
		assert.NotContains(t, string(out), `"`+chunk+`"`, "a short body chunk must not survive")
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3, "record count must not change")
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each replaced record must stay valid JSON: %s", line)
	}
}

// TestSanitizeJSONLines_ShortFragmentAfterBodyLineCovered is the record-level half
// of TestSanitizeJSONDocument_ShortFragmentAfterBodyLineFailsClosed: a short fragment
// beside a recognized body line must be covered with it (#5705).
func TestSanitizeJSONLines_ShortFragmentAfterBodyLineCovered(t *testing.T) {
	p := OutputPipeline()
	longLine := "MIIEowIBAAKCAQEAx7Qz9restOfTheBodyWq1Ez"
	content := []byte(
		`{"note":"` + pemBegin + `"}` + "\n" +
			`{"line":"` + longLine + `"}` + "\n" +
			`{"tail":"AQAB"}` + "\n" +
			`{"note":"` + pemEnd + `"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), longLine)
	assert.NotContains(t, string(out), "AQAB", "a short fragment beside a body line must not survive")
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 4, "record count must not change")
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each replaced record must stay valid JSON: %s", line)
	}
}

// TestSanitizeJSONLines_PrefixedBodyFragmentsCovered is the record-level half of
// TestSanitizeJSONDocument_PrefixedBodyFragmentsFailsClosed (#5705).
func TestSanitizeJSONLines_PrefixedBodyFragmentsCovered(t *testing.T) {
	p := OutputPipeline()
	content := []byte(
		`{"note":"` + pemBegin + `"}` + "\n" +
			`{"part":"part: MIIEowIB"}` + "\n" +
			`{"part":"part: AAKCAQEA"}` + "\n" +
			`{"note":"` + pemEnd + `"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.NotContains(t, string(out), "MIIEowIB", "a prefixed body fragment must not survive")
	assert.NotContains(t, string(out), "AAKCAQEA", "a prefixed body fragment must not survive")
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 4, "record count must not change")
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each replaced record must stay valid JSON: %s", line)
	}
}

// TestSanitizeJSONLines_BodyChunksWithLineFramingCovered is the record-level half
// of TestSanitizeJSONDocument_BodyChunksWithLineFramingFailsClosed: each middle record
// holds a short body chunk together with the newline that ended the line, and the
// framing must not stop the chunks from being joined and masked (#5705).
func TestSanitizeJSONLines_BodyChunksWithLineFramingCovered(t *testing.T) {
	p := OutputPipeline()
	content := []byte(
		`{"note":"` + pemBegin + `"}` + "\n" +
			`["MIIEowIB\n","AAKCAQEA\n","x9Kq2Lm0\n"]` + "\n" +
			`{"note":"` + pemEnd + `"}` + "\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	for _, chunk := range []string{"MIIEowIB", "AAKCAQEA", "x9Kq2Lm0"} {
		assert.NotContains(t, string(out), chunk, "a body chunk must not survive")
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3, "record count must not change")
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each replaced record must stay valid JSON: %s", line)
	}
}

// TestSanitizeJSONLines_BodyChunksSplitAcrossObjectKeysCovered is the JSONL half:
// a middle record whose body chunks are stored in separate object members must be
// replaced once the chunks are joined across the intervening keys.
func TestSanitizeJSONLines_BodyChunksSplitAcrossObjectKeysCovered(t *testing.T) {
	p := OutputPipeline()
	begin := pemBegin
	end := pemEnd
	content := []byte(
		"{\"" + begin + "\":1}\n" +
			"{\"a\":\"MIIEowIB\",\"b\":\"AAKCAQEA\",\"c\":\"x9Kq2Lm\"}\n" +
			"{\"" + end + "\":2}\n")

	out, findings, err := SanitizeJSONLines(content, p)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	for _, chunk := range []string{"MIIEowIB", "AAKCAQEA", "x9Kq2Lm"} {
		assert.NotContains(t, string(out), chunk, "a body chunk must not survive")
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, lines, 3, "record count must not change")
	for _, line := range lines {
		assert.True(t, json.Valid([]byte(line)), "each replaced record must stay valid JSON: %s", line)
		assert.Contains(t, line, "output removed")
	}
}

// The error return of SanitizeJSONDocument and SanitizeJSONLines is only
// reachable on a decoder limit after IsJSONDocument has accepted the bytes, and
// no input produces one: json.Valid and the token decoder share the same limits,
// so a document the decoder rejects is rejected before the structural path and
// falls back to the text scan. The wrap text ("could not sanitize JSON document"
// / "could not sanitize JSONL record") is therefore pinned at the CLI layer by
// TestScanOutputFiles_SanitizerErrorContainsFileAndContinues; that test ships
// with #10085 and injects the error through the sanitizer parameter rather than
// depending on a natural trigger.
