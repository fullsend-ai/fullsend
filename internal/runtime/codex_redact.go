package runtime

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
)

// Artifact-side redaction for codex runs.
//
// The sandbox hook chain protects the *model's context*: on codex a PostToolUse
// block withholds the tool result from the model, and a sanitizer's rewrite is
// dropped because codex accepts no output rewrite for built-in tools. Neither
// touches what codex writes down. The `exec --json` stream keeps each command's
// raw `aggregated_output`, and the rollout session file keeps the same tool
// output, so a credential the chain masked for the model would still land in
// `output.jsonl` and `transcripts/` — both of which are uploaded as run
// artifacts.
//
// Claude Code does not have this gap: its stream carries the post-hook result.
// So both codex artifacts are filtered here, through the same
// security.SecretRedactor the other runtimes' progress parsers use — the shared
// pattern list, not a second copy of it (fullsend#6920).
//
// This is pattern redaction, not the hook chain: it masks credential-shaped
// values and the exact runtime secrets the runner registered. It does not
// withhold a canary, and it does not condense or normalize. The security matrix
// states the difference.

// codexRedactMaxLine bounds the line buffer. A codex JSONL line is a single
// event; `aggregated_output` is already truncated by codex's own output policy,
// so anything past this is a stream that never emits a newline, and buffering
// it forever would be a memory leak on a hostile stream.
const codexRedactMaxLine = 8 << 20

// codexRedactingWriter redacts a JSONL stream line by line as it is written.
// Partial lines are buffered until their newline arrives; Flush handles a
// stream that ends without one.
type codexRedactingWriter struct {
	w   io.Writer
	buf bytes.Buffer
	// maxLine is codexRedactMaxLine; tests in this package lower it.
	maxLine int
}

func newCodexRedactingWriter(w io.Writer) *codexRedactingWriter {
	return &codexRedactingWriter{w: w, maxLine: codexRedactMaxLine}
}

// Write always reports the full input as consumed: it is the tee side of an
// io.TeeReader, and reporting a short write there would abort the read of a
// stream that is otherwise fine.
func (c *codexRedactingWriter) Write(p []byte) (int, error) {
	c.buf.Write(p)
	for {
		i := bytes.IndexByte(c.buf.Bytes(), '\n')
		if i < 0 {
			if c.buf.Len() > c.maxLine {
				// No newline in sight: flush what we have as text rather than
				// grow without bound.
				if err := c.flushBuffer(); err != nil {
					return len(p), err
				}
			}
			return len(p), nil
		}
		line := c.buf.Next(i + 1)
		if _, err := c.w.Write(append(codexRedactJSONLine(line[:i]), '\n')); err != nil {
			return len(p), err
		}
	}
}

// Flush writes any buffered partial line. Run calls it before the tee file is
// closed so a stream cut mid-line still leaves a redacted tail.
func (c *codexRedactingWriter) Flush() error {
	if c.buf.Len() == 0 {
		return nil
	}
	return c.flushBuffer()
}

func (c *codexRedactingWriter) flushBuffer() error {
	rest := c.buf.Next(c.buf.Len())
	_, err := c.w.Write(codexRedactJSONLine(rest))
	return err
}

