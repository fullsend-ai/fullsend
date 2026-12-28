package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countOpenshellCalls returns the number of upload and exec invocations in
// an installLocalUploadFake log.
func countOpenshellCalls(t *testing.T, logPath string) (uploads, execs int) {
	t.Helper()
	log, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return 0, 0
	}
	require.NoError(t, err)
	for line := range strings.SplitSeq(strings.TrimSpace(string(log)), "\n") {
		switch {
		case strings.HasPrefix(line, "sandbox upload "):
			uploads++
		case strings.HasPrefix(line, "sandbox exec "):
			execs++
		}
	}
	return uploads, execs
}

func TestUploadFiles_OneArchiveForAllFiles(t *testing.T) {
	src := t.TempDir()
	script := filepath.Join(src, "tool.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"), 0o644))
	target := filepath.Join(src, "target.txt")
	require.NoError(t, os.WriteFile(target, []byte("through a link"), 0o640))
	link := filepath.Join(src, "link.txt")
	require.NoError(t, os.Symlink("target.txt", link))

	root := t.TempDir()
	// An existing file and an existing symlink at a destination are
	// replaced; the symlink's target is left alone.
	existing := filepath.Join(root, "conf", "existing.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(existing), 0o755))
	require.NoError(t, os.WriteFile(existing, []byte("old"), 0o644))
	victim := filepath.Join(root, "victim.txt")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o644))
	linked := filepath.Join(root, "conf", "linked.txt")
	require.NoError(t, os.Symlink(victim, linked))
	neighbor := filepath.Join(root, "conf", "neighbor.txt")
	require.NoError(t, os.WriteFile(neighbor, []byte("neighbor"), 0o644))

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	installLocalUploadFake(t, logPath)

	require.NoError(t, UploadFiles("test", []FileUpload{
		{LocalPath: script, RemotePath: root + "/bin/tool.sh", Mode: 0o755},
		{LocalPath: link, RemotePath: root + "/deep/new/dir/target.txt"},
		{Data: []byte(`{"a":1}`), RemotePath: existing},
		{Data: []byte("replaced"), RemotePath: linked},
		{Data: []byte("first"), RemotePath: root + "//dup.txt"},
		{Data: []byte("second"), RemotePath: root + "/dup.txt"},
		{Data: nil, RemotePath: root + "/empty.txt", Mode: 0o644},
	}))

	uploads, execs := countOpenshellCalls(t, logPath)
	assert.Equal(t, 1, uploads, "one upload for every file")
	assert.Equal(t, 1, execs, "one extraction for every file")

	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		require.NoError(t, err, p)
		return string(b)
	}
	mode := func(p string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(p)
		require.NoError(t, err, p)
		return fi.Mode()
	}
	assert.Equal(t, "#!/bin/sh\n", read(root+"/bin/tool.sh"))
	assert.Equal(t, os.FileMode(0o755), mode(root+"/bin/tool.sh").Perm(), "an explicit Mode is applied")
	assert.Equal(t, "through a link", read(root+"/deep/new/dir/target.txt"))
	assert.Equal(t, os.FileMode(0o640), mode(root+"/deep/new/dir/target.txt").Perm(), "a local file keeps its mode")
	assert.True(t, mode(root+"/deep/new/dir/target.txt").IsRegular(), "a local symlink uploads its target's content")
	assert.Equal(t, `{"a":1}`, read(existing))
	assert.Equal(t, StagedFileMode, mode(existing).Perm(), "data defaults to the staged temp file mode")
	assert.True(t, mode(linked).IsRegular(), "an existing symlink at the destination is replaced")
	assert.Equal(t, "replaced", read(linked))
	assert.Equal(t, "keep", read(victim), "a replaced symlink's target is not written through")
	assert.Equal(t, "neighbor", read(neighbor), "neighboring files are left alone")
	assert.Equal(t, "second", read(root+"/dup.txt"), "the later entry for a destination wins")
	assert.Empty(t, read(root+"/empty.txt"))

	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	var remoteTar string
	for line := range strings.SplitSeq(string(log), "\n") {
		if fields := strings.Fields(line); len(fields) == 6 && fields[1] == "upload" {
			remoteTar = fields[5]
		}
	}
	require.NotEmpty(t, remoteTar)
	_, err = os.Stat(remoteTar)
	assert.True(t, os.IsNotExist(err), "the remote archive is removed after extraction")
}

func TestUploadFiles_ArchiveIsNotCompressed(t *testing.T) {
	bin := t.TempDir()
	saved := filepath.Join(t.TempDir(), "uploaded")
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = upload ]; then cp -- \"$5\" " + shellQuote(saved) + "; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	require.NoError(t, UploadFiles("test", []FileUpload{{Data: []byte("x"), RemotePath: "/sandbox/x"}}))
	b, err := os.ReadFile(saved)
	require.NoError(t, err)
	require.Greater(t, len(b), 262)
	assert.NotEqual(t, []byte{0x1f, 0x8b}, b[:2], "the archive must not be gzipped")
	assert.Equal(t, "ustar", string(b[257:262]), "the upload is a plain tar archive")
}

