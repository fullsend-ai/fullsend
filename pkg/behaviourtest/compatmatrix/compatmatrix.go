// Package compatmatrix builds the platform compatibility matrix from the
// behaviour test feature files and the driver metadata in
// behaviourtest.Platforms. The matrix is static analysis: it reads tags
// and driver states, not CI pass or fail results.
//
// Each scenario belongs to one layer. The feature directory sets the
// default layer (see areaLayers); a feature-level @layer:forge or
// @layer:tracker tag sets it explicitly and is required in directories
// without a default. For each platform of the scenario's layer the
// status is, in order:
//
//   - not applicable: an @only:<other platform> tag
//   - known gap: an @skip:<platform> tag, or @skip:per-repo on every
//     platform
//   - no driver: the platform's driver is a stub, absent or not wired
//     into the suite, or a mock
//     and the scenario has no @only:<platform> tag
//   - not run in CI: no CI job runs the platform, or the scenario needs
//     a capability no CI job declares
//   - tested in CI: otherwise
//
// @requires:capability:<name> and @playback tags are also listed as
// gates next to the status.
package compatmatrix

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	gherkin "github.com/cucumber/gherkin/go/v42"
	messages "github.com/cucumber/messages/go/v34"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest"
)

// Status is the compatibility status of one scenario on one platform.
type Status string

const (
	// StatusTested means a CI job runs the platform's real or mock
	// driver and no tag skips the scenario.
	StatusTested Status = "tested"
	// StatusNotRunInCI means the driver is real but no CI job runs the
	// platform.
	StatusNotRunInCI Status = "not-run-in-ci"
	// StatusKnownGap means an @skip:<platform> tag skips the scenario.
	StatusKnownGap Status = "known-gap"
	// StatusNoDriver means the platform's driver is a stub or absent.
	StatusNoDriver Status = "no-driver"
	// StatusNotApplicable means an @only:<other platform> tag limits the
	// scenario to other platforms.
	StatusNotApplicable Status = "not-applicable"
)

// Statuses lists every status in display order.
var Statuses = []Status{StatusTested, StatusNotRunInCI, StatusKnownGap, StatusNoDriver, StatusNotApplicable}

// Layers lists the layers in display order.
var Layers = []behaviourtest.Layer{behaviourtest.LayerForge, behaviourtest.LayerTracker}

// areaLayers maps each known feature directory (capability area) to its
// default layer. An empty layer means the directory mixes layers, so
// every feature in it needs an @layer tag. A feature in a directory not
// listed here is an error.
var areaLayers = map[string]behaviourtest.Layer{
	"authorization":  behaviourtest.LayerForge,
	"forks":          behaviourtest.LayerForge,
	"harness":        behaviourtest.LayerForge,
	"jira":           behaviourtest.LayerTracker,
	"mint":           behaviourtest.LayerForge,
	"pipeline":       behaviourtest.LayerForge,
	"runner-secrets": behaviourtest.LayerForge,
	"runtimes":       behaviourtest.LayerForge,
	"triggers":       "",
}

const (
	layerTagPrefix      = "layer:"
	onlyTagPrefix       = "only:"
	skipTagPrefix       = "skip:"
	capabilityTagPrefix = "requires:capability:"
	playbackTag         = "playback"
	// perRepoSkip is the install-mode skip value. v1 supports only the
	// per-repo install mode, so the scenario runs on no platform.
	perRepoSkip = "per-repo"
)

// capabilityName is the grammar of a runner capability name. It keeps
// names safe to print inside a Markdown code span on the page.
var capabilityName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Scenario is one row of the matrix.
type Scenario struct {
	// Name is the scenario name.
	Name string
	// Path is the feature file path within the scanned file system.
	Path string
	// Line is the line of the Scenario keyword.
	Line int64
	// Area is the capability area: the top-level feature directory.
	Area string
	// Layer is the scenario's layer.
	Layer behaviourtest.Layer
	// Gates lists the gate tags (with the leading @), in tag order.
	Gates []string
	// Statuses holds one status per platform of the layer, in the order
	// Matrix.PlatformsFor returns them.
	Statuses []Status
}

// Matrix is the generated compatibility matrix.
type Matrix struct {
	// Platforms is the platform metadata the matrix was built from.
	Platforms []behaviourtest.Platform
	// Scenarios is sorted by layer, area, feature path and line.
	Scenarios []Scenario
	// CICapabilities lists, sorted, the capabilities some CI job declares
	// in BEHAVIOUR_CAPABILITIES.
	CICapabilities []string
}

