package sandbox

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var shallowObjectFormats = []string{"sha1", "sha256"}

// newFormatRepo initializes a files-backend repository with an explicit object
// format, skipping when the native Git cannot create one.
func newFormatRepo(t *testing.T, objectFormat string) *gitRepo {
	t.Helper()
	requireGit(t)
	r := &gitRepo{t: t, dir: t.TempDir(), env: gitTestEnv(t.TempDir())}
	out, err := runGit(t, r.dir, r.env, "init", "--quiet", "--initial-branch=main", "--object-format="+objectFormat, ".")
	if err != nil {
		t.Skipf("git cannot create a %s repository: %s", objectFormat, out)
	}
	r.git("config", "user.name", "Test")
	r.git("config", "user.email", "test@example.invalid")
	return r
}

// newShallowCheckout builds an upstream with five commits on main and a side
// branch forked from the first, then a host clone of main at depth 1: the
// shallow checkout a GitLab CI job hands to fullsend.
func newShallowCheckout(t *testing.T, objectFormat string) (*gitRepo, []string) {
	t.Helper()
	up := newFormatRepo(t, objectFormat)
	var commits []string
	for i := 1; i <= 5; i++ {
		commits = append(commits, up.commitFile("main.txt", fmt.Sprintf("main %d", i)))
	}
	up.git("checkout", "--quiet", "-b", "other", commits[0])
	up.commitFile("other.txt", "other")
	up.git("checkout", "--quiet", "main")

	clone := &gitRepo{t: t, dir: t.TempDir(), env: up.env}
	out, err := runGit(t, clone.dir, clone.env, "clone", "--quiet", "--depth=1", "--branch=main", "file://"+up.dir, ".")
	require.NoError(t, err, out)
	marker, err := os.ReadFile(filepath.Join(clone.dir, ".git", "shallow"))
	require.NoError(t, err, "the clone must be shallow")
	require.Equal(t, commits[4]+"\n", string(marker))
	return clone, commits
}

func TestSafeDownload_AcceptsVerifiedShallowDeepen(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			clone, commits := newShallowCheckout(t, format)
			snapshot, err := CaptureRepositorySnapshot(clone.dir)
			require.NoError(t, err)
			require.Equal(t, format, snapshot.format.objectFormat)

			// The sandbox deepens the checkout for older history.
			clone.git("fetch", "--quiet", "--deepen=2", "origin", "main")
			shallowPath := filepath.Join(clone.dir, ".git", "shallow")
			marker, err := os.ReadFile(shallowPath)
			require.NoError(t, err)
			require.Equal(t, commits[2]+"\n", string(marker), "the deepen must move the boundary two commits older")
			// A duplicated entry proves the host writes its own canonical file.
			require.NoError(t, os.WriteFile(shallowPath, []byte(commits[2]+"\n"+commits[2]+"\n"), 0o644))

			serveDownloadFrom(t, clone.dir)
			localDir := filepath.Join(t.TempDir(), "repo")
			require.NoError(t, SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot))

			got, err := os.ReadFile(filepath.Join(localDir, ".git", "shallow"))
			require.NoError(t, err)
			assert.Equal(t, commits[2]+"\n", string(got), "the host must publish the canonical deepened boundary")
			assert.Equal(t, "3", shallowCommitCount(t, localDir, clone.env))
		})
	}
}

func TestSafeDownload_RejectsUnrelatedShallowFetch(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			clone, _ := newShallowCheckout(t, format)
			snapshot, err := CaptureRepositorySnapshot(clone.dir)
			require.NoError(t, err)

			// A shallow fetch of another branch adds a cutoff that is not an
			// ancestor of the trusted one.
			clone.git("fetch", "--quiet", "--depth=1", "origin", "other:refs/remotes/origin/other")

			serveDownloadFrom(t, clone.dir)
			localDir := filepath.Join(t.TempDir(), "repo")
			err = SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
			assert.Contains(t, err.Error(), "not ancestors of a trusted cutoff")
			assert.Contains(t, err.Error(), "git fetch --deepen=<n> origin <branch>")
			assert.Contains(t, err.Error(), "prepare full history before upload")
			assert.NoDirExists(t, localDir)
		})
	}
}

