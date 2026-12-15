// Package artifacts builds the copy of a run's output directory
// that CI uploads as the run artifact (ADR 0161).
//
// The runner leaves output/ untouched so eval-measure and post-scripts
// read the full run. Prepare then copies what the resolved level allows
// into a separate directory, and only that directory is uploaded:
//
//   - all: regular files in output/ except, at any depth, the working files
//     the runner uses while downloading from the sandbox: names matching
//     .fullsend-download-*, .*.fullsend-staging or .*.redact-*
//     (runtime.IsDownloadLeftover). CI stages only the cleared run.
//   - metadata: only metrics.json, eval-measurements.jsonl and
//     run-telemetry.jsonl from the top of each host run directory, with
//     content-capture attributes and events and the pre-script skip
//     reason stripped from the telemetry copy, and skip explanations
//     replaced in the measurements copy. Every other file stays out.
//   - none: nothing.
package artifacts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/evalmeasure"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
)

// MetricsFile is the behavioral metrics file the runner writes at the
// top of each run directory.
const MetricsFile = "metrics.json"

// MaxOutputFileBytes is the per-file limit for host output scanning and
// staging regular files at the all level. It preserves the 256 MiB Codex
// rollout allowance. It is not a total run-directory or memory limit.
const MaxOutputFileBytes = 256 << 20

// ErrOutputFileTooLarge indicates that an output file exceeded the byte limit.
var ErrOutputFileTooLarge = errors.New("output file exceeds the size limit")

// ErrMissingScanClearance means the CI invocation did not clear a run for
// full staging. Metadata staging does not need that clearance.
var ErrMissingScanClearance = errors.New("full artifact requires clearance from this invocation's output scan")

// ErrMissingRunIdentity means no current run can be selected for metadata.
var ErrMissingRunIdentity = errors.New("output scan did not clear this run and no current run directory could be identified; nothing is prepared")

// ClearedRun resolves the one run authorized by a runner-owned clearance file.
// Its parent must be the requested output directory; other runs are not copied.
func ClearedRun(outputDir, clearanceFile string) (string, error) {
	return readRunMarker(outputDir, clearanceFile, ErrMissingScanClearance)
}

func readRunMarker(outputDir, marker string, invalid error) (string, error) {
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", invalid
	}
	var data bytes.Buffer
	if err := readArtifactFile(marker, &data, 4096); err != nil {
		return "", invalid
	}
	runDir := data.String()
	base, err := filepath.Abs(outputDir)
	if err != nil || filepath.Dir(runDir) != base || !evalmeasure.IsHostRunDir(filepath.Base(runDir)) || filepath.Clean(runDir) != runDir {
		return "", invalid
	}
	info, err = os.Lstat(runDir)
	if err != nil || !info.IsDir() {
		return "", invalid
	}
	return runDir, nil
}

// PrepareRunMetadata stages only allowlisted metadata from the run named by
// the runner's separate identity marker. The marker never grants clearance.
func PrepareRunMetadata(outputDir, artifactDir, clearanceFile string) error {
	return prepareCopy(outputDir, artifactDir, func() error {
		if clearanceFile == "" {
			return ErrMissingRunIdentity
		}
		runDir, err := readRunMarker(outputDir, clearanceFile+".run", ErrMissingRunIdentity)
		if err != nil {
			return err
		}
		return copyRunMetadata(runDir, filepath.Join(artifactDir, filepath.Base(runDir)), MaxOutputFileBytes)
	})
}

// PrepareClearedRun stages only the authorized run, retaining its run folder.
func PrepareClearedRun(outputDir, artifactDir, clearanceFile string) error {
	if err := ResetArtifactDir(outputDir, artifactDir); err != nil {
		return err
	}
	runDir, err := ClearedRun(outputDir, clearanceFile)
	if err != nil {
		return err
	}
	return prepare(runDir, filepath.Join(artifactDir, filepath.Base(runDir)), config.ArtifactContentAll, MaxOutputFileBytes)
}

// MetadataFiles is the metadata-level allowlist: the run-level files a
// metadata artifact may hold. A file added to output/ later stays out
// until this list names it.
func MetadataFiles() []string {
	return []string{MetricsFile, evalmeasure.MeasurementsFile, telemetry.TelemetryFile}
}

// ResetArtifactDir empties artifactDir (creating it when absent), so a
// failed resolution or copy leaves nothing to upload. It refuses an
// artifactDir that overlaps outputDir.
func ResetArtifactDir(outputDir, artifactDir string) error {
	if artifactDir == "" {
		return errors.New("artifact directory is required")
	}
	if err := checkDisjoint(outputDir, artifactDir); err != nil {
		return err
	}
	if err := os.RemoveAll(artifactDir); err != nil {
		return fmt.Errorf("clearing artifact directory: %w", err)
	}
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		return fmt.Errorf("creating artifact directory: %w", err)
	}
	return nil
}

// Prepare copies what level allows from outputDir into artifactDir,
// which is emptied first. On error, artifactDir is emptied again so a partial
// copy is never uploaded. A missing outputDir copies nothing.
func Prepare(outputDir, artifactDir, level string) error {
	return prepare(outputDir, artifactDir, level, MaxOutputFileBytes)
}

func prepare(outputDir, artifactDir, level string, maxFileBytes int64) error {
	return prepareCopy(outputDir, artifactDir, func() error {
		switch level {
		case config.ArtifactContentAll:
			return prepareAll(outputDir, artifactDir, maxFileBytes)
		case config.ArtifactContentMetadata:
			return prepareMetadata(outputDir, artifactDir)
		case config.ArtifactContentNone:
			return nil
		default:
			return fmt.Errorf("unknown artifact content level %q", level)
		}
	})
}

