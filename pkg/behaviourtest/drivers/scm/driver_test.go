package scm

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// plainDriver cannot commit several files at once.
type plainDriver struct {
	Driver
	paths []string
}

func (d *plainDriver) CommitFile(_ context.Context, _, _, path, _ string, _ []byte) error {
	d.paths = append(d.paths, path)
	return nil
}

// batchDriver commits several files at once.
type batchDriver struct {
	Driver
	files []forge.TreeFile
}

func (d *batchDriver) CommitFiles(_ context.Context, _, _, _ string, files []forge.TreeFile) error {
	d.files = files
	return nil
}

// A harness can name one path twice. Every driver must end up with what one
// commit per file would leave: the last content.
func TestCommitFiles_LastFileWinsForAPath(t *testing.T) {
	t.Parallel()
	file := func(path, content string) forge.TreeFile {
		return forge.TreeFile{Path: path, Content: []byte(content), Mode: "100644"}
	}
	files := []forge.TreeFile{file("a", "old"), file("b", "b"), file("a", "new"), file("config", "c")}

	batch := &batchDriver{}
	require.NoError(t, CommitFiles(context.Background(), batch, "org", "repo", "msg", files))
	assert.Equal(t, []forge.TreeFile{file("b", "b"), file("a", "new"), file("config", "c")}, batch.files)

	plain := &plainDriver{}
	require.NoError(t, CommitFiles(context.Background(), plain, "org", "repo", "msg", files))
	assert.Equal(t, []string{"b", "a", "config"}, plain.paths)
}

func TestCommitFiles_OneByOne(t *testing.T) {
	t.Parallel()
	plain := forge.TreeFile{Path: "a", Content: []byte("a"), Mode: "100644"}

	d := &plainDriver{}
	require.NoError(t, CommitFiles(context.Background(), d, "org", "repo", "msg", []forge.TreeFile{plain, {Path: "b"}}))
	assert.Equal(t, []string{"a", "b"}, d.paths)

	for name, f := range map[string]forge.TreeFile{
		"from disk":  {Path: "b", LocalPath: "/tmp/b"},
		"deletion":   {Path: "b", Delete: true},
		"executable": {Path: "b", Mode: "100755"},
	} {
		d := &plainDriver{}
		assert.ErrorContains(t, CommitFiles(context.Background(), d, "org", "repo", "msg", []forge.TreeFile{plain, f}), "b: ", name)
		assert.Empty(t, d.paths, "%s: nothing is committed", name)
	}
}