func TestSafeDownload_ModuleStoreShallowDeepen(t *testing.T) {
	newSetup := func(t *testing.T) (*gitRepo, []string, RepositorySnapshot) {
		dep := newGitRepo(t)
		var commits []string
		for i := 1; i <= 4; i++ {
			commits = append(commits, dep.commitFile("dep.txt", fmt.Sprintf("dep %d", i)))
		}
		dep.git("checkout", "--quiet", "-b", "other", commits[0])
		dep.commitFile("other.txt", "other")
		dep.git("checkout", "--quiet", "main")

		super := newGitRepo(t)
		super.commitFile("file.txt", "x")
		super.git("-c", "protocol.file.allow=always", "submodule", "add", "-q", "--depth", "1", "file://"+dep.dir, "dep")
		super.git("commit", "--quiet", "-m", "add dep")
		marker, err := os.ReadFile(filepath.Join(super.dir, ".git", "modules", "dep", "shallow"))
		require.NoError(t, err, "the module store must be shallow")
		require.Equal(t, commits[3]+"\n", string(marker))

		snapshot, err := CaptureRepositorySnapshot(super.dir)
		require.NoError(t, err)
		require.True(t, snapshot.stores[".git/modules/dep"].shallow.Present)
		return super, commits, snapshot
	}
	fetchInStore := func(t *testing.T, super *gitRepo, args ...string) {
		out, err := runGit(t, filepath.Join(super.dir, "dep"), super.env,
			append([]string{"-c", "protocol.file.allow=always", "fetch", "--quiet"}, args...)...)
		require.NoError(t, err, out)
	}

	t.Run("deepen is accepted", func(t *testing.T) {
		super, commits, snapshot := newSetup(t)
		fetchInStore(t, super, "--deepen=2", "origin", "main")

		serveDownloadFrom(t, super.dir)
		localDir := filepath.Join(t.TempDir(), "repo")
		require.NoError(t, SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot))
		got, err := os.ReadFile(filepath.Join(localDir, ".git", "modules", "dep", "shallow"))
		require.NoError(t, err)
		assert.Equal(t, commits[1]+"\n", string(got))
	})

	t.Run("unrelated shallow fetch is rejected", func(t *testing.T) {
		super, _, snapshot := newSetup(t)
		fetchInStore(t, super, "--depth=1", "origin", "other:refs/remotes/origin/other")

		serveDownloadFrom(t, super.dir)
		localDir := filepath.Join(t.TempDir(), "repo")
		err := SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
		assert.Contains(t, err.Error(), "restoring trusted module store .git/modules/dep")
		assert.Contains(t, err.Error(), "not ancestors of a trusted cutoff")
		assert.Contains(t, err.Error(), "git fetch --deepen=<n> origin <branch>")
		assert.Contains(t, err.Error(), "prepare full history before upload")
		assert.NoDirExists(t, localDir)
	})

	t.Run("narrowing to an already-visible commit is rejected", func(t *testing.T) {
		dep := newGitRepo(t)
		var commits []string
		for i := 1; i <= 4; i++ {
			commits = append(commits, dep.commitFile("dep.txt", fmt.Sprintf("dep %d", i)))
		}
		dep.git("tag", "pinned", commits[2])

		super := newGitRepo(t)
		super.commitFile("file.txt", "x")
		super.git("-c", "protocol.file.allow=always", "submodule", "add", "-q", "--depth", "1", "file://"+dep.dir, "dep")
		super.git("commit", "--quiet", "-m", "add dep")
		// Make commits[2] visible in the trusted module store (via tag pinned)
		// while commits[3] and commits[1] are the trusted cutoffs.
		fetchInStore(t, super, "--depth=2", "origin", "refs/tags/pinned:refs/tags/pinned")

		snapshot, err := CaptureRepositorySnapshot(super.dir)
		require.NoError(t, err)
		_, ok := snapshot.stores[".git/modules/dep"].shallow.Visible[commits[2]]
		require.True(t, ok, "module store must record commits[2] as visible")

		// Sandbox removes trusted cutoff commits[3] and returns already-visible
		// commits[2] as a new cutoff alongside commits[1].
		shallowPath := filepath.Join(super.dir, ".git", "modules", "dep", "shallow")
		require.NoError(t, os.WriteFile(shallowPath, []byte(lines(commits[2], commits[1])), 0o644))

		serveDownloadFrom(t, super.dir)
		localDir := filepath.Join(t.TempDir(), "repo")
		err = SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
		assert.Contains(t, err.Error(), "restoring trusted module store .git/modules/dep")
		assert.Contains(t, err.Error(), "already visible in the trusted repository")
		assert.NoDirExists(t, localDir)
	})
}

// deepenFixture is a repository with loose objects: four linear commits on
// main and an unrelated orphan commit.
type deepenFixture struct {
	repo    *gitRepo
	format  string
	commits []string
	orphan  string
	tree    string
}

func newDeepenFixture(t *testing.T, objectFormat string) *deepenFixture {
	t.Helper()
	r := newFormatRepo(t, objectFormat)
	fx := &deepenFixture{repo: r, format: objectFormat}
	for i := 1; i <= 4; i++ {
		fx.commits = append(fx.commits, r.commitFile("file.txt", fmt.Sprintf("c%d", i)))
	}
	fx.tree = r.git("rev-parse", fx.commits[0]+"^{tree}")
	fx.orphan = r.git("commit-tree", fx.tree, "-m", "orphan")
	return fx
}

func (fx *deepenFixture) objectPath(oid string) string {
	return filepath.Join(fx.repo.dir, ".git", "objects", oid[:2], oid[2:])
}

// removeObject deletes a loose object, failing the test if it was packed.
func (fx *deepenFixture) removeObject(t *testing.T, oid string) {
	t.Helper()
	require.NoError(t, os.Remove(fx.objectPath(oid)))
}

// truncateCommit replaces the loose object for oid with a zlib stream whose
// header inflates cleanly (so git cat-file --batch prints "<oid> commit N")
// but whose body is cut off before N bytes.
func (fx *deepenFixture) truncateCommit(t *testing.T, oid string) {
	t.Helper()
	body := make([]byte, 512)
	for i := range body {
		body[i] = byte(33 + (i*73+i*i*19)%90)
	}
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, err := fmt.Fprintf(zw, "commit %d\x00", len(body))
	require.NoError(t, err)
	_, err = zw.Write(body)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	compressed := buf.Bytes()
	require.Greater(t, len(compressed), 40)

	fx.removeObject(t, oid)
	require.NoError(t, os.WriteFile(fx.objectPath(oid), compressed[:len(compressed)/2], 0o444))

	cmd := exec.Command("git", "--git-dir="+filepath.Join(fx.repo.dir, ".git"), "cat-file", "--batch")
	cmd.Env = fx.repo.env
	cmd.Stdin = strings.NewReader(oid + "\n")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err = cmd.Run()
	require.Error(t, err, "git cat-file --batch must fail on a truncated loose object")
	require.True(t, strings.HasPrefix(stdout.String(), fmt.Sprintf("%s commit %d\n", oid, len(body))),
		"git cat-file --batch must announce the commit header before failing, got %q", stdout.String())
}

