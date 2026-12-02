package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestSplitOwnerRepo(t *testing.T) {
	tests := []struct {
		input     string
		wantOwner string
		wantRepo  string
		wantOK    bool
	}{
		{"org/repo", "org", "repo", true},
		{"my-org/my-repo", "my-org", "my-repo", true},
		{"no-slash", "", "", false},
		{"/repo", "", "", false},
		{"org/", "", "", false},
		{"", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			owner, repo, ok := splitOwnerRepo(tt.input)
			assert.Equal(t, tt.wantOK, ok)
			if ok {
				assert.Equal(t, tt.wantOwner, owner)
				assert.Equal(t, tt.wantRepo, repo)
			}
		})
	}
}

func TestParseLocalCommits(t *testing.T) {
	t.Run("single commit", func(t *testing.T) {
		out := []byte("abc123\x00Test User <test@x>\x00fix: do a thing\n\nBody text.\x00")
		commits, err := parseLocalCommits(out)
		require.NoError(t, err)
		require.Len(t, commits, 1)
		assert.Equal(t, "abc123", commits[0].SHA)
		assert.Equal(t, "Test User <test@x>", commits[0].Author)
		assert.Equal(t, "fix: do a thing\n\nBody text.", commits[0].Message)
	})

	t.Run("multiple commits", func(t *testing.T) {
		out := []byte("sha1\x00A <a@x>\x00first commit\x00sha2\x00B <b@x>\x00second commit\n\nwith body\x00")
		commits, err := parseLocalCommits(out)
		require.NoError(t, err)
		require.Len(t, commits, 2)
		assert.Equal(t, "sha1", commits[0].SHA)
		assert.Equal(t, "A <a@x>", commits[0].Author)
		assert.Equal(t, "first commit", commits[0].Message)
		assert.Equal(t, "sha2", commits[1].SHA)
		assert.Equal(t, "B <b@x>", commits[1].Author)
		assert.Equal(t, "second commit\n\nwith body", commits[1].Message)
	})

	t.Run("empty output", func(t *testing.T) {
		commits, err := parseLocalCommits([]byte(""))
		require.NoError(t, err)
		assert.Empty(t, commits)
	})

	t.Run("record with empty SHA is skipped", func(t *testing.T) {
		out := []byte("\x00A <a@x>\x00orphan record\x00sha2\x00B <b@x>\x00real commit\x00")
		commits, err := parseLocalCommits(out)
		require.NoError(t, err)
		require.Len(t, commits, 1)
		assert.Equal(t, "sha2", commits[0].SHA)
		assert.Equal(t, "real commit", commits[0].Message)
	})

	t.Run("trailing newline ignored", func(t *testing.T) {
		out := []byte("abc123\x00Test <t@x>\x00message\n\x00\n")
		commits, err := parseLocalCommits(out)
		require.NoError(t, err)
		require.Len(t, commits, 1)
		assert.Equal(t, "message", commits[0].Message)
	})
}

