package harness

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
)

const entityTestBase = "agent: agents/code.md\nrole: coder\n"

// loadEntityHarness writes layers as a base: chain (the first is the root)
// and loads the last one.
func loadEntityHarness(t *testing.T, layers ...string) (*Harness, error) {
	t.Helper()
	dir := t.TempDir()
	var path string
	for i, body := range layers {
		name := []string{"l0.yaml", "l1.yaml", "l2.yaml"}[i]
		if i > 0 {
			body = "base: " + []string{"l0.yaml", "l1.yaml", "l2.yaml"}[i-1] + "\n" + body
		}
		path = writeTestHarness(t, dir, name, body)
	}
	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	return h, err
}

func TestEntityKinds_AbsentAndEmptyStayDistinct(t *testing.T) {
	h, err := loadEntityHarness(t, entityTestBase)
	require.NoError(t, err)
	assert.Nil(t, h.EntityKinds, "a harness without entity_kinds stays event-only")
	kinds, err := h.EffectiveEntityKinds()
	require.NoError(t, err)
	assert.Nil(t, kinds, "defaults never activate an event-only harness")

	h, err = loadEntityHarness(t, entityTestBase+"entity_kinds: {}\n")
	require.NoError(t, err)
	require.NotNil(t, h.EntityKinds, "entity_kinds: {} is an explicit declaration")
	assert.Empty(t, h.EntityKinds)
	kinds, err = h.EffectiveEntityKinds()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"source": "work_item", "target": "work_item"}, kinds)
}

func TestEntityKinds_Slots(t *testing.T) {
	h, err := loadEntityHarness(t, entityTestBase+`entity_kinds:
  source: work_item
  target: change_proposal
  related_work: work_item
`)
	require.NoError(t, err)
	kinds, err := h.EffectiveEntityKinds()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"source": "work_item", "target": "change_proposal", "related_work": "work_item"}, kinds)

	h, err = loadEntityHarness(t, entityTestBase+"entity_kinds:\n  source: change_proposal\n")
	require.NoError(t, err)
	kinds, err = h.EffectiveEntityKinds()
	require.NoError(t, err)
	assert.Equal(t, "change_proposal", kinds["target"], "a missing target is the effective source kind")
}

