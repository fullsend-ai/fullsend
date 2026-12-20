package runtime

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/security"
)

// fakePEM is a private-key block built at run time from random base64
// characters, so no fixture looks like a key to the secret scanners.
type fakePEM struct {
	kind  string
	begin string
	end   string
	body  []string // body lines, without newlines
}

func (k fakePEM) text(eol string) string {
	return k.begin + eol + strings.Join(k.body, eol) + eol + k.end
}

const pemBase64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func newFakePEMs(t *testing.T) []fakePEM {
	t.Helper()
	rng := rand.New(rand.NewSource(42))
	var keys []fakePEM
	for _, kind := range []string{"RSA ", "", "EC ", "OPENSSH "} {
		k := fakePEM{
			kind:  strings.TrimSpace(kind),
			begin: "-----BEGIN " + kind + "PRIVATE" + " KEY-----",
			end:   "-----END " + kind + "PRIVATE" + " KEY-----",
		}
		for i := 0; i < 20; i++ {
			n := 64
			if i == 19 {
				n = 44
			}
			var b strings.Builder
			for j := 0; j < n; j++ {
				b.WriteByte(pemBase64Alphabet[rng.Intn(len(pemBase64Alphabet))])
			}
			if i == 19 {
				b.WriteString("==")
			}
			k.body = append(k.body, b.String())
		}
		if k.kind == "" {
			k.kind = "PKCS8"
		}
		keys = append(keys, k)
	}
	return keys
}

const (
	pemTextBefore = "starting agent run, model loaded"
	pemTextAfter  = "agent run finished with exit 0"
)

// pemUnmasked describes, without printing key material, what of k survives in
// out: body lines with a 16-byte window still present, and whether a whole
// BEGIN..END block does. It returns "" when nothing is left unmasked.
func pemUnmasked(k fakePEM, out string) string {
	var unmasked []string
	for i, line := range k.body {
		for off := 0; off+16 <= len(line); off++ {
			if pos := strings.Index(out, line[off:off+16]); pos >= 0 {
				unmasked = append(unmasked, fmt.Sprintf("line %d (window@%d at out[%d])", i, off, pos))
				break
			}
		}
	}
	block := strings.Contains(out, k.begin) && strings.Contains(out, k.end)
	if len(unmasked) == 0 && !block {
		return ""
	}
	first := unmasked
	if len(first) > 3 {
		first = first[:3]
	}
	return fmt.Sprintf("%d/%d body lines unmasked (first: %s); BEGIN and END both present: %v; out len %d",
		len(unmasked), len(k.body), strings.Join(first, ", "), block, len(out))
}

func assertPEMRedacted(t *testing.T, k fakePEM, out, msg string) {
	t.Helper()
	if left := pemUnmasked(k, out); left != "" {
		t.Errorf("%s: %s key left unmasked: %s", msg, k.kind, left)
	}
	if !strings.Contains(out, pemTextBefore) || !strings.Contains(out, pemTextAfter) {
		t.Errorf("%s: %s key: surrounding text lost (out len %d)", msg, k.kind, len(out))
	}
}

// writeAll feeds parts to a fresh writer, calling Flush after each part when
// flushEach is set and always at the end.
func writeAll(t *testing.T, w *stderrRedactingWriter, parts []string, flushEach bool) {
	t.Helper()
	for _, p := range parts {
		_, err := w.Write([]byte(p))
		require.NoError(t, err)
		if flushEach {
			require.NoError(t, w.Flush())
		}
	}
	require.NoError(t, w.Flush())
}

func splitEvery(s string, n int) []string {
	var parts []string
	for len(s) > n {
		parts = append(parts, s[:n])
		s = s[n:]
	}
	return append(parts, s)
}

func splitLinesKeepEOL(s string) []string {
	var parts []string
	for {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			if s != "" {
				parts = append(parts, s)
			}
			return parts
		}
		parts = append(parts, s[:i+1])
		s = s[i+1:]
	}
}