func TestParseDiffTreeNUL(t *testing.T) {
	t.Run("added file", func(t *testing.T) {
		out := []byte(":000000 100644 0000000 abcdef1 A\x00src/new.go\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, localFileChange{Status: "A", Mode: "100644", Path: "src/new.go"}, changes[0])
	})

	t.Run("modified file", func(t *testing.T) {
		out := []byte(":100644 100644 abcdef1 1234567 M\x00src/main.go\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, localFileChange{Status: "M", Mode: "100644", Path: "src/main.go"}, changes[0])
	})

	t.Run("deleted file", func(t *testing.T) {
		out := []byte(":100644 000000 abcdef1 0000000 D\x00old_file.txt\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, localFileChange{Status: "D", Mode: "000000", Path: "old_file.txt"}, changes[0])
	})

	t.Run("executable file added", func(t *testing.T) {
		out := []byte(":000000 100755 0000000 abcdef1 A\x00scripts/run.sh\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, localFileChange{Status: "A", Mode: "100755", Path: "scripts/run.sh"}, changes[0])
	})

	t.Run("rename", func(t *testing.T) {
		out := []byte(":100644 100644 abcdef1 abcdef1 R100\x00old/path.go\x00new/path.go\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 2)
		assert.Equal(t, localFileChange{Status: "D", Path: "old/path.go"}, changes[0])
		assert.Equal(t, localFileChange{Status: "A", Mode: "100644", Path: "new/path.go"}, changes[1])
	})

	t.Run("copy", func(t *testing.T) {
		out := []byte(":100644 100644 abcdef1 abcdef1 C100\x00src/orig.go\x00src/copy.go\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, localFileChange{Status: "A", Mode: "100644", Path: "src/copy.go"}, changes[0])
	})

	t.Run("type change", func(t *testing.T) {
		out := []byte(":100644 120000 abcdef1 1234567 T\x00link.txt\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, localFileChange{Status: "T", Mode: "120000", Path: "link.txt"}, changes[0])
	})

	t.Run("multiple files", func(t *testing.T) {
		out := []byte(":000000 100644 0000000 abcdef1 A\x00new.go\x00" +
			":100644 100644 abcdef1 1234567 M\x00existing.go\x00" +
			":100644 000000 abcdef1 0000000 D\x00removed.go\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 3)
		assert.Equal(t, "A", changes[0].Status)
		assert.Equal(t, "new.go", changes[0].Path)
		assert.Equal(t, "M", changes[1].Status)
		assert.Equal(t, "existing.go", changes[1].Path)
		assert.Equal(t, "D", changes[2].Status)
		assert.Equal(t, "removed.go", changes[2].Path)
	})

	t.Run("empty output", func(t *testing.T) {
		changes, err := parseDiffTreeNUL([]byte(""))
		require.NoError(t, err)
		assert.Empty(t, changes)
	})

	t.Run("path with special characters", func(t *testing.T) {
		out := []byte(":000000 100644 0000000 abcdef1 A\x00path with\ttab.go\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, "path with\ttab.go", changes[0].Path)
	})

	t.Run("path with trailing space", func(t *testing.T) {
		out := []byte(":000000 100644 0000000 abcdef1 A\x00trailing space \x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, "trailing space ", changes[0].Path)
	})

	t.Run("malformed metadata", func(t *testing.T) {
		out := []byte(":100644 100644 abc\x00file.go\x00")
		_, err := parseDiffTreeNUL(out)
		assert.Error(t, err)
	})

	t.Run("non-metadata field is skipped", func(t *testing.T) {
		// A stray field that does not begin with ":" is not a record
		// header and must be skipped rather than parsed as one.
		out := []byte("stray\x00:000000 100644 0000000 abcdef1 A\x00real.go\x00")
		changes, err := parseDiffTreeNUL(out)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, "real.go", changes[0].Path)
	})

	t.Run("rename record missing new path", func(t *testing.T) {
		out := []byte(":100644 100644 abcdef1 abcdef1 R100\x00only/old.go")
		_, err := parseDiffTreeNUL(out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "rename record missing paths")
	})

	t.Run("copy record missing new path", func(t *testing.T) {
		out := []byte(":100644 100644 abcdef1 abcdef1 C100\x00only/orig.go")
		_, err := parseDiffTreeNUL(out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "copy record missing paths")
	})

	t.Run("record missing path", func(t *testing.T) {
		out := []byte(":100644 100644 abcdef1 1234567 M")
		_, err := parseDiffTreeNUL(out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing path")
	})
}

func TestBuildTreeFiles(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "added.go", "package main\n")
	gitAddCommit(t, repoDir, "initial")
	sha := gitHeadSHA(t, repoDir)

	changes := []localFileChange{
		{Status: "A", Mode: "100644", Path: "added.go"},
	}
	files, err := buildTreeFiles(repoDir, sha, changes)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "added.go", files[0].Path)
	assert.Equal(t, []byte("package main\n"), files[0].Content)
	assert.Equal(t, "100644", files[0].Mode)
	assert.False(t, files[0].Delete)
}

func TestBuildTreeFiles_deletion(t *testing.T) {
	changes := []localFileChange{
		{Status: "D", Path: "removed.go"},
	}
	files, err := buildTreeFiles(t.TempDir(), "abc123", changes)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "removed.go", files[0].Path)
	assert.True(t, files[0].Delete)
}

func TestBuildTreeFiles_defaultMode(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "file.txt", "content\n")
	gitAddCommit(t, repoDir, "add file")
	sha := gitHeadSHA(t, repoDir)

	changes := []localFileChange{
		{Status: "A", Mode: "", Path: "file.txt"},
	}
	files, err := buildTreeFiles(repoDir, sha, changes)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "100644", files[0].Mode, "empty mode defaults to 100644")
}

func TestBuildTreeFiles_submoduleRejected(t *testing.T) {
	changes := []localFileChange{
		{Status: "M", Mode: "160000", Path: "vendor/dep"},
	}
	_, err := buildTreeFiles(t.TempDir(), "abc123456789", changes)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "submodule")
}

func TestBuildTreeFiles_executableModeAllowed(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "scripts/run.sh", "#!/bin/bash\n")
	gitAddCommit(t, repoDir, "add script")
	sha := gitHeadSHA(t, repoDir)

	changes := []localFileChange{
		{Status: "A", Mode: "100755", Path: "scripts/run.sh"},
	}
	files, err := buildTreeFiles(repoDir, sha, changes)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "100755", files[0].Mode)
	assert.Equal(t, "scripts/run.sh", files[0].Path)
}

func TestBuildTreeFiles_symlinkModeRejected(t *testing.T) {
	changes := []localFileChange{
		{Status: "A", Mode: "120000", Path: "link.txt"},
	}
	_, err := buildTreeFiles(t.TempDir(), "abc123456789", changes)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported mode 120000")
}

func TestPushSignedCommits(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "base.txt", "base content\n")
	gitAddCommit(t, repoDir, "initial commit")
	baseSHA := gitHeadSHA(t, repoDir)

	gitCheckoutBranch(t, repoDir, "feature-branch")
	writeFile(t, repoDir, "new_file.go", "package feature\n")
	gitAddCommit(t, repoDir, "feat: add new feature")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": baseSHA,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature-branch", "main", repoDir)
	require.NoError(t, err)

	require.Len(t, fc.CreatedBranchSHAs, 1)
	assert.Equal(t, "org", fc.CreatedBranchSHAs[0].Owner)
	assert.Equal(t, "repo", fc.CreatedBranchSHAs[0].Repo)
	assert.Equal(t, "feature-branch", fc.CreatedBranchSHAs[0].Branch)
	assert.Equal(t, baseSHA, fc.CreatedBranchSHAs[0].SHA)

	require.Len(t, fc.CommittedFilesToBranch, 1)
	assert.Equal(t, "org", fc.CommittedFilesToBranch[0].Owner)
	assert.Equal(t, "repo", fc.CommittedFilesToBranch[0].Repo)
	assert.Equal(t, "feature-branch", fc.CommittedFilesToBranch[0].Branch)
	assert.Contains(t, fc.CommittedFilesToBranch[0].Message, "feat: add new feature")
	assert.Contains(t, fc.CommittedFilesToBranch[0].Message, "Authored-by: Test <test@test.local>")

	require.Len(t, fc.CommittedFilesToBranch[0].Files, 1)
	assert.Equal(t, "new_file.go", fc.CommittedFilesToBranch[0].Files[0].Path)
	assert.Equal(t, []byte("package feature\n"), fc.CommittedFilesToBranch[0].Files[0].Content)
}