func TestEntityKinds_Invalid(t *testing.T) {
	for name, tc := range map[string]struct{ body, wantErr string }{
		"extra slot without a kind": {"entity_kinds:\n  related_work:\n", `entity_kinds.related_work: kind ""`},
		"unknown kind":              {"entity_kinds:\n  source: epic\n", `entity_kinds.source: kind "epic"`},
		"invalid slot name":         {"entity_kinds:\n  Source: work_item\n", `invalid slot name "Source"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadEntityHarness(t, entityTestBase+tc.body)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestEntityKinds_Layering(t *testing.T) {
	// An explicit inherited target stays explicit when the child changes
	// the source kind.
	h, err := loadEntityHarness(t,
		entityTestBase+"entity_kinds:\n  source: work_item\n  target: work_item\n",
		"entity_kinds:\n  source: change_proposal\n")
	require.NoError(t, err)
	kinds, err := h.EffectiveEntityKinds()
	require.NoError(t, err)
	assert.Equal(t, "change_proposal", kinds["source"])
	assert.Equal(t, "work_item", kinds["target"], "the inherited explicit target survives")

	// A defaulted target follows the final source kind.
	h, err = loadEntityHarness(t,
		entityTestBase+"entity_kinds:\n  source: work_item\n",
		"entity_kinds:\n  source: change_proposal\n")
	require.NoError(t, err)
	kinds, err = h.EffectiveEntityKinds()
	require.NoError(t, err)
	assert.Equal(t, "change_proposal", kinds["target"], "the defaulted target follows the child's source")

	// A base declaration, even an empty one, is inherited by a silent child.
	h, err = loadEntityHarness(t, entityTestBase+"entity_kinds: {}\n", "model: opus\n")
	require.NoError(t, err)
	assert.NotNil(t, h.EntityKinds)

	// A child declaration activates entity mode over an event-only base.
	h, err = loadEntityHarness(t, entityTestBase, "entity_kinds: {}\n")
	require.NoError(t, err)
	assert.NotNil(t, h.EntityKinds)

	// Neither layer declares: the composed harness stays event-only.
	h, err = loadEntityHarness(t, entityTestBase, "model: opus\n")
	require.NoError(t, err)
	assert.Nil(t, h.EntityKinds)
	assert.Nil(t, h.EntityFilters)

	// Slots compose by name across three layers.
	h, err = loadEntityHarness(t,
		entityTestBase+"entity_kinds:\n  related_work: work_item\n",
		"entity_kinds:\n  target: change_proposal\n",
		"entity_kinds:\n  related_work: change_proposal\n")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"target": "change_proposal", "related_work": "change_proposal"}, h.EntityKinds)
}

func TestEntityFilters_Valid(t *testing.T) {
	h, err := loadEntityHarness(t, entityTestBase+`entity_kinds:
  source: work_item
  target: change_proposal
  related_work: work_item
entity_filters:
  source:
    github: 'is:open label:"needs-code" no:assignee'
    gitlab: open
    jira: 'statusCategory != Done'
  target:
    github: 'is:open draft:false base:main'
  related_work:
    jira: ''
`)
	require.NoError(t, err)
	q, ok := h.EntityFilter("source", "gitlab")
	assert.True(t, ok)
	assert.Equal(t, "open", q)
	q, ok = h.EntityFilter("related_work", "jira")
	assert.True(t, ok, "an explicit empty query is set")
	assert.Empty(t, q)
	_, ok = h.EntityFilter("target", "jira")
	assert.False(t, ok, "an omitted provider entry adds no restriction")
	_, ok = h.EntityFilter("missing", "github")
	assert.False(t, ok)
}

func TestEntityFilters_Invalid(t *testing.T) {
	kinds := "entity_kinds:\n  source: work_item\n  target: change_proposal\n"
	for name, tc := range map[string]struct {
		body        string
		wantErr     string
		unsupported bool
	}{
		"unknown slot":                 {kinds + "entity_filters:\n  related_work:\n    github: 'is:open'\n", "entity_filters.related_work: unknown slot", false},
		"unknown provider":             {kinds + "entity_filters:\n  source:\n    bitbucket: 'is:open'\n", `unknown provider "bitbucket"`, false},
		"unsupported provider kind":    {kinds + "entity_filters:\n  target:\n    jira: ''\n", "provider jira does not support the change_proposal kind", true},
		"invalid github query":         {kinds + "entity_filters:\n  source:\n    github: 'needs code'\n", "entity_filters.source.github", false},
		"query kind disagrees":         {kinds + "entity_filters:\n  source:\n    github: 'is:pr'\n", "not the work_item slot kind", false},
		"invalid gitlab query":         {kinds + "entity_filters:\n  source:\n    gitlab: opened\n", "entity_filters.source.gitlab", false},
		"filters without entity_kinds": {"entity_filters:\n  source:\n    github: 'is:open'\n", "entity_filters.source: unknown slot", false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadEntityHarness(t, entityTestBase+tc.body)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Equal(t, tc.unsupported, errors.Is(err, config.ErrEntityUnsupported))
		})
	}
}

func TestEntityFilters_Layering(t *testing.T) {
	h, err := loadEntityHarness(t,
		entityTestBase+`entity_kinds: {}
entity_filters:
  source:
    github: 'is:open label:bug'
    jira: 'statusCategory != Done'
`,
		`entity_filters:
  source:
    github: ''
    gitlab: open
`)
	require.NoError(t, err)
	q, ok := h.EntityFilter("source", "github")
	assert.True(t, ok)
	assert.Empty(t, q, "an explicit empty query clears the inherited restriction")
	q, _ = h.EntityFilter("source", "jira")
	assert.Equal(t, "statusCategory != Done", q, "an omitted provider inherits")
	q, _ = h.EntityFilter("source", "gitlab")
	assert.Equal(t, "open", q)
	_, ok = h.EntityFilter("target", "github")
	assert.False(t, ok, "target filters do not default to source filters")
	kinds, err := h.EffectiveEntityKinds()
	require.NoError(t, err)
	assert.Equal(t, kinds["source"], kinds["target"], "even though the target kind defaults to the source kind")

	// A child may filter a slot only its base declares.
	h, err = loadEntityHarness(t,
		entityTestBase+"entity_kinds:\n  related_work: work_item\n",
		"entity_filters:\n  related_work:\n    jira: 'project = PROJ'\n")
	require.NoError(t, err)
	q, _ = h.EntityFilter("related_work", "jira")
	assert.Equal(t, "project = PROJ", q)
}

func TestMergeEntityMaps_DoNotMutateBase(t *testing.T) {
	baseKinds := map[string]string{"source": "work_item"}
	got := mergeEntityKinds(baseKinds, map[string]string{"source": "change_proposal"})
	assert.Equal(t, "change_proposal", got["source"])
	assert.Equal(t, "work_item", baseKinds["source"])

	baseFilters := map[string]map[string]string{"source": {"github": "is:open"}}
	gotFilters := mergeEntityFilters(baseFilters, map[string]map[string]string{"source": {"github": ""}, "target": nil})
	assert.Equal(t, "", gotFilters["source"]["github"])
	assert.NotNil(t, gotFilters["target"])
	assert.Equal(t, "is:open", baseFilters["source"]["github"])

	assert.Nil(t, mergeEntityKinds(nil, nil))
	assert.Nil(t, mergeEntityFilters(nil, nil))
}

func TestEntityFields_AgentBlock(t *testing.T) {
	dir := t.TempDir()
	path := writeTestHarness(t, dir, "code.yaml", entityTestBase+`entity_kinds:
  source: work_item
  target: change_proposal
entity_filters:
  source:
    github: 'is:open'
`)
	h, err := loadWithBlocks(t, path, ComposeOpts{Agent: "code"}, `
entity_kinds:
  related_work: work_item
entity_filters:
  source:
    github: 'is:open label:ready'
  related_work:
    jira: ''
`)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"source": "work_item", "target": "change_proposal", "related_work": "work_item"}, h.EntityKinds)
	q, _ := h.EntityFilter("source", "github")
	assert.Equal(t, "is:open label:ready", q)

	// A block's own invalid kind fails when the block is decoded.
	_, err = loadWithBlocks(t, path, ComposeOpts{Agent: "code"}, "entity_kinds:\n  source: epic\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `entity_kinds.source: kind "epic"`)
	require.Error(t, checkAgentBlock(agentBlock(t, "entity_kinds:\n  source: epic\n")))
	require.NoError(t, checkAgentBlock(agentBlock(t, "entity_filters:\n  related_work:\n    jira: ''\n")),
		"a block's filters may name slots a lower layer declares")

	// A block filter for a slot no layer declares fails on the composed harness.
	_, err = loadWithBlocks(t, path, ComposeOpts{Agent: "code"}, "entity_filters:\n  related_work:\n    jira: ''\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "entity_filters.related_work: unknown slot")
}

const entityBindingsConfig = `
connections:
  jira1:
    kind: jira
    base_url: https://example.atlassian.net
entity_sources:
  jira_work:
    connection: jira1
    projects: [PROJ1]
    query: 'statusCategory != Done'
agents:
  - name: code
    entities:
      source: [jira_work]
      target: [native]
      related_work: [jira_work]
  - name: triage
    entities:
      source: [jira_work]
      related_work: [jira_work]
  - name: review
    entities:
      source: [jira_work]
      target: [native]
`

func entityBindingsEC(t *testing.T) *config.EntityConfig {
	t.Helper()
	r, err := config.ParsePerRepoConfig([]byte(entityBindingsConfig))
	require.NoError(t, err)
	ec, err := config.ResolveEntityConfig(r, &config.ConfigOrigin{Provider: "github", Host: "github.com", Repository: "example/project"})
	require.NoError(t, err)
	return ec
}

func TestResolveEntityBindings(t *testing.T) {
	ec := entityBindingsEC(t)

	h, err := loadEntityHarness(t, entityTestBase)
	require.NoError(t, err)
	got, err := h.ResolveEntityBindings(ec, "code")
	require.NoError(t, err)
	assert.Nil(t, got, "an event-only harness has no entity bindings")

	h, err = loadEntityHarness(t, entityTestBase+`entity_kinds:
  source: work_item
  target: change_proposal
  related_work: work_item
entity_filters:
  source:
    jira: 'labels = ready'
`)
	require.NoError(t, err)
	got, err = h.ResolveEntityBindings(ec, "code")
	require.NoError(t, err)
	assert.Equal(t, "jira_work", got["source"].Sources[0].Name)
	assert.Equal(t, "github", got["target"].Sources[0].Name)
	assert.Equal(t, "change_proposal", got["target"].Kind)
	assert.Equal(t, "jira_work", got["related_work"].Sources[0].Name)

	// triage's target copies its Jira source list, which cannot serve a
	// change-proposal target.
	_, err = h.ResolveEntityBindings(ec, "triage")
	require.Error(t, err)
	assert.True(t, errors.Is(err, config.ErrEntityUnsupported))
	assert.Contains(t, err.Error(), "does not support the change_proposal kind")

	// An additional slot needs an explicit binding.
	_, err = h.ResolveEntityBindings(ec, "review")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "entities.related_work: an additional slot needs an explicit, nonempty binding list")

	// Filters are checked against the effective kinds before bindings.
	h.EntityFilters = map[string]map[string]string{"target": {"jira": ""}}
	_, err = h.ResolveEntityBindings(ec, "code")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "entity_filters.target.jira")

	// An invalid declaration is reported, not treated as event-only.
	h.EntityKinds = map[string]string{"source": "epic"}
	_, err = h.ResolveEntityBindings(ec, "code")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "entity_kinds.source")
}
