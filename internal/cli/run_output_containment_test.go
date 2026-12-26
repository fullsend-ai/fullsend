package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
)

func TestReadOutputFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output.txt")
	const fixture = "ordinary output"
	require.NoError(t, os.WriteFile(path, []byte(fixture), 0o600))

	got, err := readOutputFile(path, int64(len(fixture)))
	require.NoError(t, err)
	require.Equal(t, fixture, string(got))

	got, err = readOutputFile(path, int64(len(fixture)-1))
	require.ErrorIs(t, err, artifacts.ErrOutputFileTooLarge)
	require.Nil(t, got)

	got, err = readOutputFile(dir, 100)
	require.ErrorContains(t, err, "not a regular file")
	require.Nil(t, got)

	got, err = readOutputFile(filepath.Join(dir, "missing.txt"), 100)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Nil(t, got)
}

func TestReadOutputFileRejectsDifferentOpenedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output.txt")
	other := filepath.Join(dir, "other.txt")
	const fixture = "ordinary output"
	require.NoError(t, os.WriteFile(path, []byte(fixture), 0o600))
	require.NoError(t, os.WriteFile(other, []byte(fixture), 0o600))
	expected, err := os.Lstat(path)
	require.NoError(t, err)
	f, err := os.Open(other)
	require.NoError(t, err)
	defer f.Close()

	got, err := readOpenedOutputFile(f, expected, 100)
	require.ErrorContains(t, err, "output file changed")
	require.Nil(t, got)
}