// codexRedactJSONLine redacts every string value in one JSONL line, keys
// included, and the value of a key that names a credential
// (sensitiveTranscriptKeyRe). A line that is not JSON is redacted as plain
// text rather than passed through: an unparseable line is exactly where a
// truncated or hostile payload would sit.
//
// A line that is one JSON value is decoded and redacted value by value, so
// a secret written with JSON escapes is still matched. Any other line
// (several values, or text after a value) is first redacted as text in one
// piece, so a secret is matched wherever the decoder would split it ("123"
// taken off "123opaque-secret"), and then decoded value by value, so escaped
// secrets are matched too.
//
// A line longer than the parsers' own line limit is not decoded into a value
// (codexRedactOversizeLine): decoding bounds neither the element count nor
// the memory it takes, and an agent can write the input.
func codexRedactJSONLine(line []byte) []byte {
	if len(bytes.TrimSpace(line)) == 0 {
		return line
	}
	if len(line) > maxTranscriptLineSize {
		return codexRedactOversizeLine(line)
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	// Numbers stay verbatim: without this an exit_code or a token count would
	// round-trip through float64 and could come back in exponent form.
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err == nil && len(bytes.TrimSpace(line[dec.InputOffset():])) == 0 {
		return codexEncodeJSON(codexRedactValue(v))
	}
	return codexRedactJSONValues([]byte(redactSummary(string(line))))
}

// sensitiveTranscriptKey reports whether a transcript key names a credential,
// so its value is masked even when it has no recognizable shape. It applies
// the shared rule (security.SensitiveKey), which matches a word anywhere in
// the name, so "github_token" and "database_password" count.
//
// An author field is exempt: "author" contains "auth", and masking it loses
// the sender a transcript parser reads (fullsend#9944). The exemption has to
// be narrow, though. It applies only when "author" is the whole reason the
// key looks sensitive, which is why the name is tested again with "author"
// removed: "authorizer_token" and "author_secret" name a credential on their
// own and stay masked, while "author" and "authors" do not. "authorization"
// is a credential whatever else it contains, so it never reaches that test.
func sensitiveTranscriptKey(k string) bool {
	lower := strings.ToLower(k)
	if strings.Contains(lower, "authorization") {
		return true
	}
	if withoutAuthor := strings.ReplaceAll(lower, "author", ""); withoutAuthor != lower {
		return security.SensitiveKey(withoutAuthor)
	}
	return security.SensitiveKey(k)
}

// sensitiveTranscriptValueLen is the shortest value masked under a sensitive
// key, matching json_field's {8,} quantifier.
const sensitiveTranscriptValueLen = 8

// codexWithheldLine replaces a line whose credential only a decode can see.
// It stays valid JSON so the stream a parser reads keeps one object per line.
const codexWithheldLine = `{"fullsend_withheld":"oversize line held back: it carries a credential a text scan cannot see"}`

// codexRedactOversizeLine redacts a line past maxTranscriptLineSize. Such a
// line is not decoded into a value: an agent-written array of millions of
// elements would expand without bound. The raw text pass is applied instead,
// which masks a secret spelled literally but not one written as a JSON
// escape, since the registry matches exact values.
//
// To keep the guarantee the decode path gives, the line is first scanned
// with json.Decoder.Token, which streams one token at a time so memory stays
// bounded by the longest token rather than the element count. A decoded
// string that carries a secret is checked against its own source bytes, the
// span the decoder consumed for that token (codexTextPassMissesSecret): when
// the text pass, run over those bytes, would leave a secret a decode still
// shows, the secret is spelled with an escape there and the line is held
// back whole. Otherwise the text pass masks it in place and keeps the rest of
// the line. The span has to be the token's own, not the whole line: one copy
// of a secret spelled literally would otherwise vouch for another copy of it
// spelled with an escape, and the text pass would mask only the first.
//
// The scan also tracks which strings are object keys, so a string value
// under a key that names a credential (sensitiveTranscriptKey) is masked as
// the decode path masks it. That value is replaced in place by its source
// offsets, not left to the text pass: the pass's json_field pattern sees the
// pair only when key and value are spelled literally, and even then an
// escaped quote earlier on the line can shift where it matches.
//
// The line is held back rather than the run failed. Only the live output
// tee reaches this: codexRedactFile refuses an oversized line and drops the
// transcript, while the writer cannot drop a line from a stream the agent is
// still producing, and failing a run over output the agent chose to print
// would be its own denial of service.
func codexRedactOversizeLine(line []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var (
		start int64
		// objects holds one entry per open container, true for an object.
		objects []bool
		// wantKey reports whether the next token in the innermost object is
		// a key; sensitive, whether the last key read names a credential.
		wantKey, sensitive bool
		// masked holds the source spans of values to replace with "***".
		masked [][2]int64
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			// Not JSON, or truncated: the text pass is all that applies.
			break
		}
		// InputOffset is the end of the token just read, so the span since
		// the previous one holds this token's own source bytes.
		end := dec.InputOffset()
		span := line[start:end]
		inObject := len(objects) > 0 && objects[len(objects)-1]
		switch t := tok.(type) {
		case json.Delim:
			if t == '{' || t == '[' {
				objects = append(objects, t == '{')
				wantKey = t == '{'
			} else if len(objects) > 0 {
				objects = objects[:len(objects)-1]
				// A closed container is a complete value: in an object, a key
				// comes next.
				wantKey = len(objects) > 0 && objects[len(objects)-1]
			}
		case string:
			isKey := inObject && wantKey
			redacted := redactSummary(t)
			switch {
			case inObject && !isKey && sensitive && len(redacted) >= sensitiveTranscriptValueLen:
				// The string token starts at the first quote in its span:
				// what precedes it is whitespace and a comma or colon.
				masked = append(masked, [2]int64{start + int64(bytes.IndexByte(span, '"')), end})
			case redacted != t && codexTextPassMissesSecret(span):
				return []byte(codexWithheldLine)
			}
			if isKey {
				sensitive = sensitiveTranscriptKey(t)
			}
			if inObject {
				wantKey = !isKey
			}
		default:
			// json.Number, bool, nil: always a value.
			if inObject {
				wantKey = true
			}
		}
		start = end
	}
	if len(masked) > 0 {
		var b bytes.Buffer
		b.Grow(len(line))
		var prev int64
		for _, m := range masked {
			b.Write(line[prev:m[0]])
			b.WriteString(`"***"`)
			prev = m[1]
		}
		b.Write(line[prev:])
		line = b.Bytes()
	}
	return []byte(redactSummary(string(line)))
}