// forgeCommit replaces the loose object for oid with a commit whose parent is
// parent. The bytes do not hash to oid, but Git reads them without checking.
func (fx *deepenFixture) forgeCommit(t *testing.T, oid, parent string) {
	t.Helper()
	body := fmt.Sprintf("tree %s\nparent %s\nauthor Test <test@example.invalid> 0 +0000\ncommitter Test <test@example.invalid> 0 +0000\n\nforged\n", fx.tree, parent)
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, err := fmt.Fprintf(zw, "commit %d\x00%s", len(body), body)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	fx.removeObject(t, oid)
	require.NoError(t, os.WriteFile(fx.objectPath(oid), buf.Bytes(), 0o444))
	// cat-file, which the walk reads through, returns the forged bytes.
	require.Contains(t, fx.repo.git("cat-file", "commit", oid), "parent "+parent,
		"git must return the forged object without re-hashing")
}

func lines(entries ...string) string {
	if len(entries) == 0 {
		return ""
	}
	return strings.Join(entries, "\n") + "\n"
}

// setShallowLimit lowers one verification limit for a single test.
func setShallowLimit[T any](t *testing.T, limit *T, value T) {
	t.Helper()
	prev := *limit
	*limit = value
	t.Cleanup(func() { *limit = prev })
}

