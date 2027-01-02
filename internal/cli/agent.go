package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/ui"
	"github.com/fullsend-ai/fullsend/internal/urlutil"
)

var commitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// looksLikeHexSHAPattern matches an abbreviated or uppercase commit SHA,
// which agent update treats as a ref name rather than a SHA.
var looksLikeHexSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

func loadAgentConfig(configPath string) (config.ConfigWriter, error) {
	return config.LoadConfigWriter(filepath.Dir(configPath), config.LoadOpts{MissingOK: false})
}

// writeAgentConfig writes cfg to configPath as a minimal edit of the
// existing file, so comments, key order, indentation and quoting outside
// the changed agents: and allowed_remote_resources: entries survive.
func writeAgentConfig(configPath string, cfg config.ConfigWriter) error {
	orig, err := os.ReadFile(configPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading config: %w", err)
	}
	data, err := config.MarshalPreservingLayout(orig, cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(configPath, data, 0o644); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	return nil
}

// validateAgentConfig validates a config the agent-editing commands are
// about to write, resolving the allowlist the way the commands that run
// agents do: perRepoConfig.Validate ensures fullsend's default prefixes
// on top of a non-empty layered result, so an agent covered only by a
// default prefix passes here too, and an explicit [] as the resolved
// value stays deny-all.
func validateAgentConfig(cfg config.ConfigWriter) error {
	return cfg.Validate()
}

func newAgentCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Manage agent registrations in config",
		Long:  "Commands for generating, adding, listing, updating, and removing agents in fullsend config.",
	}
	cmd.AddCommand(newAgentNewCmd())
	cmd.AddCommand(newAgentAddCmd())
	cmd.AddCommand(newAgentListCmd())
	cmd.AddCommand(newAgentUpdateCmd())
	cmd.AddCommand(newAgentRemoveCmd())
	cmd.AddCommand(newAgentSetCmd())
	return cmd
}

func newAgentAddCmd() *cobra.Command {
	var fullsendDir string
	var name string

	cmd := &cobra.Command{
		Use:   "add <url-or-path>",
		Short: "Register an agent in config",
		Long: `Add an agent to the config by URL or local path.

URL sources are automatically pinned to a specific commit SHA and annotated
with an integrity hash. The URL prefix is added to allowed_remote_resources
only when the effective allowlist does not already cover it. The effective
allowlist is the layered list plus fullsend's default prefixes. The prefix
is appended to the config's own list only: entries the parent chain
resolves (fullsend's defaults, GITHUB_SERVER_URL-derived prefixes,
config.base.yaml entries) are never written into config.yaml.

Examples:
  fullsend agent add https://github.com/my-org/agents/blob/main/harness/lint.yaml
  fullsend agent add harness/custom-review.yaml --name my-review`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := ui.New(os.Stdout)
			var forgeClient forge.Client
			if urlutil.IsURL(args[0]) {
				fc, err := defaultForgeClient()
				if err != nil {
					return err
				}
				forgeClient = fc
			}
			return runAgentAdd(cmd.Context(), args[0], name, fullsendDir, forgeClient, printer)
		},
	}
	addFullsendDirFlag(cmd, &fullsendDir)
	cmd.Flags().StringVar(&name, "name", "", "explicit agent name (default: derived from filename)")
	return cmd
}

func newAgentListCmd() *cobra.Command {
	var fullsendDir string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List registered agents",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput {
				// Stdout holds only the JSON document; warnings go to stderr.
				return runAgentListJSON(fullsendDir, cmd.OutOrStdout(), ui.New(cmd.ErrOrStderr()))
			}
			printer := ui.New(os.Stdout)
			return runAgentList(fullsendDir, printer)
		},
	}
	addFullsendDirFlag(cmd, &fullsendDir)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "emit JSON output instead of table")
	return cmd
}

func newAgentUpdateCmd() *cobra.Command {
	var fullsendDir string
	var all bool

	cmd := &cobra.Command{
		Use:   "update <name> [sha-or-ref] | --all [sha-or-ref]",
		Short: "Update a URL agent or local harness base to a new commit SHA",
		Long: `Re-pin a URL-based agent, or a local-path agent's base: URL, to a
new commit SHA and recompute the integrity hash.

The optional argument is a 40-character commit SHA, a branch or a tag. A
branch or tag is resolved to its commit (branches first, then tags, as in
agent add) and recorded in the entry's ref: (a branch by name, a tag as
tag:<name>), so a later update without an argument re-resolves it. A ref
that exists as neither a branch nor a tag is an error; there is no
fallback to the default branch. A SHA keeps the stored ref unchanged.

Without an argument, the ref stored at adoption time is re-resolved; if
no ref was stored, the default branch HEAD is used.

With --all, every agent that has something to pin is updated: URL agents
and local harnesses with a base: URL. Agents with nothing to pin are
skipped. A failed agent is left unchanged and the others are still
updated. The command ends with one line per agent and exits non-zero
only when an update failed.

URL agents are updated in config.yaml. Local-path agents with a base:
URL are updated in the local harness YAML; config.yaml changes only to
record a new ref. Local-path agents without a base: URL have nothing to
pin.

Examples:
  fullsend agent update triage
  fullsend agent update triage v0.59.0
  fullsend agent update --all v0.59.0`,
		Args: func(cmd *cobra.Command, args []string) error {
			if all {
				if len(args) > 1 {
					return fmt.Errorf("--all takes at most one argument (the SHA or ref), got %d", len(args))
				}
				return nil
			}
			return cobra.RangeArgs(1, 2)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var name, requested string
			if all {
				if len(args) > 0 {
					requested = args[0]
				}
			} else {
				name = args[0]
				if len(args) > 1 {
					requested = args[1]
				}
			}
			printer := ui.New(os.Stdout)
			var forgeClient forge.Client
			if !commitSHAPattern.MatchString(requested) {
				if all {
					// Resolve the token only when an agent has a GitHub
					// source to resolve, so a config with nothing to pin
					// needs no credentials.
					forgeClient = &lazyForgeClient{}
				} else {
					fc, err := defaultForgeClient()
					if err != nil {
						return err
					}
					forgeClient = fc
				}
			}
			if all {
				return runAgentUpdateAll(cmd.Context(), requested, fullsendDir, forgeClient, printer)
			}
			return runAgentUpdate(cmd.Context(), name, requested, fullsendDir, forgeClient, printer)
		},
	}
	addFullsendDirFlag(cmd, &fullsendDir)
	cmd.Flags().BoolVar(&all, "all", false, "update every agent that has something to pin")
	return cmd
}

func newAgentRemoveCmd() *cobra.Command {
	var fullsendDir string

	cmd := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove an agent from config",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := ui.New(os.Stdout)
			return runAgentRemove(fullsendDir, args[0], printer)
		},
	}
	addFullsendDirFlag(cmd, &fullsendDir)
	return cmd
}