func TestPushSignedCommits_multipleCommits(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")
	baseSHA := gitHeadSHA(t, repoDir)

	gitCheckoutBranch(t, repoDir, "multi-branch")
	writeFile(t, repoDir, "file1.go", "package one\n")
	gitAddCommit(t, repoDir, "first feature commit")
	writeFile(t, repoDir, "file2.go", "package two\n")
	gitAddCommit(t, repoDir, "second feature commit")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": baseSHA,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "multi-branch", "main", repoDir)
	require.NoError(t, err)

	require.Len(t, fc.CommittedFilesToBranch, 2)
	assert.Contains(t, fc.CommittedFilesToBranch[0].Message, "first feature commit")
	assert.Contains(t, fc.CommittedFilesToBranch[1].Message, "second feature commit")
}

func TestPushSignedCommits_branchAlreadyExistsAtBase(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")
	baseSHA := gitHeadSHA(t, repoDir)

	gitCheckoutBranch(t, repoDir, "existing-branch")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "new commit")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main":            baseSHA,
			"org/repo/existing-branch": baseSHA,
		},
		ExistingBranches: map[string]bool{
			"org/repo/existing-branch": true,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "existing-branch", "main", repoDir)
	require.NoError(t, err)
	require.Len(t, fc.CommittedFilesToBranch, 1)
}

