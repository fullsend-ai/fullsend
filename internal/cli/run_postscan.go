package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// postScanRunError combines the run's own terminal outcome with the failure of
// the post-agent output scan and the sandbox audit collection. The scan failure
// must not replace an agent failure: the post-script gate keys off
// agentFailedError to run the post-script with FULLSEND_AGENT_EXIT_CODE set, and
// the run error has to name every cause (#5705). Each cause also stays
// identifiable, so postScriptGate can tell a scan-only failure, which may still
// post the result the scan left intact, from one joined with a timeout or a
// broken audit chain, which must skip.
func postScanRunError(terminalErr, artifactsErr error) error {
	e := &postScanError{terminal: terminalErr}
	var artifacts *postScanArtifactsError
	if errors.As(artifactsErr, &artifacts) {
		e.scan, e.chain = artifacts.scan, artifacts.chain
	} else {
		e.scan = artifactsErr
	}
	if e.terminal == nil && e.scan == nil && e.chain == nil {
		return nil
	}
	return e
}

// postScanError is the run error once the post-agent scan has run. It keeps the
// run's terminal outcome, the output-scan failure and the audit-chain failure
// apart instead of flattening them into one join, because the post-script gate
// treats a scan-only failure differently from a run that also timed out or broke
// its audit chain (#5705). Every cause stays reachable through errors.As.
type postScanError struct {
	terminal error
	scan     error
	chain    error
}

func (e *postScanError) Error() string {
	return joinedPostScanDetail(e.terminal, e.scan, e.chain)
}

func (e *postScanError) QuietStatusDetail() string {
	var parts []string
	if e.terminal != nil {
		var agentErr *agentFailedError
		switch {
		case errors.As(e.terminal, &agentErr):
			parts = append(parts, agentErr.Error())
		case strings.HasPrefix(e.terminal.Error(), "agent timed out after "):
			parts = append(parts, "agent timed out")
		default:
			parts = append(parts, "agent run did not complete successfully")
		}
	}
	if e.scan != nil {
		var detail quietStatusDetailer
		if errors.As(e.scan, &detail) {
			parts = append(parts, detail.QuietStatusDetail())
		} else {
			parts = append(parts, postAgentScanFailurePrefix)
		}
	}
	if e.chain != nil {
		parts = append(parts, "audit log collection or integrity check failed")
	}
	return strings.Join(parts, "; ")
}

