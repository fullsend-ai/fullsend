package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
	"github.com/fullsend-ai/fullsend/internal/security"
)

// readOutputFile rejects oversized files before format detection. The size
// check avoids allocating a large buffer for a file already over the limit;
// the bounded read enforces the limit even if the file grows after Stat.
func readOutputFile(path string, maxBytes int64) ([]byte, error) {
	expected, err := lstatRegularOutput(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readOpenedOutputFile(f, expected, maxBytes)
}

func readOpenedOutputFile(f *os.File, expected os.FileInfo, maxBytes int64) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// Validate the opened file before reading any bytes: the path may have
	// changed between Lstat and Open.
	if !info.Mode().IsRegular() || !os.SameFile(expected, info) {
		return nil, errors.New("output file changed before it could be read")
	}
	var data bytes.Buffer
	if err := artifacts.CopyOutputBounded(&data, f, info.Size(), maxBytes); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func checkRegularOutput(path string) error {
	_, err := lstatRegularOutput(path)
	return err
}

func lstatRegularOutput(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("output is not a regular file")
	}
	return info, nil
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