func newAgentSetCmd() *cobra.Command {
	var fullsendDir, runtimeName, model, effort string
	var subagentFlags []string

	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Set an agent's runtime, model, effort or subagent models in config (per-repo)",
		Long: `Sets runtime, model, effort and/or subagent models for one agent in
.fullsend/config.yaml. The agent is a built-in one (triage, code, review,
fix, retro, prioritize) or a custom agents: entry by name. For a built-in
agent without an entry a name-only entry is added. Only the flags given
change; pass an empty value (--model "") to clear a setting. Per-repo
configs only.

The --subagent flag maps a persona name to a model (repeatable):

  fullsend agent set review --subagent correctness=opus --subagent default=haiku
  fullsend agent set review --subagent style-conventions=  # clears (tombstones)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := ui.New(os.Stdout)
			return runAgentSet(fullsendDir, args[0], agentSetFlags{
				runtime: runtimeName, model: model, effort: effort,
				runtimeSet:   cmd.Flags().Changed("runtime"),
				modelSet:     cmd.Flags().Changed("model"),
				effortSet:    cmd.Flags().Changed("effort"),
				subagentSet:  cmd.Flags().Changed("subagent"),
				subagentArgs: subagentFlags,
			}, printer)
		},
	}
	addFullsendDirFlag(cmd, &fullsendDir)
	cmd.Flags().StringVar(&runtimeName, "runtime", "", "agent runtime for this agent (claude, pi, codex or opencode); \"\" clears it")
	cmd.Flags().StringVar(&model, "model", "", "model for this agent (alias, model id, or provider/id on pi, codex, and opencode — codex takes OpenAI ids and gateway/<model> only); \"\" clears it")
	cmd.Flags().StringVar(&effort, "effort", "", "effort level for this agent (low, medium, high, xhigh, max); \"\" clears it")
	cmd.Flags().StringArrayVar(&subagentFlags, "subagent", nil, "persona=model mapping for sub-agents (repeatable; persona= clears)")
	return cmd
}

// agentSetFlags carries `agent set` flag values and whether each was given.
type agentSetFlags struct {
	runtime, model, effort          string
	runtimeSet, modelSet, effortSet bool
	subagentSet                     bool
	subagentArgs                    []string
}

// runAgentSet upserts runtime/model/effort/subagents for one agent on
// the overlay config.yaml and validates the result the way `fullsend
// run` will.
func runAgentSet(fullsendDir, agentName string, f agentSetFlags, printer *ui.Printer) error {
	if !f.runtimeSet && !f.modelSet && !f.effortSet && !f.subagentSet {
		return fmt.Errorf("nothing to set: pass at least one of --runtime, --model, --effort, --subagent")
	}
	absDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}
	configPath := filepath.Join(absDir, config.OverlayConfigFile)
	cfg, err := loadAgentConfig(configPath)
	if err != nil {
		return err
	}
	w, ok := cfg.(config.PerRepoConfigWriter)
	if !ok {
		return fmt.Errorf("agent set applies to per-repo configs; %s is an org config", configPath)
	}

	// Seed from the overlay's own entry so an unset flag keeps this
	// layer's value: starting from the merged view would freeze the
	// parent layer's settings (e.g. a base model) into this config.
	current, _ := config.AgentSettingsFor(localAgentEntries(cfg), agentName)
	runtimeName, model, effort := current.Runtime, current.Model, current.Effort
	if f.runtimeSet {
		runtimeName = f.runtime
	}
	if f.modelSet {
		model = f.model
	}
	if f.effortSet {
		effort = f.effort
	}

	var subagents map[string]*string
	if current.Subagents != nil {
		subagents = make(map[string]*string, len(current.Subagents))
		for k, v := range current.Subagents {
			// A nil value is a tombstone; carry it over rather than
			// dereferencing it.
			if v == nil {
				subagents[k] = nil
				continue
			}
			cp := *v
			subagents[k] = &cp
		}
	}
	if f.subagentSet {
		if subagents == nil {
			subagents = make(map[string]*string)
		}
		for _, arg := range f.subagentArgs {
			k, v, found := strings.Cut(arg, "=")
			if !found {
				// Without the separator the intent is ambiguous: bare
				// "correctness" would otherwise be indistinguishable from
				// "correctness=" and silently tombstone the entry.
				return fmt.Errorf("--subagent: %q must be key=value (use %q= to clear an inherited entry)", arg, arg)
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k == "" {
				return fmt.Errorf("--subagent: empty key in %q", arg)
			}
			if !config.ValidSubagentKey(k) {
				return fmt.Errorf("--subagent: invalid key %q: must be lowercase alphanumeric segments joined by hyphens (max 64 chars), or \"default\"", k)
			}
			if v == "" {
				// Empty value = tombstone (nil pointer clears an inherited entry).
				subagents[k] = nil
			} else {
				subagents[k] = &v
			}
		}
		// Drop empty map so it does not serialize as `subagents: {}`.
		if len(subagents) == 0 {
			subagents = nil
		}
	}

	// Only the overlay's own entries are written; an agent registered in
	// config.base.yaml gets an overlay entry that merges onto it by name.
	local := config.UpsertAgentSettings(append([]config.AgentEntry(nil), localAgentEntries(cfg)...), agentName, runtimeName, model, effort, subagents)
	w.SetAgents(local)

	if err := validateAgentConfig(cfg); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}
	if err := writeAgentConfig(configPath, cfg); err != nil {
		return err
	}
	msg := fmt.Sprintf("Set agent %q: runtime=%q model=%q effort=%q (empty = inherit)", agentName, runtimeName, model, effort)
	if s := formatSubagents(subagents); s != "" {
		msg += " subagents: " + s
	}
	printer.StepDone(msg)
	if f.subagentSet {
		// The warning needs the effective runtime, which an unset local
		// value inherits from the parent layer.
		effective, _ := config.AgentSettingsFor(cfg.AgentEntries(), agentName)
		warnOpenAISubagentWithoutProvider(cfg, absDir, agentName, effective.Runtime, subagents, printer)
	}
	return nil
}

// formatSubagents renders the subagents map for the `agent set` confirmation
// line, sorted so the output is stable. A tombstone prints as "<key>=cleared"
// so a caller can see that the entry was un-set rather than left untouched.
func formatSubagents(subagents map[string]*string) string {
	if len(subagents) == 0 {
		return ""
	}
	keys := make([]string, 0, len(subagents))
	for k := range subagents {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if v := subagents[k]; v == nil {
			parts = append(parts, k+"=cleared")
		} else {
			parts = append(parts, k+"="+*v)
		}
	}
	return strings.Join(parts, " ")
}

// localAgentEntries returns the entries the overlay itself declares (the
// parent chain's entries are not rewritten into config.yaml).
func localAgentEntries(cfg config.ConfigReader) []config.AgentEntry {
	if local, ok := cfg.(interface{ LocalAgentEntries() []config.AgentEntry }); ok {
		return local.LocalAgentEntries()
	}
	return cfg.AgentEntries()
}

// localAllowedResources returns the allowlist entries the overlay itself
// declares (the parent chain's defaults, GITHUB_SERVER_URL-derived entries
// and base prefixes are not rewritten into config.yaml).
func localAllowedResources(cfg config.ConfigReader) []string {
	if local, ok := cfg.(interface{ LocalAllowedRemoteResources() []string }); ok {
		return local.LocalAllowedRemoteResources()
	}
	return cfg.AllowedResources()
}

// localAllowlistWith returns the overlay's own allowlist plus prefix — the
// list `agent add` writes. Only this layer's entries are carried, so the
// parent chain's defaults and base prefixes are never baked into
// config.yaml by the append.
func localAllowlistWith(cfg config.ConfigReader, prefix string) []string {
	local := localAllowedResources(cfg)
	with := make([]string, 0, len(local)+1)
	with = append(with, local...)
	return append(with, prefix)
}

// upsertAgentSource sets Source for name on a layer's local agent list:
// on the entry with that name when present, else as a new override-only
// entry. Mirrors config.UpsertAgentSettings, but for the update path's
// Source field rather than runtime/model/effort/subagents.
func upsertAgentSource(agents []config.AgentEntry, name, newSource string) []config.AgentEntry {
	return upsertAgentPin(agents, name, newSource, "")
}

// upsertAgentPin is upsertAgentSource for the update path's Source and
// Ref fields: an empty value leaves that field as it is, so an override-
// only entry carries just the fields that changed.
func upsertAgentPin(agents []config.AgentEntry, name, newSource, newRef string) []config.AgentEntry {
	if i, ok := findRegisteredAgent(agents, name); ok {
		if newSource != "" {
			agents[i].Source = newSource
		}
		if newRef != "" {
			agents[i].Ref = newRef
		}
		return agents
	}
	// A disabled agent is never pinned: mutating its suppression entry, or
	// appending an enabled one after it, would change its effective state.
	if config.IsAgentExplicitlyDisabled(agents, name) {
		return agents
	}
	return append(agents, config.AgentEntry{Name: name, Source: newSource, Ref: newRef})
}

