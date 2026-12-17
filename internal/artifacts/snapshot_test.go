package artifacts

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func newSnapshotTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(t.TempDir(), "snapshot-")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestArtifactSnapshotStaging(t *testing.T) {
	t.Parallel()
	out, dest, dir := t.TempDir(), t.TempDir(), newSnapshotTestDir(t)
	runDir := filepath.Join(out, testRunDir)
	writeTree(t, out, map[string]string{
		testRunDir + "/notes.txt": "at capture", testRunDir + "/deleted.txt": "still in snapshot",
		testRunDir + "/run-telemetry.jsonl": "initial telemetry\n", "fs-cod-fedcba/notes.txt": "other run",
		testRunDir + "/iteration-1/.fullsend-download-123/notes.txt": "temporary download",
	})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Symlink(filepath.Join(runDir, "notes.txt"), filepath.Join(runDir, "link")))
	must(ResetScanSnapshot(out, dir))
	must(RecordSnapshotRun(dir, runDir))
	if err := RecordSnapshotRun(dir, filepath.Join(out, "fs-cod-fedcba")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("recording another identity returned %v, want %v", err, os.ErrExist)
	}
	must(CaptureScanSnapshot(dir, runDir))
	must(os.Remove(filepath.Join(runDir, "deleted.txt")))
	writeTree(t, runDir, map[string]string{
		"notes.txt": "later replacement", "post-script.txt": "later write",
		"run-telemetry.jsonl": "initial telemetry\nfinal telemetry\n", "eval-measurements.jsonl": "later measurement",
	})
	writeTree(t, dest, map[string]string{"stale.txt": "previous job"})
	must(PrepareScanSnapshot(out, dest, dir))
	want := []string{testRunDir + "/deleted.txt", testRunDir + "/notes.txt", testRunDir + "/run-telemetry.jsonl"}
	if got := listTree(t, dest); !slices.Equal(got, want) {
		t.Fatalf("staged files = %v, want %v", got, want)
	}
	for file, want := range map[string]string{"notes.txt": "at capture", "deleted.txt": "still in snapshot", "run-telemetry.jsonl": "initial telemetry\n"} {
		got, err := os.ReadFile(filepath.Join(dest, testRunDir, file))
		if err != nil || string(got) != want {
			t.Errorf("staged %s = %q, err = %v; want %q", file, got, err, want)
		}
	}
	// A new invocation may not reuse the old run identity or capture.
	must(ResetScanSnapshot(out, dir))
	if err := PrepareScanSnapshot(out, dest, dir); !errors.Is(err, ErrMissingScanSnapshot) || len(listTree(t, dest)) != 0 {
		t.Fatalf("snapshot survived reset: %v", err)
	}
}

func TestArtifactSnapshotUnavailable(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"identity only", "wrong root", "wrong basename", "oversized identity", "symlink capture", "legacy file", "partial capture", "empty flag", "world-readable handoff"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			out, dest, dir := t.TempDir(), t.TempDir(), newSnapshotTestDir(t)
			runDir := filepath.Join(out, testRunDir)
			writeTree(t, runDir, map[string]string{"notes.txt": "live output"})
			writeTree(t, dest, map[string]string{"stale.txt": "previous job"})
			identity := runDir
			switch mode {
			case "wrong root":
				identity = filepath.Join(t.TempDir(), testRunDir)
			case "wrong basename":
				identity = filepath.Join(out, "unrelated")
			case "oversized identity":
				identity = string(make([]byte, 4097))
			case "symlink capture":
				if err := os.Symlink(out, filepath.Join(dir, snapshotCapture)); err != nil {
					t.Fatal(err)
				}
			case "partial capture":
				writeTree(t, dir, map[string]string{".capture-partial/" + testRunDir + "/notes.txt": "incomplete"})
			case "empty flag":
				identity = ""
			}
			if err := RecordSnapshotRun(dir, identity); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "legacy file":
				dir = filepath.Join(dir, snapshotIdentity)
			case "empty flag":
				dir = ""
			case "world-readable handoff":
				// Make permissions the only reason to reject this snapshot.
				if err := CaptureScanSnapshot(dir, runDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := PrepareScanSnapshot(out, dest, dir); !errors.Is(err, ErrMissingScanSnapshot) {
				t.Fatalf("PrepareScanSnapshot: %v, want %v", err, ErrMissingScanSnapshot)
			}
			if got := listTree(t, dest); len(got) != 0 {
				t.Errorf("denied staging left files: %v", got)
			}
		})
	}
}

func TestArtifactSnapshotCopyFailure(t *testing.T) {
	t.Parallel()
	out, dir, dest := t.TempDir(), newSnapshotTestDir(t), t.TempDir()
	runDir := filepath.Join(out, testRunDir)
	writeTree(t, runDir, map[string]string{"a-note.txt": "copied first", "z-oversized.txt": "sparse", "metrics.json": `{"count":1}`})
	if err := os.Truncate(filepath.Join(runDir, "z-oversized.txt"), MaxOutputFileBytes+1); err != nil {
		t.Fatal(err)
	}
	if err := RecordSnapshotRun(dir, runDir); err != nil {
		t.Fatal(err)
	}
	if err := CaptureScanSnapshot(dir, runDir); !errors.Is(err, ErrOutputFileTooLarge) {
		t.Fatalf("CaptureScanSnapshot: %v, want %v", err, ErrOutputFileTooLarge)
	}
	if got := listTree(t, dir); !slices.Equal(got, []string{snapshotIdentity}) {
		t.Fatalf("partial snapshot was retained: %v", got)
	}
	if err := PrepareRunMetadata(out, dest, dir); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, dest); !slices.Equal(got, []string{testRunDir + "/metrics.json"}) {
		t.Fatalf("metadata fallback staged %v", got)
	}
}

func TestArtifactSnapshotOverlap(t *testing.T) {
	t.Parallel()
	out, dir := newSnapshotTestDir(t), newSnapshotTestDir(t)
	writeTree(t, dir, map[string]string{"keep.txt": "private handoff"})
	if err := PrepareScanSnapshot(out, dir, dir); err == nil {
		t.Fatal("expected overlapping snapshot and staging directories to be rejected")
	}
	if got := listTree(t, dir); !slices.Equal(got, []string{"keep.txt"}) {
		t.Fatalf("overlap cleared handoff: %v", got)
	}
	if err := ResetScanSnapshot(out, out); err == nil {
		t.Fatal("expected overlapping snapshot and output directories to be rejected")
	}
}
