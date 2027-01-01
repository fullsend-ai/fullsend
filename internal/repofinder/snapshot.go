// Package repofinder holds the host-side steps of the repo-finder agent of
// shared Jira projects (ADR 0186 items 6 and 7): before the run, Snapshot
// reads the code of the step's candidates with the credentials the host
// already has and hands the sandbox only file snapshots; after the run,
// Apply writes the target: labels the agent chose. No credential reaches
// the sandbox, and the agent writes nothing to Jira itself.
package repofinder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/jirapoll"
)

// File names in the workspace the snapshot step writes.
const (
	ManifestFile  = "candidates.json"
	SnapshotsFile = "snapshots.tar.gz"
	snapshotMeta  = ".fullsend-snapshot.json"

	// MaxFileBytes is the largest file a snapshot keeps, so a caller can
	// skip larger files before reading them.
	MaxFileBytes = maxFileBytes
)

// Snapshot bounds. A candidate's tree is read in path order until
// maxCandidateBytes; larger and binary files are left out.
const (
	maxFileBytes      = 256 << 10
	maxCandidateBytes = 8 << 20
	binarySniffBytes  = 8000
)

// Candidate is one repository of a step, as the snapshot step read it.
type Candidate struct {
	ID       string `json:"id"`
	Readable bool   `json:"readable"`
	Public   bool   `json:"public"`           // known to be public; a repository of unknown visibility is not
	Dir      string `json:"dir,omitempty"`    // where its snapshot sits in the tarball, when readable
	Reason   string `json:"reason,omitempty"` // why it is unreadable
}

// Manifest lists the candidates of one step.
type Manifest struct {
	Issue      string      `json:"issue"`
	Candidates []Candidate `json:"candidates"`
	// Turn is the lead turn the snapshot was taken under; apply confirms
	// it is still held before it writes (ADR 0186 item 2).
	Turn jirapoll.RunTurn `json:"turn,omitzero"`
	// SawPrivate records that some candidate was not known to be public
	// when the snapshot was taken. The privacy rules it sets hold for the
	// comment even if that candidate leaves the step later (ADR 0186
	// item 7).
	SawPrivate bool `json:"saw_private,omitempty"`
}

// Sources is how the snapshot step reaches candidates, in the order of ADR
// 0186's Reading candidates: this repository with the run's own checkout,
// a public candidate without a credential, and a private candidate with a
// read-only mint token scoped to it. The optional operator token is not a
// route here.
type Sources struct {
	Self        string // this repository's identity
	SelfPrivate bool   // this repository is known to be private
	// SelfTree reads this repository's own code, from the run's checkout.
	SelfTree func(ctx context.Context) (map[string][]byte, error)
	// Visibility reports a candidate's visibility.
	Visibility func(ctx context.Context, id string) jirapoll.Visibility
	// Fetch reads the default branch of the repository at cloneURL, with
	// token when it is not empty.
	Fetch func(ctx context.Context, cloneURL, token string) (map[string][]byte, error)
	// MintRead mints a read-only token scoped to candidate id; nil when the
	// run has no mint.
	MintRead func(ctx context.Context, id string) (string, error)
}

// Snapshot reads the candidates of issueKey's step and writes the manifest
// and the snapshots tarball into dir. A candidate no route can read is
// listed as unreadable with the reason; reading one never fails the step.
// A repository that is not known to be private reads no candidate that is
// not known to be public (ADR 0186 item 7).
func Snapshot(ctx context.Context, issueKey string, turn jirapoll.RunTurn, candidates []string, src Sources, dir string) (Manifest, error) {
	m := Manifest{Issue: issueKey, Candidates: []Candidate{}, Turn: turn}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, id := range candidates {
		c := Candidate{ID: id}
		files, reason := read(ctx, id, src, &c)
		if reason != "" {
			c.Reason = reason
			m.Candidates = append(m.Candidates, c)
			continue
		}
		c.Readable = true
		c.Dir = fmt.Sprintf("candidates/%d", len(m.Candidates))
		if err := writeTree(tw, c, files); err != nil {
			return Manifest{}, err
		}
		m.Candidates = append(m.Candidates, c)
	}
	m.SawPrivate = slices.ContainsFunc(m.Candidates, func(c Candidate) bool { return !c.Public })
	if err := tw.Close(); err != nil {
		return Manifest{}, fmt.Errorf("closing snapshots: %w", err)
	}
	if err := gz.Close(); err != nil {
		return Manifest{}, fmt.Errorf("closing snapshots: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("creating %s: %w", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, SnapshotsFile), buf.Bytes(), 0o644); err != nil {
		return Manifest{}, fmt.Errorf("writing snapshots: %w", err)
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), append(raw, '\n'), 0o644); err != nil {
		return Manifest{}, fmt.Errorf("writing manifest: %w", err)
	}
	return m, nil
}

