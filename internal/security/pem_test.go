package security

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Markers assembled so the fixtures do not look like keys to the scanners.
var (
	pemTestBegin = "-----BEGIN RSA " + "PRIVATE KEY-----"
	pemTestEnd   = "-----END RSA " + "PRIVATE KEY-----"
)

func TestIsPEMBodyLine(t *testing.T) {
	for line, want := range map[string]bool{
		"":                           true,
		"  \r":                       true,
		"Proc-Type: 4,ENCRYPTED":     true,
		"DEK-Info: AES-128-CBC,00FF": true,
		"MIIEvQIBADANBgkqhkiG9w0B==": true,
		"AB":                         true,
		"MIIEvQIBADANBgkq\r":         true,
		"two words":                  false,
		"time=12:00 level=info":      false,
		"X-Header: value":            false,
	} {
		assert.Equal(t, want, IsPEMBodyLine(line), "%q", line)
	}
}

func TestMaskPEMBodyRuns(t *testing.T) {
	body := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	cases := []struct {
		name               string
		text               string
		openStart, openEnd bool
		want               string
		runs               int
		rest               bool
	}{
		{"log prefix", "stderr: " + body, false, false, "stderr: ***", 1, true},
		{"timestamp", "2026-12-14T10:00:00Z ERR " + body, false, false, "2026-12-14T10:00:00Z ERR ***", 1, true},
		{"table border", "| " + body, false, false, "| ***", 1, false},
		{"quoted", `  "` + body + `",`, false, false, `  "***",`, 1, false},
		{"escaped line breaks are one run", body + `\n` + body + `\n`, false, false, "***", 1, false},
		{"short words only", "note: see the docs", false, false, "note: see the docs", 0, true},
		{"run of 15 is left", strings.Repeat("A", PEMBodyRunMin-1) + " x", false, false, strings.Repeat("A", PEMBodyRunMin-1) + " x", 0, true},
		{"run of 16 is masked", strings.Repeat("A", PEMBodyRunMin) + " x", false, false, "*** x", 1, true},
		{"short run at an open start", "QAB note", true, false, "*** note", 1, true},
		{"short run at an open end", "note QAB", false, true, "note ***", 1, true},
		{"short run at a closed end", "note QAB", false, false, "note QAB", 0, true},
		{"token after a prefix", " note ghp_" + strings.Repeat("Ab1", 12), false, false, " note ghp_***", 1, true},
	}
	for _, c := range cases {
		got, runs, rest := MaskPEMBodyRuns(c.text, "***", c.openStart, c.openEnd)
		assert.Equal(t, c.want, got, c.name)
		assert.Equal(t, c.runs, runs, c.name)
		assert.Equal(t, c.rest, rest, c.name)
	}
}

func TestPEMLineMarkers(t *testing.T) {
	padded := "-----BEGIN" + strings.Repeat(" ", pemLineMaxSpace) + "OPENSSH\t\t" + "PRIVATE KEY-----"
	assert.True(t, PEMLineBeginRe.MatchString(padded), "gaps up to the bound match")
	assert.Equal(t, PEMMarkerMaxLen, len("-----BEGIN"+strings.Repeat(" ", 8)+"OPENSSH"+strings.Repeat(" ", 8)+"PRIVATE KEY-----"))
	assert.False(t, PEMLineBeginRe.MatchString("-----BEGIN"+strings.Repeat(" ", pemLineMaxSpace+1)+"PRIVATE KEY-----"),
		"a gap past the bound does not match")
	assert.False(t, PEMLineBeginRe.MatchString("-----BEGIN\nPRIVATE KEY-----"), "a newline is not a gap")
	assert.True(t, PEMLineEndRe.MatchString(pemTestEnd))
}

func TestPEMMarkerSpans(t *testing.T) {
	text := "x " + pemTestBegin + "\nbody\n" + pemTestEnd
	spans := PEMMarkerSpans(text)
	assert.ElementsMatch(t, [][2]int{
		{2, 2 + len(pemTestBegin)},
		{len(text) - len(pemTestEnd), len(text)},
	}, spans)
	assert.Empty(t, PEMMarkerSpans("no markers here"))
	// An END before a BEGIN still comes first: spans are sorted by start.
	text = pemTestEnd + " " + pemTestBegin
	assert.Equal(t, [][2]int{
		{0, len(pemTestEnd)},
		{len(pemTestEnd) + 1, len(text)},
	}, PEMMarkerSpans(text))
}

func TestPEMPartialMarkerStart(t *testing.T) {
	for i := 1; i < len(pemTestBegin); i++ {
		assert.Equal(t, 3, PEMPartialMarkerStart("ab "+pemTestBegin[:i]), "BEGIN cut at %d", i)
	}
	for i := 1; i < len(pemTestEnd); i++ {
		assert.Equal(t, 0, PEMPartialMarkerStart(pemTestEnd[:i]), "END cut at %d", i)
	}
	padded := "-----BEGIN" + strings.Repeat(" ", 8) + "OPENSSH" + strings.Repeat("\t", 8) + "PRIVATE KEY-----"
	for i := 1; i < len(padded); i++ {
		assert.Equal(t, 0, PEMPartialMarkerStart(padded[:i]), "padded marker cut at %d", i)
	}
	assert.Equal(t, -1, PEMPartialMarkerStart(padded), "a whole padded marker is not partial")
	assert.Equal(t, -1, PEMPartialMarkerStart("-----BEGIN"+strings.Repeat(" ", 9)), "a gap past the bound")
	assert.Equal(t, -1, PEMPartialMarkerStart("ab "+pemTestBegin), "a whole marker is not partial")
	assert.Equal(t, -1, PEMPartialMarkerStart("ab -----BEGIN CERTIFICATE"), "not a private-key marker")
	assert.Equal(t, -1, PEMPartialMarkerStart("-----BEGIN PRIVATE"+" KEY----- x"), "text after a whole marker")
	assert.Equal(t, -1, PEMPartialMarkerStart(""))
	assert.Equal(t, len(pemTestBegin)+1, PEMPartialMarkerStart(pemTestBegin+" -----EN"),
		"a marker after a whole one is found")
	long := strings.Repeat("y", 300) + "-----BEG"
	assert.Equal(t, 300, PEMPartialMarkerStart(long))
}
