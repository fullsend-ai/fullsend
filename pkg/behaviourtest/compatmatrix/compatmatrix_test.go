package compatmatrix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest"
)

// fixturePlatforms covers every status: a real driver with CI, a real
// driver without CI, a stub, an absent driver and a mock with CI.
func fixturePlatforms() []behaviourtest.Platform {
	scm := func(name string, state behaviourtest.DriverState) []behaviourtest.PlatformDriver {
		return []behaviourtest.PlatformDriver{{Kind: behaviourtest.DriverKindSCM, Name: name, Package: "pkg/drivers/" + name, State: state}}
	}
	return []behaviourtest.Platform{
		{ID: "github", Name: "GitHub", Layer: behaviourtest.LayerForge, State: behaviourtest.DriverReal, Drivers: scm("github", behaviourtest.DriverReal), CIJob: "ci | job"},
		{ID: "gitlab", Name: "GitLab", Layer: behaviourtest.LayerForge, State: behaviourtest.DriverReal, Drivers: scm("gitlab", behaviourtest.DriverReal)},
		{ID: "forgejo", Name: "Forgejo", Layer: behaviourtest.LayerForge, State: behaviourtest.DriverStub, Drivers: scm("forgejo", behaviourtest.DriverStub), CIJob: "forgejo job"},
		{ID: "github", Name: "GitHub Issues", Layer: behaviourtest.LayerTracker, State: behaviourtest.DriverReal, Drivers: scm("github", behaviourtest.DriverReal), CIJob: "ci | job"},
		{ID: "gitlab", Name: "GitLab Issues", Layer: behaviourtest.LayerTracker, State: behaviourtest.DriverAbsent},
		{ID: "jira", Name: "Jira", Layer: behaviourtest.LayerTracker, State: behaviourtest.DriverMock, Drivers: []behaviourtest.PlatformDriver{{Kind: behaviourtest.DriverKindTracker, Package: "pkg/drivers/jiramock", State: behaviourtest.DriverMock}}, CIJob: "ci | job"},
	}
}

func TestBuild_FixtureDirectory(t *testing.T) {
	t.Parallel()

	m, err := Build(os.DirFS("testdata"), "features", fixturePlatforms(), []string{"x"})
	require.NoError(t, err)

	type row struct {
		Name     string
		Path     string
		Line     int64
		Area     string
		Layer    behaviourtest.Layer
		Gates    []string
		Statuses []Status
	}
	var got []row
	for _, s := range m.Scenarios {
		got = append(got, row(s))
	}
	want := []row{
		{
			Name: "untagged scenario", Path: "features/pipeline/a.feature", Line: 3, Area: "pipeline", Layer: behaviourtest.LayerForge,
			Statuses: []Status{StatusTested, StatusNotRunInCI, StatusNoDriver},
		},
		{
			Name: "scenario skipped on GitLab", Path: "features/pipeline/a.feature", Line: 7, Area: "pipeline", Layer: behaviourtest.LayerForge,
			Statuses: []Status{StatusTested, StatusKnownGap, StatusNoDriver},
		},
		{
			Name: "scenario gated on capability x", Path: "features/pipeline/a.feature", Line: 11, Area: "pipeline", Layer: behaviourtest.LayerForge,
			Gates:    []string{"@requires:capability:x"},
			Statuses: []Status{StatusTested, StatusNotRunInCI, StatusNoDriver},
		},
		{
			Name: "outline for <actor>", Path: "features/jira/b.feature", Line: 6, Area: "jira", Layer: behaviourtest.LayerTracker,
			Gates:    []string{"@playback"},
			Statuses: []Status{StatusTested, StatusNoDriver, StatusNoDriver},
		},
		{
			Name: "Jira-only scenario", Path: "features/triggers/jira.feature", Line: 5, Area: "triggers", Layer: behaviourtest.LayerTracker,
			Statuses: []Status{StatusNotApplicable, StatusNotApplicable, StatusTested},
		},
	}
	assert.Equal(t, want, got)

	assert.Equal(t, []string{"GitHub", "GitLab", "Forgejo"}, platformNames(m.PlatformsFor(behaviourtest.LayerForge)))
	assert.Equal(t, []string{"GitHub Issues", "GitLab Issues", "Jira"}, platformNames(m.PlatformsFor(behaviourtest.LayerTracker)))
	assert.Len(t, m.ScenariosFor(behaviourtest.LayerForge), 3)
	assert.Len(t, m.ScenariosFor(behaviourtest.LayerTracker), 2)
}

func platformNames(platforms []behaviourtest.Platform) []string {
	var names []string
	for _, p := range platforms {
		names = append(names, p.Name)
	}
	return names
}

