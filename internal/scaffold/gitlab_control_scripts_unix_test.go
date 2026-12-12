//go:build unix

package scaffold

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteGitLabControlScripts_ModesIgnoreUmask(t *testing.T) {
	// A restrictive umask must not narrow the directory below 0700 (which
	// would make writing fail); a permissive one must not widen anything.
	for _, mask := range []int{0o277, 0o000} {
		out := filepath.Join(t.TempDir(), "scripts")
		old := syscall.Umask(mask)
		dir, err := WriteGitLabControlScripts(out, "v1.2.3")
		syscall.Umask(old)
		require.NoError(t, err, "umask %o", mask)
		assertGitLabControlScriptsDir(t, dir, "v1.2.3")
	}
}

func TestWriteGitLabControlScripts_RefusesSymlink(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	link := filepath.Join(parent, "link")
	require.NoError(t, os.Symlink(target, link))

	_, err := WriteGitLabControlScripts(link, "v1.2.3")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not already exist")
	_, err = os.Lstat(target)
	assert.ErrorIs(t, err, os.ErrNotExist, "a dangling symlink must not be followed")
}
