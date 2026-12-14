package artifacts

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		{"run no longer exists", "no-run"},
		{"oversized clearance", "oversized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, dest := t.TempDir(), t.TempDir()
			clearance := filepath.Join(t.TempDir(), "clearance")
			writeTree(t, out, map[string]string{note: "cleared", "fs-cod-fedcba/notes.txt": "other run"})
			writeTree(t, dest, map[string]string{"stale.txt": "previous job"})
			var data []byte
			switch tc.mode {
			case "valid":
				data = []byte(filepath.Join(out, testRunDir))
			case "wrong-root":
				data = []byte(filepath.Join(t.TempDir(), testRunDir))
				require.NoError(t, os.Mkdir(string(data), 0o755))
			case "no-run":
				data = []byte(filepath.Join(out, "fs-cod-123abc"))
			case "oversized":
				data = make([]byte, 4097)
			}
			if tc.mode != "missing" {
				require.NoError(t, os.WriteFile(clearance, data, 0o600))
			}
			err := PrepareClearedRun(out, dest, clearance)
			if tc.mode != "valid" {
				require.ErrorIs(t, err, ErrMissingScanClearance)
				assert.Empty(t, listTree(t, dest))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{note}, listTree(t, dest))
			got, err := os.ReadFile(filepath.Join(dest, note))
			require.NoError(t, err)
			assert.Equal(t, "cleared", string(got))
		})
	}
}
