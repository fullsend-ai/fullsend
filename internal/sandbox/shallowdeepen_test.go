package sandbox

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		trusted      *string // nil means no trusted marker
		returned     string
		objectFormat *string // nil means the fixture format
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
			name: "cutoff that is not an ancestor is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.orphan)}
			},
			wantErr: "not ancestors of a trusted cutoff",
		},
		{
			name: "cutoff behind a retained trusted cutoff is rejected",
			setup: func(t *testing.T, fx *deepenFixture) setup {
				return setup{trusted: str(lines(fx.commits[3])), returned: lines(fx.commits[3], fx.commits[1])}
			},
			wantErr: "not ancestors of a trusted cutoff",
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
						trusted = shallowState{Present: true, Data: []byte(*s.trusted)}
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
		return fx, shallowState{Present: true, Data: []byte(lines(fx.commits[3]))}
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

	t.Run("git process failure", func(t *testing.T) {
		fx, trusted := prepare(t)
		installGitShim(t, `case "$*" in *cat-file*) echo "cat-file broke" >&2; exit 3 ;; esac`)
		err := restoreTrustedShallow(fx.repo.dir, trusted, "sha1")
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrRepositoryRejected), "a Git failure is not a rejection: %v", err)
		assert.Contains(t, err.Error(), "cat-file broke")
	})

	t.Run("git cannot start", func(t *testing.T) {
		fx, trusted := prepare(t)
		t.Setenv("PATH", t.TempDir())
		err := restoreTrustedShallow(fx.repo.dir, trusted, "sha1")
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrRepositoryRejected), "a missing Git is not a rejection: %v", err)
		assert.Contains(t, err.Error(), "git cat-file")
	})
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