// codexTextPassMissesSecret reports whether the text pass would leave a
// secret in a string token that a decode of the result still shows.
// span is the token's own source bytes, ending with its closing quote. The
// pass is run over the token's source alone and the result decoded and
// scanned again, so each secret is judged by its own spelling: a literal
// secret beside an unrelated escape in the same string is masked in place,
// while one spelled with an escape, or a pattern match whose context only
// an escape supplies, keeps the line held back. A result that no longer
// decodes counts as a miss.
func codexTextPassMissesSecret(span []byte) bool {
	q := bytes.IndexByte(span, '"')
	if q < 0 {
		return true
	}
	var after string
	if err := json.Unmarshal([]byte(redactSummary(string(span[q:]))), &after); err != nil {
		return true
	}
	return redactSummary(after) != after
}

// codexRedactJSONValues redacts each JSON value on a line on its own and
// keeps the whitespace between values; a remainder that is not JSON is
// redacted as text.
func codexRedactJSONValues(line []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var out []byte
	pos := 0
	for {
		var v any
		if err := dec.Decode(&v); err != nil {
			return append(out, redactSummary(string(line[pos:]))...)
		}
		out = append(out, codexEncodeJSON(codexRedactValue(v))...)
		off := int(dec.InputOffset())
		rest := line[off:]
		next := bytes.TrimLeft(rest, " \t\r\n")
		if len(next) == 0 {
			return out
		}
		sep := rest[:len(rest)-len(next)]
		out = append(out, sep...)
		pos = off + len(sep)
	}
}

// codexEncodeJSON encodes v as compact JSON without HTML escaping: escaping
// turns each <, > and & into six bytes, which can push a long line past the
// transcript parsers' line limit (maxTranscriptLineSize). v is a value the
// decoder produced (maps, slices, strings, json.Number, bool, nil), which
// always encodes; were it ever to fail, the value would be dropped, never
// written unredacted.
func codexEncodeJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// codexRedactValue walks a decoded JSON value and redacts its strings.
func codexRedactValue(v any) any {
	switch t := v.(type) {
	case string:
		return redactSummary(t)
	case []any:
		for i := range t {
			t[i] = codexRedactValue(t[i])
		}
		return t
	case map[string]any:
		// Keys are scanned too: an agent-chosen key can itself be
		// credential-shaped. Masking one changes its text, never the JSON.
		out := make(map[string]any, len(t))
		for k, val := range t {
			key := redactSummary(k)
			// Two keys can mask to one string (mask keeps four bytes), and a
			// map would keep only the last entry.
			for i := 2; ; i++ {
				if _, taken := out[key]; !taken {
					break
				}
				key = fmt.Sprintf("%s-%d", redactSummary(k), i)
			}
			redacted := codexRedactValue(val)
			if v, ok := redacted.(string); ok && len(v) >= sensitiveTranscriptValueLen && sensitiveTranscriptKey(k) {
				redacted = "***"
			}
			out[key] = redacted
		}
		return out
	default:
		// json.Number, bool, nil.
		return v
	}
}

