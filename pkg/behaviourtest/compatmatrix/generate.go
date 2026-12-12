package compatmatrix

import (
	"io/fs"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest"
)

const (
	// FeaturesDir is the repository-relative directory of the behaviour
	// feature files.
	FeaturesDir = "e2e/behaviour/features"
	// DocPath is the repository-relative path of the generated page.
	DocPath = "docs/reference/platform-compatibility.md"
)

// Generate builds the platform compatibility page from the repository
// rooted at repo, using behaviourtest.Platforms for the driver metadata
// and CICapabilities for the capabilities CI declares.
func Generate(repo fs.FS) ([]byte, error) {
	caps, err := CICapabilities(repo)
	if err != nil {
		return nil, err
	}
	m, err := Build(repo, FeaturesDir, behaviourtest.Platforms(), caps)
	if err != nil {
		return nil, err
	}
	return Render(m), nil
}