func TestRender_FixtureDirectory(t *testing.T) {
	t.Parallel()

	fsys := os.DirFS("testdata")
	m, err := Build(fsys, "features", fixturePlatforms(), []string{"x"})
	require.NoError(t, err)
	page := string(Render(m))

	// Output is stable across runs.
	again, err := Build(fsys, "features", fixturePlatforms(), []string{"x"})
	require.NoError(t, err)
	assert.Equal(t, page, string(Render(again)))

	for _, want := range []string{
		"# Platform compatibility\n",
		"run `make generate-compat-matrix` to update it",
		"| ✅ Tested in CI |",
		"- **GitHub** (forge layer, driver state: real)\n  - Drivers: SCM: [`pkg/drivers/github`](https://github.com/fullsend-ai/fullsend/tree/main/pkg/drivers/github) (real)\n  - CI job: ci | job\n",
		"- **GitLab Issues** (work-item tracker layer, driver state: none)\n  - Drivers: None\n  - CI job: None\n",
		"| Capability area | GitHub | GitLab | Forgejo |\n| --- | --- | --- | --- |\n| pipeline | 3 ✅ | 2 🟡 · 1 ⏭ | 3 ❌ |\n",
		"| jira | 1 ✅ | 1 ❌ | 1 ❌ |\n| triggers | 1 — | 1 — | 1 ✅ |\n",
		"## Forge layer scenarios\n\n### pipeline\n\n| Scenario | GitHub | GitLab | Forgejo | Gate |\n",
		"| [untagged scenario](https://github.com/fullsend-ai/fullsend/blob/main/features/pipeline/a.feature#L3) | ✅ | 🟡 | ❌ |  |\n",
		"| [scenario skipped on GitLab](https://github.com/fullsend-ai/fullsend/blob/main/features/pipeline/a.feature#L7) | ✅ | ⏭ | ❌ |  |\n",
		"| [scenario gated on capability x](https://github.com/fullsend-ai/fullsend/blob/main/features/pipeline/a.feature#L11) | ✅ | 🟡 | ❌ | `x` |\n",
		"| [Jira-only scenario](https://github.com/fullsend-ai/fullsend/blob/main/features/triggers/jira.feature#L5) | — | — | ✅ |  |\n",
		"| [outline for &lt;actor&gt;](https://github.com/fullsend-ai/fullsend/blob/main/features/jira/b.feature#L6) | ✅ | ❌ | ❌ | `playback` |\n",
		"## How this page is built\n",
	} {
		assert.Contains(t, page, want)
	}
	// Forge scenarios come before tracker scenarios, then by area.
	forge := strings.Index(page, "## Forge layer scenarios")
	tracker := strings.Index(page, "## Work-item tracker layer scenarios")
	built := strings.Index(page, "## How this page is built")
	assert.True(t, forge < tracker && tracker < built, "section order")
	assert.Less(t, strings.Index(page, "b.feature#L6"), strings.Index(page, "jira.feature#L5"))
}

func TestRender_EmptyLayer(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{"f/pipeline/a.feature": {Data: []byte("Feature: a\n  Scenario: s\n    Given x\n")}}
	m, err := Build(fsys, "f", fixturePlatforms(), nil)
	require.NoError(t, err)
	page := string(Render(m))
	assert.Contains(t, page, "## Work-item tracker layer scenarios\n\nNo scenarios.\n")
	assert.Contains(t, page, "### Work-item tracker layer\n\nWork-item tracking: issues, slash commands, labels and status notifications.\n\nNo scenarios.\n")
}

func TestEscapeText(t *testing.T) {
	t.Parallel()

	assert.Equal(t,
		"a \\| b &lt;c&gt; \\[d\\] \\*e\\* \\_f\\_ \\`g\\` &#123;&#123;h&#125;&#125; \\\\",
		escapeText("a | b <c> [d] *e* _f_ `g` {{h}} \\"))
}

func TestBuild_LayerOverrideAndSkipValues(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		// An explicit layer tag overrides the directory default. @skip:jira
		// skips one platform; @skip:per-repo skips every platform.
		"f/pipeline/a.feature": {Data: []byte("@layer:tracker @layer:tracker\nFeature: a\n  @skip:jira\n  Scenario: s\n    Given x\n  @skip:per-repo\n  Scenario: t\n    Given x\n")},
	}
	m, err := Build(fsys, "f", fixturePlatforms(), nil)
	require.NoError(t, err)
	require.Len(t, m.Scenarios, 2)
	assert.Equal(t, behaviourtest.LayerTracker, m.Scenarios[0].Layer)
	assert.Equal(t, []Status{StatusTested, StatusNoDriver, StatusKnownGap}, m.Scenarios[0].Statuses)
	assert.Equal(t, []Status{StatusKnownGap, StatusKnownGap, StatusKnownGap}, m.Scenarios[1].Statuses)
}