func TestPushSignedCommits_branchAlreadyExistsDiverged(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")
	baseSHA := gitHeadSHA(t, repoDir)

	gitCheckoutBranch(t, repoDir, "diverged-branch")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "new commit")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main":            baseSHA,
			"org/repo/diverged-branch": "divergedSHA6789012345678901234567890",
		},
		ExistingBranches: map[string]bool{
			"org/repo/diverged-branch": true,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "diverged-branch", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists with commits beyond")
	assert.Empty(t, fc.CommittedFilesToBranch)
}

func TestPushSignedCommits_noCommits(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")
	baseSHA := gitHeadSHA(t, repoDir)

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": baseSHA,
		},
	}

	// HEAD is main, base is main — no commits between them. Should succeed silently.
	err := pushSignedCommits(context.Background(), fc, "org", "repo", "branch", "main", repoDir)
	assert.NoError(t, err)
	assert.Empty(t, fc.CommittedFilesToBranch)
	assert.Empty(t, fc.CreatedBranchSHAs)
}

func TestPushSignedCommits_baseSHAMismatch(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")

	gitCheckoutBranch(t, repoDir, "feature")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "feature commit")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": "remoteSHA_different_from_local_12345678",
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match remote base")
}

func TestPushSignedCommits_baseNotAncestor(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")

	// Feature cut from initial.
	gitCheckoutBranch(t, repoDir, "feature")
	writeFile(t, repoDir, "feature.txt", "feature\n")
	gitAddCommit(t, repoDir, "feature commit")

	// Advance main past the branch point.
	run(t, repoDir, "git", "checkout", "main")
	writeFile(t, repoDir, "main2.txt", "main2\n")
	gitAddCommit(t, repoDir, "advance main")
	mainSHA := gitHeadSHA(t, repoDir)

	// Back to feature (cut from old main).
	run(t, repoDir, "git", "checkout", "feature")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": mainSHA,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not an ancestor of HEAD")
}

func TestPushSignedCommits_deletedFile(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "keep.txt", "keep\n")
	writeFile(t, repoDir, "remove.txt", "remove\n")
	gitAddCommit(t, repoDir, "initial")
	baseSHA := gitHeadSHA(t, repoDir)

	gitCheckoutBranch(t, repoDir, "del-branch")
	gitRm(t, repoDir, "remove.txt")
	gitCommit(t, repoDir, "remove file")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": baseSHA,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "del-branch", "main", repoDir)
	require.NoError(t, err)

	require.Len(t, fc.CommittedFilesToBranch, 1)
	files := fc.CommittedFilesToBranch[0].Files
	require.Len(t, files, 1)
	assert.Equal(t, "remove.txt", files[0].Path)
	assert.True(t, files[0].Delete)
}

func TestPushSignedCommits_mergeCommit(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")
	baseSHA := gitHeadSHA(t, repoDir)

	// Side branch adds side.txt.
	gitCheckoutBranch(t, repoDir, "side")
	writeFile(t, repoDir, "side.txt", "side content\n")
	gitAddCommit(t, repoDir, "side commit")

	// Feature branch from main: add a commit, then merge side.
	run(t, repoDir, "git", "checkout", "main")
	gitCheckoutBranch(t, repoDir, "feature")
	writeFile(t, repoDir, "feature.txt", "feature content\n")
	gitAddCommit(t, repoDir, "feature commit")
	run(t, repoDir, "git", "merge", "--no-edit", "side")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": baseSHA,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.NoError(t, err)

	// main..HEAD --first-parent: feature commit + merge commit.
	require.Len(t, fc.CommittedFilesToBranch, 2, "expect feature commit + merge commit")

	// First: feature commit adds feature.txt.
	assert.Contains(t, fc.CommittedFilesToBranch[0].Message, "feature commit")
	require.Len(t, fc.CommittedFilesToBranch[0].Files, 1)
	assert.Equal(t, "feature.txt", fc.CommittedFilesToBranch[0].Files[0].Path)

	// Merge commit: only side.txt from first-parent diff, no duplicates.
	mergeFiles := fc.CommittedFilesToBranch[1].Files
	require.Len(t, mergeFiles, 1, "merge should only show side.txt from first-parent diff")
	assert.Equal(t, "side.txt", mergeFiles[0].Path)
}