func runAgentAdd(ctx context.Context, source, name, fullsendDir string, forgeClient forge.Client, printer *ui.Printer) error {
	absDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}

	configPath := filepath.Join(absDir, "config.yaml")
	cfg, err := loadAgentConfig(configPath)
	if err != nil {
		return err
	}

	var entry config.AgentEntry

	if urlutil.IsURL(source) {
		pinnedSource, originalRef, err := pinAgentURL(ctx, source, forgeClient, printer)
		if err != nil {
			return err
		}
		entry.Source = pinnedSource
		entry.Ref = originalRef

		prefix := allowlistPrefixForURL(pinnedSource)
		if prefix != "" && agentAddWritesPrefix(cfg, prefix) {
			printer.StepInfo("Adding " + prefix + " to allowed_remote_resources")
			cfg.SetAllowedRemoteResources(localAllowlistWith(cfg, prefix))
		}
	} else {
		if err := validateLocalPath(absDir, source); err != nil {
			return err
		}
		entry.Source = source
	}

	if name != "" {
		entry.Name = name
	}

	derivedName := entry.DerivedName()
	agents := cfg.AgentEntries()
	if _, found := findAgentByName(agents, derivedName); found {
		return fmt.Errorf("agent %q already exists in config", derivedName)
	}

	// Write only this layer's own entries, as runAgentSet does: the merged
	// list would copy the parent layer's entries into config.yaml.
	cfg.SetAgents(append(append([]config.AgentEntry(nil), localAgentEntries(cfg)...), entry))

	if err := validateAgentConfig(cfg); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}

	if err := writeAgentConfig(configPath, cfg); err != nil {
		return err
	}

	printer.StepDone(fmt.Sprintf("Added agent %q", derivedName))
	return nil
}

func runAgentList(fullsendDir string, printer *ui.Printer) error {
	absDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}

	dirCfg, err := config.LoadConfig(absDir, config.LoadOpts{MissingOK: false})
	if err != nil {
		return err
	}
	if _, err := harness.RegisteredAgents(dirCfg); err != nil {
		return err
	}

	agents := dirCfg.AgentEntries()
	if len(agents) == 0 {
		printer.StepInfo("No agents registered in config")
		return nil
	}

	maxName := 4 // "NAME"
	for _, a := range agents {
		if n := len(a.DerivedName()); n > maxName {
			maxName = n
		}
	}

	printer.Raw(fmt.Sprintf("%-*s  %s\n", maxName, "NAME", "SOURCE"))
	for _, a := range agents {
		displaySource := a.Source
		if cleanURL, _, hasHash := urlutil.ParseIntegrityHash(a.Source); hasHash {
			displaySource = cleanURL
		}
		if displaySource == "" {
			displaySource = "(built-in)"
		}
		if a.HasSettings() {
			var settings []string
			if a.Runtime != "" {
				settings = append(settings, "runtime="+a.Runtime)
			}
			if a.Model != "" {
				settings = append(settings, "model="+a.Model)
			}
			if a.Effort != "" {
				settings = append(settings, "effort="+a.Effort)
			}
			if s := formatSubagents(a.Subagents); s != "" {
				settings = append(settings, "subagents: "+s)
			}
			if strings.TrimSpace(a.Trigger) != "" {
				settings = append(settings, "trigger")
			}
			if a.TriggerModes.Set() {
				settings = append(settings, "trigger_modes")
			}
			if len(a.HarnessBlocks()) > 0 {
				settings = append(settings, "harness")
			}
			displaySource += "  [" + strings.Join(settings, " ") + "]"
		}
		printer.Raw(fmt.Sprintf("%-*s  %s\n", maxName, a.DerivedName(), displaySource))
	}
	return nil
}

// agentListJSONSchemaVersion is the schema_version `agent list --json`
// writes. Keep it in lockstep with docs/cli/agent-list.schema.json.
const agentListJSONSchemaVersion = 1

// Values of agentListEntry.Kind.
const (
	agentListKindBuiltIn = "built-in"
	agentListKindURL     = "url"
	agentListKindLocal   = "local"
)

// agentListJSON is the stdout document of `agent list --json`. It is a
// dedicated output type so the config types carry no JSON contract.
type agentListJSON struct {
	SchemaVersion int              `json:"schema_version"`
	Agents        []agentListEntry `json:"agents"`
}

// agentListEntry describes one registered agent.
type agentListEntry struct {
	Name      string             `json:"name"`
	Kind      string             `json:"kind"`
	Source    string             `json:"source,omitempty"`
	SHA       string             `json:"sha,omitempty"`
	Ref       string             `json:"ref,omitempty"`
	Integrity string             `json:"integrity,omitempty"`
	Base      *agentListBase     `json:"base,omitempty"`
	Runtime   string             `json:"runtime,omitempty"`
	Model     string             `json:"model,omitempty"`
	Effort    string             `json:"effort,omitempty"`
	Subagents map[string]*string `json:"subagents,omitempty"`
	Trigger   string             `json:"trigger,omitempty"`
	Harness   bool               `json:"harness,omitempty"`
}

// agentListBase describes the base: reference of a local harness.
type agentListBase struct {
	Source    string `json:"source"`
	SHA       string `json:"sha,omitempty"`
	Integrity string `json:"integrity,omitempty"`
}

// splitAgentSource splits a raw source into the source without its
// #sha256= fragment, the commit SHA in a URL path and the integrity hash.
// It reads the raw value, so the hash is still present.
func splitAgentSource(raw string) (source, sha, integrity string) {
	source, integrity, _ = urlutil.ParseIntegrityHash(raw)
	if urlutil.IsURL(source) {
		sha = findSHAInURL(source)
	}
	return source, sha, integrity
}

// runAgentListJSON writes the registered agents as one JSON document to
// out. Nothing else is written to out; a local harness whose base: cannot
// be read is reported on warn and listed without base.
func runAgentListJSON(fullsendDir string, out io.Writer, warn *ui.Printer) error {
	absDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}

	dirCfg, err := config.LoadConfig(absDir, config.LoadOpts{MissingOK: false})
	if err != nil {
		return err
	}
	if _, err := harness.RegisteredAgents(dirCfg); err != nil {
		return err
	}

	doc := agentListJSON{
		SchemaVersion: agentListJSONSchemaVersion,
		Agents:        []agentListEntry{},
	}
	for _, a := range dirCfg.AgentEntries() {
		e := agentListEntry{
			Name:      a.DerivedName(),
			Ref:       a.Ref,
			Runtime:   a.Runtime,
			Model:     a.Model,
			Effort:    a.Effort,
			Subagents: a.Subagents,
			Harness:   len(a.HarnessBlocks()) > 0,
		}
		if strings.TrimSpace(a.Trigger) != "" {
			e.Trigger = a.Trigger
		}
		e.Source, e.SHA, e.Integrity = splitAgentSource(a.Source)
		switch {
		case a.Source == "":
			e.Kind = agentListKindBuiltIn
		case urlutil.IsURL(e.Source):
			e.Kind = agentListKindURL
		default:
			e.Kind = agentListKindLocal
			base, err := localHarnessBase(absDir, a.Source)
			if err != nil {
				warn.StepWarn(fmt.Sprintf("agent %q: base not listed: %v", e.Name, err))
			}
			e.Base = base
		}
		doc.Agents = append(doc.Agents, e)
	}

	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding JSON: %w", err)
	}
	data = append(data, '\n')
	if _, err := out.Write(data); err != nil {
		return fmt.Errorf("writing JSON: %w", err)
	}
	return nil
}

// localHarnessBase reads the base: reference of the local harness at
// source. It returns nil when the harness declares no base.
func localHarnessBase(absDir, source string) (*agentListBase, error) {
	path, err := containedLocalPath(absDir, source)
	if err != nil {
		return nil, err
	}
	h, err := harness.LoadRaw(path)
	if err != nil {
		return nil, err
	}
	if h.Base == "" {
		return nil, nil
	}
	b := &agentListBase{}
	b.Source, b.SHA, b.Integrity = splitAgentSource(h.Base)
	return b, nil
}

// nothingToPinError reports an agent that has no URL to re-pin: a
// built-in entry, or a local harness without a base: URL. `agent update
// --all` lists such agents as skipped rather than failed.
type nothingToPinError struct{ name string }

func (e *nothingToPinError) Error() string {
	return fmt.Sprintf("agent %q is a local path — nothing to update", e.name)
}

// disabledAgentError reports an agent whose effective state is disabled
// (its last config entry is enabled: false). It is never re-pinned, and
// `agent update --all` lists it as skipped rather than failed.
type disabledAgentError struct{ name string }

func (e *disabledAgentError) Error() string {
	return fmt.Sprintf("agent %q is disabled in config — enable it before updating", e.name)
}

// agentUpdateResult is the outcome of re-pinning one agent. OldSHA is
// empty when the previous URL carried no commit SHA. The ref and integrity
// fields let the summary report a rewrite that kept the same commit.
type agentUpdateResult struct {
	OldSHA string
	NewSHA string

	// OldRef and NewRef are the stored ref before and after the update.
	OldRef string
	NewRef string

	// OldIntegrity and NewIntegrity are the sha256 hashes in the pinned URL
	// before and after the update.
	OldIntegrity string
	NewIntegrity string
}

