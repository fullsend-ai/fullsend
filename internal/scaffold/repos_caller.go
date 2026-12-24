package scaffold

import (
	"bytes"
	_ "embed"
	"fmt"
	"slices"
)

// ReposCallerPath is shared by bootstrap, upgrades, CODEOWNERS and the
// reusable workflows that verify the caller. It is separate from the agent dispatch shim.
const ReposCallerPath = ".github/workflows/fullsend-repos.yml"

// Require the caller template at build time, before an install can render it.
//
//go:embed fullsend-repo/templates/repos-per-repo.yaml
var reposCallerTemplate []byte

// RenderReposCaller builds the same caller for repos init and repos install.
// workflowPaths must be the repository-relative paths at the reviewed Fullsend
// commit, not files from the adopting repository. GitHub resolves called
// workflows even on skipped routes. Never emit a partially usable caller.
func RenderReposCaller(commitSHA string, workflowPaths []string) (InstallFile, error) {
	if !validCommitSHA.MatchString(commitSHA) {
		return InstallFile{}, fmt.Errorf("the repos caller requires a full lowercase commit SHA")
	}
	for _, name := range []string{"plan", "preview", "apply", "drift"} {
		path := ".github/workflows/reusable-repos-" + name + ".yml"
		if !slices.Contains(workflowPaths, path) {
			return InstallFile{}, fmt.Errorf("cannot render the repos caller: missing %s at %s", path, commitSHA)
		}
	}
	return InstallFile{
		Path:    ReposCallerPath,
		Content: bytes.ReplaceAll(reposCallerTemplate, []byte("__FULLSEND_AI_REF__"), []byte(commitSHA)),
		Mode:    "100644",
	}, nil
}