func TestRestoreTrustedShallow_VerifiesDeepen(t *testing.T) {
	type setup struct {
		trusted       *string // nil means no trusted marker
		returned      string
		objectFormat  *string  // nil means the fixture format
		omitVisible   bool     // true leaves Visible nil (old/hand-built snapshot)
		visibleCapped bool     // true marks the trusted visible set as capped
		visibleErr    string   // non-empty marks visible-set capture as failed
		extraVisible  []string // extra commits visible in the trusted snapshot
	}
	str := func(s string) *string { return &s }
	cases := []struct {
		name        string
		setup       func(t *testing.T, fx *deepenFixture) setup
		wantShallow func(fx *deepenFixture) string
		wantErr     string
	}{
		{
			name: "ancestor cutoff is accepted",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1])}
			},
			wantShallow: func(fx *deepenFixture) string { return lines(fx.commits[1]) },
		},
		{
			name: "retained trusted cutoff stays and the output is sorted",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{
					trusted:  str(lines(fx.commits[3], fx.orphan)),
					returned: lines(fx.commits[1], fx.orphan, fx.commits[1]),
				}
			},
			wantShallow: func(fx *deepenFixture) string {
				if fx.commits[1] < fx.orphan {
					return lines(fx.commits[1], fx.orphan)
				}
				return lines(fx.orphan, fx.commits[1])
			},
		},
		{
			name: "removed trusted cutoff with genuine complete ancestry is accepted",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				// orphan is a root commit (complete ancestry behind it); dropping it
				// while deepening commits[3] -> commits[1] verifies both sides.
				return setup{
					trusted:  str(lines(fx.commits[3], fx.orphan)),
					returned: lines(fx.commits[1]),
				}
			},
			wantShallow: func(fx *deepenFixture) string { return lines(fx.commits[1]) },
		},
		{
			name: "removed trusted cutoff with forged parent is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				side1 := fx.repo.git("commit-tree", fx.tree, "-m", "side1")
				side2 := fx.repo.git("commit-tree", fx.tree, "-p", side1, "-m", "side2")
				fx.forgeCommit(t, side1, fx.orphan)
				return setup{
					trusted:  str(lines(fx.commits[3], side2)),
					returned: lines(fx.commits[2]),
				}
			},
			wantErr: "does not hash to its object ID",
		},
		{
			name: "removed trusted cutoff with missing parent is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				side1 := fx.repo.git("commit-tree", fx.tree, "-m", "side1")
				side2 := fx.repo.git("commit-tree", fx.tree, "-p", side1, "-m", "side2")
				fx.removeObject(t, side1)
				return setup{
					trusted:  str(lines(fx.commits[3], side2)),
					returned: lines(fx.commits[2]),
				}
			},
			wantErr: "is missing",
		},
		{
			name: "returned cutoff already visible in trusted repo is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{
					trusted:      str(lines(fx.commits[3])),
					returned:     lines(fx.commits[1]),
					extraVisible: []string{fx.commits[1]},
				}
			},
			wantErr: "already visible in the trusted repository",
		},
		{
			name: "snapshot without visible set rejects new cutoffs",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{
					trusted:     str(lines(fx.commits[3])),
					returned:    lines(fx.commits[1]),
					omitVisible: true,
				}
			},
			wantErr: "trusted visible commits were not captured",
		},
		{
			name: "visible-set cap exceeded rejects new cutoffs",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				setShallowLimit(t, &maxShallowVisibleCommits, 2)
				return setup{
					trusted:       str(lines(fx.commits[3])),
					returned:      lines(fx.commits[1]),
					visibleCapped: true,
				}
			},
			wantErr: "more than 2 visible commits",
		},
		{
			name: "visible-set capture failure rejects new cutoffs with reason",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{
					trusted:    str(lines(fx.commits[3])),
					returned:   lines(fx.commits[1]),
					visibleErr: "git rev-list: exit status 128: fatal: bad object refs/heads/broken",
				}
			},
			wantErr: "trusted visible commits could not be captured: git rev-list: exit status 128: fatal: bad object refs/heads/broken",
		},
		{
			name: "cutoff that is not an ancestor is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.orphan)}
			},
			wantErr: "not ancestors of a trusted cutoff; deepen only the checked-out branch (e.g. git fetch --deepen=<n> origin <branch>) or prepare full history before upload",
		},
		{
			name: "cutoff behind a retained trusted cutoff is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[3], fx.commits[1])}
			},
			wantErr: "not ancestors of a trusted cutoff; deepen only the checked-out branch (e.g. git fetch --deepen=<n> origin <branch>) or prepare full history before upload",
		},
		{
			name: "new cutoff without a trusted marker is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{returned: lines(fx.commits[1])}
			},
			wantErr: "no cutoffs to deepen",
		},
		{
			name: "new cutoff with an empty trusted marker is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(""), returned: lines(fx.commits[1])}
			},
			wantErr: "no cutoffs to deepen",
		},
		{
			name: "forged trusted cutoff object is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.forgeCommit(t, fx.commits[3], fx.orphan)
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.orphan)}
			},
			wantErr: "does not hash to its object ID",
		},
		{
			name: "forged intermediate commit object is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.forgeCommit(t, fx.commits[2], fx.orphan)
				// Git's ancestry query trusts a forged commit it reaches as a
				// parent, which is why the walk re-hashes every object.
				_, err := runGit(t, fx.repo.dir, fx.repo.env, "merge-base", "--is-ancestor", fx.orphan, fx.commits[3])
				require.NoError(t, err, "git must follow the forged parent")
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.orphan)}
			},
			wantErr: "does not hash to its object ID",
		},
		{
			name: "truncated commit object is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.truncateCommit(t, fx.commits[2])
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1])}
			},
			wantErr: "truncated or corrupt",
		},
		{
			name: "missing parent object is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.removeObject(t, fx.commits[2])
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[0])}
			},
			wantErr: "is missing",
		},
		{
			name: "missing new cutoff object is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.removeObject(t, fx.commits[1])
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1])}
			},
			wantErr: "is missing",
		},
		{
			name: "missing trusted cutoff object is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.removeObject(t, fx.commits[3])
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1])}
			},
			wantErr: "is missing",
		},
		{
			name: "uppercase entry is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(strings.ToUpper(fx.commits[1]))}
			},
			wantErr: "lowercase hex object ID",
		},
		{
			name: "wrong-length entry is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1][:len(fx.commits[1])-1])}
			},
			wantErr: "lowercase hex object ID",
		},
		{
			name: "entry with trailing whitespace is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: fx.commits[1] + " \n"}
			},
			wantErr: "lowercase hex object ID",
		},
		{
			name: "blank line is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: "\n" + lines(fx.commits[1])}
			},
			wantErr: "lowercase hex object ID",
		},
		{
			name: "missing final newline is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: fx.commits[1]}
			},
			wantErr: "does not end with a newline",
		},
		{
			name: "unknown trusted object format is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1]), objectFormat: str("")}
			},
			wantErr: "object format",
		},
		{
			name: "entry count cap is enforced",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				setShallowLimit(t, &maxShallowEntries, 1)
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[3], fx.commits[1])}
			},
			wantErr: "more than 1 entries",
		},
		{
			name: "visit cap is enforced",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				setShallowLimit(t, &maxShallowWalkCommits, 2)
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[0])}
			},
			wantErr: "more than 2 commits",
		},
		{
			name: "queue cap bounds octopus parents",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				p1 := fx.repo.git("commit-tree", fx.tree, "-m", "p1")
				p2 := fx.repo.git("commit-tree", fx.tree, "-m", "p2")
				p3 := fx.repo.git("commit-tree", fx.tree, "-m", "p3")
				oct := fx.repo.git("commit-tree", fx.tree, "-p", p1, "-p", p2, "-p", p3, "-m", "octopus")
				setShallowLimit(t, &maxShallowWalkCommits, 3)
				return setup{trusted: str(lines(oct)), returned: lines(p1)}
			},
			wantErr: "more than 3 commits",
		},
		{
			name: "commit size cap is enforced",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				setShallowLimit(t, &maxShallowCommitBytes, int64(16))
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1])}
			},
			wantErr: "larger than 16 bytes",
		},
		{
			name: "trusted cutoff that is not a commit is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.tree)), returned: lines(fx.commits[1])}
			},
			wantErr: "is a tree, not a commit",
		},
		{
			name: "truncated packfile is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.repo.git("repack", "-adq")
				packs, err := filepath.Glob(filepath.Join(fx.repo.dir, ".git", "objects", "pack", "*.pack"))
				require.NoError(t, err)
				require.Len(t, packs, 1)
				require.NoError(t, os.Chmod(packs[0], 0o644))
				info, err := os.Stat(packs[0])
				require.NoError(t, err)
				require.NoError(t, os.Truncate(packs[0], info.Size()/2))
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1])}
			},
			wantErr: "is missing",
		},
		{
			name: "corrupt multi-pack-index killing cat-file before header is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				fx.repo.git("repack", "-adq")
				fx.repo.git("multi-pack-index", "write")
				midx := filepath.Join(fx.repo.dir, ".git", "objects", "pack", "multi-pack-index")
				require.NoError(t, os.Chmod(midx, 0o644))
				corrupt := append([]byte("MIDX"), make([]byte, 40)...)
				require.NoError(t, os.WriteFile(midx, corrupt, 0o644))
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[1])}
			},
			wantErr: "header is truncated or corrupt",
		},
		{
			name: "malformed trusted cutoff is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines("HEAD")), returned: lines(fx.commits[1])}
			},
			wantErr: "a trusted cutoff is not",
		},
	}
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					fx := newDeepenFixture(t, format)
					s := tc.setup(t, fx)
					trusted := shallowState{}
					if s.trusted != nil {
						trusted = shallowState{
							Present:       true,
							Data:          []byte(*s.trusted),
							VisibleCapped: s.visibleCapped,
							VisibleErr:    s.visibleErr,
						}
						if !s.omitVisible && !s.visibleCapped && s.visibleErr == "" {
							trusted.Visible = make(map[string]struct{})
							for _, entry := range strings.Fields(*s.trusted) {
								trusted.Visible[entry] = struct{}{}
							}
							for _, entry := range s.extraVisible {
								trusted.Visible[entry] = struct{}{}
							}
						}
					}
					objectFormat := format
					if s.objectFormat != nil {
						objectFormat = *s.objectFormat
					}
					shallowPath := filepath.Join(fx.repo.dir, ".git", "shallow")
					require.NoError(t, os.WriteFile(shallowPath, []byte(s.returned), 0o644))

					err := restoreTrustedShallow(fx.repo.dir, trusted, objectFormat)
					got, readErr := os.ReadFile(shallowPath)
					require.NoError(t, readErr)
					if tc.wantErr != "" {
						require.Error(t, err)
						assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
						assert.Contains(t, err.Error(), "unsupported sandbox shallow boundary change")
						assert.Contains(t, err.Error(), tc.wantErr)
						assert.Equal(t, s.returned, string(got), "a rejected boundary must be left untouched")
						return
					}
					require.NoError(t, err)
					assert.Equal(t, tc.wantShallow(fx), string(got))
				})
			}
		})
	}
}

