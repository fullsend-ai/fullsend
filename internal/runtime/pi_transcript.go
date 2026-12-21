package runtime

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
)

// piSubagentSessionDir matches a sub-agent's session directory in a remote
// path: fullsend-agent.js gives child <seq> its own `--session-dir
// <sessionsDir>/<prefix>-<seq>`, so the sequence number is recoverable from
// the path and the child transcript can be named after the call that made
// it rather than colliding with the parent's on basename alone. The prefix
// is `agent` for an anonymous child and the persona name for a persona
// dispatch (#7031); a persona name is lowercase alphanumeric segments
// joined by hyphens, so the sequence is the last hyphen-separated run of
// digits and the greedy first group backtracks off it.
var piSubagentSessionDir = regexp.MustCompile(`/sessions/([a-z0-9][a-z0-9-]*)-(\d+)/`)

// piSubagentTranscriptName renders the local name of a session file found
// under the sessions dir: <agentLabel>-sub<seq>-<basename> for an anonymous
// child, <agentLabel>-sub<seq>-<persona>-<basename> when the child ran as a
// persona, and <agentLabel>-<basename> for the parent's own session.
func piSubagentTranscriptName(agentLabel, remotePath string) string {
	base := filepath.Base(remotePath)
	if m := piSubagentSessionDir.FindStringSubmatch(remotePath); m != nil {
		if m[1] == "agent" {
			return fmt.Sprintf("%s-sub%s-%s", agentLabel, m[2], base)
		}
		return fmt.Sprintf("%s-sub%s-%s-%s", agentLabel, m[2], m[1], base)
	}
	return fmt.Sprintf("%s-%s", agentLabel, base)
}

// piSubagentUsageLocalName is the extracted name of the Agent extension's
// usage file. It sits next to the transcripts so a run's sub-agent cost is
// auditable from the artifacts alone, not only through metrics.json.
func piSubagentUsageLocalName(agentLabel string) string {
	return agentLabel + "-subagents-usage.jsonl"
}

