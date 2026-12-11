package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/security"
)

// TestRedaction_NoSecretSurvivesAnyWrapping states what the Level 3
// record and the execute_tool spans guarantee, and checks it over every
// hostile wrapping a reviewer has constructed so far, enumerated — not
// one example per finding. The invariant: for every string the record or
// a span exports, no 12-byte run of a known secret's body appears, read
// three ways — as raw bytes, after the normalizer, and after decoding the
// record's JSON with every string walked. A known secret is one a
// SecretRedactor pattern matches, a runner env / provider-only env
// value the literal pass holds, or what a URL carries before its host or
// after its path — userinfo, a query, a fragment.
//
// Named exclusions, skipped below with the reason beside them and listed
// in docs/guides/dev/tracing.md ("Guarantee and limits"): an env value
// written in compatibility (fullwidth) forms, since the normalizer
// rewrites it and the literal pass matches only what the env has; a
// secret split across two parts or events; a secret matching no pattern
// and in no env — a token in a URL's path, in a URL holding a double
// quote that ends it (urlRun), what follows the quote and userinfo whose
// '@' follows it among them; a summary a pi or codex parser cut before the collector
// saw it, since that cut can split a value the parser's own scan did not
// see joined (a Claude summary is cut from a member the collector scans
// whole). Nothing else is excluded.
func TestRedaction_NoSecretSurvivesAnyWrapping(t *testing.T) {
	const window = 12

	// Deterministic bodies: lowercase letters and digits, so no 12-byte
	// window can occur in the noise (lowercase letters only) or in a mask.
	alnum := func(seed uint32, n int, alphabet string) string {
		var b strings.Builder
		x := seed
		for i := 0; i < n; i++ {
			x = x*1664525 + 1013904223
			b.WriteByte(alphabet[int(x>>24)%len(alphabet)])
		}
		return b.String()
	}
	const lowerDigits = "abcdefghijklmnopqrstuvwxyz0123456789"
	const upperDigits = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	noise := func(seed uint32, n int) string { return alnum(seed, n, "abcdefghijklmnopqrstuvwxyz") }

	type secret struct {
		name string
		text string // the whole secret as a stream would carry it
		body string // the part whose 12-byte windows must not survive
		env  bool   // held by the literal pass, not a pattern
	}
	envValue := alnum(11, 32, lowerDigits)
	providerValue := alnum(12, 32, lowerDigits)
	runnerEnv := map[string]string{"DEPLOY_PASSWORD": envValue}
	t.Setenv(workflowTokenEnv, providerValue)
	pemBody := alnum(13, 64, lowerDigits) + "\n" + alnum(14, 64, lowerDigits)
	pemHeader := "-----BEGIN " + "PRIVATE KEY-----" // split so the private-key lint stays quiet
	pemFooter := "-----END " + "PRIVATE KEY-----"
	mk := func(name string, seed uint32) [2]secret { // two instances, for the two-secrets wrapping
		var out [2]secret
		for i := range out {
			b := alnum(seed+uint32(i), 36, lowerDigits)
			switch name {
			case "github_pat":
				out[i] = secret{name, "ghp_" + b, b, false}
			case "aws_access_key":
				u := alnum(seed+uint32(i), 16, upperDigits)
				out[i] = secret{name, "AKIA" + u, u, false}
			case "runner_env":
				out[i] = secret{name, envValue, envValue, true}
			case "provider_env":
				out[i] = secret{name, providerValue, providerValue, true}
			case "private_key":
				out[i] = secret{name, pemHeader + "\n" + pemBody + "\n" + pemFooter, pemBody[:64], false}
			case "db_connection_password":
				p := b[:16]
				out[i] = secret{name, "postgres://user:" + p + "@db.example.com/app", p, false}
			case "json_field":
				p := b[:16]
				out[i] = secret{name, `"password":"` + p + `"`, p, false}
			case "env_assignment":
				out[i] = secret{name, "AWS_SECRET_ACCESS_KEY=" + b, b, false}
			case "auth_header":
				out[i] = secret{name, "Authorization: Bearer " + b[:32], b[:32], false}
			case "url_userinfo":
				out[i] = secret{name, "https://deploy:" + b[:16] + "@git.example.com/o/r", b[:16], false}
			case "url_userinfo_quoted": // shell quoting around the password
				out[i] = secret{name, "https://deploy:'" + b[:16] + "'@git.example.com/o/r", b[:16], false}
			case "url_userinfo_fullwidth": // a colon and an at sign the normalizer folds
				out[i] = secret{name, "https://deploy" + string(rune(0xff1a)) + b[:16] + string(rune(0xff20)) + "git.example.com/o/r", b[:16], false}
			case "url_query":
				out[i] = secret{name, "https://h.example.com/x?access_token=" + b[:16], b[:16], false}
			case "url_query_fullwidth": // a question mark the normalizer folds
				out[i] = secret{name, "https://h.example.com/x" + string(rune(0xff1f)) + "access_token=" + b[:16], b[:16], false}
			case "url_fragment":
				out[i] = secret{name, "https://app.example.com/cb#access_token=" + b[:16], b[:16], false}
			case "url_userinfo_escaped": // separators escaped for the shell or JSON
				out[i] = secret{name, `https:\/\/deploy:` + b[:16] + `@git.example.com\/o\/r`, b[:16], false}
			case "url_query_escaped":
				out[i] = secret{name, `https:\/\/h.example.com\/x?access_token=` + b[:16], b[:16], false}
			case "url_userinfo_slash": // a base64 password holds a '/'
				out[i] = secret{name, "https://deploy:ab+c/" + b[:16] + "=@git.example.com/o/r", b[:16], false}
			case "url_userinfo_double_quote": // a password holding a quote
				out[i] = secret{name, "https://deploy:" + b[:16] + `"x@git.example.com/o/r`, b[:16], false}
			case "url_userinfo_question": // a password holding a '?'
				out[i] = secret{name, "https://deploy:" + b[:16] + "?rest@git.example.com/o/r", b[:16], false}
			case "url_userinfo_hash": // a password holding a '#'
				out[i] = secret{name, "https://deploy:" + b[:16] + "#rest@git.example.com/o/r", b[:16], false}
			case "url_userinfo_escaped_colon": // the colon escaped for the shell too
				out[i] = secret{name, `https\:\/\/deploy:` + b[:16] + `@git.example.com/o/r`, b[:16], false}
			case "url_percent_encoded": // the whole URL percent-encoded, as a query value is
				out[i] = secret{name, "https%3A%2F%2Fdeploy%3A" + b[:16] + "%40git.example.com%2Fo%2Fr", b[:16], false}
			case "url_percent_encoded_nested": // percent-encoded, in a plain URL's path
				out[i] = secret{name, "https://proxy.example.com/fetch/https%3A%2F%2Fdeploy%3A" + b[:16] + "%40git.example.com", b[:16], false}
			case "url_percent_encoded_twice": // encoded in a query that was itself encoded
				out[i] = secret{name, "https%253A%252F%252Fdeploy%253A" + b[:16] + "%2540git.example.com", b[:16], false}
			case "url_mixed_colon_encoded": // the colon encoded, the slashes plain (Python's quote)
				out[i] = secret{name, "https%3A//deploy%3A" + b[:16] + "%40git.example.com/o/r", b[:16], false}
			case "url_mixed_colon_encoded_nested": // the same in a plain URL's path
				out[i] = secret{name, "https://proxy.example.com/fetch/https%3A//deploy%3A" + b[:16] + "%40git.example.com", b[:16], false}
			case "url_mixed_slashes_encoded": // the slashes encoded, the colon plain (Go's PathEscape)
				out[i] = secret{name, "https:%2F%2Fdeploy:" + b[:16] + "@git.example.com%2Fo%2Fr", b[:16], false}
			case "url_mixed_slashes_encoded_nested": // the same in a plain URL's path
				out[i] = secret{name, "https://proxy.example.com/fetch/https:%2F%2Fdeploy:" + b[:16] + "@git.example.com%2Fo%2Fr", b[:16], false}
			case "url_userinfo_percent_encoded": // userinfo encoded behind a plain separator
				out[i] = secret{name, "https://deploy%3A" + b[:16] + "%40git.example.com/o/r", b[:16], false}
			case "url_userinfo_percent_encoded_nested": // the same in a plain URL's path
				out[i] = secret{name, "https://proxy.example.com/fetch/https://deploy%3A" + b[:16] + "%40git.example.com", b[:16], false}
			case "url_query_percent_encoded": // the query's '?' encoded behind a plain separator
				out[i] = secret{name, "https://h.example.com/x%3Faccess_token=" + b[:16], b[:16], false}
			case "url_fragment_percent_encoded": // the fragment's '#' encoded behind a plain separator
				out[i] = secret{name, "https://app.example.com/cb%23access_token=" + b[:16], b[:16], false}
			case "url_nested": // a URL in another's path
				out[i] = secret{name, "https://proxy.example.com/https://u:" + b[:16] + "@h.example.com/x", b[:16], false}
			}
		}
		return out
	}
	secrets := [][2]secret{
		mk("github_pat", 100), mk("aws_access_key", 200), mk("runner_env", 300), mk("provider_env", 400),
		mk("private_key", 500), mk("db_connection_password", 600), mk("json_field", 700),
		mk("env_assignment", 800), mk("auth_header", 900),
		mk("url_userinfo", 1000), mk("url_userinfo_quoted", 1100), mk("url_userinfo_fullwidth", 1200),
		mk("url_query", 1300), mk("url_query_fullwidth", 1400), mk("url_fragment", 1500), mk("url_nested", 1600),
		mk("url_userinfo_escaped", 1700), mk("url_query_escaped", 1800),
		mk("url_userinfo_slash", 1900), mk("url_userinfo_double_quote", 2000), mk("url_userinfo_question", 2100), mk("url_userinfo_hash", 2200), mk("url_userinfo_escaped_colon", 2300), mk("url_percent_encoded", 2400), mk("url_percent_encoded_nested", 2500), mk("url_percent_encoded_twice", 2600),
		mk("url_mixed_colon_encoded", 2700), mk("url_mixed_colon_encoded_nested", 2800), mk("url_mixed_slashes_encoded", 2900), mk("url_mixed_slashes_encoded_nested", 3000), mk("url_userinfo_percent_encoded", 3100), mk("url_userinfo_percent_encoded_nested", 3200), mk("url_query_percent_encoded", 3300), mk("url_fragment_percent_encoded", 3400),
	}

	// Wrappings over the secret text; the ones that insert a character
	// do so at an offset into the body.
	insert := func(s secret, off int, ins string) string {
		i := strings.Index(s.text, s.body) + off
		return s.text[:i] + ins + s.text[i:]
	}
	zwSplit := func(s secret) string { return insert(s, len(s.body)/2, "\u200b") }
	fullwidth := func(s secret) string {
		var b strings.Builder
		for _, r := range s.body {
			if r >= 0x21 && r <= 0x7e {
				r += 0xfee0
			}
			b.WriteRune(r)
		}
		return strings.Replace(s.text, s.body, b.String(), 1)
	}
	tags := func(s secret) string {
		var b strings.Builder
		for i, r := range s.body {
			if i > 0 && i%4 == 0 {
				b.WriteRune(0xe0041) // TAG LATIN CAPITAL LETTER A
			}
			b.WriteRune(r)
		}
		return strings.Replace(s.text, s.body, b.String(), 1)
	}
	type wrapping struct {
		name      string
		wrap      func(a, b secret) string
		excluded  func(s secret) string // non-empty = the named exclusion's reason
		twoBodies bool
	}
	envExcluded := func(s secret) string {
		if s.env {
			return "an env value in compatibility forms: the normalizer rewrites it and the literal pass matches only what the env has"
		}
		return ""
	}
	none := func(secret) string { return "" }
	wrappings := []wrapping{
		{"plain", func(a, _ secret) string { return "see " + a.text + " here" }, none, false},
		{"csi eats the first letter", func(a, _ secret) string { return "\x1b[" + a.text }, none, false},
		{"csi eats the first letter, zero-width inside", func(a, _ secret) string { return "\x1b[" + zwSplit(a) }, none, false},
		{"csi colour around", func(a, _ secret) string { return "\x1b[31m" + a.text + "\x1b[0m" }, none, false},
		{"csi inside", func(a, _ secret) string { return insert(a, 3, "\x1b[0m") }, none, false},
		{"osc bel around", func(a, _ secret) string { return "\x1b]" + a.text + "\x07" }, none, false},
		{"osc st before", func(a, _ secret) string { return "\x1b]8;;x\x1b\\" + a.text }, none, false},
		{"repeated after csi", func(a, _ secret) string { return "\x1b[" + a.text + " " + a.text }, none, false},
		{"two secrets, second zero-width split", func(a, b secret) string { return a.text + " " + zwSplit(b) }, none, true},
		{"two secrets after csi, second zero-width split", func(a, b secret) string { return "\x1b[" + a.text + " " + zwSplit(b) }, none, true},
		{"U+200B at body+1", func(a, _ secret) string { return insert(a, 1, "\u200b") }, none, false},
		{"U+FEFF at body+4", func(a, _ secret) string { return insert(a, 4, "\ufeff") }, none, false},
		{"U+2060 at body middle", func(a, _ secret) string { return insert(a, len(a.body)/2, "\u2060") }, none, false},
		{"bidi override around", func(a, _ secret) string { return "\u202e" + a.text + "\u202c" }, none, false},
		{"tag characters every four bytes", func(a, _ secret) string { return tags(a) }, none, false},
		{"NUL inside", func(a, _ secret) string { return insert(a, 5, "\x00") }, none, false},
		{"invalid byte inside the body", func(a, _ secret) string { return insert(a, 1, "\xff") }, none, false},
		{"replacement character inside the body", func(a, _ secret) string { return insert(a, 1, "\ufffd") }, none, false},
		{"invalid byte after the body, secret straddling the summary cut", func(a, _ secret) string { return noise(4, 100) + " " + a.text + " \xff" }, none, false},
		{"variation selector inside", func(a, _ secret) string { return insert(a, 5, "\ufe0f") }, none, false},
		{"fullwidth body", func(a, _ secret) string { return fullwidth(a) }, envExcluded, false},
		{"inside 2 KiB of noise each side", func(a, _ secret) string { return noise(1, 2048) + " " + a.text + " " + noise(2, 2048) }, none, false},
		// The feedback is cut twice (truncateMiddleUTF8): feedbackHeadBytes
		// from the start, and feedbackTailBytes before the end.
		{"fullwidth body straddling the feedback head cut", func(a, _ secret) string {
			return noise(3, feedbackHeadBytes-48) + " " + fullwidth(a) + " " + noise(6, maxFeedbackBytes)
		}, envExcluded, false},
		{"body straddling the feedback head cut, 12 bytes before it", func(a, _ secret) string {
			return noise(5, feedbackHeadBytes-1-window-strings.Index(a.text, a.body)) + " " + a.text + " " + noise(7, maxFeedbackBytes)
		}, none, false},
		{"fullwidth body straddling the feedback tail cut", func(a, _ secret) string {
			fw := fullwidth(a)
			return noise(8, maxFeedbackBytes) + " " + fw + " " + noise(9, feedbackTailBytes-1-(len(fw)-48))
		}, envExcluded, false},
		{"body straddling the feedback tail cut, 12 bytes after it", func(a, _ secret) string {
			after := len(a.text) - strings.Index(a.text, a.body) - len(a.body)
			return noise(10, maxFeedbackBytes) + " " + a.text + " " + noise(11, feedbackTailBytes-1-window-after)
		}, none, false},
	}

	// Views of one exported string.
	normalizer := security.NewUnicodeNormalizer()
	views := func(out string) []string {
		vs := []string{out}
		if n := normalizer.Scan(out); n.Sanitized != "" {
			vs = append(vs, n.Sanitized)
		}
		if json.Valid([]byte(out)) {
			var v any
			if json.Unmarshal([]byte(out), &v) == nil {
				var walk func(any)
				walk = func(x any) {
					switch t := x.(type) {
					case string:
						vs = append(vs, t)
						if n := normalizer.Scan(t); n.Sanitized != "" {
							vs = append(vs, n.Sanitized)
						}
					case []any:
						for _, e := range t {
							walk(e)
						}
					case map[string]any:
						for _, e := range t {
							walk(e)
						}
					}
				}
				walk(v)
			}
		}
		return vs
	}
	survives := func(out, body string) string {
		for _, v := range views(out) {
			for i := 0; i+window <= len(body); i++ {
				if strings.Contains(v, body[i:i+window]) {
					return body[i : i+window]
				}
			}
		}
		return ""
	}

	// Surfaces: each takes the wrapped text and returns what was exported.
	collector := func() *contentCollector {
		c := newContentCollector(maxContentBytes)
		c.runnerEnv = runnerEnv
		return c
	}
	// jsonStr quotes text as a JSON string while keeping its bytes as the
	// stream would carry them: json.Marshal would coerce an invalid byte to
	// U+FFFD before the collector could see it.
	jsonStr := func(text string) string {
		var b strings.Builder
		b.WriteByte('"')
		for i := 0; i < len(text); i++ {
			switch c := text[i]; {
			case c == '"' || c == '\\':
				b.WriteByte('\\')
				b.WriteByte(c)
			case c < 0x20:
				fmt.Fprintf(&b, "\\u%04x", c)
			default:
				b.WriteByte(c)
			}
		}
		b.WriteByte('"')
		return b.String()
	}

	type surface struct {
		name string
		run  func(t *testing.T, text string) []string
	}
	viaCollector := func(f func(c *contentCollector, text string)) func(*testing.T, string) []string {
		return func(_ *testing.T, text string) []string {
			c := collector()
			f(c, text)
			return []string{c.Result("stop").OutputMessages}
		}
	}
	viaTracker := func(f func(tr *toolSpanTracker, text string)) func(*testing.T, string) []string {
		return func(t *testing.T, text string) []string {
			tr, rec, _ := toolSpanFixture(t)
			tr.runnerEnv = runnerEnv
			f(tr, text)
			var out []string
			for _, s := range endedToolSpans(rec) {
				out = append(out, s.Name)
				for _, kv := range s.Attributes {
					out = append(out, kv.Value.Emit())
				}
			}
			return out
		}
	}
	// The pi parser's real path to the record: its wire lines, through
	// ParsePiStream, into the collector, the tracker or both.
	piWire := func(toolName, args, result string, isError bool) string {
		return `{"type":"tool_execution_start","toolCallId":"toolu_01","toolName":` + jsonStr(toolName) + `,"args":` + args + "}\n" +
			`{"type":"tool_execution_end","toolCallId":"toolu_01","toolName":` + jsonStr(toolName) + `,"result":` + result +
			`,"isError":` + strconv.FormatBool(isError) + "}\n"
	}
	piResult := func(text string) string { return `{"content":[{"type":"text","text":` + jsonStr(text) + `}]}` }
	viaPi := func(wire func(text string) string) func(*testing.T, string) []string {
		return func(t *testing.T, text string) []string {
			c := collector()
			_, err := agentruntime.ParsePiStream(strings.NewReader(wire(text)), c.Handle)
			require.NoError(t, err)
			return []string{c.Result("stop").OutputMessages}
		}
	}
	// The codex parser's real path: one item, started then completed,
	// through ParseCodexStream into the collector.
	codexWire := func(item string) string {
		return `{"type":"item.started","item":` + item + "}\n" +
			`{"type":"item.completed","item":` + item + "}\n"
	}
	codexCommand := func(command, output string, exitCode int) string {
		return `{"id":"item_1","type":"command_execution","command":` + jsonStr(command) +
			`,"aggregated_output":` + jsonStr(output) + `,"exit_code":` + strconv.Itoa(exitCode) + `,"status":"completed"}`
	}
	codexMcp := func(args, result, errMsg string) string {
		errPart := "null"
		if errMsg != "" {
			errPart = `{"message":` + jsonStr(errMsg) + `}`
		}
		return `{"id":"item_1","type":"mcp_tool_call","server":"github","tool":"get_issue","arguments":` + args +
			`,"result":` + result + `,"error":` + errPart + `,"status":"completed"}`
	}
	viaCodex := func(wire func(text string) string) func(*testing.T, string) []string {
		return func(t *testing.T, text string) []string {
			c := collector()
			_, err := agentruntime.ParseCodexStream(strings.NewReader(wire(text)), c.Handle)
			require.NoError(t, err)
			return []string{c.Result("stop").OutputMessages}
		}
	}
	surfaces := []surface{
		{"redactText", func(_ *testing.T, text string) []string {
			var findings []security.Finding
			return []string{redactText(security.OutputPipeline(), runnerEnv, text, &findings)}
		}},
		{"text part", viaCollector(func(c *contentCollector, text string) { c.Handle(agentruntime.TextEvent{Text: text}) })},
		{"call name", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: text})
		})},
		{"call summary", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Summary: text})
		})},
		{"listed argument", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Arguments: `{"command":` + jsonStr(text) + `}`})
		})},
		{"unlisted argument", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Write", Arguments: `{"file_path":"/x","content":` + jsonStr(text) + `}`})
		})},
		{"array under a listed member", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Grep", Arguments: `{"path":[` + jsonStr(text) + `]}`})
		})},
		{"Claude call with its derived summary", viaCollector(func(c *contentCollector, text string) {
			// As the Claude parser derives a Bash summary: the member decoded
			// into a Go string (an invalid byte becomes U+FFFD) and cut to
			// maxCommandDisplay runes.
			var cmd string
			_ = json.Unmarshal([]byte(jsonStr(text)), &cmd)
			summary := cmd
			if r := []rune(cmd); len(r) > 120 {
				summary = string(r[:120]) + "…"
			}
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Summary: summary, Arguments: `{"command":` + jsonStr(text) + `}`})
		})},
		{"arguments that are not JSON", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Arguments: text})
		})},
		{"trailing input after the object", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Arguments: `{"command":"ls"} ` + text})
		})},
		{"tool result", viaCollector(func(c *contentCollector, text string) {
			c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash"})
			c.Handle(agentruntime.ToolResultEvent{ID: "toolu_01", Result: text})
		})},
		{"pi command and result", viaPi(func(text string) string {
			return piWire("bash", `{"command":`+jsonStr(text)+`}`, piResult(text), false)
		})},
		{"pi read path", viaPi(func(text string) string {
			return piWire("read", `{"path":`+jsonStr(text)+`}`, piResult("ok"), false)
		})},
		{"pi unlisted argument", viaPi(func(text string) string {
			return piWire("write", `{"path":"/x","content":`+jsonStr(text)+`}`, piResult("ok"), false)
		})},
		{"pi failed call", viaPi(func(text string) string {
			return piWire("bash", `{"command":"ls"}`, piResult(text), true)
		})},
		{"pi result as a plain string", viaPi(func(text string) string {
			return piWire("bash", `{"command":"ls"}`, jsonStr(text), false)
		})},
		{"pi result with no content list", viaPi(func(text string) string {
			return piWire("bash", `{"command":"ls"}`, `{"output":`+jsonStr(text)+`}`, false)
		})},
		{"pi failed call with no content list", viaPi(func(text string) string {
			return piWire("bash", `{"command":"ls"}`, `{"output":`+jsonStr(text)+`}`, true)
		})},
		{"pi failed call with a result that is not an object", viaPi(func(text string) string {
			return piWire("bash", `{"command":"ls"}`, `[`+jsonStr(text)+`]`, true)
		})},
		{"pi call cut off before it ends", viaPi(func(text string) string {
			return `{"type":"tool_execution_start","toolCallId":"toolu_01","toolName":"bash","args":{"command":` + jsonStr(text) + `}}` + "\n"
		})},
		{"pi result with no start", viaPi(func(text string) string {
			return `{"type":"tool_execution_end","toolCallId":"toolu_01","toolName":"bash","result":` + piResult(text) + `,"isError":false}` + "\n"
		})},
		{"codex command and output", viaCodex(func(text string) string {
			return codexWire(codexCommand(text, text, 0))
		})},
		{"codex failed command", viaCodex(func(text string) string {
			return codexWire(codexCommand("ls", text, 1))
		})},
		{"codex file change path", viaCodex(func(text string) string {
			return codexWire(`{"id":"item_1","type":"file_change","changes":[{"path":` + jsonStr(text) + `,"kind":"update"},{"path":"/x","kind":"add"}],"status":"completed"}`)
		})},
		{"codex MCP result", viaCodex(func(text string) string {
			return codexWire(codexMcp(`{}`, `{"content":[{"type":"text","text":`+jsonStr(text)+`}],"structured_content":null}`, ""))
		})},
		{"codex MCP error", viaCodex(func(text string) string {
			return codexWire(codexMcp(`{}`, "null", text))
		})},
		{"codex MCP arguments", viaCodex(func(text string) string {
			return codexWire(codexMcp(`{"query":`+jsonStr(text)+`}`, "null", ""))
		})},
		{"codex web search", viaCodex(func(text string) string {
			return codexWire(`{"id":"item_1","type":"web_search","query":` + jsonStr(text) + `}`)
		})},
		{"codex MCP structured content", viaCodex(func(text string) string {
			return codexWire(codexMcp(`{}`, `{"content":[],"structured_content":{"body":`+jsonStr(text)+`}}`, ""))
		})},
		{"codex MCP structured content, secret-named key", viaCodex(func(text string) string {
			return codexWire(codexMcp(`{}`, `{"content":[],"structured_content":{"password":`+jsonStr(text)+`}}`, ""))
		})},
		{"input message", func(t *testing.T, text string) []string {
			// The real path: the feedback is redacted, then composed into the
			// retry prompt (sanitized, cut, framed), then recorded.
			fb := redactFeedback(text, runnerEnv)
			prompt, sanitized := buildFeedbackPrompt(fb)
			attrs := recordedInput(t, collector(), prompt, promptHidesAlterations(fb, sanitized))
			var out []string
			for _, v := range attrs {
				out = append(out, v.Emit())
			}
			return out
		}},
		{"span name", viaTracker(func(tr *toolSpanTracker, text string) {
			tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: text})
			tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_01"})
		})},
		{"span id", viaTracker(func(tr *toolSpanTracker, text string) {
			tr.Handle(agentruntime.ToolUseEvent{ID: text, Name: "Bash"})
			tr.Handle(agentruntime.ToolResultEvent{ID: text})
		})},
		{"pi span id", func(t *testing.T, text string) []string {
			tr, rec, _ := toolSpanFixture(t)
			tr.runnerEnv = runnerEnv
			wire := `{"type":"tool_execution_start","toolCallId":` + jsonStr(text) + `,"toolName":"bash","args":{}}` + "\n" +
				`{"type":"tool_execution_end","toolCallId":` + jsonStr(text) + `,"toolName":"bash","result":"","isError":false}` + "\n"
			_, err := agentruntime.ParsePiStream(strings.NewReader(wire), tr.Handle)
			require.NoError(t, err)
			var out []string
			for _, s := range endedToolSpans(rec) {
				out = append(out, s.Name)
				for _, kv := range s.Attributes {
					out = append(out, kv.Value.Emit())
				}
			}
			return out
		}},
		{"codex span id", func(t *testing.T, text string) []string {
			tr, rec, _ := toolSpanFixture(t)
			tr.runnerEnv = runnerEnv
			wire := codexWire(`{"id":` + jsonStr(text) + `,"type":"command_execution","command":"ls","aggregated_output":"","exit_code":0,"status":"completed"}`)
			_, err := agentruntime.ParseCodexStream(strings.NewReader(wire), tr.Handle)
			require.NoError(t, err)
			var out []string
			for _, s := range endedToolSpans(rec) {
				out = append(out, s.Name)
				for _, kv := range s.Attributes {
					out = append(out, kv.Value.Emit())
				}
			}
			return out
		}},
	}

	for _, pair := range secrets {
		a, b := pair[0], pair[1]
		for _, w := range wrappings {
			for _, s := range surfaces {
				t.Run(fmt.Sprintf("%s/%s/%s", a.name, w.name, s.name), func(t *testing.T) {
					// The cases share only read-only fixtures, so run them
					// in parallel: serially, this test alone takes minutes
					// under -race. The parent's t.Setenv stays in force
					// until every parallel subtest has finished.
					t.Parallel()
					if reason := w.excluded(a); reason != "" {
						t.Skip("named exclusion: " + reason)
					}
					text := w.wrap(a, b)
					require.NotEmpty(t, survives(text, a.body), "control: the detector must see the secret in the input")
					for _, out := range s.run(t, text) {
						if run := survives(out, a.body); run != "" {
							t.Fatalf("%q of the first secret survives in %q", run, out)
						}
						if w.twoBodies {
							if run := survives(out, b.body); run != "" {
								t.Fatalf("%q of the second secret survives in %q", run, out)
							}
						}
					}
				})
			}
		}
	}
}