// TestRestoreTrustedShallow_DeepenVerificationFailuresAreRetryable keeps a
// timeout or a Git process failure out of ErrRepositoryRejected.
func TestRestoreTrustedShallow_DeepenVerificationFailuresAreRetryable(t *testing.T) {
	prepare := func(t *testing.T) (*deepenFixture, shallowState) {
		fx := newDeepenFixture(t, "sha1")
		require.NoError(t, os.WriteFile(filepath.Join(fx.repo.dir, ".git", "shallow"), []byte(lines(fx.commits[1])), 0o644))
		return fx, shallowState{
			Present: true,
			Data:    []byte(lines(fx.commits[3])),
			Visible: map[string]struct{}{fx.commits[3]: {}},
		}
	}

	t.Run("timeout", func(t *testing.T) {
		fx, trusted := prepare(t)
		setShallowLimit(t, &shallowWalkTimeout, time.Nanosecond)
		err := restoreTrustedShallow(fx.repo.dir, trusted, "sha1")
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.DeadlineExceeded), "want a deadline error, got %v", err)
		assert.False(t, errors.Is(err, ErrRepositoryRejected), "a timeout is not a rejection: %v", err)
		assert.Contains(t, err.Error(), "verifying sandbox shallow boundary change")
	})

	t.Run("unexpected cat-file protocol response is retryable", func(t *testing.T) {
		fx, trusted := prepare(t)
		installGitShim(t, `case "$*" in *cat-file*) read _; echo "cat-file broke" >&2; echo "unexpected"; exit 3 ;; esac`)
		err := restoreTrustedShallow(fx.repo.dir, trusted, "sha1")
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrRepositoryRejected), "an unexpected protocol response is not a rejection: %v", err)
		assert.Contains(t, err.Error(), "cat-file broke")
	})

	t.Run("cat-file exiting before header is a content rejection", func(t *testing.T) {
		fx, trusted := prepare(t)
		installGitShim(t, `case "$*" in *cat-file*) read _; echo "cat-file broke" >&2; exit 128 ;; esac`)
		err := restoreTrustedShallow(fx.repo.dir, trusted, "sha1")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrRepositoryRejected), "a cat-file stream failure before header must be rejected: %v", err)
		assert.Contains(t, err.Error(), "header is truncated or corrupt")
	})

	t.Run("git cannot start", func(t *testing.T) {
		fx, trusted := prepare(t)
		t.Setenv("PATH", t.TempDir())
		err := restoreTrustedShallow(fx.repo.dir, trusted, "sha1")
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrRepositoryRejected), "a missing Git is not a rejection: %v", err)
		assert.Contains(t, err.Error(), "git cat-file")
	})

	t.Run("unterminated commit body is a content rejection", func(t *testing.T) {
		fx, trusted := prepare(t)
		installGitShim(t, fmt.Sprintf(`case "$*" in *cat-file*) read oid; printf '%%s commit 5\n12345X' "$oid"; exit 0 ;; esac`))
		err := restoreTrustedShallow(fx.repo.dir, trusted, "sha1")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrRepositoryRejected), "an unterminated body must be rejected: %v", err)
		assert.Contains(t, err.Error(), "unterminated object body")
	})
}

func sortedShallowLines(s string) string {
	f := strings.Fields(s)
	sort.Strings(f)
	return strings.Join(f, "\n") + "\n"
}