// TestStderrRedactingWriter_MultilinePrivateKey checks a PEM private key
// written to stderr is masked however the writes split it.
func TestStderrRedactingWriter_MultilinePrivateKey(t *testing.T) {
	for _, k := range newFakePEMs(t) {
		for _, eol := range []string{"\n", "\r\n"} {
			in := pemTextBefore + eol + k.text(eol) + eol + pemTextAfter + eol
			name := fmt.Sprintf("%s eol=%q", k.kind, eol)

			t.Run(name+"/one write", func(t *testing.T) {
				var out bytes.Buffer
				writeAll(t, newStderrRedactingWriter(&out), []string{in}, false)
				assertPEMRedacted(t, k, out.String(), "one write")
			})

			t.Run(name+"/one write per line", func(t *testing.T) {
				var out bytes.Buffer
				writeAll(t, newStderrRedactingWriter(&out), splitLinesKeepEOL(in), false)
				assertPEMRedacted(t, k, out.String(), "per line")
			})

			t.Run(name+"/every 7 bytes", func(t *testing.T) {
				var out bytes.Buffer
				writeAll(t, newStderrRedactingWriter(&out), splitEvery(in, 7), false)
				assertPEMRedacted(t, k, out.String(), "every 7 bytes")
			})

			t.Run(name+"/Flush after each line", func(t *testing.T) {
				var out bytes.Buffer
				writeAll(t, newStderrRedactingWriter(&out), splitLinesKeepEOL(in), true)
				assertPEMRedacted(t, k, out.String(), "Flush after each line")
			})

			t.Run(name+"/Flush in the middle of each body line", func(t *testing.T) {
				var parts []string
				for _, line := range splitLinesKeepEOL(in) {
					if strings.Contains(line, "-----") || len(line) < 16 {
						parts = append(parts, line)
						continue
					}
					parts = append(parts, line[:len(line)/2], line[len(line)/2:])
				}
				var out bytes.Buffer
				writeAll(t, newStderrRedactingWriter(&out), parts, true)
				assertPEMRedacted(t, k, out.String(), "Flush mid body line")
			})

			t.Run(name+"/two writes at every split point", func(t *testing.T) {
				failed := 0
				for cut := 1; cut < len(in); cut++ {
					var out bytes.Buffer
					writeAll(t, newStderrRedactingWriter(&out), []string{in[:cut], in[cut:]}, false)
					if pemUnmasked(k, out.String()) != "" {
						if failed == 0 {
							assertPEMRedacted(t, k, out.String(), fmt.Sprintf("split at %d", cut))
						}
						failed++
					}
				}
				if failed > 0 {
					t.Errorf("%d of %d split points left key text unmasked", failed, len(in)-1)
				}
			})

			t.Run(name+"/key longer than the chunk limit", func(t *testing.T) {
				var out bytes.Buffer
				w := newStderrRedactingWriter(&out)
				w.max, w.overlap = 32, 16
				writeAll(t, w, splitEvery(in, 7), false)
				assertPEMRedacted(t, k, out.String(), "small chunk limit")
			})
		}

		// The block on one line with escaped newlines, as an env dump or a
		// JSON string prints it.
		escaped := pemTextBefore + " PRIVATE_KEY=\"" + k.text(`\n`) + "\" " + pemTextAfter + "\n"
		t.Run(k.kind+"/escaped one line", func(t *testing.T) {
			var out bytes.Buffer
			writeAll(t, newStderrRedactingWriter(&out), splitEvery(escaped, 7), false)
			assertPEMRedacted(t, k, out.String(), "escaped one line")
		})
	}
}

// TestDownloadRedactedDebugLog_MultilinePrivateKey checks a PEM private key in
// a downloaded debug log is masked.
func TestDownloadRedactedDebugLog_MultilinePrivateKey(t *testing.T) {
	for _, k := range newFakePEMs(t) {
		for _, eol := range []string{"\n", "\r\n"} {
			t.Run(fmt.Sprintf("%s eol=%q", k.kind, eol), func(t *testing.T) {
				body := pemTextBefore + eol + k.text(eol) + eol + pemTextAfter + eol
				localPath := filepath.Join(t.TempDir(), "agent-debug.log")
				err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
					return os.WriteFile(dst, []byte(body), 0o600)
				}, "sb", "/sandbox/workspace/debug.log", localPath)
				require.NoError(t, err)
				assertPEMRedacted(t, k, readFileString(t, localPath), "debug log")
			})
		}
	}
}