func TestPushSignedCommits_rootCommit(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	writeFile(t, repoDir, "root.txt", "root content\n")
	gitAddCommit(t, repoDir, "root commit")
	baseSHA := gitHeadSHA(t, repoDir)

	gitCheckoutBranch(t, repoDir, "feature")
	writeFile(t, repoDir, "feature.txt", "feature content\n")
	gitAddCommit(t, repoDir, "feature commit")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{
			"org/repo/main": baseSHA,
		},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.NoError(t, err)
	require.Len(t, fc.CommittedFilesToBranch, 1)
	assert.Contains(t, fc.CommittedFilesToBranch[0].Message, "feature commit")
}

func TestAppendAuthoredByTrailer(t *testing.T) {
	t.Run("appends trailer", func(t *testing.T) {
		msg := appendAuthoredByTrailer("feat: add feature", "fullsend-code <bot@x>")
		assert.Equal(t, "feat: add feature\n\nAuthored-by: fullsend-code <bot@x>", msg)
	})

	t.Run("appends to message with body", func(t *testing.T) {
		msg := appendAuthoredByTrailer("feat: add feature\n\nBody text.", "fullsend-code <bot@x>")
		assert.Equal(t, "feat: add feature\n\nBody text.\n\nAuthored-by: fullsend-code <bot@x>", msg)
	})

	t.Run("does not duplicate existing trailer", func(t *testing.T) {
		original := "feat: thing\n\nAuthored-by: fullsend-code <bot@x>"
		msg := appendAuthoredByTrailer(original, "fullsend-code <bot@x>")
		assert.Equal(t, original, msg)
	})

	t.Run("empty author is no-op", func(t *testing.T) {
		msg := appendAuthoredByTrailer("feat: thing", "")
		assert.Equal(t, "feat: thing", msg)
	})

	t.Run("strips trailing newlines before appending", func(t *testing.T) {
		msg := appendAuthoredByTrailer("feat: thing\n\n", "fullsend-code <bot@x>")
		assert.Equal(t, "feat: thing\n\nAuthored-by: fullsend-code <bot@x>", msg)
	})

	t.Run("appends to existing trailer block with single newline", func(t *testing.T) {
		msg := appendAuthoredByTrailer("feat: thing\n\nSigned-off-by: Dev <dev@x>\nCo-authored-by: Bot <bot@x>", "agent <a@x>")
		assert.Equal(t, "feat: thing\n\nSigned-off-by: Dev <dev@x>\nCo-authored-by: Bot <bot@x>\nAuthored-by: agent <a@x>", msg)
	})

	t.Run("strips spoofed Authored-by and re-adds", func(t *testing.T) {
		msg := appendAuthoredByTrailer("feat: thing\n\nAuthored-by: spoofed <s@x>", "real <r@x>")
		assert.Equal(t, "feat: thing\n\nAuthored-by: real <r@x>", msg)
	})

	t.Run("strips old Authored-by in trailer block", func(t *testing.T) {
		msg := appendAuthoredByTrailer("feat: thing\n\nSigned-off-by: Dev <d@x>\nAuthored-by: old <o@x>", "new <n@x>")
		assert.Equal(t, "feat: thing\n\nSigned-off-by: Dev <d@x>\nAuthored-by: new <n@x>", msg)
	})
}

