package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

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
	if err := os.MkdirAll(findingsDir, 0o755); err != nil {
		printer.StepWarn("Could not create the sandbox security findings directory")
		return postScanArtifactsOutcome(scanErr, err)
	}
	remoteFindingsDir := sandbox.SandboxWorkspace + "/.security/"
	if dlErr := downloadFindings(sandboxName, remoteFindingsDir, findingsDir); dlErr != nil {
		printer.StepInfo("No sandbox security findings to extract")
	} else {
		printer.StepDone("Security findings extracted")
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