// unchanged reports whether the update left the commit, the stored ref and
// the integrity hash as they were.
func (r agentUpdateResult) unchanged() bool {
	return r.OldSHA == r.NewSHA && r.OldRef == r.NewRef && r.OldIntegrity == r.NewIntegrity
}

// String renders the result as the per-agent summary text: "old -> new"
// when the commit moved, with any ref change noted; "ref a -> b (sha)" or
// "integrity hash updated (sha)" when only those were rewritten; or
// "unchanged (sha)".
func (r agentUpdateResult) String() string {
	if r.unchanged() {
		return "unchanged (" + shortSHA(r.NewSHA) + ")"
	}
	var details []string
	if r.OldRef != r.NewRef {
		details = append(details, "ref "+refLabel(r.OldRef)+" -> "+refLabel(r.NewRef))
	}
	if r.OldSHA != r.NewSHA {
		moved := "-> " + shortSHA(r.NewSHA)
		if r.OldSHA != "" {
			moved = shortSHA(r.OldSHA) + " -> " + shortSHA(r.NewSHA)
		}
		if len(details) == 0 {
			return moved
		}
		return moved + " (" + strings.Join(details, ", ") + ")"
	}
	if r.OldIntegrity != r.NewIntegrity {
		details = append(details, "integrity hash updated")
	}
	return strings.Join(details, ", ") + " (" + shortSHA(r.NewSHA) + ")"
}

// refLabel renders a stored ref for the update summary.
func refLabel(ref string) string {
	if ref == "" {
		return "(none)"
	}
	return ref
}

// sourceIntegrity returns the sha256 hash in a pinned source URL, or "".
func sourceIntegrity(source string) string {
	_, hash, _ := urlutil.ParseIntegrityHash(source)
	return hash
}

// runAgentUpdate re-pins one agent. requested is a commit SHA, a branch
// or tag name, or empty for the stored ref (or the default branch).
func runAgentUpdate(ctx context.Context, agentName, requested, fullsendDir string, forgeClient forge.Client, printer *ui.Printer) error {
	res, err := updateAgent(ctx, agentName, requested, fullsendDir, forgeClient, printer)
	if err != nil {
		return err
	}
	if res.unchanged() {
		printer.StepDone(fmt.Sprintf("Agent %q unchanged at %s", agentName, shortSHA(res.NewSHA)))
	} else {
		printer.StepDone(fmt.Sprintf("Updated agent %q: %s", agentName, res))
	}
	return nil
}

// runAgentUpdateAll re-pins every registered agent that has something to
// pin. A failed agent leaves its entry unchanged and does not stop the
// others. It prints one summary line per agent and returns an error only
// when an update failed; skipped and unchanged agents do not count.
func runAgentUpdateAll(ctx context.Context, requested, fullsendDir string, forgeClient forge.Client, printer *ui.Printer) error {
	absDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}
	cfg, err := loadAgentConfig(filepath.Join(absDir, "config.yaml"))
	if err != nil {
		return err
	}

	// Each agent is looked up again by name when it is updated, because
	// every successful update rewrites config.yaml.
	var names []string
	seen := make(map[string]bool)
	for _, a := range cfg.AgentEntries() {
		name := a.DerivedName()
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, name)
	}
	if len(names) == 0 {
		printer.StepInfo("No agents registered in config")
		return nil
	}

	// Resolve every agent before writing anything, so agents that share a
	// local harness file but resolve to different pins are caught while the
	// harness is still untouched.
	plans := make([]*agentUpdatePlan, len(names))
	planErrs := make([]error, len(names))
	for i, name := range names {
		plans[i], planErrs[i] = planAgentUpdate(ctx, name, requested, absDir, forgeClient, printer)
	}
	markConflictingHarnesses(plans, planErrs)

	groupErrs := applySharedHarnessGroups(plans, planErrs)

	summary := make([]string, len(names))
	failed := 0
	for i, name := range names {
		var res agentUpdateResult
		err := planErrs[i]
		if err == nil {
			if groupErr, inGroup := groupErrs[i]; inGroup {
				err = groupErr
			} else {
				err = applyAgentUpdate(plans[i])
			}
			res = plans[i].res
		}
		var nothing *nothingToPinError
		var disabled *disabledAgentError
		switch {
		case errors.As(err, &disabled):
			summary[i] = "skipped (disabled)"
		case errors.As(err, &nothing):
			summary[i] = "skipped (nothing to pin)"
		case err != nil:
			failed++
			printer.StepFail(fmt.Sprintf("Agent %q: %v", name, err))
			summary[i] = "failed: " + err.Error()
		default:
			summary[i] = res.String()
		}
	}

	maxName := 0
	for _, name := range names {
		maxName = max(maxName, len(name))
	}
	printer.Blank()
	for i, name := range names {
		printer.Raw(fmt.Sprintf("%-*s  %s\n", maxName, name, summary[i]))
	}

	if failed > 0 {
		return fmt.Errorf("%d of %d agents failed to update", failed, len(names))
	}
	return nil
}

// updateAgent re-pins one agent and writes the result. On error nothing
// is written. A *nothingToPinError means the agent has no URL to pin.
func updateAgent(ctx context.Context, agentName, requested, fullsendDir string, forgeClient forge.Client, printer *ui.Printer) (agentUpdateResult, error) {
	absDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return agentUpdateResult{}, fmt.Errorf("resolving fullsend dir: %w", err)
	}
	plan, err := planAgentUpdate(ctx, agentName, requested, absDir, forgeClient, printer)
	if err != nil {
		return agentUpdateResult{}, err
	}
	if err := applyAgentUpdate(plan); err != nil {
		return agentUpdateResult{}, err
	}
	return plan.res, nil
}

// agentUpdatePlan is one agent's resolved re-pin: everything agent update
// decided without writing. harnessPath is set for a local-harness agent.
type agentUpdatePlan struct {
	name       string
	res        agentUpdateResult
	configPath string
	newRef     string

	// URL agent: the replacement source.
	newSource string

	// Local-harness agent: the harness file and its base: URL before and
	// after. source is the path as registered.
	source      string
	harnessPath string
	oldBase     string
	newBase     string
}

// markConflictingHarnesses fails agents whose shared local harness cannot
// be updated safely. The file can hold only one pin, so writing it for one
// agent would silently move the others. A harness is left unchanged when
// any agent registered on it failed to resolve (plans keep harnessPath
// for failed agents so the registration is still counted), and when its
// agents resolved to different base: URLs. Agents sharing a file that
// resolve to the same URL are not in conflict.
func markConflictingHarnesses(plans []*agentUpdatePlan, errs []error) {
	byPath := make(map[string][]int)
	for i, p := range plans {
		if p != nil && p.harnessPath != "" {
			byPath[p.harnessPath] = append(byPath[p.harnessPath], i)
		}
	}
	for path, group := range byPath {
		var failed, resolved []int
		for _, i := range group {
			if errs[i] != nil {
				failed = append(failed, i)
			} else {
				resolved = append(resolved, i)
			}
		}
		quote := func(idx []int, skip int) string {
			var names []string
			for _, j := range idx {
				if j != skip {
					names = append(names, fmt.Sprintf("%q", plans[j].name))
				}
			}
			return strings.Join(names, ", ")
		}
		if len(failed) > 0 {
			for _, i := range resolved {
				errs[i] = fmt.Errorf("harness %s is shared with agent %s, which failed to resolve; harness left unchanged", path, quote(failed, -1))
			}
			continue
		}
		conflict := false
		for _, i := range group[1:] {
			if plans[i].newBase != plans[group[0]].newBase {
				conflict = true
				break
			}
		}
		if !conflict {
			continue
		}
		for _, i := range group {
			errs[i] = fmt.Errorf("harness %s is shared with agent %s, which resolves to a different pin; harness left unchanged", path, quote(group, i))
		}
	}
}