func writeAllString(t *testing.T, parts ...string) string {
	t.Helper()
	var out bytes.Buffer
	writeAll(t, newStderrRedactingWriter(&out), parts, false)
	return out.String()
}

// The block is replaced by one placeholder line; text before a BEGIN marker
// on its line is kept.
func TestStderrRedactingWriter_PrivateKeyExactOutput(t *testing.T) {
	k := newFakePEMs(t)[0]
	assert.Equal(t,
		pemTextBefore+"\n"+stderrKeyPlaceholder+"\n"+pemTextAfter+"\n",
		writeAllString(t, pemTextBefore+"\n"+k.text("\n")+"\n"+pemTextAfter+"\n"))
	assert.Equal(t,
		"PRIVATE_KEY="+stderrKeyPlaceholder+"\n"+pemTextAfter+"\n",
		writeAllString(t, "PRIVATE_KEY="+k.text("\n")+"\n"+pemTextAfter+"\n"))
	assert.Equal(t,
		pemTextBefore+" "+stderrKeyPlaceholder+" "+pemTextAfter+"\n",
		writeAllString(t, pemTextBefore+" "+k.text(" ")+" "+pemTextAfter+"\n"),
		"a block on one line")
	encrypted := k.begin + "\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00FF\n\n" +
		strings.Join(k.body, "\n") + "\n" + k.end + "\n"
	assert.Equal(t, stderrKeyPlaceholder+"\n"+pemTextAfter+"\n",
		writeAllString(t, encrypted+pemTextAfter+"\n"), "PEM headers are part of the block")
}

// A line with no run of key body ends the block and is written, redacted as
// usual. With no block open, bare base64 lines after it are written as they
// are: the writer does not guess that they continue the key.
func TestStderrRedactingWriter_PrivateKeyEndedByOtherLine(t *testing.T) {
	k := newFakePEMs(t)[0]
	const password = "hunter2xyz"
	logLine := "2026-12-14T10:00:00Z ERROR login { password: '" + password + "' }"
	in := pemTextBefore + "\n" + k.begin + "\n" + strings.Join(k.body[:5], "\n") + "\n" +
		logLine + "\n" + strings.Join(k.body[5:10], "\n") + "\n" + pemTextAfter + "\n"
	out := writeAllString(t, in)
	assert.NotContains(t, out, password, "the line that ends the block is still redacted")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	require.Len(t, lines, 9, "before, placeholder, log line, 5 bare lines, after")
	assert.Equal(t, pemTextBefore, lines[0])
	assert.Equal(t, stderrKeyPlaceholder, lines[1])
	assert.True(t, strings.HasPrefix(lines[2], "2026-12-14T10:00:00Z ERROR login { password: '"), lines[2])
	assert.Equal(t, k.body[5:10], lines[3:8], "bare base64 after the block ended is written as is")
	assert.Equal(t, pemTextAfter, lines[8])
	for _, line := range k.body[:5] {
		assert.NotContains(t, out, line[:16])
	}
}

