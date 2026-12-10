package binary

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGzipFile_RoundTripsAndShrinks(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "fullsend")
	content := bytes.Repeat([]byte("\x7fELF fullsend vendored binary "), 4096)
	require.NoError(t, os.WriteFile(src, content, 0o755))

	dst := filepath.Join(dir, "fullsend.gz")
	require.NoError(t, GzipFile(src, dst))

	compressed, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Less(t, len(compressed), len(content))

	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	require.NoError(t, err)
	assert.Empty(t, zr.Name, "gzip header must not carry a file name")
	assert.True(t, zr.ModTime.IsZero(), "gzip header must not carry a modification time")
	got, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Equal(t, content, got)
}

func TestGzipFile_Deterministic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "fullsend")
	require.NoError(t, os.WriteFile(src, []byte("same bytes every time"), 0o755))

	a := filepath.Join(dir, "a.gz")
	b := filepath.Join(dir, "b.gz")
	require.NoError(t, GzipFile(src, a))
	require.NoError(t, GzipFile(src, b))

	aData, err := os.ReadFile(a)
	require.NoError(t, err)
	bData, err := os.ReadFile(b)
	require.NoError(t, err)
	assert.Equal(t, aData, bData)
}

func TestGzipFile_MissingSource(t *testing.T) {
	dir := t.TempDir()
	err := GzipFile(filepath.Join(dir, "missing"), filepath.Join(dir, "out.gz"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "opening")
}

func TestGzipFile_UnwritableDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "fullsend")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o755))
	err := GzipFile(src, filepath.Join(dir, "no-such-dir", "out.gz"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating")
}
