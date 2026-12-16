package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mvFTPrelude is shell that emulates "mv -fT -- SRC DST" portably. The sandbox
// runs GNU coreutils, but BSD mv on macOS lacks -T, so fakes that run the
// sandbox command on the host define this before it.
const mvFTPrelude = `mv() {
  if [ "$1" = -fT ] && [ "$2" = -- ] && [ "$#" -eq 4 ]; then
    if [ -d "$4" ]; then
      echo "mv: cannot overwrite directory $4" >&2
      return 1
    fi
    command mv -f -- "$3" "$4"
  else
    command mv "$@"
  fi
}`

// installLocalUploadFake installs an openshell that copies uploads to their
// exact destination and runs exec commands on the host, so UploadDirs'
// extraction runs for real against a temp directory. Every invocation is
// logged to logPath.
func installLocalUploadFake(t *testing.T, logPath string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + shellQuote(logPath) + "\n" +
		"if [ \"$2\" = upload ]; then cp -- \"$5\" \"$6\"; exit $?; fi\n" +
		"prelude='" + mvFTPrelude + "'\n" +
		"if [ \"$2\" = exec ]; then for last; do :; done; sh -c \"$prelude\n$last\"; exit $?; fi\n" +
		"exit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestUploadDirs_OneArchiveForAllDirs(t *testing.T) {
	src := t.TempDir()

	// A plain directory with a nested file and in-tree symlinks.
	alpha := filepath.Join(src, "alpha")
	require.NoError(t, os.MkdirAll(filepath.Join(alpha, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(alpha, "SKILL.md"), []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(alpha, "sub", "run.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Symlink("sub", filepath.Join(alpha, "link-dir")))
	require.NoError(t, os.Symlink("../SKILL.md", filepath.Join(alpha, "sub", "link-file")))

	// A cache-style symlink to a directory: its content must be uploaded,
	// under the declared name rather than the link target's name.
	tree := filepath.Join(src, "tree")
	require.NoError(t, os.MkdirAll(tree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "SKILL.md"), []byte("beta"), 0o644))
	betaLink := filepath.Join(src, "beta-link")
	require.NoError(t, os.Symlink("tree", betaLink))

	// An empty directory still lands as a directory.
	empty := filepath.Join(src, "empty")
	require.NoError(t, os.MkdirAll(empty, 0o755))

	remoteRoot := filepath.Join(t.TempDir(), "skills")
	// An existing destination is replaced, not merged; unrelated content
	// under remoteRoot is left alone.
	require.NoError(t, os.MkdirAll(filepath.Join(remoteRoot, "alpha"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteRoot, "alpha", "stale.txt"), []byte("old"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(remoteRoot, "other"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteRoot, "other", "keep.txt"), []byte("keep"), 0o644))

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	installLocalUploadFake(t, logPath)

	require.NoError(t, UploadDirs("test", remoteRoot, []NamedDir{
		{LocalPath: alpha, Name: "alpha"},
		{LocalPath: betaLink, Name: "beta"},
		{LocalPath: empty, Name: "empty"},
	}))

	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	var uploads, execs int
	for line := range strings.SplitSeq(strings.TrimSpace(string(log)), "\n") {
		switch {
		case strings.HasPrefix(line, "sandbox upload "):
			uploads++
		case strings.HasPrefix(line, "sandbox exec "):
			execs++
		}
	}
	assert.Equal(t, 1, uploads, "one upload for every directory")
	assert.Equal(t, 1, execs, "one extraction for every directory")

	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(remoteRoot, filepath.FromSlash(rel)))
		require.NoError(t, err, rel)
		return string(b)
	}
	assert.Equal(t, "alpha", read("alpha/SKILL.md"))
	assert.Equal(t, "#!/bin/sh\n", read("alpha/sub/run.sh"))
	assert.Equal(t, "beta", read("beta/SKILL.md"))
	assert.Equal(t, "keep", read("other/keep.txt"))

	fi, err := os.Stat(filepath.Join(remoteRoot, "alpha", "sub", "run.sh"))
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&0o100, "file modes are preserved")

	_, err = os.Stat(filepath.Join(remoteRoot, "alpha", "stale.txt"))
	assert.True(t, os.IsNotExist(err), "an existing destination is replaced, not merged")
	_, err = os.Stat(filepath.Join(remoteRoot, "tree"))
	assert.True(t, os.IsNotExist(err), "the link target's name must not appear")

	fi, err = os.Stat(filepath.Join(remoteRoot, "empty"))
	require.NoError(t, err)
	assert.True(t, fi.IsDir())

	for link, want := range map[string]string{
		"alpha/link-dir":      "sub",
		"alpha/sub/link-file": "../SKILL.md",
	} {
		p := filepath.Join(remoteRoot, filepath.FromSlash(link))
		fi, err := os.Lstat(p)
		require.NoError(t, err, link)
		assert.NotZero(t, fi.Mode()&os.ModeSymlink, "%s must stay a symlink", link)
		got, err := os.Readlink(p)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func TestUploadDirs_NoDirsIsNoop(t *testing.T) {
	t.Setenv("PATH", "")
	require.NoError(t, UploadDirs("test", "/remote", nil))
}

func TestUploadDirs_RejectsBadNamesBeforeUpload(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	installLocalUploadFake(t, logPath)

	for _, tc := range []struct {
		name string
		dirs []NamedDir
		want string
	}{
		{"empty", []NamedDir{{LocalPath: dir, Name: ""}}, "single path segment"},
		{"dot", []NamedDir{{LocalPath: dir, Name: "."}}, "single path segment"},
		{"dotdot", []NamedDir{{LocalPath: dir, Name: ".."}}, "single path segment"},
		{"slash", []NamedDir{{LocalPath: dir, Name: "a/b"}}, "single path segment"},
		{"backslash", []NamedDir{{LocalPath: dir, Name: `a\b`}}, "single path segment"},
		{"duplicate", []NamedDir{{LocalPath: dir, Name: "a"}, {LocalPath: dir + "2", Name: "a"}}, "both upload to"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := UploadDirs("test", "/remote", tc.dirs)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	_, err := os.Stat(logPath)
	assert.True(t, os.IsNotExist(err), "nothing may reach openshell")
}

func TestUploadDirs_LocalErrorsFailBeforeUpload(t *testing.T) {
	src := t.TempDir()
	file := filepath.Join(src, "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	dangling := filepath.Join(src, "dangling")
	require.NoError(t, os.Symlink("missing", dangling))

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	installLocalUploadFake(t, logPath)

	for name, tc := range map[string]struct {
		path string
		want string
	}{
		"not a directory":  {file, "is not a directory"},
		"dangling symlink": {dangling, "resolving"},
		"missing":          {filepath.Join(src, "missing"), "resolving"},
	} {
		t.Run(name, func(t *testing.T) {
			err := UploadDirs("test", "/remote", []NamedDir{{LocalPath: tc.path, Name: "s"}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	_, err := os.Stat(logPath)
	assert.True(t, os.IsNotExist(err), "nothing may reach openshell")
}

func TestUploadDirs_ExtractFailureReported(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = exec ]; then echo 'tar: broken' >&2; exit 2; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := UploadDirs("test", "/remote", []NamedDir{{LocalPath: dir, Name: "s"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "extracting tarball")
}

func TestUploadDirs_UploadFailureReported(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = upload ]; then echo 'refused' >&2; exit 1; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := UploadDirs("test", "/remote", []NamedDir{{LocalPath: dir, Name: "s"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refused")
}

func TestUploadDirs_UnsupportedFileTypeFails(t *testing.T) {
	dir := t.TempDir()
	if err := exec.Command("mkfifo", filepath.Join(dir, "pipe")).Run(); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	installLocalUploadFake(t, logPath)

	err := UploadDirs("test", "/remote", []NamedDir{{LocalPath: dir, Name: "s"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported file type")
}