// At most security.MaxKeyBodyLines lines are dropped from a block with no
// END marker; later lines are written as they are.
func TestStderrRedactingWriter_PrivateKeyBodyLineCap(t *testing.T) {
	k := newFakePEMs(t)[0]
	var body []string
	for i := 0; i < security.MaxKeyBodyLines+44; i++ {
		body = append(body, k.body[i%19][:60]+fmt.Sprintf("%04d", i))
	}
	in := pemTextBefore + "\n" + k.begin + "\n" + strings.Join(body, "\n") + "\n" + pemTextAfter + "\n"
	want := pemTextBefore + "\n" + stderrKeyPlaceholder + "\n" +
		strings.Join(body[security.MaxKeyBodyLines:], "\n") + "\n" + pemTextAfter + "\n"
	assert.Equal(t, want, writeAllString(t, splitEvery(in, 7)...))

	// The cap counts lines, not the chunks a long line is written in.
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	w.max, w.overlap = 16, 4
	under := body[:200]
	writeAll(t, w, []string{pemTextBefore + "\n" + k.begin + "\n" + strings.Join(under, "\n") + "\n" + k.end + "\n" + pemTextAfter + "\n"}, false)
	for i, line := range under {
		if strings.Contains(out.String(), line[:16]) {
			t.Fatalf("body line %d of %d written in chunks was left unmasked", i, len(under))
		}
	}
	assert.Contains(t, out.String(), pemTextAfter)
}

// A key still open when the stream ends, with a partial body line Flush
// writes, shows nothing of its body.
func TestStderrRedactingWriter_PrivateKeyUnterminatedAtEnd(t *testing.T) {
	k := newFakePEMs(t)[0]
	in := pemTextBefore + "\n" + k.begin + "\n" + strings.Join(k.body[:6], "\n") + "\n" + k.body[6][:30]
	assert.Equal(t, pemTextBefore+"\n"+stderrKeyPlaceholder+"\n", writeAllString(t, splitEvery(in, 7)...))
}

// In a long line written in chunks, a BEGIN or END marker that would straddle
// a chunk boundary is kept whole, at every offset.
func TestStderrRedactingWriter_PrivateKeyMarkerStraddlesChunk(t *testing.T) {
	for _, k := range newFakePEMs(t) {
		for off := 0; off < 64; off++ {
			in := pemTextBefore + " " + strings.Repeat("x", off) + " PRIVATE_KEY=\"" + k.text(`\n`) + "\" " + pemTextAfter + "\n"
			for _, size := range []int{1, 7, len(in)} {
				var out bytes.Buffer
				w := newStderrRedactingWriter(&out)
				w.max, w.overlap = 32, 16
				writeAll(t, w, splitEvery(in, size), false)
				assertPEMRedacted(t, k, out.String(), fmt.Sprintf("BEGIN offset %d, writes of %d", off, size))
			}
		}
		for pad := 0; pad < 64; pad++ {
			k2 := k
			k2.body = append(append([]string(nil), k.body[:19]...), k.body[19]+strings.Repeat("A", pad))
			in := pemTextBefore + " PRIVATE_KEY=\"" + k2.text(`\n`) + "\" " + pemTextAfter + "\n"
			var out bytes.Buffer
			w := newStderrRedactingWriter(&out)
			w.max, w.overlap = 32, 16
			writeAll(t, w, splitEvery(in, 7), false)
			assertPEMRedacted(t, k2, out.String(), fmt.Sprintf("END offset %d", pad))
			if strings.Contains(out.String(), "END ") && !strings.Contains(out.String(), k.end) {
				t.Errorf("END offset %d: END marker split across chunks", pad)
			}
		}
	}
}

// stderrRedactCut never cuts inside a private-key marker, nor inside a marker
// cut off at the end of the region.
func TestStderrRedactCut_NeverSplitsAPEMMarker(t *testing.T) {
	for _, k := range newFakePEMs(t) {
		for _, marker := range []string{k.begin, k.end} {
			for p := 0; p < 40; p++ {
				region := strings.Repeat("y", p) + marker + strings.Repeat(" z", 20)
				for size := 1; size < len(region); size++ {
					cut := stderrRedactCut([]byte(region), size)
					if cut > p && cut < p+len(marker) {
						t.Fatalf("%s at %d, size %d: cut %d inside the marker", k.kind, p, size, cut)
					}
				}
				// The region ends partway through the marker.
				for end := p + 1; end < p+len(marker); end++ {
					for size := 1; size < end; size++ {
						if cut := stderrRedactCut([]byte(region[:end]), size); cut > p && cut < end {
							t.Fatalf("%s at %d, region cut off at %d, size %d: cut %d inside the partial marker",
								k.kind, p, end, size, cut)
						}
					}
				}
			}
		}
	}
}