func prepareCopy(outputDir, artifactDir string, stage func() error) error {
	if err := ResetArtifactDir(outputDir, artifactDir); err != nil {
		return err
	}
	if err := stage(); err != nil {
		if clearErr := ResetArtifactDir(outputDir, artifactDir); clearErr != nil {
			return errors.Join(err, clearErr)
		}
		return err
	}
	return nil
}

// checkDisjoint rejects an artifact directory equal to, inside, or
// containing the output directory: copying into it would recurse or
// clearing it would destroy the raw output. Both paths are compared after
// resolving symlinks, so a path reached through a symlinked parent cannot
// hide an overlap.
func checkDisjoint(outputDir, artifactDir string) error {
	out, err := resolvePath(outputDir)
	if err != nil {
		return err
	}
	art, err := resolvePath(artifactDir)
	if err != nil {
		return err
	}
	if within(out, art) || within(art, out) {
		return fmt.Errorf("artifact directory %s must not overlap output directory %s", artifactDir, outputDir)
	}
	return nil
}

// resolvePath returns the absolute path with symlinks resolved. When the
// path does not exist yet, its nearest existing ancestor is resolved and
// the missing components are joined back on.
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	var missing []string
	cur := abs
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolving %s: %w", p, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func within(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// prepareAll copies eligible regular files with a per-file size limit. It
// skips download working entries at any depth and omits symlinks, which an
// uploader might follow outside the staging directory.
func prepareAll(outputDir, artifactDir string, maxFileBytes int64) error {
	if _, err := os.Lstat(outputDir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(outputDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(outputDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			if !d.IsDir() {
				return errors.New("output root is not a directory")
			}
			return nil
		}
		if agentruntime.IsDownloadLeftover(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dst := filepath.Join(artifactDir, rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			return nil
		case d.IsDir():
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(dst, info.Mode().Perm()|0o700)
		case d.Type().IsRegular():
			if err := copyFile(path, dst, maxFileBytes); err != nil {
				return fmt.Errorf("staging output file: %w", err)
			}
			return nil
		default:
			// Sockets, devices and pipes are not artifact content.
			return nil
		}
	})
}

// metadataFilters rewrite the metadata files that can carry free text.
// A file whose filter fails is left out of the copy CI uploads.
var metadataFilters = map[string]func([]byte) ([]byte, error){
	telemetry.TelemetryFile:      StripTelemetry,
	evalmeasure.MeasurementsFile: StripMeasurements,
}

// unfilteredMetadataFiles are the metadata files copied as written, with
// the reason no filter applies. Every MetadataFiles entry is either here
// or in metadataFilters (TestMetadataFilesAllFilteredOrExplained).
var unfilteredMetadataFiles = map[string]string{
	MetricsFile: "runner-written counts, costs, model fallback reasons and runner paths; no agent, tracker or pre-script text",
}

// prepareMetadata copies the allowlisted run-level files from the top of
// each host run directory under outputDir. The telemetry copy has
// content capture and pre-script free text stripped, and the measurements
// copy has skip explanations replaced; a file that cannot be filtered is
// left out.
func prepareMetadata(outputDir, artifactDir string) error {
	entries, err := os.ReadDir(outputDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		// DirEntry type comes from Lstat, so a symlink is never a dir here.
		if !e.IsDir() || !evalmeasure.IsHostRunDir(e.Name()) {
			continue
		}
		srcDir := filepath.Join(outputDir, e.Name())
		dstDir := filepath.Join(artifactDir, e.Name())
		if err := copyRunMetadata(srcDir, dstDir, 0); err != nil {
			return err
		}
	}
	return nil
}

func copyRunMetadata(srcDir, dstDir string, maxBytes int64) error {
	for _, name := range MetadataFiles() {
		src := filepath.Join(srcDir, name)
		info, err := os.Lstat(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return err
		}
		dst := filepath.Join(dstDir, name)
		strip, filtered := metadataFilters[name]
		if !filtered {
			if err := copyFile(src, dst, maxBytes); err != nil {
				return err
			}
			continue
		}
		var data bytes.Buffer
		if err := readArtifactFile(src, &data, maxBytes); err != nil {
			return err
		}
		stripped, err := strip(data.Bytes())
		if err != nil {
			// Do not print the filter error: it may quote input text.
			fmt.Fprintf(os.Stderr, "fullsend: leaving %s out of the artifact: metadata could not be filtered\n", name)
			continue
		}
		if err := os.WriteFile(dst, stripped, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func readArtifactFile(path string, dst io.Writer, maxBytes int64) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	if maxBytes == 0 {
		_, err := io.Copy(dst, in)
		return err
	}
	info, err := in.Stat()
	if err != nil {
		return err
	}
	return CopyOutputBounded(dst, in, info.Size(), maxBytes)
}

// copyFile streams a file; a zero limit keeps the metadata copy unchanged.
// Prepare clears staging on any error, including a file growing past the cap.
func copyFile(src, dst string, maxBytes int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if maxBytes == 0 {
		_, err = io.Copy(out, in)
	} else {
		err = CopyOutputBounded(out, in, info.Size(), maxBytes)
	}
	return errors.Join(err, out.Close())
}

// CopyOutputBounded rejects an oversized file based on its reported size,
// then checks the actual byte count in case the file grew. On error the
// destination may hold partial data; callers must discard it.
func CopyOutputBounded(dst io.Writer, src io.Reader, size, maxBytes int64) error {
	if size > maxBytes {
		return ErrOutputFileTooLarge
	}
	n, err := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	if err != nil {
		return err
	}
	if n > maxBytes {
		return ErrOutputFileTooLarge
	}
	return nil
}