// PlatformsFor returns the platforms of one layer, in metadata order.
func (m *Matrix) PlatformsFor(layer behaviourtest.Layer) []behaviourtest.Platform {
	var out []behaviourtest.Platform
	for _, p := range m.Platforms {
		if p.Layer == layer {
			out = append(out, p)
		}
	}
	return out
}

// ScenariosFor returns the scenarios of one layer, in matrix order.
func (m *Matrix) ScenariosFor(layer behaviourtest.Layer) []Scenario {
	var out []Scenario
	for _, s := range m.Scenarios {
		if s.Layer == layer {
			out = append(out, s)
		}
	}
	return out
}

// Build parses every *.feature file under dir in fsys and returns the
// matrix for platforms. It fails on a feature outside a known area
// directory, a feature without a layer, and a malformed layer, only or
// gate tag.
func Build(fsys fs.FS, dir string, platforms []behaviourtest.Platform, ciCapabilities []string) (*Matrix, error) {
	var files []string
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".feature") {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing feature files under %s: %w", dir, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no feature files under %s", dir)
	}

	caps := map[string]bool{}
	for _, c := range ciCapabilities {
		caps[c] = true
	}
	m := &Matrix{Platforms: platforms, CICapabilities: slices.Sorted(maps.Keys(caps))}
	for _, file := range files {
		scenarios, err := parseFeature(fsys, dir, file, platforms, caps)
		if err != nil {
			return nil, err
		}
		m.Scenarios = append(m.Scenarios, scenarios...)
	}

	layerOrder := map[behaviourtest.Layer]int{}
	for i, l := range Layers {
		layerOrder[l] = i
	}
	sort.SliceStable(m.Scenarios, func(i, j int) bool {
		a, b := m.Scenarios[i], m.Scenarios[j]
		if a.Layer != b.Layer {
			return layerOrder[a.Layer] < layerOrder[b.Layer]
		}
		if a.Area != b.Area {
			return a.Area < b.Area
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Line < b.Line
	})
	return m, nil
}