// ExtractTranscripts downloads pi's session JSONL files (written under the
// runner-owned sessions dir, possibly nested by working directory) into
// outputDir as <agentLabel>-<basename>, with the same path containment as
// the Claude handler. Sub-agent sessions (sessions/agent-<seq>/, written by
// the children fullsend-agent.js spawns) are saved as
// <agentLabel>-sub<seq>-<basename>, and the extension's usage file
// alongside them.
func (r PiRuntime) ExtractTranscripts(sandboxName, agentLabel, outputDir, progressVerbosity string) error {
	rep := newTranscriptReport(agentLabel, progressVerbosity)
	// The quiet count line prints however extraction ends, so a usage file
	// saved before a failed find is still counted.
	defer rep.end()
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("creating output dir: %w", err)
	}
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return fmt.Errorf("opening output root: %w", err)
	}
	defer root.Close()

	// The usage file lives beside the sessions dir, not inside it, so the
	// find below never sees it. Its absence is the ordinary case (no
	// sub-agent was dispatched, or the Agent tool is off).
	// Run renames it to <name>.read when it folds the cost into the metrics
	// (piSubagentUsageReadCommand), so that is the usual name here; the
	// un-renamed one is what is left when Run never got that far.
	read := r.piAgentUsagePath() + piSubagentUsageReadSuffix
	if remote, _, _, uerr := sandbox.Exec(sandboxName,
		fmt.Sprintf("if %s; then echo %s; elif %s; then echo %s; fi",
			piNonEmptyRegularFileTest(read), shellQuote(read),
			piNonEmptyRegularFileTest(r.piAgentUsagePath()), shellQuote(r.piAgentUsagePath())),
		10*time.Second,
	); uerr == nil && strings.TrimSpace(remote) != "" {
		remotePath := strings.TrimSpace(remote)
		localName := piSubagentUsageLocalName(agentLabel)
		// Through the same containment as the transcripts: this name is
		// built from agentLabel too, and agentLabel is the caller's.
		localPath, createErr := reserveContainedFile(root, outputDir, localName)
		switch {
		case createErr != nil:
			rep.skip("Skipping the sub-agent usage file (path rejected): %s: %v", QuoteForLog(localName), logSafeError{createErr})
		default:
			if dlErr := downloadRedactedTranscript(sandboxName, remotePath, localPath); dlErr != nil {
				rep.skip("Failed to copy the sub-agent usage file: %v", logSafeError{dlErr})
			} else {
				rep.saved("Saved sub-agent usage: %s", QuoteForLog(localName))
			}
		}
	}

	// NUL-separated: the sessions dir is agent-writable, and a file name with
	// a newline in it would otherwise split into two paths, either of which
	// can name a file outside the sessions dir. Each path is then checked as
	// codex checks its rollouts (codexValidSessionPath): under the sessions
	// dir, no "..", no control character, since the local name and the
	// report line are built from it.
	stdout, _, _, err := sandbox.Exec(sandboxName,
		fmt.Sprintf("find %s -type f -name '*.jsonl' -print0 2>/dev/null || true", shellQuote(r.piSessionsDir())),
		10*time.Second,
	)
	if err != nil {
		return fmt.Errorf("finding transcripts: %w", err)
	}
	if strings.TrimSpace(strings.ReplaceAll(stdout, "\x00", "")) == "" {
		rep.noneFound("No transcripts found")
		return nil
	}
	for _, remotePath := range strings.Split(stdout, "\x00") {
		// Whitespace alone (a trailing newline after the last NUL) names
		// no file and is not counted as a skip.
		if strings.TrimSpace(remotePath) == "" {
			continue
		}
		if vErr := codexValidSessionPath(r.piSessionsDir(), remotePath); vErr != nil {
			rep.skip("Skipping transcript (path rejected): %s",
				logSafeError{fmt.Errorf("%s: %w", redactSummary(remotePath), vErr)})
			continue
		}
		localName := piSubagentTranscriptName(agentLabel, remotePath)
		if !transcriptNameIsSafe(localName) {
			rep.skip("Skipping transcript (the name carries a secret): %s", QuoteForLog(redactSummary(localName)))
			continue
		}
		localPath, createErr := reserveContainedFile(root, outputDir, localName)
		if createErr != nil {
			rep.skip("Skipping (path rejected): %s: %v", QuoteForLog(localName), logSafeError{createErr})
			continue
		}
		if dlErr := downloadRedactedTranscript(sandboxName, remotePath, localPath); dlErr != nil {
			rep.skip("Failed to copy transcript: %v", logSafeError{dlErr})
			continue
		}
		rep.saved("Saved transcript: %s", QuoteForLog(localName))
	}
	return nil
}

// piNonEmptyRegularFileTest is a shell test for a non-empty regular file at
// path that is not a symlink: `[ -s ]` alone is true for a directory and
// follows a symlink. The downloads go through downloadSingleRegularFile all
// the same, since the path can change between this test and the download.
func piNonEmptyRegularFileTest(path string) string {
	q := shellQuote(path)
	return fmt.Sprintf("[ -f %s ] && [ ! -L %s ] && [ -s %s ]", q, q, q)
}

// reserveContainedFile checks localName against an os.Root opened on
// outputDir and returns the path to download to. Every name this file
// builds embeds the caller-supplied agentLabel, so none of them may be
// joined onto outputDir unchecked: root.Create refuses a name that would
// traverse out of the directory or follow a symlink out of it, and
// sandbox.DownloadFile takes a plain path, so the check has to happen
// before the download rather than inside it. The reservation is removed
// again because the downloader wants to create the file itself.
func reserveContainedFile(root *os.Root, outputDir, localName string) (string, error) {
	f, err := root.Create(localName)
	if err != nil {
		return "", err
	}
	f.Close()
	localPath := filepath.Join(outputDir, localName)
	os.Remove(localPath)
	return localPath, nil
}

// ExtractDebugLog downloads pi's stderr capture written when --debug is set,
// redacted (downloadRedactedDebugLog).
func (r PiRuntime) ExtractDebugLog(sandboxName, localPath, debug string) error {
	if debug == "" {
		return nil
	}
	return downloadRedactedDebugLog(sandboxName, r.WorkspaceDir()+"/"+piDebugLogFile, localPath)
}

