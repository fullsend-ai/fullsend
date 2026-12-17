package forge

import (
	"context"
	"fmt"
	"path"
	"strings"
)

// symlinkTargetReader is an optional capability of clients whose contents
// API does not follow directory symlinks.
type symlinkTargetReader interface {
	GetSymlinkTargetAtRef(ctx context.Context, owner, repo, path, ref string) (target string, isSymlink bool, err error)
}

// Bound the total links followed across all components of one path.
const maxRemoteSymlinkHops = 8

// ResolveRemoteSymlinks walks dir from the already resolved repository
// directory base ("." for the root) at ref. The caller supplies a relative
// path within the repository. That directory may be missing, but every
// component of a symlink target must exist inside the repository.
// Clients without symlink metadata get the joined path.
func ResolveRemoteSymlinks(ctx context.Context, client Client, owner, repo, ref, base, dir string) (string, error) {
	reader, ok := client.(symlinkTargetReader)
	if !ok {
		return path.Join(base, dir), nil
	}
	walk := remoteSymlinkWalk{reader: reader, owner: owner, repo: repo, ref: ref, requested: dir}
	return walk.resolve(ctx, base, dir, false)
}

type remoteSymlinkWalk struct {
	reader           symlinkTargetReader
	owner, repo, ref string
	requested        string
	hops             int
}

// Resolve each link target before continuing through the caller's path.
// Cleaning the target first would turn a broken link like missing/../cfg
// into a successful lookup of cfg.
func (w *remoteSymlinkWalk) resolve(ctx context.Context, cur, dir string, inTarget bool) (string, error) {
	for dir != "" {
		var part string
		part, dir, _ = strings.Cut(dir, "/")
		switch part {
		case "", ".":
			continue
		case "..":
			if cur == "." {
				return "", fmt.Errorf("a symlink on %s leaves the repository while resolving %s", w.ref, w.requested)
			}
			cur = path.Dir(cur)
			continue
		}

		p := path.Join(cur, part)
		target, isLink, err := w.reader.GetSymlinkTargetAtRef(ctx, w.owner, w.repo, p, w.ref)
		if IsNotFound(err) && !inTarget {
			return path.Join(p, dir), nil
		}
		if err != nil {
			return "", fmt.Errorf("checking %s on %s for a symlink: %w", p, w.ref, err)
		}
		if !isLink {
			cur = p
			continue
		}
		w.hops++
		if w.hops > maxRemoteSymlinkHops || path.IsAbs(target) || target == "" {
			return "", fmt.Errorf("the symlink %s on %s cannot be resolved", p, w.ref)
		}
		cur, err = w.resolve(ctx, cur, target, true)
		if err != nil {
			return "", err
		}
	}
	return cur, nil
}