func TestNewPushSignedCmd_requiredFlags(t *testing.T) {
	t.Run("missing repo", func(t *testing.T) {
		t.Setenv("GITHUB_REPOSITORY", "")
		t.Setenv("REPO_DIR", "")
		cmd := newPushSignedCmd()
		cmd.SetArgs([]string{"--branch", "b", "--base", "main"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--repo is required")
	})

	t.Run("invalid repo format", func(t *testing.T) {
		cmd := newPushSignedCmd()
		cmd.SetArgs([]string{"--repo", "noslash", "--branch", "b", "--base", "main"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "owner/repo format")
	})

	t.Run("missing branch", func(t *testing.T) {
		cmd := newPushSignedCmd()
		cmd.SetArgs([]string{"--repo", "org/repo", "--base", "main"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--branch is required")
	})

	t.Run("missing base", func(t *testing.T) {
		cmd := newPushSignedCmd()
		cmd.SetArgs([]string{"--repo", "org/repo", "--branch", "feature"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--base is required")
	})

	t.Run("branch equals base", func(t *testing.T) {
		cmd := newPushSignedCmd()
		cmd.SetArgs([]string{"--repo", "org/repo", "--branch", "main", "--base", "main"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--branch and --base must differ")
	})

	t.Run("base starting with dash rejected", func(t *testing.T) {
		cmd := newPushSignedCmd()
		cmd.SetArgs([]string{"--repo", "org/repo", "--branch", "feature", "--base", "--evil"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be a branch name, not a flag")
	})
}

// errInjected is a sentinel for FakeClient error injection.
var errInjected = errors.New("injected failure")

// getBranchRefFailer wraps a forge.Client and fails the Nth GetBranchRef
// call, so tests can target the second lookup (the existing-branch ref)
// while letting the first (the base ref) succeed.
type getBranchRefFailer struct {
	forge.Client
	calls  int
	failOn int
}

func (g *getBranchRefFailer) GetBranchRef(ctx context.Context, owner, repo, branch string) (string, error) {
	g.calls++
	if g.calls == g.failOn {
		return "", errInjected
	}
	return g.Client.GetBranchRef(ctx, owner, repo, branch)
}

// newBaseRepo creates a temp repo with one commit on main, then checks
// out branch and returns the repo dir plus the base (main) SHA.
func newBaseRepo(t *testing.T, branch string) (repoDir, baseSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "base.txt", "base\n")
	gitAddCommit(t, repoDir, "initial")
	baseSHA = gitHeadSHA(t, repoDir)
	gitCheckoutBranch(t, repoDir, branch)
	return repoDir, baseSHA
}

func TestPushSignedCommits_listLocalCommitsError(t *testing.T) {
	// A directory that is not a git repository makes `git log` fail.
	err := pushSignedCommits(context.Background(), &forge.FakeClient{}, "org", "repo", "feature", "main", t.TempDir())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listing local commits")
}

func TestPushSignedCommits_remoteBaseRefError(t *testing.T) {
	repoDir, _ := newBaseRepo(t, "feature")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "feature commit")

	fc := &forge.FakeClient{Errors: map[string]error{"GetBranchRef": errInjected}}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "getting remote base branch")
	assert.ErrorIs(t, err, errInjected)
}

func TestPushSignedCommits_skipsEmptyCommit(t *testing.T) {
	repoDir, baseSHA := newBaseRepo(t, "feature")
	gitEmptyCommit(t, repoDir, "empty commit")
	writeFile(t, repoDir, "real.go", "package real\n")
	gitAddCommit(t, repoDir, "real commit")

	fc := &forge.FakeClient{BranchRefs: map[string]string{"org/repo/main": baseSHA}}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.NoError(t, err)

	// Only the non-empty commit is replayed.
	require.Len(t, fc.CommittedFilesToBranch, 1)
	assert.Contains(t, fc.CommittedFilesToBranch[0].Message, "real commit")
}

func TestPushSignedCommits_allCommitsEmpty(t *testing.T) {
	repoDir, baseSHA := newBaseRepo(t, "feature")
	gitEmptyCommit(t, repoDir, "empty one")
	gitEmptyCommit(t, repoDir, "empty two")

	fc := &forge.FakeClient{BranchRefs: map[string]string{"org/repo/main": baseSHA}}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.NoError(t, err)

	// No branch is created when there is nothing to replay.
	assert.Empty(t, fc.CreatedBranchSHAs)
	assert.Empty(t, fc.CommittedFilesToBranch)
}

func TestPushSignedCommits_buildTreeFilesError(t *testing.T) {
	repoDir, baseSHA := newBaseRepo(t, "feature")
	// A symlink has mode 120000, which buildTreeFiles rejects.
	require.NoError(t, os.Symlink("base.txt", filepath.Join(repoDir, "link.txt")))
	gitAddCommit(t, repoDir, "add symlink")

	fc := &forge.FakeClient{BranchRefs: map[string]string{"org/repo/main": baseSHA}}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "building tree files for commit")
	assert.Contains(t, err.Error(), "unsupported mode 120000")

	// Validation happens before branch creation, so no stray branch is left.
	assert.Empty(t, fc.CreatedBranchSHAs)
}

func TestPushSignedCommits_createBranchError(t *testing.T) {
	repoDir, baseSHA := newBaseRepo(t, "feature")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "feature commit")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{"org/repo/main": baseSHA},
		Errors:     map[string]error{"CreateBranchFromSHA": errInjected},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `creating remote branch "feature"`)
	assert.ErrorIs(t, err, errInjected)
	assert.Empty(t, fc.CommittedFilesToBranch)
}

func TestPushSignedCommits_existingBranchRefError(t *testing.T) {
	repoDir, baseSHA := newBaseRepo(t, "feature")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "feature commit")

	fc := &forge.FakeClient{
		BranchRefs:       map[string]string{"org/repo/main": baseSHA},
		ExistingBranches: map[string]bool{"org/repo/feature": true},
	}
	// The base lookup succeeds; the existing-branch lookup fails.
	client := &getBranchRefFailer{Client: fc, failOn: 2}

	err := pushSignedCommits(context.Background(), client, "org", "repo", "feature", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `getting existing branch "feature" ref`)
	assert.ErrorIs(t, err, errInjected)
}

func TestPushSignedCommits_commitFilesError(t *testing.T) {
	repoDir, baseSHA := newBaseRepo(t, "feature")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "feature commit")

	fc := &forge.FakeClient{
		BranchRefs: map[string]string{"org/repo/main": baseSHA},
		Errors:     map[string]error{"CommitFilesToBranch": errInjected},
	}

	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pushing commit")
	assert.ErrorIs(t, err, errInjected)
}

func TestPushSignedCommits_commitReportedUnchanged(t *testing.T) {
	repoDir, baseSHA := newBaseRepo(t, "feature")
	writeFile(t, repoDir, "new.go", "package new\n")
	gitAddCommit(t, repoDir, "feature commit")

	unchanged := false
	fc := &forge.FakeClient{
		BranchRefs:         map[string]string{"org/repo/main": baseSHA},
		CommitFilesChanged: &unchanged,
	}

	// A commit the API reports as a no-op is logged as skipped, not an error.
	err := pushSignedCommits(context.Background(), fc, "org", "repo", "feature", "main", repoDir)
	require.NoError(t, err)
	require.Len(t, fc.CommittedFilesToBranch, 1)
}

func TestBuildTreeFiles_readFileError(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "present.txt", "content\n")
	gitAddCommit(t, repoDir, "initial")
	sha := gitHeadSHA(t, repoDir)

	// The path does not exist at this commit, so `git show sha:path` fails.
	changes := []localFileChange{{Status: "A", Mode: "100644", Path: "absent.txt"}}
	_, err := buildTreeFiles(repoDir, sha, changes)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading absent.txt at")
}

func TestListLocalCommits_gitError(t *testing.T) {
	_, err := listLocalCommits(t.TempDir(), "main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "git log main..HEAD")
}

func TestListCommitChanges_gitError(t *testing.T) {
	_, err := listCommitChanges(t.TempDir(), "deadbeef")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "git diff-tree deadbeef")
}

func TestGitRevParseVerify(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "f.txt", "x\n")
	gitAddCommit(t, repoDir, "initial")

	t.Run("resolves HEAD", func(t *testing.T) {
		sha, err := gitRevParseVerify(repoDir, "HEAD")
		require.NoError(t, err)
		assert.Equal(t, gitHeadSHA(t, repoDir), sha)
	})

	t.Run("unknown ref errors", func(t *testing.T) {
		_, err := gitRevParseVerify(repoDir, "no-such-ref")
		require.Error(t, err)
	})
}

func TestGitMergeBaseIsAncestor_gitError(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "f.txt", "x\n")
	gitAddCommit(t, repoDir, "initial")

	// An unknown ref makes git exit non-zero with a code other than 1,
	// which must surface as an error rather than a false "not ancestor".
	_, err := gitMergeBaseIsAncestor(repoDir, "no-such-ref")
	require.Error(t, err)
}