func (e *postScanError) Unwrap() []error {
	errs := make([]error, 0, 3)
	for _, err := range []error{e.terminal, e.scan, e.chain} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// postScanArtifactsError is what collectPostScanSecurityArtifacts returns: the
// output-scan failure and the audit-chain failure kept apart so postScanRunError
// can preserve the distinction (#5705).
type postScanArtifactsError struct {
	scan  error
	chain error
}

func (e *postScanArtifactsError) Error() string {
	return joinedPostScanDetail(e.scan, e.chain)
}

func joinedPostScanDetail(causes ...error) string {
	if err := errors.Join(causes...); err != nil {
		return err.Error()
	}
	return ""
}

func (e *postScanArtifactsError) Unwrap() []error {
	errs := make([]error, 0, 2)
	for _, err := range []error{e.scan, e.chain} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// agentFailedError ends a run without a validation_loop whose agent failed
// (#8305). The post-script gate tells it apart from other run errors.
type agentFailedError struct {
	exitCode int
}

func (e *agentFailedError) Error() string {
	return fmt.Sprintf("agent failed with exit code %d", e.exitCode)
}

// postScriptDecision says whether the post-script runs, with the warning to
// print. agentExitCode is set when it runs after a failed agent.
type postScriptDecision struct {
	run           bool
	message       string
	failure       error // fails an otherwise successful run when posting is blocked
	agentExitCode int
	scanOnly      bool // the post-script is running despite a contained scan-only failure
}

var errOutputScanRemovedResult = errors.New("the output scan removed the result file")

// postScriptGate decides whether the post-script runs once the agent is done.
// With a validation_loop it needs a validated result (ADR 0022). Without one
// it runs after a successful agent, after a failed agent only when the agent
// left a result file that parses (#8305), and after a failed output scan only
// when that scan is the run's only failure and it left a result file that
// parses, so the result is still reported while the run fails. --no-post-script
// is checked by the caller.
func postScriptGate(h *harness.Harness, validationPassed, transcriptErrorOverride bool, runErr error, outputDir string) postScriptDecision {
	if h.ValidationLoop != nil && !validationPassed {
		return postScriptDecision{message: "Skipping post-script: validation did not pass"}
	}
	if errors.Is(runErr, errUncontainedOversizedOutput) {
		return postScriptDecision{message: "Skipping post-script: the output scan could not contain an oversized file"}
	}
	if errors.Is(runErr, errUncontainedOutput) {
		return postScriptDecision{message: "Skipping post-script: some unscanned output could not be contained"}
	}
	// A result file the scan could not write or sanitize is only still parseable
	// because the quarantine could not replace it either: its bytes were never
	// redacted, so posting it would publish them (#5705). This is checked before
	// the agent-failure branch because a joined error can hold both causes, and
	// that branch would otherwise post the file without ever consulting the scan
	// failure.
	var scanErr *outputScanError
	scanFailed := errors.As(runErr, &scanErr)
	for _, resultFile := range []string{agentResultPath(h, outputDir), filepath.Join(outputDir, "result.json")} {
		if resultFile == "" {
			continue
		}
		if scanFailed && scanErr.failedOn(resultFile) {
			return postScriptDecision{message: "Skipping post-script: the output scan could not redact the result file"}
		}
		if data, err := readOutputFile(resultFile, agentResultMaxBytes); err == nil {
			if _, removed := security.OutputRemoval(data); removed {
				return postScriptDecision{
					message: "Skipping post-script: " + errOutputScanRemovedResult.Error(),
					failure: errOutputScanRemovedResult,
				}
			}
		}
	}
	if scanFailed && transcriptErrorOverride {
		return postScriptDecision{message: "Skipping post-script: agent reported error via transcript"}
	}
	// A scan-only failure may still report the result it left intact, but a run
	// that also timed out, broke its audit chain or reported a transcript error
	// keeps that cause's outcome: the scan must not turn it into a post-script
	// run (#5705).
	scanOnly := scanFailed && scanOnlyRunError(runErr)
	var agentErr *agentFailedError
	if errors.As(runErr, &agentErr) {
		if scanFailed && !scanOnly {
			return postScriptDecision{message: "Skipping post-script: agent run failed"}
		}
		// A broken audit chain or any other terminal cause joined with the
		// agent failure must skip the post-script even when the output scan was
		// clean: on main that chain error was the run error by itself, so the
		// result was never posted (#5705).
		if postScanBlocksAgentFailure(runErr) {
			return postScriptDecision{message: "Skipping post-script: agent run failed"}
		}
		resultFile, ok := agentResultFile(h, outputDir)
		if !ok {
			return postScriptDecision{message: fmt.Sprintf("Skipping post-script: agent failed with exit code %d and left no result file that parses", agentErr.exitCode)}
		}
		return postScriptDecision{
			run:           true,
			message:       fmt.Sprintf("Agent failed with exit code %d but left %s: running the post-script; the run still fails", agentErr.exitCode, filepath.Base(resultFile)),
			agentExitCode: agentErr.exitCode,
		}
	}
	// A scan failure fails the run, but one unreadable, unwritable or
	// unsanitizable file anywhere under the run directory must not turn a
	// completed report into silence: when the agent's own result file survived
	// the scan and still parses, the post-script runs and the run still fails
	// (#5705).
	if scanOnly {
		resultFile, ok := agentResultFile(h, outputDir)
		if !ok {
			return postScriptDecision{message: "Skipping post-script: the output scan failed and left no result file that parses"}
		}
		return postScriptDecision{
			run:      true,
			message:  fmt.Sprintf("The output scan failed but left %s: running the post-script; the run still fails", filepath.Base(resultFile)),
			scanOnly: true,
		}
	}
	if runErr != nil {
		return postScriptDecision{message: "Skipping post-script: agent run failed"}
	}
	if transcriptErrorOverride {
		return postScriptDecision{message: "Skipping post-script: agent reported error via transcript"}
	}
	return postScriptDecision{run: true}
}

// postScanBlocksAgentFailure reports whether a post-scan run error carries, next
// to an agent failure, a cause that must skip the post-script: a broken audit
// chain or any terminal cause other than the agent failure itself. A scan-only
// post-scan error around the agent failure does not block; postScriptGate handles
// that case itself so the intact result is still reported (#5705).
func postScanBlocksAgentFailure(runErr error) bool {
	var postScan *postScanError
	if !errors.As(runErr, &postScan) {
		return false
	}
	if postScan.chain != nil {
		return true
	}
	if postScan.terminal == nil {
		return false
	}
	var agentErr *agentFailedError
	return !errors.As(postScan.terminal, &agentErr)
}

// scanOnlyRunError reports whether the output scan is the run's only failure, or
// shares it with nothing worse than a failed agent, which the gate handles on its
// own. A timeout, a broken audit chain or any other joined cause makes a scan
// failure ineligible to run the post-script: on main a broken chain returned the
// chain error alone and skipped it (#5705).
func scanOnlyRunError(runErr error) bool {
	var postScan *postScanError
	if errors.As(runErr, &postScan) {
		if postScan.chain != nil {
			return false
		}
		if postScan.terminal == nil {
			return true
		}
		var agentErr *agentFailedError
		return errors.As(postScan.terminal, &agentErr)
	}
	// A run error that did not come through postScanRunError holds no separate
	// causes to inspect, so it counts as scan-only only when it is a single
	// error chain: a bare scan failure or one wrapped for the quiet wording.
	var scanErr *outputScanError
	if !errors.As(runErr, &scanErr) {
		return false
	}
	_, joined := runErr.(interface{ Unwrap() []error })
	return !joined
}

// agentResultMaxBytes caps how much of the sandbox-written result file the
// runner reads; a larger file counts as no result.
const agentResultMaxBytes = 4 << 20

func agentResultPath(h *harness.Harness, outputDir string) string {
	name := h.RunnerEnv["FULLSEND_OUTPUT_FILE"]
	if name == "" {
		name = "agent-result.json"
	}
	if name != filepath.Base(name) || name == "." || name == ".." {
		return ""
	}
	return filepath.Join(outputDir, name)
}

// agentResultFile returns the configured result when it is a JSON object and
// not a fail-closed marker. It defaults to agent-result.json.
func agentResultFile(h *harness.Harness, outputDir string) (string, bool) {
	path := agentResultPath(h, outputDir)
	if path == "" {
		return "", false
	}
	data, err := readOutputFile(path, agentResultMaxBytes)
	if err != nil {
		return "", false
	}
	var obj map[string]any
	if json.Unmarshal(data, &obj) != nil || obj == nil {
		return "", false
	}
	// A file the output scan replaced with a fail-closed marker is valid JSON
	// but not the agent's result: posting it would report a marker as the
	// review (#5705).
	if _, removed := security.OutputRemoval(data); removed {
		return "", false
	}
	return path, true
}

// scanOutputFiles runs the output security pipeline (unicode normalization and
// secret redaction) on extracted output files, recursively walking all
// subdirectories (iteration-N/output/, etc.). At the quiet progress level
// (ADR 0163) it prints counts only: file paths and finding details, which
// can carry agent-chosen names and matched text, stay in findings.jsonl.
func scanOutputFiles(outputDir, traceID, progressVerbosity string, printer *ui.Printer) error {
	return scanOutputFilesWithOptions(outputDir, traceID, progressVerbosity, printer, outputScanOptions{})
}

// sanitizeDocumentFn sanitizes one JSON document. It is injected as a parameter
// rather than read from a package global so tests can stub the decoder-limit
// failure without introducing mutable package state.
type sanitizeDocumentFn func([]byte, *security.Pipeline) ([]byte, []security.Finding, error)

// sanitizeLinesFn sanitizes one JSONL stream record by record.
type sanitizeLinesFn func([]byte, *security.Pipeline) ([]byte, []security.Finding, error)

type outputScanOptions struct {
	write      func(string, []byte, os.FileMode) error
	document   sanitizeDocumentFn
	lines      sanitizeLinesFn
	read       func(string, int64) ([]byte, error)
	walk       func(string, fs.WalkDirFunc) error
	quarantine func(string) error
	annotation *bool // nil uses the runner environment
	pipeline   *security.Pipeline
}

func scanOutputFilesWithOptions(outputDir, traceID, progressVerbosity string, printer *ui.Printer, opts outputScanOptions) error {
	if opts.write == nil {
		opts.write = os.WriteFile
	}
	if opts.document == nil {
		opts.document = security.SanitizeJSONDocument
	}
	if opts.lines == nil {
		opts.lines = security.SanitizeJSONLines
	}
	if opts.read == nil {
		opts.read = readOutputFile
	}
	if opts.walk == nil {
		opts.walk = filepath.WalkDir
	}
	if opts.quarantine == nil {
		opts.quarantine = quarantineOutput
	}
	annotations := os.Getenv("GITHUB_ACTIONS") == "true"
	if opts.annotation != nil {
		annotations = *opts.annotation
	}
	quiet := config.ProgressIsQuiet(progressVerbosity)
	if _, err := os.Lstat(outputDir); os.IsNotExist(err) {
		printer.StepInfo("No output files to scan")
		return nil
	}

	pipeline := opts.pipeline
	if pipeline == nil {
		pipeline = security.OutputPipeline()
	}
	findingCount := 0
	// At every verbosity, unreadable, unwritable and unsanitizable files are counted, not
	// named, in the printed log. The collected failures still name each file and
	// wrap its cause, so telemetry keeps the full text, and the returned error's
	// QuietStatusDetail gives the completion comment the count (ADR 0163).
	unreadable, unwritable, unsanitizable := 0, 0, 0
	// Write and sanitizer failures are collected rather than returned from the
	// walk callback so every remaining file is still scanned and redacted. The
	// run still fails closed once the walk finishes (#5705).
	var writeErrs []error
	var auditErr error
	findingsDir := filepath.Join(outputDir, "security")
	findingsPath := filepath.Join(findingsDir, "findings.jsonl")
	apply := func(path, relPath string, input, output []byte, findings []security.Finding, alert func(*ui.Printer, []byte)) {
		if len(findings) == 0 && bytes.Equal(input, output) {
			return
		}
		if annotations && alert != nil {
			alert(printer, output)
		}
		findingCount += len(findings)
		for _, finding := range findings {
			if !quiet {
				printer.StepWarn(fmt.Sprintf("Sanitized [%s] in %s: %s", finding.Name, relPath, finding.Detail))
			}
			if auditErr == nil {
				auditErr = appendHostOutputFinding(findingsDir, findingsPath, security.TracedFinding{
					TraceID: traceID, Timestamp: time.Now().UTC().Format(time.RFC3339), Phase: "host_output", Finding: finding,
				})
			}
		}
		if err := opts.write(path, output, 0o644); err != nil {
			unwritable++
			writeErrs = append(writeErrs, containOutputFailure(path, fmt.Errorf("could not write sanitized %s: %w", relPath, err), opts.quarantine))
		}
	}

	err := opts.walk(outputDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// An entry the walk cannot open is output that cannot be scanned:
			// everything under it would reach the artifact unredacted. The walk
			// continues and the run fails closed once it finishes (#5705).
			writeErrs = append(writeErrs, walkFailure(outputDir, path, err, &unreadable))
			return nil
		}
		if path == outputDir && !d.IsDir() {
			return errUncontainedOutput
		}
		if d.IsDir() {
			// Skip the security findings directory itself.
			if path == findingsDir {
				return filepath.SkipDir
			}
			// The staged skill trees are runner input, not agent output.
			if path == filepath.Join(outputDir, "skills") {
				return filepath.SkipDir
			}
			return nil
		}
		relPath, _ := filepath.Rel(outputDir, path)
		if !d.Type().IsRegular() {
			unreadable++
			writeErrs = append(writeErrs, containOutputFailure(path, fmt.Errorf("could not inspect non-regular output %s", relPath), opts.quarantine))
			return nil
		}
		// The persona manifest is runner-written input as well (#6158).
		if path == filepath.Join(outputDir, personasFileName) {
			return nil
		}
		// Skip the telemetry JSONL: it is still open for append, and any
		// Level 3 conversation content in it was already redacted at
		// assembly (contentCollector) before reaching a span, as were the
		// tool names and call ids on execute_tool spans (toolSpanTracker), so
		// it needs no post-hoc sweep.
		if path == filepath.Join(outputDir, telemetry.TelemetryFile) {
			return nil
		}
		content, readErr := opts.read(path, artifacts.MaxOutputFileBytes)
		if readErr != nil {
			// A file that cannot be read cannot be scanned, so its bytes would
			// reach the artifact unredacted. It is contained like a write
			// failure and the run fails closed (#5705).
			unreadable++
			writeErrs = append(writeErrs, containOutputFailure(path, fmt.Errorf("could not read %s: %w", relPath, readErr), opts.quarantine))
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))

		// JSONL and NDJSON are sanitized record by record so one record never
		// rewrites another (#5705). Multi-document streams in files with other
		// extensions (such as a .json file holding multiple records) are also
		// recognized by content and handled per record rather than falling
		// through to the plain-text scan.
		isDocument := security.IsJSONDocument(content)
		streamExt := ext == ".jsonl" || ext == ".ndjson"
		isLines := (!isDocument && (streamExt || security.IsJSONLines(content))) ||
			(isDocument && streamExt && !bytes.Contains(bytes.TrimSpace(content), []byte("\n")))
		if isLines {
			out, jsonLineFindings, scanErr := opts.lines(content, pipeline)
			if scanErr != nil {
				unsanitizable++
				writeErrs = append(writeErrs, containOutputFailure(path, fmt.Errorf("could not sanitize %s: %w", relPath, scanErr), opts.quarantine))
				return nil
			}
			// A record that was replaced with a marker is not a whole-file
			// marker, so this is the only place its loss reaches an operator.
			// The alert is gated on findings so a clean file that already
			// contains a marker-equal line (a re-scanned artifact, a fixture,
			// or a line the agent wrote on purpose) does not raise a false
			// error when this pass removed nothing.
			apply(path, relPath, content, out, jsonLineFindings, alertOnRecordRemoval)
			return nil
		}

		// Structurally sanitize valid JSON so redaction never breaks JSON
		// syntax and fails closed (#5705). The test tolerates a leading UTF-8
		// BOM, so a document that carries one is not left to the text scan,
		// where a redaction could still break its syntax. Non-JSON files fall
		// through to the plain text scan below.
		if isDocument {
			out, jsonFindings, jsonErr := opts.document(content, pipeline)
			if jsonErr != nil {
				unsanitizable++
				writeErrs = append(writeErrs, containOutputFailure(path, fmt.Errorf("could not sanitize %s: %w", relPath, jsonErr), opts.quarantine))
				return nil
			}
			apply(path, relPath, content, out, jsonFindings, alertOnOutputRemoval)
			return nil
		}

		// Non-JSON files: run plain text pipeline scan.
		result := pipeline.Scan(string(content))
		if len(result.Findings) > 0 {
			apply(path, relPath, content, []byte(result.Sanitized), result.Findings, nil)
		}
		return nil
	})
	if err != nil {
		return errors.Join(errUncontainedOutput, err)
	}

	if unreadable > 0 {
		printer.StepWarn(fmt.Sprintf("Could not read %d output file(s)", unreadable))
	}
	if unwritable > 0 {
		printer.StepWarn(fmt.Sprintf("Could not write %d sanitized output file(s)", unwritable))
	}
	if unsanitizable > 0 {
		printer.StepWarn(fmt.Sprintf("Could not sanitize %d output file(s)", unsanitizable))
	}
	if findingCount > 0 {
		printer.StepWarn(fmt.Sprintf("Sanitized %d finding(s) in output files", findingCount))
	} else if len(writeErrs) == 0 && auditErr == nil {
		printer.StepDone("Output files clean — no issues found")
	}
	var scanErr error
	if err := errors.Join(writeErrs...); err != nil {
		scanErr = &outputScanError{
			err:    err,
			files:  unreadable + unwritable + unsanitizable,
			failed: failedOutputPaths(writeErrs),
		}
	}
	if auditErr != nil {
		return &postScanArtifactsError{scan: scanErr, chain: fmt.Errorf("recording host output findings: %w", auditErr)}
	}
	return scanErr
}

