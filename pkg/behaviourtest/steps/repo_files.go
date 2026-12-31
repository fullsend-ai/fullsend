package steps

import (
	"context"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/scm"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// Steps commit files only through this file, so that the World always knows
// what the scenario committed last (World.RememberCommittedFile).

// readRepoFile returns a file of the leased repository for a step that
// changes it and commits it back. Once the scenario has committed the file,
// that version is returned instead of asking the forge: right after a commit
// it can still serve an older one, and a change built on that would drop what
// an earlier step added.
func readRepoFile(ctx context.Context, w *world.World, path string) ([]byte, error) {
	// Custom suites can register steps that write through SCM directly.
	// Their next read must still see those writes.
	if w.UseCommittedFiles {
		if data, ok := w.CommittedFile(w.Org, w.RepoName, path); ok {
			return data, nil
		}
	}
	return w.SCM.GetFileContent(ctx, w.Org, w.RepoName, path)
}

// commitRepoFile commits a file to the leased repository.
func commitRepoFile(ctx context.Context, w *world.World, path, message string, content []byte) error {
	return commitFileTo(ctx, w, w.Org, w.RepoName, path, message, content)
}

// commitRepoFiles commits files to the leased repository, in one commit where
// the driver can. Every file carries its Content.
func commitRepoFiles(ctx context.Context, w *world.World, message string, files []forge.TreeFile) error {
	if err := scm.CommitFiles(ctx, w.SCM, w.Org, w.RepoName, message, files); err != nil {
		return err
	}
	for _, f := range files {
		w.RememberCommittedFile(w.Org, w.RepoName, f.Path, f.Content)
	}
	return nil
}

// commitFileTo commits a file to any repository, such as one that hosts
// harnesses.
func commitFileTo(ctx context.Context, w *world.World, owner, repo, path, message string, content []byte) error {
	if err := w.SCM.CommitFile(ctx, owner, repo, path, message, content); err != nil {
		return err
	}
	w.RememberCommittedFile(owner, repo, path, content)
	return nil
}
