package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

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
	opts.setDefaults()
	annotations := os.Getenv("GITHUB_ACTIONS") == "true"
	if opts.annotation != nil {
		annotations = *opts.annotation
	}
	if _, err := os.Lstat(outputDir); os.IsNotExist(err) {
		printer.StepInfo("No output files to scan")
		return nil
	}
	if opts.pipeline == nil {
		opts.pipeline = security.OutputPipeline()
	}
	s := outputScan{
		outputDir: outputDir, findingsDir: filepath.Join(outputDir, "security"), traceID: traceID,
		printer: printer, quiet: config.ProgressIsQuiet(progressVerbosity), annotations: annotations, opts: opts,
	}
	if err := opts.walk(outputDir, s.visit); err != nil {
		return errors.Join(errUncontainedOutput, err)
	}
	return s.finish()
}

// outputScan accumulates per-file failures so the walk can still sanitize the
// remaining files. Printed failures are count-only at every verbosity; wrapped
// paths and causes remain available to telemetry and the posting gate (ADR 0163).
type outputScan struct {
	outputDir, findingsDir, traceID                     string
	printer                                             *ui.Printer
	quiet, annotations                                  bool
	opts                                                outputScanOptions
	unreadable, unwritable, unsanitizable, findingCount int
	writeErrs                                           []error
	auditErr                                            error
}

func (s *outputScan) visit(path string, d os.DirEntry, err error) error {
	if err != nil {
		// An entry the walk cannot open is output that cannot be scanned:
		// everything under it would reach the artifact unredacted. The walk
		// continues and the run fails closed once it finishes (#5705).
		s.writeErrs = append(s.writeErrs, walkFailure(s.outputDir, path, err, &s.unreadable))
		return nil
	}
	if path == s.outputDir && !d.IsDir() {
		return errUncontainedOutput
	}
	if d.IsDir() {
		// Skip the security findings directory itself.
		if path == s.findingsDir {
			return filepath.SkipDir
		}
		// The staged skill trees are runner input, not agent output.
		if path == filepath.Join(s.outputDir, "skills") {
			return filepath.SkipDir
		}
		return nil
	}
	relPath, _ := filepath.Rel(s.outputDir, path)
	if !d.Type().IsRegular() {
		s.unreadable++
		s.writeErrs = append(s.writeErrs, containOutputFailure(path, fmt.Errorf("could not inspect non-regular output %s", relPath), s.opts.quarantine))
		return nil
	}
	// The persona manifest is runner-written input as well (#6158).
	if path == filepath.Join(s.outputDir, personasFileName) {
		return nil
	}
	// Skip the telemetry JSONL: it is still open for append, and any
	// Level 3 conversation content in it was already redacted at
	// assembly (contentCollector) before reaching a span, as were the
	// tool names and call ids on execute_tool spans (toolSpanTracker), so
	// it needs no post-hoc sweep.
	if path == filepath.Join(s.outputDir, telemetry.TelemetryFile) {
		return nil
	}
	content, readErr := s.opts.read(path, artifacts.MaxOutputFileBytes)
	if readErr != nil {
		// A file that cannot be read cannot be scanned, so its bytes would
		// reach the artifact unredacted. It is contained like a write
		// failure and the run fails closed (#5705).
		s.unreadable++
		s.writeErrs = append(s.writeErrs, containOutputFailure(path, fmt.Errorf("could not read %s: %w", relPath, readErr), s.opts.quarantine))
		return nil
	}
	out, findings, alert, scanErr := sanitizeOutputContent(path, content, s.opts.pipeline, s.opts)
	if scanErr != nil {
		s.unsanitizable++
		s.writeErrs = append(s.writeErrs, containOutputFailure(path, fmt.Errorf("could not sanitize %s: %w", relPath, scanErr), s.opts.quarantine))
		return nil
	}
	if alert != nil || len(findings) > 0 {
		s.apply(path, relPath, content, out, findings, alert)
	}
	return nil
}

func (s *outputScan) apply(path, relPath string, input, output []byte, findings []security.Finding, alert func(*ui.Printer, []byte)) {
	if len(findings) == 0 && bytes.Equal(input, output) {
		return
	}
	if s.annotations && alert != nil {
		alert(s.printer, output)
	}
	s.findingCount += len(findings)
	for _, finding := range findings {
		if !s.quiet {
			s.printer.StepWarn(fmt.Sprintf("Sanitized [%s] in %s: %s", finding.Name, relPath, finding.Detail))
		}
		if s.auditErr == nil {
			s.auditErr = appendHostOutputFinding(s.findingsDir, filepath.Join(s.findingsDir, "findings.jsonl"), security.TracedFinding{
				TraceID: s.traceID, Timestamp: time.Now().UTC().Format(time.RFC3339), Phase: "host_output", Finding: finding,
			})
		}
	}
	if err := s.opts.write(path, output, 0o644); err != nil {
		s.unwritable++
		s.writeErrs = append(s.writeErrs, containOutputFailure(path, fmt.Errorf("could not write sanitized %s: %w", relPath, err), s.opts.quarantine))
	}
}

func (s *outputScan) finish() error {
	if s.unreadable > 0 {
		s.printer.StepWarn(fmt.Sprintf("Could not read %d output file(s)", s.unreadable))
	}
	if s.unwritable > 0 {
		s.printer.StepWarn(fmt.Sprintf("Could not write %d sanitized output file(s)", s.unwritable))
	}
	if s.unsanitizable > 0 {
		s.printer.StepWarn(fmt.Sprintf("Could not sanitize %d output file(s)", s.unsanitizable))
	}
	if s.findingCount > 0 {
		s.printer.StepWarn(fmt.Sprintf("Sanitized %d finding(s) in output files", s.findingCount))
	} else if len(s.writeErrs) == 0 && s.auditErr == nil {
		s.printer.StepDone("Output files clean — no issues found")
	}
	var scanErr error
	if err := errors.Join(s.writeErrs...); err != nil {
		scanErr = &outputScanError{
			err:    err,
			files:  s.unreadable + s.unwritable + s.unsanitizable,
			failed: failedOutputPaths(s.writeErrs),
		}
	}
	if s.auditErr != nil {
		return &postScanArtifactsError{scan: scanErr, chain: fmt.Errorf("recording host output findings: %w", s.auditErr)}
	}
	return scanErr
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

// sanitizeOutputContent keeps structured streams and documents out of the
// plain-text pipeline, where replacement could corrupt JSON syntax.
func sanitizeOutputContent(path string, content []byte, pipeline *security.Pipeline, opts outputScanOptions) ([]byte, []security.Finding, func(*ui.Printer, []byte), error) {
	ext := strings.ToLower(filepath.Ext(path))
	isDocument := security.IsJSONDocument(content)
	streamExt := ext == ".jsonl" || ext == ".ndjson"
	isLines := (!isDocument && (streamExt || security.IsJSONLines(content))) ||
		(isDocument && streamExt && !bytes.Contains(bytes.TrimSpace(content), []byte("\n")))
	if isLines {
		out, findings, err := opts.lines(content, pipeline)
		return out, findings, alertOnRecordRemoval, err
	}
	if isDocument {
		out, findings, err := opts.document(content, pipeline)
		return out, findings, alertOnOutputRemoval, err
	}
	result := pipeline.Scan(string(content))
	if len(result.Findings) == 0 {
		return nil, nil, nil, nil
	}
	return []byte(result.Sanitized), result.Findings, nil, nil
}

func (opts *outputScanOptions) setDefaults() {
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
}