// applySharedHarnessGroups applies the agents that share a local harness
// as one transaction. Each agent of the group needs the shared file and
// its own stored ref written, so a write that fails for one agent must
// not leave the others' changes behind: the harness and config.yaml are
// restored to their state before the group and every member is reported
// failed. The result maps the plan index of each member of a group of two
// or more to its outcome (nil on success). Agents that are not in such a
// group are not in the map.
func applySharedHarnessGroups(plans []*agentUpdatePlan, errs []error) map[int]error {
	byPath := make(map[string][]int)
	var paths []string // harness paths in plan order, so groups apply deterministically
	for i, p := range plans {
		if p != nil && errs[i] == nil && p.harnessPath != "" {
			if _, seen := byPath[p.harnessPath]; !seen {
				paths = append(paths, p.harnessPath)
			}
			byPath[p.harnessPath] = append(byPath[p.harnessPath], i)
		}
	}
	out := make(map[int]error)
	for _, path := range paths {
		group := byPath[path]
		if len(group) < 2 {
			continue
		}
		err := applyHarnessGroup(plans, group)
		for _, i := range group {
			out[i] = err
		}
	}
	return out
}

// fileSnapshot is a file's contents and permissions, for restoring it.
type fileSnapshot struct {
	path string
	data []byte
	mode os.FileMode
}

func snapshotFile(path string) (fileSnapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("reading %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return fileSnapshot{path: path, data: data, mode: info.Mode().Perm()}, nil
}

// applyHarnessGroup applies the plans at group (indices into plans, all
// sharing one harness and config file) and restores both files if any of
// them fails.
func applyHarnessGroup(plans []*agentUpdatePlan, group []int) error {
	first := plans[group[0]]
	harnessSnap, err := snapshotFile(first.harnessPath)
	if err != nil {
		return err
	}
	configSnap, err := snapshotFile(first.configPath)
	if err != nil {
		return err
	}
	for _, i := range group {
		applyErr := applyAgentUpdate(plans[i])
		if applyErr == nil {
			continue
		}
		err := fmt.Errorf("harness %s is shared with other agents and the group was rolled back: %w", first.harnessPath, applyErr)
		for _, snap := range []fileSnapshot{harnessSnap, configSnap} {
			if rerr := snap.restoreIfChanged(); rerr != nil {
				err = fmt.Errorf("%w (restoring %s also failed: %v)", err, snap.path, rerr)
			}
		}
		return err
	}
	return nil
}

// restoreIfChanged puts the snapshot back when the file no longer matches
// it. A file the failed apply never wrote is left alone, so its inode is
// not replaced and a read-only file or directory does not fail the
// rollback.
func (s fileSnapshot) restoreIfChanged() error {
	cur, err := os.ReadFile(s.path)
	if err == nil {
		if info, serr := os.Stat(s.path); serr == nil && bytes.Equal(cur, s.data) && info.Mode().Perm() == s.mode {
			return nil
		}
	}
	return writeFileAtomic(s.path, s.data, s.mode)
}

// planAgentUpdate resolves one agent's new pin without writing anything.
// A *nothingToPinError means the agent has no URL to pin.
func planAgentUpdate(ctx context.Context, agentName, requested, absDir string, forgeClient forge.Client, printer *ui.Printer) (*agentUpdatePlan, error) {
	configPath := filepath.Join(absDir, "config.yaml")
	cfg, err := loadAgentConfig(configPath)
	if err != nil {
		return nil, err
	}

	agents := cfg.AgentEntries()
	idx, found := findRegisteredAgent(agents, agentName)
	if !found {
		if config.IsAgentExplicitlyDisabled(agents, agentName) {
			return nil, &disabledAgentError{name: agentName}
		}
		return nil, fmt.Errorf("agent %q not found in config", agentName)
	}

	entry := agents[idx]
	plan := &agentUpdatePlan{name: agentName, configPath: configPath, source: entry.Source}
	if urlutil.IsURL(entry.Source) {
		newSource, newSHA, newRef, err := repinSourceURL(ctx, entry.Source, requested, entry.Ref, forgeClient, printer)
		if err != nil {
			return nil, err
		}
		plan.newSource, plan.newRef = newSource, newRef
		plan.res = agentUpdateResult{
			OldSHA: sourceSHA(entry.Source), NewSHA: newSHA,
			OldRef: entry.Ref, NewRef: newRef,
			OldIntegrity: sourceIntegrity(entry.Source), NewIntegrity: sourceIntegrity(newSource),
		}
		return plan, nil
	}

	// Local-path source: re-pin a base: URL in the harness YAML, if present.
	if entry.Source == "" {
		return nil, &nothingToPinError{name: agentName}
	}
	if err := validateLocalPath(absDir, entry.Source); err != nil {
		return nil, err
	}
	// Resolve symlinks and re-check containment: validateLocalPath only
	// rejects absolute paths and ".." segments, so a symlink at the
	// source path (or an intermediate directory) could otherwise point
	// the write below outside the fullsend directory.
	harnessPath, err := containedLocalPath(absDir, entry.Source)
	if err != nil {
		return nil, err
	}
	h, err := harness.LoadRaw(harnessPath)
	if err != nil {
		return nil, fmt.Errorf("loading local harness: %w", err)
	}
	if !urlutil.IsURL(h.Base) {
		return nil, &nothingToPinError{name: agentName}
	}

	// Keep the resolved harness path even when ref resolution fails, so
	// runAgentUpdateAll still sees this registration of a shared harness.
	plan.harnessPath, plan.oldBase = harnessPath, h.Base
	newBase, newSHA, newRef, err := repinSourceURL(ctx, h.Base, requested, entry.Ref, forgeClient, printer)
	if err != nil {
		return plan, err
	}
	plan.newBase, plan.newRef = newBase, newRef
	plan.res = agentUpdateResult{
		OldSHA: sourceSHA(h.Base), NewSHA: newSHA,
		OldRef: entry.Ref, NewRef: newRef,
		OldIntegrity: sourceIntegrity(h.Base), NewIntegrity: sourceIntegrity(newBase),
	}
	return plan, nil
}

// applyAgentUpdate writes a plan: the config entry for a URL agent, or the
// harness file and the stored ref for a local-harness agent.
func applyAgentUpdate(plan *agentUpdatePlan) error {
	cfg, err := loadAgentConfig(plan.configPath)
	if err != nil {
		return err
	}
	agents := cfg.AgentEntries()
	idx, found := findRegisteredAgent(agents, plan.name)
	if !found {
		return fmt.Errorf("agent %q not found in config", plan.name)
	}
	entry := agents[idx]

	if plan.harnessPath == "" {
		if plan.newSource == entry.Source && plan.newRef == entry.Ref {
			return nil
		}
		if err := setAgentPin(cfg, agents, idx, plan.name, plan.newSource, plan.newRef); err != nil {
			return err
		}
		return writeAgentConfig(plan.configPath, cfg)
	}

	refChanged := plan.newRef != entry.Ref
	if refChanged {
		// Validate the config edit before rewriting the harness, so an
		// invalid config does not leave the harness half-updated.
		if err := setAgentPin(cfg, agents, idx, plan.name, "", plan.newRef); err != nil {
			return err
		}
	}
	var origHarness []byte
	var origMode os.FileMode
	if plan.newBase != plan.oldBase {
		// An agent sharing this harness with the same target may already
		// have rewritten it.
		if cur, err := harness.LoadRaw(plan.harnessPath); err != nil {
			return fmt.Errorf("loading local harness: %w", err)
		} else if cur.Base != plan.newBase {
			if refChanged {
				// Keep the original so the harness can be restored if the
				// config write below fails.
				if origHarness, err = os.ReadFile(plan.harnessPath); err != nil {
					return fmt.Errorf("reading harness file: %w", err)
				}
				info, err := os.Stat(plan.harnessPath)
				if err != nil {
					return fmt.Errorf("reading harness file: %w", err)
				}
				origMode = info.Mode().Perm()
			}
			if err := rewriteHarnessBaseURL(plan.harnessPath, plan.oldBase, plan.newBase); err != nil {
				return err
			}
		}
	}
	if refChanged {
		// Record the requested ref so a later update without an argument
		// re-resolves it, as for URL agents.
		if err := writeAgentConfig(plan.configPath, cfg); err != nil {
			if origHarness != nil {
				// A failed agent keeps its entry unchanged: put the
				// harness back, with its original permissions, so it does
				// not move without its ref.
				if rerr := writeFileAtomic(plan.harnessPath, origHarness, origMode); rerr != nil {
					return fmt.Errorf("%w (restoring harness %s also failed: %v)", err, plan.harnessPath, rerr)
				}
			}
			return err
		}
	}
	return nil
}

// sourceSHA returns the commit SHA in a pinned source URL, or "".
func sourceSHA(source string) string {
	clean, _, _ := urlutil.ParseIntegrityHash(source)
	return findSHAInURL(clean)
}

// setAgentPin applies the Source and/or Ref change to cfg (an empty value
// is left as it is) and validates it without writing. newRef is kept
// only when it differs from the merged entry's ref, so a parent layer's
// ref is not copied into config.yaml.
func setAgentPin(cfg config.ConfigWriter, agents []config.AgentEntry, idx int, agentName, newSource, newRef string) error {
	if newRef == agents[idx].Ref {
		newRef = ""
	}
	// Only this layer's own entries are written; an agent registered
	// in config.base.yaml gets an overlay entry that merges onto it
	// by name, instead of freezing the parent layer's entries into
	// config.yaml (mirrors runAgentSet).
	if w, ok := cfg.(config.PerRepoConfigWriter); ok {
		local := upsertAgentPin(append([]config.AgentEntry(nil), localAgentEntries(cfg)...), agentName, newSource, newRef)
		w.SetAgents(local)
	} else {
		if newSource != "" {
			agents[idx].Source = newSource
		}
		if newRef != "" {
			agents[idx].Ref = newRef
		}
		cfg.SetAgents(agents)
	}

	if err := validateAgentConfig(cfg); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}
	return nil
}

