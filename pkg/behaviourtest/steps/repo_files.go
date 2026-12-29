package steps

import (
	"context"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// readRepoFile returns a file of the leased repository for a step that
// changes it and commits it back. Once the scenario has committed the file,
// that version is returned instead of asking the forge: right after a commit
// it can still serve an older one, and a change built on that would drop what
// an earlier step added.
func readRepoFile(ctx context.Context, w *world.World, path string) ([]byte, error) {
	if data, ok := w.CommittedFiles[repoFileKey(w, path)]; ok {
		return data, nil
	}
	return w.SCM.GetFileContent(ctx, w.Org, w.RepoName, path)
}

// commitRepoFile commits a file that readRepoFile may read later in the
// scenario.
func commitRepoFile(ctx context.Context, w *world.World, path, message string, content []byte) error {
	if err := w.SCM.CommitFile(ctx, w.Org, w.RepoName, path, message, content); err != nil {
		return err
	}
	rememberRepoFile(w, path, content)
	return nil
}

// rememberRepoFile records what the scenario committed to path. A step that
// commits config.yaml or config.base.yaml without commitRepoFile must call it.
func rememberRepoFile(w *world.World, path string, content []byte) {
	if w.CommittedFiles == nil {
		w.CommittedFiles = map[string][]byte{}
	}
	w.CommittedFiles[repoFileKey(w, path)] = content
}

func repoFileKey(w *world.World, path string) string {
	return w.Org + "/" + w.RepoName + "/" + path
}