// read reads candidate id by the first route that works, and returns why
// it could not when none does.
func read(ctx context.Context, id string, src Sources, c *Candidate) (map[string][]byte, string) {
	if !jirapoll.ValidRepositoryIdentity(id) {
		return nil, "not a repository identity"
	}
	if id == src.Self {
		c.Public = !src.SelfPrivate && src.Visibility != nil && src.Visibility(ctx, id) == jirapoll.VisibilityPublic
		if src.SelfTree == nil {
			return nil, "the run's checkout is not available"
		}
		files, err := src.SelfTree(ctx)
		if err != nil {
			return nil, "the run's checkout could not be read"
		}
		return files, ""
	}
	vis := jirapoll.VisibilityUnknown
	if src.Visibility != nil {
		vis = src.Visibility(ctx, id)
	}
	cloneURL := "https://" + id
	switch {
	case vis == jirapoll.VisibilityPublic:
		c.Public = true
		files, err := src.Fetch(ctx, cloneURL, "")
		if err != nil {
			return nil, "fetching it failed"
		}
		return files, ""
	case !src.SelfPrivate:
		return nil, "it is not known to be public, and this repository is not known to be private"
	case src.MintRead == nil:
		return nil, "no read grant reaches it"
	}
	token, err := src.MintRead(ctx, id)
	if err != nil || token == "" {
		return nil, "no read grant reaches it"
	}
	files, err := src.Fetch(ctx, cloneURL, token)
	if err != nil {
		return nil, "fetching it failed"
	}
	return files, ""
}

// snapshotInfo is written beside each candidate's tree.
type snapshotInfo struct {
	ID           string `json:"id"`
	Truncated    bool   `json:"truncated"`
	FilesOmitted int    `json:"files_omitted"`
}

// writeTree adds candidate c's files to tw under c.Dir, in path order,
// leaving out binary files, files over maxFileBytes, unsafe paths and
// anything past maxCandidateBytes.
func writeTree(tw *tar.Writer, c Candidate, files map[string][]byte) error {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	info := snapshotInfo{ID: c.ID}
	total := 0
	for _, p := range paths {
		data := files[p]
		clean := path.Clean(p)
		switch {
		case clean != p, strings.HasPrefix(clean, "../"), clean == "..", path.IsAbs(clean), clean == ".git" || strings.HasPrefix(clean, ".git/"), clean == snapshotMeta:
			info.FilesOmitted++
			continue
		case len(data) > maxFileBytes, bytes.IndexByte(data[:min(len(data), binarySniffBytes)], 0) >= 0:
			info.FilesOmitted++
			continue
		case total+len(data) > maxCandidateBytes:
			info.FilesOmitted++
			info.Truncated = true
			continue
		}
		total += len(data)
		if err := addFile(tw, c.Dir+"/"+clean, data); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return addFile(tw, c.Dir+"/"+snapshotMeta, raw)
}

// addFile writes one regular file to tw.
func addFile(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("writing snapshot %s: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("writing snapshot %s: %w", name, err)
	}
	return nil
}

// ReadManifest reads the manifest the snapshot step wrote into dir.
func ReadManifest(dir string) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return Manifest{}, fmt.Errorf("reading %s: %w", ManifestFile, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("parsing %s: %w", ManifestFile, err)
	}
	return m, nil
}
