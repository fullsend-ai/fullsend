package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/security"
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
	return strings.Join(e.appendArtifactSummaries(parts), "; ")
}

func (e *postScanError) consoleDetail() string {
	var parts []string
	if e.terminal != nil {
		// runTerminalError only formats runner-owned counts, durations and exit codes.
		parts = append(parts, e.terminal.Error())
	}
	return strings.Join(e.appendArtifactSummaries(parts), "; ")
}

func (e *postScanError) appendArtifactSummaries(parts []string) []string {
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
	return parts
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
// With a validation_loop it needs a validated result (ADR 0022), even after
// a contained scan-only failure. Without one it runs after a successful agent,
// or after an agent or contained scan failure if the agent left a result file
// that parses and no other cause blocks posting. --no-post-script is checked
// by the caller.
func postScriptGate(h *harness.Harness, validationPassed, transcriptErrorOverride bool, runErr error, outputDir string) postScriptDecision {
	if h.ValidationLoop != nil && !validationPassed {
		return postScriptDecision{message: "Skipping post-script: validation did not pass"}
	}
	if veto := postScriptContainmentVeto(runErr); veto.message != "" {
		return veto
	}
	var scanErr *outputScanError
	scanFailed := errors.As(runErr, &scanErr)
	if veto := postScriptResultVeto(h, outputDir, scanErr); veto.message != "" {
		return veto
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
	// Validation establishes that the harness has a usable result, which need
	// not be the conventional JSON file. The containment and result vetoes
	// above still apply. Without validation, require a parseable result (#5705).
	if scanOnly {
		if h.ValidationLoop != nil {
			return postScriptDecision{
				run:      true,
				message:  "Validation passed but the output scan failed: running the post-script; the run still fails",
				scanOnly: true,
			}
		}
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

func postScriptContainmentVeto(runErr error) postScriptDecision {
	switch {
	case errors.Is(runErr, errUncontainedOversizedOutput):
		return postScriptDecision{message: "Skipping post-script: the output scan could not contain an oversized file"}
	case errors.Is(runErr, errUncontainedOutput):
		return postScriptDecision{message: "Skipping post-script: some unscanned output could not be contained"}
	default:
		return postScriptDecision{}
	}
}

func postScriptResultVeto(h *harness.Harness, outputDir string, scanErr *outputScanError) postScriptDecision {
	// A result file the scan could not write or sanitize is only still parseable
	// because the quarantine could not replace it either: its bytes were never
	// redacted, so posting it would publish them (#5705). This is checked before
	// the agent-failure branch because a joined error can hold both causes, and
	// that branch would otherwise post the file without ever consulting the scan
	// failure.
	for _, resultFile := range []string{agentResultPath(h, outputDir), filepath.Join(outputDir, "result.json")} {
		if resultFile == "" {
			continue
		}
		if scanErr != nil && scanErr.failedOn(resultFile) {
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
	return postScriptDecision{}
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

func captureArtifactScanSnapshot(dir, runDir string, outcome error, printer *ui.Printer) {
	if dir == "" || !scanPermitsFullArtifact(outcome) {
		return
	}
	if err := artifacts.CaptureScanSnapshot(dir, runDir); err != nil {
		printer.StepWarn("Could not capture the post-scan artifact snapshot; a full artifact will not be uploaded")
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
