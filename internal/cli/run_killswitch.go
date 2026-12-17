package cli

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

// killSwitchParseError marks a default-branch config that was read but
// could not be parsed. Reading it again would not help, so it is not
// retried.
type killSwitchParseError struct {
	err error
}

func (e *killSwitchParseError) Error() string { return e.err.Error() }
func (e *killSwitchParseError) Unwrap() error { return e.err }

// readDefaultBranchKillSwitch checks both paths at one commit. Moving the
// switch between files during a read must not mix layers from different
// revisions. A root listing distinguishes a missing config from a token
// that can see repository metadata but gets 404s for all contents.
func readDefaultBranchKillSwitch(ctx context.Context, client forge.Client, owner, repo string, dirs killSwitchDirs, hasLocalConfig bool) (bool, error) {
	r, err := client.GetRepo(ctx, owner, repo)
	if err != nil {
		return false, fmt.Errorf("looking up the repository: %w", err)
	}
	if r == nil || r.DefaultBranch == "" {
		return false, errors.New("the repository reports no default branch")
	}
	ref, err := client.GetBranchRef(ctx, owner, repo, r.DefaultBranch)
	if err != nil {
		return false, fmt.Errorf("looking up the default branch: %w", err)
	}
	if ref == "" {
		return false, errors.New("the default branch reports no commit")
	}
	if _, err := client.ListDirectoryContents(ctx, owner, repo, "", ref, false); err != nil {
		return false, fmt.Errorf("listing the root of %s to confirm contents access: %w", ref, err)
	}

	reader := pinnedConfigReader{client: client, owner: owner, repo: repo, ref: ref, files: make(map[string]pinnedFile)}
	return reader.check(ctx, dirs, hasLocalConfig)
}

// pinnedConfigReader reads the requested and selected config at one commit.
type pinnedConfigReader struct {
	client           forge.Client
	owner, repo, ref string
	files            map[string]pinnedFile
}

func (r pinnedConfigReader) check(ctx context.Context, dirs killSwitchDirs, hasLocalConfig bool) (bool, error) {
	// Resolve before looking for a fallback. Treating an alias as empty
	// could select an unrelated nested .fullsend under its real target.
	var checked []string
	found := false
	for _, candidate := range dirs.requested {
		dir, err := forge.ResolveRemoteSymlinks(ctx, r.client, r.owner, r.repo, r.ref, ".", candidate)
		if err != nil {
			return false, err
		}
		if slices.Contains(checked, dir) {
			continue
		}
		checked = append(checked, dir)
		cfg, err := r.readConfig(ctx, dir, dirs.fallback)
		if err != nil {
			return false, err
		}
		if cfg != nil {
			found = true
			if cfg.IsKillSwitchActive() {
				return true, nil
			}
		}
	}
	if hasLocalConfig && !found {
		return false, errors.New("the checkout has a config but none was found on the default branch")
	}
	return false, nil
}

// A run checks the requested directory's own switch even when runtime
// selection uses a sibling overlay. A workflow-created alias and a link
// committed on the default branch may point to different siblings.
func (r pinnedConfigReader) readConfig(ctx context.Context, dir, fallback string) (config.PerRepoConfigReader, error) {
	cfg, haveOverlay, err := r.load(ctx, dir)
	if err != nil || haveOverlay || (cfg != nil && cfg.IsKillSwitchActive()) {
		return cfg, err
	}
	probe := func(dir, name string) (bool, error) {
		file, err := r.file(ctx, path.Join(dir, name))
		return file.present, err
	}
	var checked string
	for _, candidate := range []struct{ base, path string }{{dir, ".fullsend"}, {".", fallback}} {
		if candidate.path == "" {
			continue
		}
		sibling, err := forge.ResolveRemoteSymlinks(ctx, r.client, r.owner, r.repo, r.ref, candidate.base, candidate.path)
		if err != nil {
			return nil, err
		}
		if sibling == checked || sibling == dir {
			continue
		}
		checked = sibling
		selected, _, err := selectRunConfigFile(dir, sibling, probe)
		if err != nil {
			return nil, err
		}
		if selected == sibling {
			cfg, _, err = r.load(ctx, sibling)
			if err != nil || cfg.IsKillSwitchActive() {
				return cfg, err
			}
		}
	}
	return cfg, nil
}

// load also reports whether an overlay precludes a sibling fallback.
func (r pinnedConfigReader) load(ctx context.Context, dir string) (config.PerRepoConfigReader, bool, error) {
	overlayPath, basePath := path.Join(dir, config.OverlayConfigFile), path.Join(dir, config.BaseConfigFile)
	overlay, err := r.file(ctx, overlayPath)
	if err != nil {
		return nil, false, err
	}
	base, err := r.file(ctx, basePath)
	if err != nil || (!overlay.present && !base.present) {
		return nil, false, err
	}
	cfg, err := config.ParsePerRepoConfigWriterLayered(overlay.data, base.data)
	if err != nil {
		return nil, false, &killSwitchParseError{err: fmt.Errorf("parsing %s or %s on %s: %w", overlayPath, basePath, r.ref, err)}
	}
	return cfg, overlay.present, nil
}

// Cache missing files separately from empty overlays. Probing and loading
// the selected directory must read each file only once per pinned commit.
type pinnedFile struct {
	data    []byte
	present bool
}

func (r pinnedConfigReader) file(ctx context.Context, name string) (pinnedFile, error) {
	if file, ok := r.files[name]; ok {
		return file, nil
	}
	// Prefer raw contents because GitHub's JSON API returns empty content
	// for files larger than 1 MiB.
	read := r.client.GetFileContentAtRef
	if raw, ok := r.client.(rawFileContentReader); ok {
		read = raw.GetRawFileContentAtRef
	}
	data, err := read(ctx, r.owner, r.repo, name, r.ref)
	var file pinnedFile
	if err == nil {
		file = pinnedFile{data: data, present: true}
	} else if !forge.IsNotFound(err) {
		return pinnedFile{}, fmt.Errorf("reading %s on %s: %w", name, r.ref, err)
	}
	r.files[name] = file
	return file, nil
}