// TestCodexStructuredContentIsNotRecorded covers a secret only its field name
// identifies: no pattern matches the value alone, so it must not reach the
// record without that name. The invariant test's secrets each have a form
// the redactor knows, so its structured-content surfaces cannot show this.
func TestCodexStructuredContentIsNotRecorded(t *testing.T) {
	const value = "Zq9xLm2Pw7KdR4tY"
	var findings []security.Finding
	require.Equal(t, value, redactText(security.OutputPipeline(), nil, value, &findings),
		"control: the redactor must not recognise the value by itself")

	record := func(t *testing.T, result, status string) string {
		t.Helper()
		item := `{"id":"item_1","type":"mcp_tool_call","server":"s","tool":"t","arguments":{},"result":` + result +
			`,"error":null,"status":"` + status + `"}`
		c := newContentCollector(maxContentBytes)
		_, err := agentruntime.ParseCodexStream(strings.NewReader(
			`{"type":"item.started","item":`+item+"}\n"+`{"type":"item.completed","item":`+item+"}\n"), c.Handle)
		require.NoError(t, err)
		return c.Result("stop").OutputMessages
	}

	for _, key := range []string{"password", "value"} {
		for _, status := range []string{"completed", "failed"} {
			t.Run(key+"/"+status, func(t *testing.T) {
				structured := `{"` + key + `":"` + value + `","nested":{"` + key + `":["` + value + `"]}}`
				out := record(t, `{"content":[],"structured_content":`+structured+`}`, status)
				require.Contains(t, out, `"tool_call"`, "control: the call is recorded")
				require.NotContains(t, out, value)
			})
		}
	}

	t.Run("the same object as a text block is masked by its key", func(t *testing.T) {
		out := record(t, `{"content":[{"type":"text","text":`+strconv.Quote(`{"password":"`+value+`"}`)+`}],"structured_content":null}`, "completed")
		require.Contains(t, out, `"tool_call_response"`)
		require.NotContains(t, out, value)
	})
}
