package sandbox

import (
	"archive/tar"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// FileUpload is one file for UploadFiles, written in the sandbox at
// RemotePath.
type FileUpload struct {
	// LocalPath is the host file to upload. A symlink is followed. When
	// empty, Data is uploaded instead.
	LocalPath string
	// Data is the file content when LocalPath is empty.
	Data []byte
	// RemotePath is the absolute destination path in the sandbox. It must
	// not contain a ".." component.
	RemotePath string
	// Mode holds the destination's permission bits. Zero means LocalPath's
	// own permission bits, or 0o600 for Data: the mode of the temp file
	// that callers used to stage bytes for UploadFile.
	Mode fs.FileMode
}

// StagedFileMode is the mode os.CreateTemp gives a staged file: what a byte
// upload through a temp file and UploadFile carried before UploadFiles, and
// the default mode for a FileUpload with Data.
const StagedFileMode fs.FileMode = 0o600

// UploadFiles writes several files into a sandbox with one uncompressed
// archive, one upload and one exec, instead of the four openshell calls
// UploadFile makes per file. Each file lands at its exact RemotePath with
// UploadFile's semantics: it is extracted into a private staging directory
// and moved into place with mkdir -p and mv -fT, so missing parent
// directories are created, an existing file or symlink at RemotePath is
// replaced, neighboring files are left alone and a directory at RemotePath
// fails the call. The archive is not compressed: the upload goes to a
// gateway on the same host, so gzip costs CPU time and saves nothing.
//
// Files are moved in order, so when two entries share a RemotePath the later
// one wins, as it would with UploadFile calls in the same order. Every
// RemotePath is checked before anything is uploaded. With no files it does
// nothing.
func UploadFiles(sandboxName string, files []FileUpload) error {
	if len(files) == 0 {
		return nil
	}
	dests := make([]string, len(files))
	for i, f := range files {
		dest, err := uploadFileDest(f.RemotePath)
		if err != nil {
			return err
		}
		dests[i] = dest
	}

	tmp, err := os.CreateTemp("", "openshell-upload-*.tar")
	if err != nil {
		return fmt.Errorf("creating temp archive: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	writeErr := writeFilesTar(tmp, files)
	if closeErr := tmp.Close(); writeErr == nil && closeErr != nil {
		writeErr = fmt.Errorf("closing temp archive: %w", closeErr)
	}
	if writeErr != nil {
		return writeErr
	}

	// The local archive's random suffix keeps concurrent or partially
	// failed uploads apart; the path is inside this sandbox, so its name
	// adds nothing.
	remoteTar := "/tmp/fs-upload-" + filepath.Base(tmpPath)
	if err := Upload(sandboxName, tmpPath, remoteTar); err != nil {
		return err
	}

	extractCmd := uploadFilesCommand(remoteTar, "/tmp/fs-upload-"+randStringBytes(20), dests)
	_, stderr, exitCode, err := Exec(sandboxName, extractCmd, transferTimeout)
	if err != nil {
		return fmt.Errorf("extracting archive in sandbox %q: %w", sandboxName, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("extracting archive in sandbox %q: exit %d: %s", sandboxName, exitCode, stderr)
	}
	return nil
}

// uploadFilesCommand returns the sandbox command that extracts remoteTar
// into the staging directory stage and moves member i to dests[i]. The
// staging directory and the archive are removed whether or not it succeeds.
func uploadFilesCommand(remoteTar, stage string, dests []string) string {
	var parents []string
	seen := make(map[string]bool)
	for _, dest := range dests {
		if parent := path.Dir(dest); !seen[parent] {
			seen[parent] = true
			parents = append(parents, shellQuote(parent))
		}
	}
	steps := []string{
		"mkdir -m 700 -- " + shellQuote(stage),
		// tar applies the umask to a member's archived mode when it runs as a
		// non-root user, so clear it in a subshell: the members land in the
		// private staging directory with exactly the mode the archive holds,
		// and mkdir -p below still creates parents under the caller's umask.
		fmt.Sprintf("(umask 0 && tar -xf %s -C %s)", shellQuote(remoteTar), shellQuote(stage)),
		"mkdir -p -- " + strings.Join(parents, " "),
	}
	for i, dest := range dests {
		steps = append(steps, fmt.Sprintf("mv -fT -- %s %s", shellQuote(stage+"/"+uploadMemberName(i)), shellQuote(dest)))
	}
	return fmt.Sprintf("%s; rc=$?; rm -rf -- %s; rm -f -- %s; exit $rc",
		strings.Join(steps, " && "), shellQuote(stage), shellQuote(remoteTar))
}

// uploadMemberName is the archive member name of the i-th file. Members are
// numbered rather than named after their destination, so a destination
// never shapes where tar writes in the staging directory.
func uploadMemberName(i int) string {
	return "f" + strconv.Itoa(i)
}

// uploadFileDest validates remotePath and returns it cleaned. ".." is
// refused rather than cleaned away: in the sandbox it is resolved after any
// symlink before it, which a lexical Clean cannot see.
func uploadFileDest(remotePath string) (string, error) {
	if !strings.HasPrefix(remotePath, "/") {
		return "", fmt.Errorf("upload destination %q must be an absolute path", remotePath)
	}
	for part := range strings.SplitSeq(remotePath, "/") {
		if part == ".." {
			return "", fmt.Errorf("upload destination %q must not contain a \"..\" path component", remotePath)
		}
	}
	clean := path.Clean(remotePath)
	if clean == "/" || strings.HasSuffix(remotePath, "/") {
		return "", fmt.Errorf("upload destination %q must name a file", remotePath)
	}
	return clean, nil
}

// writeFilesTar writes an uncompressed tar archive to w holding each file
// as a regular-file member named by uploadMemberName.
func writeFilesTar(w io.Writer, files []FileUpload) error {
	tw := tar.NewWriter(w)
	for i, f := range files {
		if err := addFileToTar(tw, f, uploadMemberName(i)); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("finishing archive: %w", err)
	}
	return nil
}

func addFileToTar(tw *tar.Writer, f FileUpload, name string) error {
	if f.LocalPath == "" {
		mode := f.Mode
		if mode == 0 {
			mode = StagedFileMode
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Mode:     int64(mode.Perm()),
			Size:     int64(len(f.Data)),
			ModTime:  time.Now(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("archiving %q: %w", f.RemotePath, err)
		}
		if _, err := tw.Write(f.Data); err != nil {
			return fmt.Errorf("archiving %q: %w", f.RemotePath, err)
		}
		return nil
	}

	info, err := os.Stat(f.LocalPath)
	if err != nil {
		return fmt.Errorf("reading %q for upload: %w", f.LocalPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot upload %q: not a regular file", f.LocalPath)
	}
	mode := f.Mode
	if mode == 0 {
		mode = info.Mode()
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     int64(mode.Perm()),
		Size:     info.Size(),
		ModTime:  info.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("archiving %q: %w", f.LocalPath, err)
	}
	return copyFileToTar(tw, f.LocalPath)
}