// codexRedactFile rewrites a downloaded JSONL artifact in place with every
// string value redacted. Used on every runtime's transcripts: codex's rollout
// session files, which carry the same raw tool output the stream does, and
// the Claude, pi and OpenCode transcripts (downloadRedactedTranscript). A file
// it cannot rewrite is dropped by the caller rather than shipped. The
// rewritten file is mode 0600, whatever mode the download had, as for any
// file that may hold credentials.
func codexRedactFile(path string) error {
	data, err := codexReadRegular(path)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	out.Grow(len(data))
	for rest := data; len(rest) > 0; {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			i = len(rest)
		}
		// A line past the parsers' limit is dropped rather than redacted as
		// text: the text scan does not decode JSON escapes, so padding one
		// past the limit would let an escaped secret through. The live-stream
		// writer takes the text path instead, because it cannot drop a line
		// from a stream the agent is still writing.
		if i > maxTranscriptLineSize {
			return fmt.Errorf("%s line of %d bytes is past the %d-byte limit",
				filepath.Base(path), i, maxTranscriptLineSize)
		}
		out.Write(codexRedactJSONLine(rest[:i]))
		if i == len(rest) {
			break
		}
		out.WriteByte('\n')
		rest = rest[i+1:]
	}
	return codexReplaceFile(path, out.Bytes(), 0o600)
}

// codexRedactTextFile rewrites a plain-text artifact in place with the shared
// secret patterns and the debug-output ones applied (redactDebugOutput). Used
// on the debug log, which is not JSONL. The rewritten file is mode 0600,
// whatever mode the download had, as for any file that may hold credentials.
func codexRedactTextFile(path string) error {
	data, err := codexReadRegular(path)
	if err != nil {
		return err
	}
	return codexReplaceFile(path, []byte(redactDebugOutput(string(data))), 0o600)
}

// downloadRedactedDebugLog downloads a runtime's debug log to localPath and
// redacts it (codexRedactTextFile) before it gets there. Every runtime's debug
// log can carry what its stderr does, credentials included, and it is uploaded
// as a run artifact. A log that cannot be redacted is not kept: better no
// debug log than an unredacted one, since the run does not depend on it.
func downloadRedactedDebugLog(sandboxName, remotePath, localPath string) error {
	return downloadRedactedDebugLogWith(sandbox.DownloadFile, sandboxName, remotePath, localPath)
}

// downloadRedactedDebugLogWith is downloadRedactedDebugLog with the download
// step passed in, so a test can stand in for the sandbox.
func downloadRedactedDebugLogWith(download downloadFunc, sandboxName, remotePath, localPath string) error {
	return downloadSingleRegularFile(download, sandboxName, remotePath, localPath, func(path string) error {
		if err := codexRedactTextFile(path); err != nil {
			return fmt.Errorf("redacting %s: %w", filepath.Base(remotePath), err)
		}
		return nil
	})
}

// downloadRedactedTranscript downloads a JSONL transcript to localPath and
// redacts it (codexRedactFile) before it gets there, as downloadRedactedDebugLog
// does for debug logs. Transcripts carry raw tool output and are uploaded as
// run artifacts whether or not the post-agent output scan runs. A transcript
// that cannot be redacted is not kept.
func downloadRedactedTranscript(sandboxName, remotePath, localPath string) error {
	return downloadRedactedTranscriptWith(sandbox.DownloadFile, sandboxName, remotePath, localPath)
}

// downloadRedactedTranscriptWith is downloadRedactedTranscript with the
// download step passed in, so a test can stand in for the sandbox. The
// returned error is plain: it names files the agent chose, so a caller that
// prints it wraps it in logSafeError, once.
func downloadRedactedTranscriptWith(download downloadFunc, sandboxName, remotePath, localPath string) error {
	return downloadSingleRegularFile(download, sandboxName, remotePath, localPath, func(path string) error {
		if err := codexRedactFile(path); err != nil {
			return fmt.Errorf("redacting %s: %w", filepath.Base(remotePath), err)
		}
		return nil
	})
}