// newMergeNarrowingCheckout builds an upstream with main commits c[0]..c[7],
// a side branch forked from c[2] merged back into main, and a depth-5 clone
// whose trusted cutoffs are {c[0], c[4]}. Commit c[2] is visible before upload
// via the side branch while also being an ancestor of cutoff c[4].
func newMergeNarrowingCheckout(t *testing.T, objectFormat string) (*gitRepo, []string, RepositorySnapshot) {
	t.Helper()
	up := newFormatRepo(t, objectFormat)
	var c []string
	for i := 1; i <= 8; i++ {
		c = append(c, up.commitFile("main.txt", fmt.Sprintf("main %d", i)))
	}
	up.git("checkout", "--quiet", "-b", "side", c[2])
	up.commitFile("side.txt", "side")
	up.git("checkout", "--quiet", "main")
	up.git("merge", "--quiet", "--no-ff", "-m", "merge", "side")

	clone := &gitRepo{t: t, dir: t.TempDir(), env: up.env}
	out, err := runGit(t, clone.dir, clone.env, "clone", "--quiet", "--depth=5", "--branch=main", "file://"+up.dir, ".")
	require.NoError(t, err, out)
	trusted, err := os.ReadFile(filepath.Join(clone.dir, ".git", "shallow"))
	require.NoError(t, err)
	require.Equal(t, sortedShallowLines(lines(c[0], c[4])), sortedShallowLines(string(trusted)))
	require.Equal(t, "9", clone.git("rev-list", "--count", "HEAD"))

	snapshot, err := CaptureRepositorySnapshot(clone.dir)
	require.NoError(t, err)
	return clone, c, snapshot
}

func TestSafeDownload_ShallowMergeNarrowing(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			t.Run("narrowing via SafeDownload is rejected", func(t *testing.T) {
				clone, c, snapshot := newMergeNarrowingCheckout(t, format)
				clone.git("fetch", "--quiet", "--deepen=1", "origin", "main")
				shallowPath := filepath.Join(clone.dir, ".git", "shallow")
				// Cutoff c[4] removed; already-visible c[2] listed as a "new cutoff".
				require.NoError(t, os.WriteFile(shallowPath, []byte(lines(c[0], c[2])), 0o644))

				serveDownloadFrom(t, clone.dir)
				localDir := filepath.Join(t.TempDir(), "repo")
				err := SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot)
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
				assert.Contains(t, err.Error(), "already visible in the trusted repository")
				assert.NoDirExists(t, localDir)
			})

			t.Run("narrowing directly via restoreTrustedShallow is rejected", func(t *testing.T) {
				clone, c, snapshot := newMergeNarrowingCheckout(t, format)
				clone.git("fetch", "--quiet", "--deepen=1", "origin", "main")
				shallowPath := filepath.Join(clone.dir, ".git", "shallow")
				require.NoError(t, os.WriteFile(shallowPath, []byte(lines(c[0], c[2])), 0o644))

				err := restoreTrustedShallow(clone.dir, snapshot.shallow, snapshot.format.objectFormat)
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
				assert.Contains(t, err.Error(), "already visible in the trusted repository")
			})

			t.Run("genuine deepen in the same merge topology is accepted", func(t *testing.T) {
				clone, c, snapshot := newMergeNarrowingCheckout(t, format)
				clone.git("fetch", "--quiet", "--deepen=1", "origin", "main")

				serveDownloadFrom(t, clone.dir)
				localDir := filepath.Join(t.TempDir(), "repo")
				require.NoError(t, SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot))

				got, err := os.ReadFile(filepath.Join(localDir, ".git", "shallow"))
				require.NoError(t, err)
				// Deepening by 1 moves cutoff c[4] to c[3] and drops root cutoff c[0].
				assert.Equal(t, lines(c[3]), string(got))
				assert.Equal(t, "10", shallowCommitCount(t, localDir, clone.env))
			})
		})
	}
}

func TestRestoreTrustedShallow_DrainsRemovedMergeCutoff(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			newMergeFixture := func(t *testing.T) (*deepenFixture, string, string, string, shallowState) {
				fx := newDeepenFixture(t, format)
				// P1 side: commits[3] -> commits[2] -> commits[1] -> commits[0]
				// P2 side: b2 -> b1 (root), two hops from merge M
				b1 := fx.repo.git("commit-tree", fx.tree, "-m", "b1")
				b2 := fx.repo.git("commit-tree", fx.tree, "-p", b1, "-m", "b2")
				merge := fx.repo.git("commit-tree", fx.tree, "-p", fx.commits[3], "-p", b2, "-m", "merge")
				trusted := shallowState{
					Present: true,
					Data:    []byte(lines(merge)),
					Visible: map[string]struct{}{merge: {}},
				}
				return fx, merge, b1, b2, trusted
			}

			t.Run("genuine other parent side is accepted", func(t *testing.T) {
				fx, _, _, _, trusted := newMergeFixture(t)
				shallowPath := filepath.Join(fx.repo.dir, ".git", "shallow")
				// Returned cutoff is commits[3] (1 hop on P1's side); P2's side
				// (b2 -> b1) is exposed down to root b1 and must be verified.
				require.NoError(t, os.WriteFile(shallowPath, []byte(lines(fx.commits[3])), 0o644))

				require.NoError(t, restoreTrustedShallow(fx.repo.dir, trusted, format))
				got, err := os.ReadFile(shallowPath)
				require.NoError(t, err)
				assert.Equal(t, lines(fx.commits[3]), string(got))
			})

			t.Run("forged object on other parent side is rejected", func(t *testing.T) {
				fx, _, b1, _, trusted := newMergeFixture(t)
				fx.forgeCommit(t, b1, fx.orphan)
				shallowPath := filepath.Join(fx.repo.dir, ".git", "shallow")
				require.NoError(t, os.WriteFile(shallowPath, []byte(lines(fx.commits[3])), 0o644))

				err := restoreTrustedShallow(fx.repo.dir, trusted, format)
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
				assert.Contains(t, err.Error(), "does not hash to its object ID")
			})

			t.Run("missing object on other parent side is rejected", func(t *testing.T) {
				fx, _, b1, _, trusted := newMergeFixture(t)
				fx.removeObject(t, b1)
				shallowPath := filepath.Join(fx.repo.dir, ".git", "shallow")
				require.NoError(t, os.WriteFile(shallowPath, []byte(lines(fx.commits[3])), 0o644))

				err := restoreTrustedShallow(fx.repo.dir, trusted, format)
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
				assert.Contains(t, err.Error(), "is missing")
			})
		})
	}
}