// repinSourceURL re-pins source to requested and returns the new URL with
// a recomputed integrity hash, the SHA and the ref to store. requested is
// a commit SHA, a branch or tag name, or empty for storedRef (or the
// default branch when no ref is stored). A branch or tag is resolved
// branch-first, as agent add does, and returned as the ref to store (a
// bare branch name or tag:<name>); otherwise storedRef is returned.
func repinSourceURL(ctx context.Context, source, requested, storedRef string, forgeClient forge.Client, printer *ui.Printer) (newSource, newSHA, newRef string, err error) {
	info, err := parseAgentSourceURL(source, forge.ConfiguredGitHubURL())
	if err != nil {
		return "", "", "", fmt.Errorf("parsing agent URL: %w", err)
	}

	cleanURL, _, _ := urlutil.ParseIntegrityHash(source)
	isGH := isGitHubURL(cleanURL)

	newRef = storedRef
	switch {
	case commitSHAPattern.MatchString(requested):
		newSHA = requested
	case !isGH && requested != "":
		return "", "", "", fmt.Errorf("non-GitHub URL agents require an explicit SHA to update: %q is not a 40-character lowercase hex commit SHA", requested)
	case !isGH:
		return "", "", "", fmt.Errorf("non-GitHub URL agents require an explicit SHA to update")
	case forgeClient == nil:
		return "", "", "", fmt.Errorf("URL agents require a forge client for branch resolution")
	case requested != "":
		// The user named this ref explicitly: resolve exactly it, branch
		// first and then tag, with no fallback to the default branch.
		printer.StepStart(fmt.Sprintf("Resolving %s/%s@%s", info.Owner, info.Repo, requested))
		matched, _, sha, resolveErr := resolveBranchAndPath(ctx, forgeClient, info.Owner, info.Repo, requested, "")
		if resolveErr != nil {
			if forge.IsNotFound(resolveErr) {
				printer.StepFail(fmt.Sprintf("Ref %q not found", requested))
				hint := ""
				if looksLikeHexSHAPattern.MatchString(requested) {
					hint = " (did you mean a full 40-character lowercase commit SHA?)"
				}
				return "", "", "", fmt.Errorf("ref %q not found as a branch or tag in %s/%s%s: %w", requested, info.Owner, info.Repo, hint, resolveErr)
			}
			return "", "", "", fmt.Errorf("resolving ref %q: %w", requested, resolveErr)
		}
		if !commitSHAPattern.MatchString(sha) {
			return "", "", "", fmt.Errorf("resolved ref is not a valid commit SHA: %q", sha)
		}
		newSHA, newRef = sha, matched
		printer.StepDone("Resolved to " + newSHA[:12])
	default:
		// Use the stored ref from adoption when available; fall back to
		// the repo's default branch for backward compatibility with
		// entries that predate the Ref field.
		branch := storedRef
		if branch == "" {
			repo, err := forgeClient.GetRepo(ctx, info.Owner, info.Repo)
			if err != nil {
				return "", "", "", fmt.Errorf("looking up repo %s/%s: %w", info.Owner, info.Repo, err)
			}
			branch = repo.DefaultBranch
		}
		printer.StepStart(fmt.Sprintf("Resolving %s/%s@%s", info.Owner, info.Repo, branch))
		if storedRef != "" {
			// The stored ref may name a branch or a tag.
			newSHA, err = resolveNamedRef(ctx, forgeClient, info.Owner, info.Repo, branch)
		} else {
			newSHA, err = forgeClient.GetBranchRef(ctx, info.Owner, info.Repo, branch)
		}
		if err != nil {
			return "", "", "", fmt.Errorf("resolving ref %q: %w", branch, err)
		}
		if !commitSHAPattern.MatchString(newSHA) {
			return "", "", "", fmt.Errorf("resolved ref is not a valid commit SHA: %q", newSHA)
		}
		printer.StepDone("Resolved to " + newSHA[:12])
	}

	var newURL string
	if isGH {
		newURL = buildRawURL(info.Owner, info.Repo, newSHA, info.Path)
	} else {
		oldSHA := findSHAInURL(cleanURL)
		if oldSHA == "" {
			return "", "", "", fmt.Errorf("could not find a commit SHA in the existing URL")
		}
		newURL = strings.Replace(cleanURL, oldSHA, newSHA, 1)
	}

	printer.StepStart("Fetching content at new SHA")
	content, err := fetchRepinContentFn(ctx, newURL)
	if err != nil {
		printer.StepFail("Failed to fetch content")
		return "", "", "", fmt.Errorf("fetching content: %w", err)
	}
	hash := fetch.ComputeSHA256(content)
	printer.StepDone("Computed integrity hash")

	return newURL + "#sha256=" + hash, newSHA, newRef, nil
}

// fetchRepinContentFn fetches the content agent update hashes. Override
// in tests to serve raw.githubusercontent.com URLs offline.
var fetchRepinContentFn = func(ctx context.Context, url string) ([]byte, error) {
	return fetch.FetchURL(ctx, url, fetch.DefaultPolicy)
}