// downloadPathForLog renders a remote path, or its base name, that came from
// the sandbox for a download error message: sanitizeOutput strips control
// characters and the workflow-command "::" form, QuoteForLog breaks up the
// legacy "##[" form the runner matches anywhere in a line.
func downloadPathForLog(s string) string { return QuoteForLog(sanitizeOutput(s)) }

// downloadFunc has sandbox.DownloadFile's shape: the directory of localPath is
// the destination the sandbox CLI extracts into, and the file named after the
// remote basename there is renamed to localPath.
type downloadFunc func(sandboxName, remotePath, localPath string) error

// downloadSingleRegularFile downloads remotePath into a fresh temporary
// directory next to localPath and moves it to localPath only if it arrived as
// one regular file named after the remote basename, with nothing else beside
// it. prepare, when set, runs on the file inside the temporary directory
// before the move (the redaction step). The temporary directory is always
// removed, so on any failure nothing new is left next to localPath.
//
// The sandbox CLI resolves a remote symlink and, when the remote path is a
// directory, unpacks that directory's contents straight into the destination
// rather than into a subdirectory. Downloading into a temporary directory
// keeps such contents away from localPath and its neighbours: they are
// detected there and discarded with the directory.
func downloadSingleRegularFile(download downloadFunc, sandboxName, remotePath, localPath string,
	prepare func(path string) error,
) (err error) {
	base := filepath.Base(remotePath)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return fmt.Errorf("remote path %q does not name a file", remotePath)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(localPath), ".fullsend-download-*")
	if err != nil {
		return fmt.Errorf("creating a download directory: %w", err)
	}
	defer func() { err = errors.Join(err, removeDownloadLeftover(tmp)) }()

	got := filepath.Join(tmp, base)
	if err := download(sandboxName, remotePath, got); err != nil {
		return fmt.Errorf("downloading %s: %w", downloadPathForLog(remotePath), err)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return err
	}
	if len(entries) != 1 || entries[0].Name() != base {
		return fmt.Errorf("%s did not arrive as a single file (%d entries)", downloadPathForLog(base), len(entries))
	}
	info, err := os.Lstat(got)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (mode %s)", downloadPathForLog(base), info.Mode().Type())
	}
	if prepare != nil {
		if err := prepare(got); err != nil {
			return err
		}
	}
	return os.Rename(got, localPath)
}

// downloadLeftoverPatterns name the working files the downloads above create
// next to an artifact before it is final: the temporary download directory,
// codex's rollout staging file and codexReplaceFile's rewrite. Each holds
// bytes that have not been redacted (or not yet checked).
var downloadLeftoverPatterns = []string{".fullsend-download-*", ".*.fullsend-staging", ".*.redact-*"}