func TestSafeDownload_VisibleSetCapExceeded(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			clone, commits := newShallowCheckout(t, format)
			setShallowLimit(t, &maxShallowVisibleCommits, 0)

			snapshot, err := CaptureRepositorySnapshot(clone.dir)
			require.NoError(t, err)
			require.True(t, snapshot.shallow.Present)
			assert.Nil(t, snapshot.shallow.Visible)
			assert.True(t, snapshot.shallow.VisibleCapped)

			// An unchanged boundary still succeeds and restores trusted bytes.
			serveDownloadFrom(t, clone.dir)
			unchangedDir := filepath.Join(t.TempDir(), "unchanged")
			require.NoError(t, SafeDownload("test-sandbox", "/sandbox/workspace/repo", unchangedDir, snapshot))
			got, err := os.ReadFile(filepath.Join(unchangedDir, ".git", "shallow"))
			require.NoError(t, err)
			assert.Equal(t, commits[4]+"\n", string(got))

			// A deepen fails closed once the trusted visible set was capped.
			clone.git("fetch", "--quiet", "--deepen=1", "origin", "main")
			serveDownloadFrom(t, clone.dir)
			deepenedDir := filepath.Join(t.TempDir(), "deepened")
			err = SafeDownload("test-sandbox", "/sandbox/workspace/repo", deepenedDir, snapshot)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
			assert.Contains(t, err.Error(), "visible commits")
			assert.NoDirExists(t, deepenedDir)
		})
	}
}

func TestSafeDownload_VisibleSetCaptureFailure(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			t.Run("dangling ref does not fail capture or unchanged download, rejects deepen", func(t *testing.T) {
				clone, commits := newShallowCheckout(t, format)
				missingOID := strings.Repeat("d", objectIDHexLen(format))
				brokenRef := filepath.Join(clone.dir, ".git", "refs", "heads", "broken")
				require.NoError(t, os.WriteFile(brokenRef, []byte(missingOID+"\n"), 0o644))

				snapshot, err := CaptureRepositorySnapshot(clone.dir)
				require.NoError(t, err)
				require.True(t, snapshot.shallow.Present)
				assert.Nil(t, snapshot.shallow.Visible)
				assert.False(t, snapshot.shallow.VisibleCapped)
				assert.Contains(t, snapshot.shallow.VisibleErr, "refs/heads/broken")

				// An unchanged boundary still succeeds and restores trusted bytes.
				serveDownloadFrom(t, clone.dir)
				unchangedDir := filepath.Join(t.TempDir(), "unchanged")
				require.NoError(t, SafeDownload("test-sandbox", "/sandbox/workspace/repo", unchangedDir, snapshot))
				got, err := os.ReadFile(filepath.Join(unchangedDir, ".git", "shallow"))
				require.NoError(t, err)
				assert.Equal(t, commits[4]+"\n", string(got))

				// A deepen fails closed and names the capture failure.
				clone.git("fetch", "--quiet", "--deepen=1", "origin", "main")
				serveDownloadFrom(t, clone.dir)
				deepenedDir := filepath.Join(t.TempDir(), "deepened")
				err = SafeDownload("test-sandbox", "/sandbox/workspace/repo", deepenedDir, snapshot)
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
				assert.Contains(t, err.Error(), "trusted visible commits could not be captured")
				assert.Contains(t, err.Error(), "refs/heads/broken")
				assert.NoDirExists(t, deepenedDir)
			})

			t.Run("capture timeout does not fail capture or unchanged download, rejects deepen", func(t *testing.T) {
				clone, commits := newShallowCheckout(t, format)
				var snapshot RepositorySnapshot
				func() {
					prev := shallowWalkTimeout
					shallowWalkTimeout = time.Nanosecond
					defer func() { shallowWalkTimeout = prev }()
					var err error
					snapshot, err = CaptureRepositorySnapshot(clone.dir)
					require.NoError(t, err)
				}()
				require.True(t, snapshot.shallow.Present)
				assert.Nil(t, snapshot.shallow.Visible)
				assert.False(t, snapshot.shallow.VisibleCapped)
				assert.Contains(t, snapshot.shallow.VisibleErr, "deadline exceeded")

				serveDownloadFrom(t, clone.dir)
				unchangedDir := filepath.Join(t.TempDir(), "unchanged")
				require.NoError(t, SafeDownload("test-sandbox", "/sandbox/workspace/repo", unchangedDir, snapshot))
				got, err := os.ReadFile(filepath.Join(unchangedDir, ".git", "shallow"))
				require.NoError(t, err)
				assert.Equal(t, commits[4]+"\n", string(got))

				clone.git("fetch", "--quiet", "--deepen=1", "origin", "main")
				serveDownloadFrom(t, clone.dir)
				deepenedDir := filepath.Join(t.TempDir(), "deepened")
				err = SafeDownload("test-sandbox", "/sandbox/workspace/repo", deepenedDir, snapshot)
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
				assert.Contains(t, err.Error(), "trusted visible commits could not be captured")
				assert.Contains(t, err.Error(), "deadline exceeded")
				assert.NoDirExists(t, deepenedDir)
			})
		})
	}
}