func parseFeature(fsys fs.FS, dir, file string, platforms []behaviourtest.Platform, ciCapabilities map[string]bool) ([]Scenario, error) {
	rel := strings.TrimPrefix(file, strings.TrimSuffix(dir, "/")+"/")
	area, _, nested := strings.Cut(rel, "/")
	if !nested {
		return nil, fmt.Errorf("%s: feature files must live in a capability area directory under %s", file, dir)
	}
	defaultLayer, known := areaLayers[area]
	if !known {
		return nil, fmt.Errorf("%s: unknown feature directory %q; add it to areaLayers in pkg/behaviourtest/compatmatrix", file, area)
	}

	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", file, err)
	}
	doc, err := gherkin.ParseGherkinDocument(bytes.NewReader(data), (&messages.Incrementing{}).NewId)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", file, err)
	}
	if doc.Feature == nil {
		return nil, fmt.Errorf("%s: no Feature", file)
	}

	featureTags := tagNames(doc.Feature.Tags)
	layer, err := featureLayer(file, featureTags, defaultLayer)
	if err != nil {
		return nil, err
	}
	layerPlatforms := platformsFor(platforms, layer)
	skipValues := map[string]bool{perRepoSkip: true}
	for _, p := range platforms {
		skipValues[p.ID] = true
	}

	var out []Scenario
	add := func(sc *messages.Scenario, inherited []string) error {
		own := tagNames(sc.Tags)
		for _, ex := range sc.Examples {
			if len(ex.Tags) > 0 {
				return fmt.Errorf("%s:%d: tags on an Examples block are not supported; tag the scenario or split it", file, ex.Location.Line)
			}
		}
		for _, tag := range own {
			if strings.HasPrefix(tag, layerTagPrefix) {
				return fmt.Errorf("%s:%d: @%s must be a feature-level tag", file, sc.Location.Line, tag)
			}
		}
		tags := append(append([]string{}, inherited...), own...)
		row, err := scenarioRow(file, sc, tags, layerPlatforms, skipValues, ciCapabilities)
		if err != nil {
			return err
		}
		row.Path = file
		row.Area = area
		row.Layer = layer
		out = append(out, row)
		return nil
	}
	for _, child := range doc.Feature.Children {
		switch {
		case child.Scenario != nil:
			if err := add(child.Scenario, featureTags); err != nil {
				return nil, err
			}
		case child.Rule != nil:
			for _, tag := range tagNames(child.Rule.Tags) {
				if strings.HasPrefix(tag, layerTagPrefix) {
					return nil, fmt.Errorf("%s:%d: @%s must be a feature-level tag", file, child.Rule.Location.Line, tag)
				}
			}
			ruleTags := append(append([]string{}, featureTags...), tagNames(child.Rule.Tags)...)
			for _, rc := range child.Rule.Children {
				if rc.Scenario == nil {
					continue
				}
				if err := add(rc.Scenario, ruleTags); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// featureLayer returns the layer the feature's @layer tag names, or the
// area default when it has none.
func featureLayer(file string, tags []string, defaultLayer behaviourtest.Layer) (behaviourtest.Layer, error) {
	var layer behaviourtest.Layer
	for _, tag := range tags {
		value, ok := strings.CutPrefix(tag, layerTagPrefix)
		if !ok {
			continue
		}
		l := behaviourtest.Layer(value)
		if l != behaviourtest.LayerForge && l != behaviourtest.LayerTracker {
			return "", fmt.Errorf("%s: unknown layer tag @%s; use @layer:%s or @layer:%s", file, tag, behaviourtest.LayerForge, behaviourtest.LayerTracker)
		}
		if layer != "" && layer != l {
			return "", fmt.Errorf("%s: conflicting layer tags @layer:%s and @layer:%s", file, layer, l)
		}
		layer = l
	}
	if layer != "" {
		return layer, nil
	}
	if defaultLayer == "" {
		return "", fmt.Errorf("%s: its directory mixes layers, so the feature needs a feature-level @layer:%s or @layer:%s tag", file, behaviourtest.LayerForge, behaviourtest.LayerTracker)
	}
	return defaultLayer, nil
}

func scenarioRow(file string, sc *messages.Scenario, tags []string, platforms []behaviourtest.Platform, skipValues, ciCapabilities map[string]bool) (Scenario, error) {
	row := Scenario{Name: sc.Name, Line: sc.Location.Line}
	only := map[string]bool{}
	skip := map[string]bool{}
	gatedOutOfCI := false
	for _, tag := range tags {
		switch {
		case strings.HasPrefix(tag, onlyTagPrefix):
			id := strings.TrimPrefix(tag, onlyTagPrefix)
			if !hasPlatform(platforms, id) {
				return Scenario{}, fmt.Errorf("%s:%d: @%s names no platform of this scenario's layer", file, sc.Location.Line, tag)
			}
			only[id] = true
		case strings.HasPrefix(tag, skipTagPrefix):
			value := strings.TrimPrefix(tag, skipTagPrefix)
			if !skipValues[value] {
				return Scenario{}, fmt.Errorf("%s:%d: @%s names no platform and no install mode", file, sc.Location.Line, tag)
			}
			skip[value] = true
		case strings.HasPrefix(tag, capabilityTagPrefix):
			capability := strings.TrimPrefix(tag, capabilityTagPrefix)
			if !capabilityName.MatchString(capability) {
				return Scenario{}, fmt.Errorf("%s:%d: malformed tag @%s: requires:capability: needs a name of letters, digits, dots, dashes or underscores", file, sc.Location.Line, tag)
			}
			if !ciCapabilities[capability] {
				gatedOutOfCI = true
			}
			row.Gates = appendUnique(row.Gates, "@"+tag)
		case tag == playbackTag:
			row.Gates = appendUnique(row.Gates, "@"+tag)
		}
	}
	for _, p := range platforms {
		row.Statuses = append(row.Statuses, status(p, only, skip, gatedOutOfCI))
	}
	return row, nil
}

func status(p behaviourtest.Platform, only, skip map[string]bool, gatedOutOfCI bool) Status {
	switch {
	case len(only) > 0 && !only[p.ID]:
		return StatusNotApplicable
	case skip[p.ID] || skip[perRepoSkip]:
		return StatusKnownGap
	case p.State == behaviourtest.DriverMock && !only[p.ID]:
		return StatusNoDriver
	case p.State != behaviourtest.DriverReal && p.State != behaviourtest.DriverMock:
		return StatusNoDriver
	case p.CIJob == "" || gatedOutOfCI:
		return StatusNotRunInCI
	default:
		return StatusTested
	}
}

func platformsFor(platforms []behaviourtest.Platform, layer behaviourtest.Layer) []behaviourtest.Platform {
	m := Matrix{Platforms: platforms}
	return m.PlatformsFor(layer)
}

func hasPlatform(platforms []behaviourtest.Platform, id string) bool {
	for _, p := range platforms {
		if p.ID == id {
			return true
		}
	}
	return false
}

// tagNames returns tag names without the leading @.
func tagNames(tags []*messages.Tag) []string {
	names := make([]string, 0, len(tags))
	for _, t := range tags {
		names = append(names, strings.TrimPrefix(t.Name, "@"))
	}
	return names
}

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}