// stderrKeyLineForms wrap each line of a key the way a logger or a pipe can:
// a stream label, a timestamp and level, a table border, a quoted array
// element, and ANSI colour.
var stderrKeyLineForms = map[string]func(string) string{
	"stream label": func(l string) string { return "stderr: " + l },
	"timestamp":    func(l string) string { return "2026-12-14T10:00:00Z ERR " + l },
	"table border": func(l string) string { return "| " + l },
	"quoted":       func(l string) string { return `  "` + l + `",` },
	"ansi colour":  func(l string) string { return "\x1b[31m" + l + "\x1b[0m" },
}

func wrapKeyLines(k fakePEM, wrap func(string) string) string {
	lines := []string{wrap(k.begin)}
	for _, l := range k.body {
		lines = append(lines, wrap(l))
	}
	lines = append(lines, wrap(k.end))
	return pemTextBefore + "\n" + strings.Join(lines, "\n") + "\n" + pemTextAfter + "\n"
}

// Key lines with text around each one are masked by the writer, written at
// once or a line at a time, and by the debug-log path alike.
func TestStderrRedactingWriter_PrivateKeyLinesWithPrefix(t *testing.T) {
	for _, k := range newFakePEMs(t) {
		for name, wrap := range stderrKeyLineForms {
			in := wrapKeyLines(k, wrap)
			t.Run(k.kind+"/"+name+"/one write", func(t *testing.T) {
				assertPEMRedacted(t, k, writeAllString(t, in), "one write")
			})
			t.Run(k.kind+"/"+name+"/per line", func(t *testing.T) {
				assertPEMRedacted(t, k, writeAllString(t, splitLinesKeepEOL(in)...), "per line")
			})
			t.Run(k.kind+"/"+name+"/debug log", func(t *testing.T) {
				localPath := filepath.Join(t.TempDir(), "agent-debug.log")
				require.NoError(t, downloadRedactedDebugLogWith(func(_, _, dst string) error {
					return os.WriteFile(dst, []byte(in), 0o600)
				}, "sb", "/sandbox/workspace/debug.log", localPath))
				assertPEMRedacted(t, k, readFileString(t, localPath), "debug log")
			})
		}
	}
	k := newFakePEMs(t)[0]
	out := writeAllString(t, wrapKeyLines(k, stderrKeyLineForms["timestamp"]))
	assert.Contains(t, out, "2026-12-14T10:00:00Z ERR "+stderrKeyRunMask+"\n",
		"a log prefix is kept and the run masked in place")
	out = writeAllString(t, wrapKeyLines(k, stderrKeyLineForms["table border"]))
	assert.Equal(t, pemTextBefore+"\n| "+stderrKeyPlaceholder+"\n"+pemTextAfter+"\n", out,
		"a line with nothing but punctuation beside the run is dropped")
}

// Text after a BEGIN marker with no END is masked a run at a time, so a word
// cut short never leaves the rest of a token in clear.
func TestStderrRedactingWriter_PrivateKeyTokenAfterBegin(t *testing.T) {
	token := "ghp_" + strings.Repeat("Ab1", 12)
	k := newFakePEMs(t)[0]
	out := writeAllString(t, k.begin+" note "+token+"\n"+pemTextAfter+"\n")
	assert.NotContains(t, out, token[4:20])
	assert.Equal(t, stderrKeyPlaceholder+" note ghp_"+stderrKeyRunMask+"\n"+pemTextAfter+"\n", out)
}