// rewriteHarnessBaseURL replaces the first occurrence of oldURL with newURL
// in the harness file, preserving comments and unrelated fields.
func rewriteHarnessBaseURL(path, oldURL, newURL string) error {
	if oldURL == "" {
		return fmt.Errorf("empty base URL")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading harness file: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("reading harness file: %w", err)
	}
	if !bytes.Contains(data, []byte(oldURL)) {
		return fmt.Errorf("base URL not found in %s", path)
	}
	updated := bytes.Replace(data, []byte(oldURL), []byte(newURL), 1)

	// The replace above is a first-match, file-wide byte substitution, so
	// oldURL appearing earlier in the file (e.g. in a comment) could mean
	// the wrong occurrence was rewritten. Verify the parsed base: field
	// actually changed to newURL against a temp file *before* touching the
	// real harness file, so a failed verification never leaves path
	// mutated with a wrong-occurrence replacement.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rewrite-harness-*")
	if err != nil {
		return fmt.Errorf("creating temp file for verification: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(updated); err != nil {
		tmp.Close()
		return fmt.Errorf("writing temp file for verification: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp file for verification: %w", err)
	}

	h, err := harness.LoadRaw(tmpPath)
	if err != nil {
		return fmt.Errorf("verifying rewritten harness file: %w", err)
	}
	if h.Base != newURL {
		return fmt.Errorf("base URL in %s was not updated to the new value; a matching URL may have been replaced elsewhere in the file", path)
	}

	// Keep the permissions the file already had; the temp file starts 0600.
	if err := os.Chmod(tmpPath, info.Mode().Perm()); err != nil {
		return fmt.Errorf("setting permissions on harness file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("writing harness file: %w", err)
	}
	return nil
}

// writeFileAtomic replaces path with data at the given permissions. The
// temp file is chmodded before the rename, so the content is never visible
// at looser permissions than mode.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".restore-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func runAgentRemove(fullsendDir, agentName string, printer *ui.Printer) error {
	absDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}

	configPath := filepath.Join(absDir, "config.yaml")
	cfg, err := loadAgentConfig(configPath)
	if err != nil {
		return err
	}

	agents := cfg.AgentEntries()
	idx, found := findAgentByName(agents, agentName)
	if !found {
		return fmt.Errorf("agent %q not found in config", agentName)
	}

	removedEntry := agents[idx]
	// Write only this layer's own entries, as runAgentSet does: the merged
	// list would copy the parent layer's entries into config.yaml.
	local := slices.Clone(localAgentEntries(cfg))
	if i, ok := findAgentByName(local, agentName); ok {
		local = slices.Delete(local, i, i+1)
	}
	cfg.SetAgents(local)
	// An agent that config.base.yaml registers is still there, and this
	// command edits config.yaml only.
	agents = cfg.AgentEntries()
	if _, inLocal := findAgentByName(local, agentName); !inLocal {
		if _, inBase := findAgentByName(agents, agentName); inBase {
			return fmt.Errorf("agent %q is registered in config.base.yaml, which this command does not edit; to turn it off, add an entry with `name: %s` and `enabled: false` to config.yaml", agentName, agentName)
		}
	}

	if urlutil.IsURL(removedEntry.Source) {
		prefix := allowlistPrefixForURL(removedEntry.Source)
		if prefix != "" && !anyAgentUsesPrefix(agents, prefix) {
			// Clean only the overlay's own list. The resolved value
			// (AllowedResources) unions the parent chain — fullsend's
			// default prefixes, the GITHUB_SERVER_URL-derived entries,
			// any base prefixes — and writing it back would bake all of
			// them into config.yaml. A prefix the base owns is left to
			// the base: nothing is written and nothing is announced.
			local := localAllowedResources(cfg)
			cleaned := make([]string, 0, len(local))
			found := false
			for _, r := range local {
				if r == prefix {
					found = true
					continue
				}
				cleaned = append(cleaned, r)
			}
			if found {
				printer.StepInfo("Removed unused prefix from allowed_remote_resources: " + prefix)
				if len(cleaned) > 0 {
					cfg.SetAllowedRemoteResources(cleaned)
				} else {
					// Removing the last local prefix must not write an
					// explicit [] (deny-all): drop the key so the parent
					// chain resolves again, and when that chain is itself
					// deny-all (a base []) keep fullsend's default
					// prefixes so agents under them stay admitted and
					// the config stays editable — but only the prefixes
					// a remaining agent still sits under: a base that
					// asked for deny-all keeps it once no remaining
					// agent needs a default prefix, and the
					// GITHUB_SERVER_URL-derived entries are baked in
					// only when a remaining agent itself sits under one.
					cfg.SetAllowedRemoteResources(nil)
					if len(config.EffectiveAllowedResources(cfg)) == 0 {
						var needed []string
						for _, p := range config.DefaultAllowedRemoteResources() {
							if anyAgentUsesPrefix(agents, p) {
								needed = append(needed, p)
							}
						}
						// A nil needed keeps the key dropped (deny-all).
						cfg.SetAllowedRemoteResources(needed)
					}
				}
			}
		}
	}

	if err := validateAgentConfig(cfg); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}

	if err := writeAgentConfig(configPath, cfg); err != nil {
		return err
	}

	printer.StepDone(fmt.Sprintf("Removed agent %q", agentName))
	return nil
}

func isGitHubURL(rawURL string) bool {
	return strings.Contains(rawURL, "github.com/") || strings.Contains(rawURL, "raw.githubusercontent.com/")
}

// pinAgentURL resolves source to a SHA-pinned URL with an integrity hash.
// It returns the pinned source URL and the original branch/tag ref that was
// resolved (empty when the URL already contained a commit SHA).
func pinAgentURL(ctx context.Context, source string, forgeClient forge.Client, printer *ui.Printer) (pinnedSource string, originalRef string, err error) {
	cleanURL, existingHash, hasExistingHash := urlutil.ParseIntegrityHash(source)

	info, err := parseAgentSourceURL(cleanURL, forge.ConfiguredGitHubURL())
	if err != nil {
		return "", "", fmt.Errorf("cannot parse URL %q: %w", source, err)
	}

	isGH := isGitHubURL(cleanURL)

	sha := info.Ref
	if !commitSHAPattern.MatchString(sha) {
		if !isGH {
			return "", "", fmt.Errorf("non-GitHub URLs must use a pinned commit SHA in the path")
		}
		if forgeClient == nil {
			return "", "", fmt.Errorf("URL agents require a forge client for branch resolution")
		}

		printer.StepStart(fmt.Sprintf("Resolving %s/%s@%s", info.Owner, info.Repo, sha))
		ref, refPath, resolvedSHA, resolveErr := resolveBranchAndPath(ctx, forgeClient, info.Owner, info.Repo, info.Ref, info.Path)
		if resolveErr != nil {
			if forge.IsNotFound(resolveErr) {
				// The user named this ref explicitly; resolving a different
				// revision (such as the default branch) would silently pin
				// something they did not ask for.
				printer.StepFail(fmt.Sprintf("Ref %q not found", info.Ref))
				return "", "", fmt.Errorf("ref %q not found as a branch or tag in %s/%s; "+
					"check the URL or pin it to a commit SHA: %w", info.Ref, info.Owner, info.Repo, resolveErr)
			}
			return "", "", fmt.Errorf("resolving ref %q: %w", ref, resolveErr)
		}
		originalRef = ref
		if name := strings.TrimPrefix(ref, storedTagPrefix); name != info.Ref {
			printer.StepInfo(fmt.Sprintf("Using ref %q", name))
			info.Path = refPath
		}
		if !commitSHAPattern.MatchString(resolvedSHA) {
			return "", "", fmt.Errorf("resolved ref is not a valid commit SHA: %q", resolvedSHA)
		}
		sha = resolvedSHA
		printer.StepDone("Resolved to " + sha[:12])
	}

	pinnedURL := buildRawURL(info.Owner, info.Repo, sha, info.Path)
	if !isGH {
		pinnedURL = strings.Replace(cleanURL, info.Ref, sha, 1)
	}

	printer.StepStart("Fetching content and computing integrity hash")
	content, err := fetch.FetchURL(ctx, pinnedURL, fetch.DefaultPolicy)
	if err != nil {
		printer.StepFail("Failed to fetch content")
		return "", "", fmt.Errorf("fetching %s: %w", pinnedURL, err)
	}
	hash := fetch.ComputeSHA256(content)

	if hasExistingHash && existingHash != hash {
		return "", "", fmt.Errorf("integrity hash mismatch: URL has #sha256=%s but content hashes to %s", existingHash, hash)
	}
	printer.StepDone("Integrity hash verified")

	return pinnedURL + "#sha256=" + hash, originalRef, nil
}

// A colon cannot occur in a Git ref. The prefix distinguishes tags from
// every existing branch name, including branches named "refs/tags/...".
const storedTagPrefix = "tag:"

// resolveBranchAndPath resolves the branch or tag named by a forge URL to a
// commit SHA. Ref names may contain "/", which makes URLs such as
// .../blob/user/feature/dir/agent.yaml ambiguous: URL parsing takes only the
// first segment ("user") as the ref. When ref is not found, the leading
// segments of repoPath are appended to it one at a time ("user/feature", ...)
// and probed, always leaving at least one segment as the file path. Git does
// not allow one branch name to be a path prefix of another, so at most one
// branch candidate can match (likewise for tags).
//
// All branch candidates are probed before any tag candidate, so branch URLs
// resolve exactly as they would without tag support even when a tag shares
// a prefix with a slash-containing branch name.
//
// It returns the ref to store (a bare branch name or tag:<name>), the
// remaining path, and the resolved SHA.
// On error, matched is the last candidate tried.
func resolveBranchAndPath(ctx context.Context, forgeClient forge.Client, owner, repo, ref, repoPath string) (matched, path, sha string, err error) {
	resolveBranch := func(name string) (string, error) {
		return forgeClient.GetBranchRef(ctx, owner, repo, name)
	}
	resolveTag := func(name string) (string, error) {
		return forgeClient.GetRef(ctx, owner, repo, "tags/"+name)
	}
	matched, path, sha, err = probeRefCandidates(resolveBranch, ref, repoPath)
	if err == nil || !forge.IsNotFound(err) {
		return matched, path, sha, err
	}
	matched, path, sha, err = probeRefCandidates(resolveTag, ref, repoPath)
	if err == nil {
		matched = storedTagPrefix + matched
	}
	return matched, path, sha, err
}

