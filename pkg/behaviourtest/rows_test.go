//go:build behaviour || playback

package behaviourtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/retryselect"
)

func TestObserveRows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "artifacts")
	path := filepath.Join(dir, observationsFile)
	run := func(row string) string {
		t.Run(row, func(t *testing.T) { // closes the file
			rec := &behaviourfail.Recorder{}
			observeRows(t, rec, "behaviour")
			rec.RecordRow(row, behaviourfail.RowStart, "")
		})
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(data)
	}
	t.Setenv(artifactDirEnv, dir)
	t.Setenv("GITHUB_RUN_ID", "7")
	run("stale")
	first := run("first")
	require.NotContains(t, first, "stale", "an earlier run's rows must go")
	require.Contains(t, first, `"attempt":1,"row":"first","status":"start"`)
	require.Contains(t, first, `"status":"run"`)
	require.Contains(t, first, `"run_id":"7"`)

	t.Setenv(retryselect.EnvVar, "report.json")
	both := run("second")
	require.True(t, strings.HasPrefix(both, first), "a retry must keep attempt 1's rows")
	require.Contains(t, both, `"attempt":2,"row":"second"`)

	t.Setenv(artifactDirEnv, "")
	observeRows(t, nil, "behaviour") // nothing to write to
}