func TestCmdOutputWithStderr(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)

	t.Run("failure includes git stderr", func(t *testing.T) {
		cmd := exec.Command("git", "rev-parse", "--verify", "no-such-ref")
		cmd.Dir = repoDir
		_, err := cmdOutputWithStderr(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exit status", "the exec error should be preserved")
		assert.Contains(t, err.Error(), "fatal:", "git's stderr should be preserved")
	})

	t.Run("failure with no stderr returns bare error", func(t *testing.T) {
		// The command never starts, so nothing is written to stderr.
		cmd := exec.Command("git", "status")
		cmd.Dir = filepath.Join(t.TempDir(), "does-not-exist")
		_, err := cmdOutputWithStderr(cmd)
		require.Error(t, err)
	})

	t.Run("success returns stdout", func(t *testing.T) {
		cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
		cmd.Dir = repoDir
		out, err := cmdOutputWithStderr(cmd)
		require.NoError(t, err)
		assert.Equal(t, "true", strings.TrimSpace(string(out)))
	})
}

func TestNewPushSignedCmd_missingToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	old := ghAuthTokenFn
	t.Cleanup(func() { ghAuthTokenFn = old })
	ghAuthTokenFn = func() ([]byte, error) { return nil, errInjected }

	cmd := newPushSignedCmd()
	cmd.SetArgs([]string{"--repo", "org/repo", "--branch", "feature", "--base", "main", "--repo-dir", t.TempDir()})
	err := cmd.Execute()
	require.Error(t, err)
	assert.ErrorIs(t, err, errGitHubTokenMissing)
	assert.Contains(t, err.Error(), "--token", "the message should name the command's token flag")
}