func TestSafeDownload_ShallowVisibleRefOutsideHead(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			up := newFormatRepo(t, format)
			var commits []string
			for i := 1; i <= 5; i++ {
				commits = append(commits, up.commitFile("main.txt", fmt.Sprintf("main %d", i)))
			}
			up.git("tag", "pinned", commits[3])

			clone := &gitRepo{t: t, dir: t.TempDir(), env: up.env}
			out, err := runGit(t, clone.dir, clone.env, "clone", "--quiet", "--depth=1", "--branch=main", "file://"+up.dir, ".")
			require.NoError(t, err, out)
			// Fetch tag pinned at depth 2: commits[3] is visible only from
			// refs/tags/pinned (HEAD stops at cutoff commits[4]), and commits[2]
			// becomes a second cutoff.
			clone.git("fetch", "--quiet", "--depth=2", "origin", "refs/tags/pinned:refs/tags/pinned")
			require.Equal(t, commits[4], clone.git("rev-list", "HEAD"),
				"commits[3] must not be reachable from HEAD")

			snapshot, err := CaptureRepositorySnapshot(clone.dir)
			require.NoError(t, err)
			_, ok := snapshot.shallow.Visible[commits[3]]
			require.True(t, ok, "commit reachable only from a tag must be in trusted visible commits")

			// Sandbox removes trusted cutoff commits[4] and returns already-visible
			// commits[3] as a new cutoff alongside commits[2]. Without --all in
			// captureTrustedVisibleCommits, the walk from commits[4] would reach
			// commits[3] and accept it.
			shallowPath := filepath.Join(clone.dir, ".git", "shallow")
			require.NoError(t, os.WriteFile(shallowPath, []byte(lines(commits[3], commits[2])), 0o644))

			serveDownloadFrom(t, clone.dir)
			localDir := filepath.Join(t.TempDir(), "repo")
			err = SafeDownload("test-sandbox", "/sandbox/workspace/repo", localDir, snapshot)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrRepositoryRejected), "want ErrRepositoryRejected, got %v", err)
			assert.Contains(t, err.Error(), "already visible in the trusted repository")
			assert.NoDirExists(t, localDir)
		})
	}
}

func TestCaptureRepositorySnapshot_ShallowDetachedHeadVisible(t *testing.T) {
	for _, format := range shallowObjectFormats {
		t.Run(format, func(t *testing.T) {
			clone, _ := newShallowCheckout(t, format)
			clone.git("checkout", "--quiet", "--detach", "HEAD")
			detached := clone.commitFile("detached.txt", "detached")

			snapshot, err := CaptureRepositorySnapshot(clone.dir)
			require.NoError(t, err)
			require.NotNil(t, snapshot.shallow.Visible)
			_, ok := snapshot.shallow.Visible[detached]
			assert.True(t, ok, "detached HEAD commit must be recorded in trusted visible commits")
		})
	}
}

func TestCommitObjectID(t *testing.T) {
	body := []byte("tree " + strings.Repeat("a", 40) + "\n\nmsg\n")
	sha1ID, err := commitObjectID("sha1", body)
	require.NoError(t, err)
	assert.Len(t, sha1ID, 40)

	sha256ID, err := commitObjectID("sha256", body)
	require.NoError(t, err)
	assert.Len(t, sha256ID, 64)

	_, err = commitObjectID("md5", body)
	require.Error(t, err)
	var contentErr *shallowContentError
	assert.True(t, errors.As(err, &contentErr), "want *shallowContentError, got %v", err)
	assert.Contains(t, err.Error(), "unsupported trusted object format")
}

func TestCommitParents(t *testing.T) {
	tree := strings.Repeat("a", 40)
	p1 := strings.Repeat("b", 40)
	p2 := strings.Repeat("c", 40)
	cases := []struct {
		name    string
		body    string
		want    []string
		wantErr string
	}{
		{name: "root commit", body: "tree " + tree + "\nauthor x\n\nmsg\n"},
		{name: "merge commit", body: "tree " + tree + "\nparent " + p1 + "\nparent " + p2 + "\nauthor x\n\nparent " + p1 + "\n", want: []string{p1, p2}},
		{
			name: "gpgsig multi-line header",
			body: "tree " + tree + "\nparent " + p1 + "\nauthor Test <t@e> 0 +0000\ncommitter Test <t@e> 0 +0000\n" +
				"gpgsig -----BEGIN PGP SIGNATURE-----\n \n parent " + p2 + "\n iQIzBAABCAAdFiEE\n -----END PGP SIGNATURE-----\n\n" +
				"signed commit\n",
			want: []string{p1},
		},
		{
			name: "mergetag multi-line header",
			body: "tree " + tree + "\nparent " + p1 + "\nparent " + p2 + "\nauthor Test <t@e> 0 +0000\ncommitter Test <t@e> 0 +0000\n" +
				"mergetag object " + p2 + "\n type commit\n tag v1.0\n tagger Test <t@e> 0 +0000\n \n parent " + tree + "\n -----BEGIN PGP SIGNATURE-----\n \n iQIz\n -----END PGP SIGNATURE-----\n\n" +
				"Merge tag 'v1.0'\n",
			want: []string{p1, p2},
		},
		{name: "missing tree", body: "parent " + p1 + "\n\nmsg\n", wantErr: "malformed tree header"},
		{name: "malformed parent", body: "tree " + tree + "\nparent " + p1[:39] + "\n\nmsg\n", wantErr: "malformed parent header"},
		{name: "late parent", body: "tree " + tree + "\nauthor x\nparent " + p1 + "\n\nmsg\n", wantErr: "parent header after other headers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := commitParents("oid", []byte(tc.body), 40)
			if tc.wantErr != "" {
				require.Error(t, err)
				var contentErr *shallowContentError
				assert.True(t, errors.As(err, &contentErr), "want a content error, got %v", err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