func TestBuild_FailsClosed(t *testing.T) {
	t.Parallel()

	feature := func(body string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(body)} }
	for _, tc := range []struct {
		name    string
		files   fstest.MapFS
		wantErr string
	}{
		{
			name:    "unknown feature directory",
			files:   fstest.MapFS{"f/billing/a.feature": feature("Feature: a\n  Scenario: s\n    Given x\n")},
			wantErr: `f/billing/a.feature: unknown feature directory "billing"`,
		},
		{
			name:    "feature outside an area directory",
			files:   fstest.MapFS{"f/a.feature": feature("Feature: a\n  Scenario: s\n    Given x\n")},
			wantErr: "f/a.feature: feature files must live in a capability area directory",
		},
		{
			name:    "mixed directory without a layer tag",
			files:   fstest.MapFS{"f/triggers/a.feature": feature("Feature: a\n  Scenario: s\n    Given x\n")},
			wantErr: "f/triggers/a.feature: its directory mixes layers, so the feature needs a feature-level @layer:forge or @layer:tracker tag",
		},
		{
			name:    "unknown layer",
			files:   fstest.MapFS{"f/triggers/a.feature": feature("@layer:ci\nFeature: a\n  Scenario: s\n    Given x\n")},
			wantErr: "unknown layer tag @layer:ci",
		},
		{
			name:    "conflicting layers",
			files:   fstest.MapFS{"f/triggers/a.feature": feature("@layer:forge @layer:tracker\nFeature: a\n  Scenario: s\n    Given x\n")},
			wantErr: "conflicting layer tags @layer:forge and @layer:tracker",
		},
		{
			name:    "scenario-level layer",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  @layer:tracker\n  Scenario: s\n    Given x\n")},
			wantErr: "f/pipeline/a.feature:3: @layer:tracker must be a feature-level tag",
		},
		{
			name:    "only names a platform outside the layer",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  @only:jira\n  Scenario: s\n    Given x\n")},
			wantErr: "f/pipeline/a.feature:3: @only:jira names no platform of this scenario's layer",
		},
		{
			name:    "capability name with markup",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  @requires:capability:x`<b>\n  Scenario: s\n    Given x\n")},
			wantErr: "f/pipeline/a.feature:3: malformed tag @requires:capability:x`<b>",
		},
		{
			name:    "rule-level layer",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  @layer:tracker\n  Rule: r\n    Scenario: s\n      Given x\n")},
			wantErr: "f/pipeline/a.feature:3: @layer:tracker must be a feature-level tag",
		},
		{
			name:    "skip names no platform",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  @skip:gitab\n  Scenario: s\n    Given x\n")},
			wantErr: "f/pipeline/a.feature:3: @skip:gitab names no platform and no install mode",
		},
		{
			name:    "tags on an Examples block",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  Scenario Outline: s <x>\n    Given <x>\n    @skip:gitlab\n    Examples:\n      | x |\n      | 1 |\n")},
			wantErr: "f/pipeline/a.feature:5: tags on an Examples block are not supported",
		},
		{
			name:    "capability tag without a name",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  Rule: r\n    @requires:capability:\n    Scenario: s\n      Given x\n")},
			wantErr: "malformed tag @requires:capability:",
		},
		{
			name:    "rule scenario with a layer tag",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("Feature: a\n  Rule: r\n    @layer:forge\n    Scenario: s\n      Given x\n")},
			wantErr: "must be a feature-level tag",
		},
		{
			name:    "unparseable feature",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("not gherkin\n")},
			wantErr: "parsing f/pipeline/a.feature",
		},
		{
			name:    "feature file without a Feature",
			files:   fstest.MapFS{"f/pipeline/a.feature": feature("# only a comment\n")},
			wantErr: "f/pipeline/a.feature: no Feature",
		},
		{
			name:    "no feature files",
			files:   fstest.MapFS{"f/pipeline/readme.md": feature("x")},
			wantErr: "no feature files under f",
		},
		{
			name:    "missing directory",
			files:   fstest.MapFS{},
			wantErr: "listing feature files under f",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Build(tc.files, "f", fixturePlatforms(), nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestBuild_RepositoryFeaturesHaveLayers(t *testing.T) {
	t.Parallel()

	// Every real feature resolves to a layer and every directory is known.
	repo := os.DirFS(filepath.Join("..", "..", ".."))
	caps, err := CICapabilities(repo)
	require.NoError(t, err)
	m, err := Build(repo, FeaturesDir, behaviourtest.Platforms(), caps)
	require.NoError(t, err)
	require.NotEmpty(t, m.ScenariosFor(behaviourtest.LayerForge))
	require.NotEmpty(t, m.ScenariosFor(behaviourtest.LayerTracker))
}

// TestPlatformCompatibilityDocUpToDate fails when the committed page
// differs from what the generator produces now.
func TestPlatformCompatibilityDocUpToDate(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..", "..")
	want, err := Generate(os.DirFS(root))
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(root, DocPath))
	require.NoError(t, err, "%s is missing; run `make generate-compat-matrix`", DocPath)
	if string(got) != string(want) {
		t.Fatalf("%s is out of date; run `make generate-compat-matrix` and commit the result", DocPath)
	}
}

func TestGenerate_Error(t *testing.T) {
	t.Parallel()

	_, err := Generate(fstest.MapFS{})
	require.Error(t, err)
}

func TestFeatureURL_EscapesSegments(t *testing.T) {
	t.Parallel()

	assert.Equal(t,
		"https://github.com/fullsend-ai/fullsend/blob/main/f/pipeline/a%20%28b%29%3C%3E.feature#L3",
		featureURL("f/pipeline/a (b)<>.feature", 3))
}