func appendHostOutputFinding(dir, path string, finding security.TracedFinding) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("findings directory is not a real directory")
	}
	if err := checkRegularOutput(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return security.AppendFinding(path, finding)
}

// readOutputFile rejects oversized files before format detection. The size
// check avoids allocating a large buffer for a file already over the limit;
// the bounded read enforces the limit even if the file grows after Stat.
func readOutputFile(path string, maxBytes int64) ([]byte, error) {
	if err := checkRegularOutput(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var data bytes.Buffer
	if err := artifacts.CopyOutputBounded(&data, f, info.Size(), maxBytes); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func checkRegularOutput(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("output is not a regular file")
	}
	return nil
}

// failedOutputPaths collects the paths of the output files the scan could not
// handle. The gate needs them to tell a result file that survived the scan from
// one the scan failed on, and the paths stay internal: they name agent-chosen
// files, so they never reach a printed line (ADR 0163).
func failedOutputPaths(errs []error) []string {
	var paths []string
	for _, err := range errs {
		var failure *outputFileFailure
		if errors.As(err, &failure) {
			paths = append(paths, failure.path)
		}
	}
	return paths
}

// outputFileFailure records one output file the scan could not read, sanitize or
// write, with the path it could not handle. The path is not part of the message
// the quiet level prints; it is kept so the post-script gate can refuse to post a
// result file this scan could not redact (#5705).
type outputFileFailure struct {
	path string
	err  error
}

func (e *outputFileFailure) Error() string { return e.err.Error() }
func (e *outputFileFailure) Unwrap() error { return e.err }

// postAgentScanFailurePrefix labels a failed post-agent output scan in the run
// error and in the fixed text the completion comment carries at quiet.
const postAgentScanFailurePrefix = "post-agent output scan failed"

// outputScanError is the run error for a post-agent output scan that could not
// handle some output files. Its message names each file and wraps the cause, so
// telemetry and the root span keep the detail (ADR 0163). At the quiet progress
// level the completion comment gets QuietStatusDetail instead: an output file
// name is the agent's to choose, and the comment is posted where anyone who can
// see the issue or pull request reads it (#5705).
type outputScanError struct {
	err   error
	files int
	// failed holds the paths of the output files the scan could not handle. The
	// post-script gate uses it to tell a result file that survived the scan from
	// one whose write or sanitization failed, which can still parse when the
	// quarantine could not replace it (#5705). Like every other path here it is
	// internal: never printed, never posted.
	failed []string
}

func (e *outputScanError) Error() string { return e.err.Error() }
func (e *outputScanError) Unwrap() error { return e.err }

// failedOn reports whether the scan could not handle path, or any directory that
// contains it, so the bytes at path were never guaranteed redacted.
func (e *outputScanError) failedOn(path string) bool {
	for _, failed := range e.failed {
		if failed == path {
			return true
		}
		// A directory the walk could not open was never scanned, and neither was
		// anything under it.
		if strings.HasPrefix(path, failed+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// QuietStatusDetail is the fixed text the completion comment carries at quiet:
// how many output files the scan could not handle, never a name or a cause.
func (e *outputScanError) QuietStatusDetail() string {
	return fmt.Sprintf("%s: %d file(s) could not be scanned", postAgentScanFailurePrefix, e.files)
}

// alertOnOutputRemoval emits a ::error:: workflow command when an output file
// was replaced whole by a fail-closed marker. Everything the agent wrote into
// that file is gone, and a lost review that only shows up as one scan line is
// the silent failure #5705 set out to fix. GitHub Actions renders the command as
// an error annotation; Forgejo Actions sets GITHUB_ACTIONS too but prints the
// line in the step log, since it has no annotation view. Only the marker's fixed
// reason reaches the line: a file path or a matched value could carry
// agent-chosen text (ADR 0163).
func alertOnOutputRemoval(printer *ui.Printer, sanitized []byte) {
	reason, removed := security.OutputRemoval(sanitized)
	if !removed {
		return
	}
	printer.Raw("::error::Output file replaced with a fail-closed marker: " + reason + "\n")
}

// alertOnRecordRemoval emits a ::error:: workflow command for each distinct
// reason a JSONL record was replaced with a fail-closed marker. Such a file
// keeps its records, so it is never a whole-file marker, and the record's loss
// would otherwise show up only as one scan line — the silent failure #5705 set
// out to fix. GitHub Actions renders the command as an annotation; Forgejo
// prints it in the step log. Only the marker's fixed reason reaches the line,
// never a path or a matched value (ADR 0163).
func alertOnRecordRemoval(printer *ui.Printer, sanitized []byte) {
	for _, reason := range security.OutputRecordRemovals(sanitized) {
		printer.Raw("::error::Output record replaced with a fail-closed marker: " + reason + "\n")
	}
}

var errUncontainedOutput = errors.New("unscanned output could not be contained")
var errUncontainedOversizedOutput = errors.New("oversized output file could not be replaced or removed")

func containOutputFailure(path string, cause error, quarantine func(string) error) error {
	if err := quarantine(path); err != nil {
		cause = errors.Join(cause, errUncontainedOutput, err)
		if errors.Is(cause, artifacts.ErrOutputFileTooLarge) {
			cause = errors.Join(cause, errUncontainedOversizedOutput)
		}
	}
	return &outputFileFailure{path: path, err: cause}
}

// walkFailure records an entry the walk could not open. Nothing under it was
// scanned, so the run fails closed instead of shipping those bytes as an
// artifact (#5705). The entry is not quarantined: it may be a directory, and the
// files it holds were never opened. The path stays in the error at every
// progress level; only the printed line is trimmed at quiet, and the completion
// comment gets a count (failureStatusDetail, ADR 0163).
func walkFailure(outputDir, path string, walkErr error, unreadable *int) error {
	*unreadable = *unreadable + 1
	relPath, err := filepath.Rel(outputDir, path)
	if err != nil {
		relPath = path
	}
	return &outputFileFailure{path: path, err: errors.Join(errUncontainedOutput, fmt.Errorf("could not read %s: %w", relPath, walkErr))}
}

// quarantineOutput replaces path with the fail-closed marker, removing it if even
// that write fails, so unredacted bytes do not reach the uploaded artifact. When
// neither works — a read-only directory is the common case — the original file is
// still on disk, and the returned error says so instead of leaving the failed
// quarantine unreported while the run's failure looks like a plain write error.
func quarantineOutput(path string) error {
	if marker, ok := security.OutputRemovalDocument(security.RemovalReasonUnwritable); ok && checkRegularOutput(path) == nil {
		if err := os.WriteFile(path, marker, 0o644); err == nil {
			return nil
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		// No path reaches the message: the file name can be agent-chosen
		// (ADR 0163), and the caller already names it when it is safe to.
		return errors.New("unredacted output file could not be replaced or removed")
	}
	return nil
}

// downloadFindingsFn extracts the sandbox-side findings directory. It is a
// parameter of collectPostScanSecurityArtifacts rather than a package global so
// tests can observe the ordering contract without a sandbox and without mutable
// package state.
type downloadFindingsFn func(sandboxName, remoteDir, localDir string) error

// collectPostScanSecurityArtifacts extracts the sandbox-side security findings
// and verifies the audit hash chain. scanErr is the outcome of the host output
// scan; it is returned after the audit trail has been collected, so a failed
// scan never skips the artifacts that explain the failure.
func collectPostScanSecurityArtifacts(runDir, sandboxName string, printer *ui.Printer, progressVerbosity string, scanErr error, downloadFindings downloadFindingsFn) error {
	findingsDir := filepath.Join(runDir, "security")
	if err := os.MkdirAll(findingsDir, 0o755); err == nil {
		remoteFindingsDir := sandbox.SandboxWorkspace + "/.security/"
		if dlErr := downloadFindings(sandboxName, remoteFindingsDir, findingsDir); dlErr != nil {
			printer.StepInfo("No sandbox security findings to extract")
		} else {
			printer.StepDone("Security findings extracted")
		}
	}
	var chainErr error
	findingsJSONL := filepath.Join(runDir, "security", "findings.jsonl")
	if statErr := checkRegularOutput(findingsJSONL); statErr == nil {
		cv, verifyErr := security.VerifyChain(findingsJSONL)
		switch {
		case verifyErr != nil:
			printer.StepWarn(failureLine("Audit log verification error", verifyErr, progressVerbosity))
			chainErr = verifyErr
		case !cv.Valid:
			line, err := auditChainFailure(cv.BrokenMsg, progressVerbosity)
			printer.StepFail(line)
			chainErr = err
		case cv.Entries > 0:
			printer.StepDone(fmt.Sprintf("Audit log integrity verified (%d entries)", cv.Entries))
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		printer.StepWarn(failureLine("Audit log verification error", statErr, progressVerbosity))
		chainErr = statErr
	}
	return postScanArtifactsOutcome(scanErr, chainErr)
}

func postScanArtifactsOutcome(scanErr, chainErr error) error {
	var audit *postScanArtifactsError
	if errors.As(chainErr, &audit) {
		chainErr = audit.chain
	}
	if errors.As(scanErr, &audit) {
		chainErr = errors.Join(chainErr, audit.chain)
		scanErr = audit.scan
	}
	if scanErr != nil {
		// The wrap keeps a scan error's own fixed quiet wording reachable
		// through errors.As, so the completion comment can post a count instead
		// of the agent-chosen file names (outputScanError, ADR 0163).
		scanErr = fmt.Errorf("%s: %w", postAgentScanFailurePrefix, scanErr)
	}
	if scanErr == nil && chainErr == nil {
		return nil
	}
	return &postScanArtifactsError{scan: scanErr, chain: chainErr}
}

func recordArtifactRunIdentity(path, runDir string, printer *ui.Printer) {
	if path == "" {
		return
	}
	if err := os.WriteFile(path+".run", []byte(runDir), 0o600); err != nil {
		printer.StepWarn("Could not record the current run for artifact metadata fallback")
	}
}

func recordArtifactScanClearance(path, runDir string, outcome error, printer *ui.Printer) {
	if path == "" || !scanPermitsFullArtifact(outcome) {
		return
	}
	if err := os.WriteFile(path, []byte(runDir), 0o600); err != nil {
		printer.StepWarn("Could not record output scan clearance; a full artifact will not be uploaded")
	}
}

func scanPermitsFullArtifact(outcome error) bool {
	if outcome == nil {
		return true
	}
	var artifactsErr *postScanArtifactsError
	var scanErr *outputScanError
	return errors.As(outcome, &artifactsErr) && artifactsErr.chain == nil &&
		errors.As(artifactsErr.scan, &scanErr) && !errors.Is(scanErr, errUncontainedOutput)
}
