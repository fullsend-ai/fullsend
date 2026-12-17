package sandbox

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// NamedDir is one local directory for UploadDirs, placed in the sandbox at
// <remoteRoot>/<Name>.
type NamedDir struct {
	// LocalPath is the directory to upload. It may be a symlink to a
	// directory; the link is followed, symlinks inside the tree are kept.
	LocalPath string
	// Name is the destination directory name under remoteRoot. It must be
	// a single path segment.
	Name string
}

// UploadDirs uploads several local directories into a sandbox with one
// archive, one upload and one extraction, instead of one round trip set per
// directory as calling UploadDir in a loop does. Each directory lands at
// remoteRoot/<Name>, with the same semantics UploadDir gives a single
// directory: a LocalPath that is a symlink to a directory is followed,
// symlinks inside the tree are preserved, and an existing remoteRoot/<Name>
// is removed before extraction so it is replaced rather than merged. Other
// content under remoteRoot is left alone.
//
// Every Name must be a single path segment and names must be distinct;
// both are checked before anything is uploaded. With no directories it does
// nothing.
func UploadDirs(sandboxName, remoteRoot string, dirs []NamedDir) error {
	if len(dirs) == 0 {
		return nil
	}
	seen := make(map[string]string, len(dirs))
	for _, d := range dirs {
		if d.Name == "" || d.Name == "." || d.Name == ".." || strings.ContainsAny(d.Name, `/\`) {
			return fmt.Errorf("upload name %q for %q must be a single path segment", d.Name, d.LocalPath)
		}
		if prior, ok := seen[d.Name]; ok {
			return fmt.Errorf("%q and %q both upload to %q", prior, d.LocalPath, d.Name)
		}
		seen[d.Name] = d.LocalPath
	}

	tmp, err := os.CreateTemp("", "openshell-upload-*.tar.gz")
	if err != nil {
		return fmt.Errorf("creating temp tarball: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	writeErr := writeDirsTarball(tmp, dirs)
	if closeErr := tmp.Close(); writeErr == nil && closeErr != nil {
		writeErr = fmt.Errorf("closing temp tarball: %w", closeErr)
	}
	if writeErr != nil {
		return writeErr
	}

	// Same remote naming as UploadDir: the local tarball's random suffix
	// keeps concurrent or partially failed uploads apart.
	remoteTar := fmt.Sprintf("/tmp/fs-upload-%s-%s", sandboxName, filepath.Base(tmpPath))
	if err := Upload(sandboxName, tmpPath, remoteTar); err != nil {
		return err
	}

	dests := make([]string, 0, len(dirs))
	for _, d := range dirs {
		dests = append(dests, shellQuote(remoteRoot+"/"+d.Name))
	}
	extractCmd := fmt.Sprintf("mkdir -p %s && rm -rf %s && tar -xzf %s -C %s && rm %s",
		shellQuote(remoteRoot), strings.Join(dests, " "), shellQuote(remoteTar), shellQuote(remoteRoot), shellQuote(remoteTar))
	_, stderr, exitCode, err := Exec(sandboxName, extractCmd, transferTimeout)
	if err != nil {
		return fmt.Errorf("extracting tarball in sandbox %q: %w", sandboxName, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("extracting tarball in sandbox %q: exit %d: %s", sandboxName, exitCode, stderr)
	}
	return nil
}

// writeDirsTarball writes a gzip-compressed tar archive to w holding each
// directory's tree under <Name>/. The top-level LocalPath is resolved
// through symlinks; entries inside the tree are archived as found, so
// symlinks stay symlinks. Entries that are not regular files, directories
// or symlinks fail the archive rather than being dropped silently.
func writeDirsTarball(w io.Writer, dirs []NamedDir) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, d := range dirs {
		if err := addDirToTar(tw, d); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("finishing tarball: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("finishing tarball: %w", err)
	}
	return nil
}

func addDirToTar(tw *tar.Writer, d NamedDir) error {
	root, err := filepath.EvalSymlinks(d.LocalPath)
	if err != nil {
		return fmt.Errorf("resolving %q for upload: %w", d.LocalPath, err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("reading %q for upload: %w", d.LocalPath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", d.LocalPath)
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("reading %q for upload: %w", d.LocalPath, walkErr)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := d.Name
		if rel != "." {
			name += "/" + filepath.ToSlash(rel)
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("reading %q for upload: %w", path, err)
		}
		link := ""
		switch mode := info.Mode(); {
		case mode.IsRegular(), mode.IsDir():
		case mode&fs.ModeSymlink != 0:
			if link, err = os.Readlink(path); err != nil {
				return fmt.Errorf("reading symlink %q for upload: %w", path, err)
			}
		default:
			return fmt.Errorf("cannot upload %q: unsupported file type %s", path, mode.Type())
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return fmt.Errorf("archiving %q: %w", path, err)
		}
		hdr.Name = name
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("archiving %q: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFileToTar(tw, path)
	})
}

func copyFileToTar(tw *tar.Writer, path string) (err error) {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("archiving %q: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := io.Copy(tw, f); err != nil {
		return fmt.Errorf("archiving %q: %w", path, err)
	}
	return nil
}
