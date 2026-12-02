package sticky

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// historyFoldingShimMarker is the justification marker every allowlisted
// read-side shim must carry: a comment naming itself a read-side shim.
// The guard requires it, so deleting a shim's why-and-until-when comment
// fails the test instead of silently keeping the exemption.
const historyFoldingShimMarker = "Read-side shim"

// historyFoldingReadSideShims lists the production Go files that may keep
// referencing the sticky history sentinels after the cleanup (#9517). Both
// parse comments that pre-#9334 CLIs posted and that still sit unedited on
// old pull requests, so they read the sentinels rather than write them.
// Each shim must carry the historyFoldingShimMarker justification comment
// saying why it is kept and until when — the guard below requires the
// marker, and a person checks the full comment on the PR; anything outside
// this list that references a sentinel is new code reaching back into the
// removed machinery.
var historyFoldingReadSideShims = map[string]bool{
	// reviewHashAndHead cuts a review body at the history sentinel so the
	// diff-hash and head markers are read from the current section only.
	"internal/cli/reviewdedup.go": true,
	// The Jira Markdown→ADF conversion strips sentinel comments so they do
	// not render as visible text inside <details> expansions quoted from
	// comments posted by older CLIs.
	"internal/forge/jira/adf.go": true,
}

// historyFoldingShimFiles returns the allowlist's paths for failure
// messages.
func historyFoldingShimFiles() []string {
	out := make([]string, 0, len(historyFoldingReadSideShims))
	for p := range historyFoldingReadSideShims {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// TestHistoryFoldingMachineryRemovedFromProductionGo is the acceptance
// test for #9517's first criterion (and, through the BuildUpdatedBody
// token, its fifth): after the cleanup no production Go file references
// the history-folding machinery — BuildUpdatedBody, the detailsRe and
// legacyDetailsRe matchers, Config.KeepHistory — or the keep_history
// setting, and the sticky history sentinels survive only in the read-side
// shims allowlisted above. The guard pins production sources the way
// internal/repos' quiescence guard does; test files, testdata fixtures,
// docs and the scaffold's shell scripts are read by a person on the PR
// (they keep their own read-side sentinel handling for old comments).
func TestHistoryFoldingMachineryRemovedFromProductionGo(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	// Tokens that must vanish outright: the folding entry point, its
	// matchers, and the keep_history surface (the Go symbol and the YAML
	// key). A deliberate compatibility shim for the key would have to name
	// it here; the PR decides against one, so the loader's existing
	// behaviour for unknown keys is the whole story.
	forbidden := []string{
		"BuildUpdatedBody",
		"detailsRe",
		"legacyDetailsRe",
		"KeepHistory",
		"keep_history",
	}
	// The sentinels old comments still carry; reading them is a shim.
	sentinels := []string{
		"sticky:history-start",
		"sticky:history-end",
	}

	var hits []string
	scanned := 0
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		walkErr := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case "testdata", "vendor", "node_modules":
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			scanned++
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			rel = filepath.ToSlash(rel)
			text := string(data)
			for _, tok := range forbidden {
				if strings.Contains(text, tok) {
					hits = append(hits, rel+" references "+tok)
				}
			}
			if historyFoldingReadSideShims[rel] {
				// The allowlist is an exemption with a stated reason:
				// a shim without its justification marker fails closed.
				if !strings.Contains(text, historyFoldingShimMarker) {
					hits = append(hits, rel+" is allowlisted as a read-side shim but carries no '"+historyFoldingShimMarker+"' justification")
				}
			} else {
				for _, tok := range sentinels {
					if strings.Contains(text, tok) {
						hits = append(hits, rel+" references "+tok)
					}
				}
			}
			return nil
		})
		require.NoError(t, walkErr)
	}
	require.NotZero(t, scanned, "the guard must scan the production sources")
	sort.Strings(hits)
	assert.Empty(t, hits, "the history-folding machinery and the keep_history setting are removed (#9517); "+
		"the sticky history sentinels may survive only as read-side shims in %v, each with a comment saying why it is kept and until when",
		historyFoldingShimFiles())
}
