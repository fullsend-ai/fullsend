package artifacts

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestClearedRunStaging(t *testing.T) {
	t.Parallel()
	const note = testRunDir + "/notes.txt"
	for _, tc := range []struct {
		name string
		mode string
	}{
		{"only the cleared run is staged", "valid"},
		{"missing clearance", "missing"},
		{"empty clearance", "empty"},
		{"wrong output root", "wrong-root"},
		{"not a host run directory", "wrong-basename"},
		{"run no longer exists", "no-run"},
		{"oversized clearance", "oversized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, dest := t.TempDir(), t.TempDir()
			clearance := filepath.Join(t.TempDir(), "clearance")
			writeTree(t, out, map[string]string{
				note: "cleared", "fs-cod-fedcba/notes.txt": "other run",
				testRunDir + "/iteration-1/.fullsend-download-123/notes.txt": "temporary download",
			})
			writeTree(t, dest, map[string]string{"stale.txt": "previous job"})
			var data []byte
			switch tc.mode {
			case "valid":
				data = []byte(filepath.Join(out, testRunDir))
			case "wrong-root":
				data = []byte(filepath.Join(t.TempDir(), testRunDir))
				if err := os.Mkdir(string(data), 0o755); err != nil {
					t.Fatal(err)
				}
			case "wrong-basename":
				writeTree(t, out, map[string]string{"unrelated/notes.txt": "not a host run"})
				data = []byte(filepath.Join(out, "unrelated"))
			case "no-run":
				data = []byte(filepath.Join(out, "fs-cod-123abc"))
			case "oversized":
				data = make([]byte, 4097)
			}
			if tc.mode != "missing" {
				if err := os.WriteFile(clearance, data, 0o600); err != nil {
					t.Fatalf("write clearance: %v", err)
				}
			}
			err := PrepareClearedRun(out, dest, clearance)
			if tc.mode != "valid" {
				if !errors.Is(err, ErrMissingScanClearance) {
					t.Errorf("PrepareClearedRun error = %v, want %v", err, ErrMissingScanClearance)
				}
				if got := listTree(t, dest); len(got) != 0 {
					t.Errorf("denied staging left files: %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("stage cleared run: %v", err)
			}
			if got := listTree(t, dest); !slices.Equal(got, []string{note}) {
				t.Errorf("staged files = %v, want [%s]", got, note)
			}
			got, err := os.ReadFile(filepath.Join(dest, note))
			if err != nil || string(got) != "cleared" {
				t.Errorf("staged note = %q, err = %v; want %q", got, err, "cleared")
			}
		})
	}
}