// SweepDownloadLeftovers removes, from each of dirs, the working files a
// download left behind (downloadLeftoverPatterns), without descending into
// anything else. The runner calls this before and after each extraction to
// remove working files an earlier extraction in the same process could not.
// A killed process never reaches it; the artifact copy both forges upload
// (artifacts.Prepare) leaves out any name IsDownloadLeftover matches, so
// what such a run leaves is not uploaded either. A directory that does not
// exist is skipped. A leftover that is a symlink is removed itself, never
// followed. A failure names the path escaped for a log line.
func SweepDownloadLeftovers(dirs ...string) error {
	var errs []error
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		for _, e := range entries {
			if !isDownloadLeftover(e.Name()) {
				continue
			}
			if err := removeDownloadLeftover(filepath.Join(dir, e.Name())); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// removeDownloadLeftover removes a download working file or directory with
// sandbox.RemoveTree, so a subdirectory that arrived without write permission
// does not keep the tree in place. A failure's text names a path from the
// sandbox's file tree, so it is returned escaped for a log line
// (logSafeError).
func removeDownloadLeftover(path string) error {
	if err := sandbox.RemoveTree(path); err != nil {
		return logSafeError{err}
	}
	return nil
}

// IsDownloadLeftover reports whether name is one of the working file names
// the downloads use (downloadLeftoverPatterns).
func IsDownloadLeftover(name string) bool {
	return isDownloadLeftover(name)
}

func isDownloadLeftover(name string) bool {
	for _, pattern := range downloadLeftoverPatterns {
		if ok, _ := filepath.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

// codexReadRegular reads a file the sandbox produced. It refuses anything that is not a regular file — a symlink
// (which could point at a host file on the runner), a directory, a device —
// and one larger than codexMaxArtifactBytes rather than reading it into the
// runner in full. The opened file is checked to be the one Lstat saw, so a
// path swapped for a symlink in between is refused too.
func codexReadRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (mode %s)", filepath.Base(path), info.Mode().Type())
	}
	if info.Size() > codexMaxArtifactBytes {
		return nil, fmt.Errorf("%s is %d bytes, past the %d-byte artifact limit",
			filepath.Base(path), info.Size(), codexMaxArtifactBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%s changed while it was being opened", filepath.Base(path))
	}
	data, err := io.ReadAll(io.LimitReader(f, codexMaxArtifactBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > codexMaxArtifactBytes {
		return nil, fmt.Errorf("%s grew past the %d-byte artifact limit",
			filepath.Base(path), codexMaxArtifactBytes)
	}
	return data, nil
}

// codexReplaceFile writes data to a new file in path's directory and renames
// it over path. The rename replaces whatever entry sits at path — a symlink
// included — instead of writing through it, as os.WriteFile would.
func codexReplaceFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".redact-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		os.Remove(tmpName)
	}
	return err
}

// codexRolloutEnvelopes are the top-level `type` values a codex rollout line
// carries: every variant of RolloutItemWire in
// codex-rs/history/src/rollout_payload.rs, 0.152.1 through 0.170.0
// (dynamic_tools_updated arrived in 0.166.0; the set was unchanged from
// 0.157.0 to 0.159.3). Update it on a CODEX_VERSION bump, since one unknown
// line discards the whole file. They are
// underscored, where the tee'd `exec --json` stream uses dotted names, so
// the two never collide.
var codexRolloutEnvelopes = map[string]bool{
	"session_meta": true, "response_item": true, "event_msg": true,
	"turn_context": true, "compacted": true, "world_state": true,
	"inter_agent_communication": true, "inter_agent_communication_metadata": true,
	"security_risk_score": true, "realtime_item": true,
	// Added in 0.157.0; token_usage_record is on every response.
	"token_usage_record": true, "retained_context": true,
	// Added in 0.166.0: written when a thread's dynamic tools change
	// (codex-rs/core/src/session/thread_settings.rs).
	"dynamic_tools_updated": true,
}

// codexMaxArtifactBytes bounds what the artifact filters will read. A codex
// rollout for a long run is megabytes; the sessions directory is
// agent-writable, so without a bound a planted multi-gigabyte file would be
// read into the runner's memory to be "redacted".
const codexMaxArtifactBytes = 256 << 20

// codexIsRolloutFile reports whether path is a codex rollout, by parsing
// *every* line. The sessions directory is agent-writable, so a `.jsonl` there
// is a claim, not a fact — and checking only the first line would let a file
// open with one genuine envelope and carry anything after it into the run's
// artifacts.
func codexIsRolloutFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	if info, err := f.Stat(); err == nil && info.Size() > codexMaxArtifactBytes {
		return fmt.Errorf("is %d bytes, past the %d-byte artifact limit", info.Size(), codexMaxArtifactBytes)
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), maxTranscriptLineSize)
	seen := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			return fmt.Errorf("line %d is not JSON", seen+1)
		}
		if !codexRolloutEnvelopes[envelope.Type] {
			return fmt.Errorf("line %d is %q, not a codex rollout envelope",
				seen+1, sanitizeOutput(envelope.Type))
		}
		seen++
	}
	if seen > 0 {
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("cannot read the whole file: %w", err)
		}
		return nil
	}
	if err := scanner.Err(); err != nil {
		// An oversized first line reads as "no lines" without this, and the
		// file would be refused for the wrong reason.
		return fmt.Errorf("cannot read the first line: %w", err)
	}
	return fmt.Errorf("file is empty")
}
