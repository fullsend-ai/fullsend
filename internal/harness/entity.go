package harness

import (
	"maps"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// Harness entity_kinds and entity_filters (entity-source configuration v1,
// docs/normative/entity-source-configuration/v1). Composition keeps the
// declared values only; the defaults of entity_kinds apply after every layer
// is composed, so an explicit inherited target kind stays explicit when a
// child changes the source kind while a defaulted target follows it.

// mergeEntityKinds composes child over base by slot name: a slot the child
// declares replaces the base's kind for that slot, and omitted slots
// inherit. A declaration in either layer, including an empty map, makes the
// result a declaration; nil in both stays nil, so an event-only harness is
// not activated by composition.
func mergeEntityKinds(base, child map[string]string) map[string]string {
	if base == nil {
		return child
	}
	merged := make(map[string]string, len(base)+len(child))
	maps.Copy(merged, base)
	maps.Copy(merged, child)
	return merged
}

// mergeEntityFilters composes child over base by slot and provider: a query
// the child sets, including an empty one, replaces the base's query for that
// slot and provider, and omitted entries inherit. Nothing is copied between
// slots, so a target filter never defaults from a source filter.
func mergeEntityFilters(base, child map[string]map[string]string) map[string]map[string]string {
	if base == nil {
		return child
	}
	merged := make(map[string]map[string]string, len(base)+len(child))
	for slot, providers := range base {
		m := make(map[string]string, len(providers))
		maps.Copy(m, providers)
		merged[slot] = m
	}
	for slot, providers := range child {
		m := merged[slot]
		if m == nil {
			m = make(map[string]string, len(providers))
			merged[slot] = m
		}
		maps.Copy(m, providers)
	}
	return merged
}

// validateEntityFields checks entity_kinds slot names and kinds in any
// layer. With whole it also checks entity_filters against the effective slot
// kinds: unknown slots and providers, provider/kind pairs no adapter
// supports, and invalid queries fail. A single layer cannot be held to the
// slot check, since its filters may name slots a lower layer declares.
func (h *Harness) validateEntityFields(whole bool) error {
	kinds, err := config.ResolveEntityKinds(h.EntityKinds)
	if err != nil {
		return err
	}
	if !whole {
		return nil
	}
	return config.ValidateEntityFilters(h.EntityFilters, kinds)
}

// EffectiveEntityKinds returns the harness's effective entity slot kinds: the
// composed entity_kinds declaration with the v1 defaults applied (a missing
// source is work_item, a missing target is the effective source kind). It
// returns nil for a harness that declares no entity_kinds, which stays on the
// event-only path.
func (h *Harness) EffectiveEntityKinds() (map[string]string, error) {
	return config.ResolveEntityKinds(h.EntityKinds)
}

// EntityFilter returns the composed entity_filters query for slot and
// provider (github, gitlab, or jira) and whether one is set. An unset entry
// adds no restriction; a set empty query is an explicit "no restriction"
// that cleared an inherited one.
func (h *Harness) EntityFilter(slot, provider string) (string, bool) {
	query, ok := h.EntityFilters[slot][provider]
	return query, ok
}

// ResolveEntityBindings resolves agent's entity bindings in ec, the canonical
// entity-source configuration, against the harness's effective slot kinds,
// after checking the harness's filters against those kinds. Every bound
// source must support its slot's kind; an incompatible or unsupported
// combination fails with a diagnostic. It returns nil for a harness without
// entity_kinds: an event-only harness has no entity bindings.
func (h *Harness) ResolveEntityBindings(ec *config.EntityConfig, agent string) (map[string]config.ResolvedSlot, error) {
	kinds, err := h.EffectiveEntityKinds()
	if err != nil || kinds == nil {
		return nil, err
	}
	if err := config.ValidateEntityFilters(h.EntityFilters, kinds); err != nil {
		return nil, err
	}
	return ec.AgentBindings(agent, kinds)
}