// probeRefCandidates tries ref, then ref extended by successive leading
// segments of repoPath, against resolve until one is found. It stops at the
// first non-not-found error and always leaves at least one segment of
// repoPath as the file path.
func probeRefCandidates(resolve func(string) (string, error), ref, repoPath string) (matched, path, sha string, err error) {
	var segments []string
	if repoPath != "" {
		segments = strings.Split(repoPath, "/")
	}
	matched = ref
	for i := 0; ; i++ {
		sha, err = resolve(matched)
		if err == nil {
			return matched, strings.Join(segments[i:], "/"), sha, nil
		}
		if !forge.IsNotFound(err) || i >= len(segments)-1 {
			return matched, "", "", err
		}
		matched += "/" + segments[i]
	}
}

// resolveNamedRef looks up only the namespace selected by agent add.
// A new branch must not shadow a stored tag, or vice versa.
func resolveNamedRef(ctx context.Context, forgeClient forge.Client, owner, repo, ref string) (string, error) {
	if tag, ok := strings.CutPrefix(ref, storedTagPrefix); ok {
		return forgeClient.GetRef(ctx, owner, repo, "tags/"+tag)
	}
	return forgeClient.GetBranchRef(ctx, owner, repo, ref)
}

// parseAgentSourceURL parses an agent source URL. githubURL is the configured
// GitHub instance (forge.ConfiguredGitHubURL()); raw-content URLs served by
// that host are accepted in addition to raw.githubusercontent.com.
func parseAgentSourceURL(source, githubURL string) (*forge.ForgeURLInfo, error) {
	cleanSource, _, _ := urlutil.ParseIntegrityHash(source)
	info, err := forge.ParseRawContentURLOnHost(cleanSource, githubURL)
	if err == nil {
		return info, nil
	}
	info, err = forge.ParseForgeURL(cleanSource)
	if err == nil {
		if info.Forge != "github" {
			return nil, fmt.Errorf("forge %q is recognized but fetch support has not landed yet", info.Forge)
		}
		return info, nil
	}
	return parseGenericURL(cleanSource)
}

func parseGenericURL(rawURL string) (*forge.ForgeURLInfo, error) {
	if !urlutil.IsURL(rawURL) {
		return nil, fmt.Errorf("not a valid HTTPS URL: %s", rawURL)
	}
	parts := strings.Split(strings.TrimPrefix(rawURL, "https://"), "/")
	if len(parts) < 4 {
		return nil, fmt.Errorf("URL path too short: need at least /{owner}/{repo}/{ref}")
	}
	return &forge.ForgeURLInfo{
		Owner: parts[1],
		Repo:  parts[2],
		Ref:   parts[3],
		Path:  strings.Join(parts[4:], "/"),
	}, nil
}

func defaultForgeClient() (forge.Client, error) {
	token, err := resolveToken()
	if err != nil {
		return nil, fmt.Errorf("URL agents require a GitHub token: %w", err)
	}
	return gh.New(token), nil
}

// lazyForgeClient is a forge.Client that resolves the GitHub token on
// first use. agent update --all uses it so that a config with no
// pinnable GitHub source succeeds without credentials. It implements
// only the lookups repinSourceURL makes; any other method panics on the
// nil embedded interface.
type lazyForgeClient struct {
	forge.Client
	once sync.Once
	fc   forge.Client
	err  error
}

func (l *lazyForgeClient) client() (forge.Client, error) {
	l.once.Do(func() { l.fc, l.err = defaultForgeClient() })
	return l.fc, l.err
}

func (l *lazyForgeClient) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	fc, err := l.client()
	if err != nil {
		return nil, err
	}
	return fc.GetRepo(ctx, owner, repo)
}

func (l *lazyForgeClient) GetRef(ctx context.Context, owner, repo, refPath string) (string, error) {
	fc, err := l.client()
	if err != nil {
		return "", err
	}
	return fc.GetRef(ctx, owner, repo, refPath)
}

func (l *lazyForgeClient) GetBranchRef(ctx context.Context, owner, repo, branch string) (string, error) {
	fc, err := l.client()
	if err != nil {
		return "", err
	}
	return fc.GetBranchRef(ctx, owner, repo, branch)
}

func buildRawURL(owner, repo, sha, path string) string {
	return "https://raw.githubusercontent.com/" + owner + "/" + repo + "/" + sha + "/" + path
}

// findRegisteredAgent returns the entry that registers name under
// last-writer-wins: the last entry of that name, when it is enabled. An
// agent whose last entry is enabled: false is effectively disabled, so it
// is not registered, even when an earlier entry enabled it.
func findRegisteredAgent(agents []config.AgentEntry, name string) (int, bool) {
	lower := strings.ToLower(name)
	for i := len(agents) - 1; i >= 0; i-- {
		if strings.ToLower(agents[i].DerivedName()) == lower {
			return i, agents[i].IsEnabled()
		}
	}
	return -1, false
}

func findAgentByName(agents []config.AgentEntry, name string) (int, bool) {
	lower := strings.ToLower(name)
	for i, a := range agents {
		if strings.ToLower(a.DerivedName()) == lower {
			return i, true
		}
	}
	return -1, false
}

// agentAddWritesPrefix reports whether `agent add` must write the URL's
// prefix into config.yaml: the effective allowlist (the layered chain
// with fullsend's default prefixes ensured on a non-empty result) does
// not already cover it, so a default prefix the running commands admit
// is never written. The gate needs a default-prefix source, which the
// offline test server cannot serve, so the decision is pinned directly
// by TestAgentAddWritesPrefix_AllowlistOverBaseEmptyList; the write it
// gates is pinned end-to-end by TestAgentAddWritesLocalOnly.
func agentAddWritesPrefix(cfg config.ConfigReader, prefix string) bool {
	return !hasAllowlistPrefix(config.EffectiveAllowedResources(cfg), prefix)
}

func allowlistPrefixForURL(rawURL string) string {
	cleanURL, _, _ := urlutil.ParseIntegrityHash(rawURL)
	info, err := parseAgentSourceURL(cleanURL, forge.ConfiguredGitHubURL())
	if err != nil {
		return ""
	}
	if isConfiguredHostForge(info.Forge) {
		// A raw URL on the configured GitHub host is scoped to the repo's
		// raw/ path, the same shape as the default prefixes
		// (config.DefaultAllowedRemoteResources), so a default-repo source
		// matches its default prefix and nothing broader is written.
		return "https://" + info.Forge + "/" + info.Owner + "/" + info.Repo + "/raw/"
	}
	idx := strings.Index(cleanURL, "/"+info.Owner+"/"+info.Repo+"/")
	if idx < 0 {
		return ""
	}
	return cleanURL[:idx] + "/" + info.Owner + "/" + info.Repo + "/"
}

// isConfiguredHostForge reports whether a parsed source's Forge names the
// configured GitHub host (forge.ParseRawContentURLOnHost stores that host as
// Forge) rather than a well-known forge or a generic URL.
func isConfiguredHostForge(forgeName string) bool {
	return forgeName != "" && forgeName != "github" && forgeName != "gitlab"
}

func hasAllowlistPrefix(resources []string, prefix string) bool {
	for _, r := range resources {
		if r == prefix {
			return true
		}
	}
	return false
}

func anyAgentUsesPrefix(agents []config.AgentEntry, prefix string) bool {
	for _, a := range agents {
		if urlutil.IsURL(a.Source) && urlutil.MatchingAllowedPrefixInList(a.Source, []string{prefix}) != "" {
			return true
		}
	}
	return false
}

func findSHAInURL(rawURL string) string {
	for _, seg := range strings.Split(rawURL, "/") {
		if commitSHAPattern.MatchString(seg) {
			return seg
		}
	}
	return ""
}

func validateLocalPath(absDir, source string) error {
	if filepath.IsAbs(source) {
		return fmt.Errorf("local path must be relative, not absolute: %s", source)
	}
	for _, seg := range strings.Split(source, "/") {
		if seg == ".." {
			return fmt.Errorf("local path must not contain path traversal (..)")
		}
	}
	path := filepath.Join(absDir, source)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("local path does not exist: %s", path)
		}
		return fmt.Errorf("checking local path: %w", err)
	}
	return nil
}