// A look-ahead shorter than a marker that opens with one is extended, so the
// marker still lands whole in one chunk, at every offset.
func TestStderrRedactingWriter_PrivateKeyMarkerAtLookAheadStart(t *testing.T) {
	for _, k := range newFakePEMs(t) {
		for off := 0; off < 24; off++ {
			in := pemTextBefore + " " + strings.Repeat("x", off) + " K=\"" + k.text(`\n`) + "\" " + pemTextAfter + "\n"
			for _, max := range []int{4, 8, 12} {
				var out bytes.Buffer
				w := newStderrRedactingWriter(&out)
				w.max, w.overlap = max, 4
				writeAll(t, w, splitEvery(in, 5), false)
				msg := fmt.Sprintf("offset %d, max %d", off, max)
				assertPEMRedacted(t, k, out.String(), msg)
				assert.NotContains(t, out.String(), "-----", msg+": a marker piece was written")
			}
		}
	}
}

// Markers with gaps up to the bound (8 spaces or tabs) are tracked, on their
// own lines and straddling chunk boundaries.
func TestStderrRedactingWriter_PrivateKeyPaddedMarkers(t *testing.T) {
	for _, k := range newFakePEMs(t) {
		kind := ""
		if k.kind != "PKCS8" {
			kind = k.kind + "\t\t\t\t\t\t\t\t"
		}
		k.begin = "-----BEGIN        " + kind + "PRIVATE KEY-----"
		k.end = "-----END \t \t \t \t" + kind + "PRIVATE KEY-----"
		require.LessOrEqual(t, len(k.begin), 56)
		t.Run(k.kind+"/lines", func(t *testing.T) {
			in := pemTextBefore + "\n" + k.text("\n") + "\n" + pemTextAfter + "\n"
			assert.Equal(t, pemTextBefore+"\n"+stderrKeyPlaceholder+"\n"+pemTextAfter+"\n", writeAllString(t, splitEvery(in, 7)...))
		})
		t.Run(k.kind+"/chunks", func(t *testing.T) {
			for off := 0; off < 48; off++ {
				in := pemTextBefore + " " + strings.Repeat("x", off) + " K=\"" + k.text(`\n`) + "\" " + pemTextAfter + "\n"
				var out bytes.Buffer
				w := newStderrRedactingWriter(&out)
				w.max, w.overlap = 32, 16
				writeAll(t, w, splitEvery(in, 7), false)
				assertPEMRedacted(t, k, out.String(), fmt.Sprintf("offset %d", off))
				assert.NotContains(t, out.String(), "-----", "offset %d: a marker piece was written", off)
			}
		})
	}
}

// When a chunk cut falls right after the BEGIN marker, the rest of that line
// arrives as its own chunk (a closing quote, an opening brace, a colour
// reset). It must leave the block open as it does when it shares a chunk with
// the marker, at every cut offset.
func TestStderrRedactingWriter_PrivateKeyBeginLineRestInNextChunk(t *testing.T) {
	forms := map[string]struct {
		rest string
		wrap func(string) string
	}{
		// Each rest is longer than the look-ahead has room for after the
		// marker, so the line is cut, and holds no run of key body.
		"quoted":      {`", "level": "error", "source": "agent", "n": 1,`, stderrKeyLineForms["quoted"]},
		"brace":       {` { "level": "error", "source": "agent", "n": 1`, func(l string) string { return "  " + l }},
		"ansi colour": {"\x1b[0m level=error source=agent n=1 more=words", stderrKeyLineForms["ansi colour"]},
	}
	for _, k := range newFakePEMs(t) {
		for name, f := range forms {
			for off := 0; off < 64; off++ {
				begin := pemTextBefore + " " + strings.Repeat("x", off) + " " + k.begin + f.rest
				lines := []string{begin}
				for _, l := range k.body {
					lines = append(lines, f.wrap(l))
				}
				lines = append(lines, f.wrap(k.end))
				in := strings.Join(lines, "\n") + "\n" + pemTextAfter + "\n"
				for _, size := range []int{1, len(in)} {
					var out bytes.Buffer
					w := newStderrRedactingWriter(&out)
					w.max, w.overlap = 32, 16
					writeAll(t, w, splitEvery(in, size), false)
					assertPEMRedacted(t, k, out.String(), fmt.Sprintf("%s, offset %d, writes of %d", name, off, size))
				}
			}
		}
	}
}