// TestUploadFiles_ModesSurviveRestrictiveUmask runs the sandbox command under
// a umask that would strip group and other bits from the archived modes.
func TestUploadFiles_ModesSurviveRestrictiveUmask(t *testing.T) {
	src := t.TempDir()
	local := filepath.Join(src, "local.txt")
	require.NoError(t, os.WriteFile(local, []byte("local"), 0o660))
	require.NoError(t, os.Chmod(local, 0o660))

	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = upload ]; then cp -- \"$5\" \"$6\"; exit $?; fi\n" +
		"prelude='" + mvFTPrelude + "'\n" +
		"if [ \"$2\" = exec ]; then for last; do :; done; umask 0077; sh -c \"$prelude\n$last\"; exit $?; fi\n" +
		"exit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	require.NoError(t, UploadFiles("test", []FileUpload{
		{LocalPath: local, RemotePath: root + "/local.txt"},
		{Data: []byte("x"), RemotePath: root + "/new/exec.sh", Mode: 0o755},
		{Data: []byte("y"), RemotePath: root + "/data.txt", Mode: 0o664},
	}))

	perm := func(p string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(p)
		require.NoError(t, err, p)
		return fi.Mode().Perm()
	}
	assert.Equal(t, os.FileMode(0o660), perm(root+"/local.txt"), "a local file keeps its mode")
	assert.Equal(t, os.FileMode(0o755), perm(root+"/new/exec.sh"), "an explicit Mode is not narrowed")
	assert.Equal(t, os.FileMode(0o664), perm(root+"/data.txt"), "an explicit Mode is not narrowed")
	assert.Equal(t, os.FileMode(0o700), perm(root+"/new"), "created parents still follow the caller's umask")
}

func TestUploadFiles_DirectoryDestinationFails(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "taken")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	installLocalUploadFake(t, filepath.Join(t.TempDir(), "openshell.log"))

	err := UploadFiles("test", []FileUpload{{Data: []byte("x"), RemotePath: dir}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "extracting archive")
	fi, statErr := os.Stat(dir)
	require.NoError(t, statErr)
	assert.True(t, fi.IsDir(), "a directory destination is left in place")
}

func TestUploadFiles_RejectsBadDestinationsBeforeUpload(t *testing.T) {
	for _, dest := range []string{"relative/path", "/sandbox/../etc/passwd", "/", "/sandbox/dir/", ""} {
		t.Run(dest, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "openshell.log")
			installLocalUploadFake(t, logPath)
			err := UploadFiles("test", []FileUpload{
				{Data: []byte("ok"), RemotePath: "/sandbox/ok"},
				{Data: []byte("bad"), RemotePath: dest},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "upload destination")
			uploads, execs := countOpenshellCalls(t, logPath)
			assert.Zero(t, uploads+execs, "nothing is uploaded when a destination is invalid")
		})
	}
}

func TestUploadFiles_LocalErrorsBeforeUpload(t *testing.T) {
	src := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	installLocalUploadFake(t, logPath)

	err := UploadFiles("test", []FileUpload{{LocalPath: filepath.Join(src, "missing"), RemotePath: "/sandbox/x"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading")

	err = UploadFiles("test", []FileUpload{{LocalPath: src, RemotePath: "/sandbox/x"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")

	uploads, execs := countOpenshellCalls(t, logPath)
	assert.Zero(t, uploads+execs)
}

func TestUploadFiles_NoFilesDoesNothing(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	installLocalUploadFake(t, logPath)
	require.NoError(t, UploadFiles("test", nil))
	uploads, execs := countOpenshellCalls(t, logPath)
	assert.Zero(t, uploads+execs)
}

func TestUploadFiles_UploadAndExtractFailures(t *testing.T) {
	bin := t.TempDir()
	mode := filepath.Join(t.TempDir(), "mode")
	script := "#!/bin/sh\n" +
		"m=$(cat " + shellQuote(mode) + ")\n" +
		"if [ \"$2\" = upload ] && [ \"$m\" = upload ]; then echo boom >&2; exit 1; fi\n" +
		"if [ \"$2\" = exec ] && [ \"$m\" = exec ]; then echo bad >&2; exit 2; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	files := []FileUpload{{Data: []byte("x"), RemotePath: "/sandbox/x"}}

	require.NoError(t, os.WriteFile(mode, []byte("upload"), 0o644))
	err := UploadFiles("test", files)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upload to sandbox")

	require.NoError(t, os.WriteFile(mode, []byte("exec"), 0o644))
	err = UploadFiles("test", files)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit 2")
}