func TestNewPushSignedCmd_runsAgainstRepoDir(t *testing.T) {
	// HEAD is main and --base is main, so there is nothing to push and
	// the command returns before making any API call.
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "f.txt", "x\n")
	gitAddCommit(t, repoDir, "initial")

	cmd := newPushSignedCmd()
	cmd.SetArgs([]string{
		"--repo", "org/repo", "--branch", "feature", "--base", "main",
		"--repo-dir", repoDir, "--token", "fake-token",
	})
	require.NoError(t, cmd.Execute())
}

func TestNewPushSignedCmd_defaultsRepoDirToWorkingDirectory(t *testing.T) {
	repoDir := t.TempDir()
	gitInit(t, repoDir)
	writeFile(t, repoDir, "f.txt", "x\n")
	gitAddCommit(t, repoDir, "initial")

	t.Setenv("REPO_DIR", "")
	t.Chdir(repoDir)

	// With no --repo-dir, the command operates on the current directory.
	cmd := newPushSignedCmd()
	cmd.SetArgs([]string{
		"--repo", "org/repo", "--branch", "feature", "--base", "main",
		"--token", "fake-token",
	})
	require.NoError(t, cmd.Execute())
}

// Test helpers for local git operations.

func gitInit(t *testing.T, dir string) {
	t.Helper()
	run(t, dir, "git", "init", "-b", "main")
	run(t, dir, "git", "config", "user.email", "test@test.local")
	run(t, dir, "git", "config", "user.name", "Test")
}

func gitAddCommit(t *testing.T, dir, message string) {
	t.Helper()
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-m", message)
}

func gitCommit(t *testing.T, dir, message string) {
	t.Helper()
	run(t, dir, "git", "commit", "-m", message)
}

func gitEmptyCommit(t *testing.T, dir, message string) {
	t.Helper()
	run(t, dir, "git", "commit", "--allow-empty", "-m", message)
}

func gitCheckoutBranch(t *testing.T, dir, branch string) {
	t.Helper()
	run(t, dir, "git", "checkout", "-b", branch)
}

func gitHeadSHA(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	return string(out[:len(out)-1])
}

func gitRm(t *testing.T, dir, file string) {
	t.Helper()
	run(t, dir, "git", "rm", file)
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func run(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@test.local",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@test.local",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "command %s %v failed: %s", name, args, string(out))
}
