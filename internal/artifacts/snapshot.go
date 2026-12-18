package artifacts

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"

	"github.com/fullsend-ai/fullsend/internal/evalmeasure"
)

// ScanSnapshotEnv is the private handoff directory supplied by CI to the runner.
const ScanSnapshotEnv = "FULLSEND_ARTIFACT_SCAN_SNAPSHOT_DIR"

// ErrMissingScanSnapshot means no complete post-scan copy is available for CI.
var ErrMissingScanSnapshot = errors.New("full artifact requires a snapshot from this invocation's output scan")

// ErrMissingRunIdentity means no current run can be selected for metadata.
var ErrMissingRunIdentity = errors.New("no scan snapshot is available and no current run directory could be identified; nothing is prepared")

const (
	snapshotIdentity = "run"
	snapshotCapture  = "captured"
)

func privateSnapshotDir(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o077 == 0
}

// ResetScanSnapshot invalidates previous state before the runner identifies a
// new run. The wrapper owns and removes the handoff directory itself.
func ResetScanSnapshot(outputDir, dir string) error {
	if !privateSnapshotDir(dir) {
		return ErrMissingScanSnapshot
	}
	if err := checkDisjoint(outputDir, dir); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, snapshotIdentity)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.RemoveAll(filepath.Join(dir, snapshotCapture))
}

// RecordSnapshotRun records the live run's identity for metadata fallback;
// this marker alone never authorizes a full artifact. A handoff is single-use
// until reset; do not overwrite an identity or follow a link in its place.
func RecordSnapshotRun(dir, runDir string) error {
	if !privateSnapshotDir(dir) {
		return ErrMissingScanSnapshot
	}
	f, err := os.OpenFile(filepath.Join(dir, snapshotIdentity), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(runDir)
	return errors.Join(err, f.Close())
}

func snapshotRun(outputDir, dir string) (string, error) {
	if !privateSnapshotDir(dir) {
		return "", ErrMissingRunIdentity
	}
	marker := filepath.Join(dir, snapshotIdentity)
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", ErrMissingRunIdentity
	}
	var data bytes.Buffer
	if err := readArtifactFile(marker, &data, 4096); err != nil {
		return "", ErrMissingRunIdentity
	}
	runDir := data.String()
	base, err := filepath.Abs(outputDir)
	if err != nil || filepath.Dir(runDir) != base || !evalmeasure.IsHostRunDir(filepath.Base(runDir)) || filepath.Clean(runDir) != runDir {
		return "", ErrMissingRunIdentity
	}
	return runDir, nil
}

func isRealDir(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir()
}

// CaptureScanSnapshot copies eligible bytes, then publishes the copied tree
// with a rename. A partial copy is never visible at the published path.
func CaptureScanSnapshot(dir, runDir string) error {
	identified, err := snapshotRun(filepath.Dir(runDir), dir)
	if err != nil || identified != runDir || !isRealDir(runDir) {
		return ErrMissingRunIdentity
	}
	if err := checkDisjoint(filepath.Dir(runDir), dir); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".capture-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	copyDir := filepath.Join(tmp, filepath.Base(runDir))
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		return err
	}
	if err := prepareAll(runDir, copyDir, MaxOutputFileBytes); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, snapshotCapture))
}

// CheckSnapshotPaths prevents either staging or capture from clearing or
// copying an overlapping tree. An empty handoff cannot authorize any run.
func CheckSnapshotPaths(outputDir, artifactDir, dir string) error {
	if dir == "" {
		return nil
	}
	return errors.Join(checkDisjoint(outputDir, dir), checkDisjoint(dir, artifactDir))
}

// ResetArtifactDirAfterSnapshotError clears stale staging only when it is
// separate from both the nonempty snapshot path and the raw output.
func ResetArtifactDirAfterSnapshotError(outputDir, artifactDir, dir string) error {
	if err := checkDisjoint(dir, artifactDir); err != nil {
		return err
	}
	return ResetArtifactDir(outputDir, artifactDir)
}

// PrepareRunMetadata stages allowlisted live metadata for the identified run.
func PrepareRunMetadata(outputDir, artifactDir, dir string) error {
	if err := CheckSnapshotPaths(outputDir, artifactDir, dir); err != nil {
		return err
	}
	return prepareCopy(outputDir, artifactDir, func() error {
		runDir, err := snapshotRun(outputDir, dir)
		if err != nil || !isRealDir(runDir) {
			return ErrMissingRunIdentity
		}
		return copyRunMetadata(runDir, filepath.Join(artifactDir, filepath.Base(runDir)), MaxOutputFileBytes)
	})
}

// PrepareScanSnapshot stages only the captured tree, never the live run.
func PrepareScanSnapshot(outputDir, artifactDir, dir string) error {
	if err := CheckSnapshotPaths(outputDir, artifactDir, dir); err != nil {
		return err
	}
	return prepareCopy(outputDir, artifactDir, func() error {
		runDir, err := snapshotRun(outputDir, dir)
		if err != nil {
			return ErrMissingScanSnapshot
		}
		capture := filepath.Join(dir, snapshotCapture)
		name := filepath.Base(runDir)
		source := filepath.Join(capture, name)
		if !isRealDir(capture) || !isRealDir(source) {
			return ErrMissingScanSnapshot
		}
		dest := filepath.Join(artifactDir, name)
		if err := os.Mkdir(dest, 0o755); err != nil {
			return err
		}
		return prepareAll(source, dest, MaxOutputFileBytes)
	})
}