// ParseTranscriptErrors scans every JSONL file in transcriptDir (the
// extracted session files and, when present, the tee'd output.jsonl) and
// reports those whose last run ended in error.
func (PiRuntime) ParseTranscriptErrors(transcriptDir string) []TranscriptError {
	entries, err := os.ReadDir(transcriptDir)
	if err != nil {
		return nil
	}
	var summaries []TranscriptError
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		if te, ok := parsePiTranscriptFile(filepath.Join(transcriptDir, entry.Name())); ok && te.IsError {
			summaries = append(summaries, te)
		}
	}
	return summaries
}

// ParseTranscriptFile is the runner's exit-0 override input: the tee'd
// --mode json stream. It also understands pi session files so
// ParseTranscriptErrors can use it on extracted sessions.
func (PiRuntime) ParseTranscriptFile(path string) (TranscriptError, bool) {
	return parsePiTranscriptFile(path)
}

func (PiRuntime) EmitTranscriptErrors(w io.Writer, summaries []TranscriptError) {
	emitTranscriptErrors(w, summaries)
}

// parsePiTranscriptFile classifies the file by its event vocabulary: a
// --mode json capture carries agent lifecycle events and is judged by
// parsePiStream's single ResultEvent; a session file carries
// {type:"message"} entries and is judged by its last assistant message's
// stopReason. Files with neither yield ok=false.
func parsePiTranscriptFile(path string) (TranscriptError, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return TranscriptError{}, false
	}
	source := filepath.Base(path)
	if isPiStreamCapture(data) {
		var result *ResultEvent
		_, _ = parsePiStream(bytes.NewReader(data), func(evt AgentEvent) {
			if e, ok := evt.(ResultEvent); ok {
				result = &e
			}
		})
		if result == nil {
			return TranscriptError{}, false
		}
		return TranscriptError{
			Source:       source,
			IsError:      result.IsError,
			ErrorMessage: truncateError(result.ErrorMessage),
			Subtype:      result.Subtype,
		}, true
	}
	return parsePiSessionEntries(data, source)
}

// isPiStreamCapture reports whether the JSONL contains agent lifecycle
// events, which only the --mode json stream emits (session files persist
// messages, not agent_start/agent_end). A whole-file substring check is
// safe against tool output that mentions these markers: inside a JSON
// string the quotes are escaped (\"type\":\"agent_end\"), so the raw byte
// sequence can only occur as a top-level event key.
func isPiStreamCapture(data []byte) bool {
	// pi writes compact JSON; the spaced variants cost nothing and cover a
	// hand-reformatted capture.
	for _, marker := range [][]byte{
		[]byte(`"type":"agent_start"`), []byte(`"type":"agent_end"`),
		[]byte(`"type":"message_end"`), []byte(`"type":"agent_settled"`),
		[]byte(`"type": "agent_start"`), []byte(`"type": "agent_end"`),
		[]byte(`"type": "message_end"`), []byte(`"type": "agent_settled"`),
	} {
		if bytes.Contains(data, marker) {
			return true
		}
	}
	return false
}

// piSessionEntry is the subset of a pi session file entry
// (packages/coding-agent/src/core/session-manager.ts SessionMessageEntry)
// needed to find the last assistant stopReason.
type piSessionEntry struct {
	Type    string        `json:"type"`
	Message piWireMessage `json:"message"`
}

func parsePiSessionEntries(data []byte, source string) (TranscriptError, bool) {
	var last *piWireMessage
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), maxTranscriptLineSize)
	for scanner.Scan() {
		line := scanner.Bytes()
		// Cheap pre-filter before unmarshalling; accept the spaced variant
		// too, as isPiStreamCapture does.
		if !bytes.Contains(line, []byte(`"type":"message"`)) && !bytes.Contains(line, []byte(`"type": "message"`)) {
			continue
		}
		var entry piSessionEntry
		if err := json.Unmarshal(line, &entry); err != nil || entry.Type != "message" {
			continue
		}
		if entry.Message.Role == "assistant" {
			msg := entry.Message
			last = &msg
		}
	}
	if last == nil {
		return TranscriptError{}, false
	}
	errMsg := ""
	if last.ErrorMessage != "" {
		errMsg = truncateError(redactSummary(last.ErrorMessage))
	}
	return TranscriptError{
		Source:       source,
		IsError:      piIsErrorStop(last.StopReason),
		ErrorMessage: errMsg,
		Subtype:      last.StopReason,
	}, true
}
