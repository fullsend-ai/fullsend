package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/gitfetch"
	"github.com/fullsend-ai/fullsend/internal/pluginformat"
	"github.com/fullsend-ai/fullsend/internal/skill"
)

// MaxBaseDepth is the maximum depth of base chain inheritance.
// This prevents runaway recursion from circular or pathologically deep chains.
const MaxBaseDepth = 5

// Dependency records a single URL that was resolved to a local cache path.
// This mirrors resolve.Dependency but lives here to avoid circular imports.
type Dependency struct {
	Field     string
	URL       string
	LocalPath string
	SHA256    string
	FetchedAt time.Time
	CacheHit  bool
	Type      string // "file" for base harnesses
	Warning   string // non-fatal warning about this dependency (e.g., partial skill fetch)
}

// ComposeOpts controls base composition behavior.
type ComposeOpts struct {
	// WorkspaceRoot is the root directory for cache paths (typically the repo root).
	WorkspaceRoot string

	// FetchPolicy controls SSRF protection, offline mode, and size limits.
	FetchPolicy fetch.FetchPolicy

	// FetchFile, when non-nil, replaces fetch.FetchURL for the single-file
	// reads of relative companion resources (agent, policy, scripts, ...)
	// resolved against SourceURL. The allowlist check, cache, lock pins, and
	// audit log still apply; only the transport differs. It lets a run on a
	// GitHub host other than github.com read those files through that host's
	// authenticated API instead of the default github.com-only fetch policy.
	FetchFile func(ctx context.Context, rawURL string) ([]byte, error)

	// ParseRawURL, when non-nil, replaces forge.ParseRawContentURLOnHost for the
	// directory resources (skills, plugins, script directories) resolved
	// against SourceURL, so a run on a GitHub host other than github.com can
	// describe its own raw-content URLs. The ForgeURLInfo it returns is handed
	// to TreeFetcher, which must be able to read that host.
	ParseRawURL func(rawURL string) (*forge.ForgeURLInfo, error)

	// TraceID is a correlation ID for audit log entries.
	TraceID string

	// GitHubURL is the URL of the GitHub instance the run is configured for
	// (e.g. "https://ghe.example.com" on GitHub Enterprise Server). Raw-content
	// URLs served by that host are accepted for directory fetches in addition
	// to raw.githubusercontent.com URLs (see forge.ParseRawContentURLOnHost).
	// Empty or github.com means only raw.githubusercontent.com is accepted.
	GitHubURL string

	// AuditLogPath is the path to the fetch audit log (JSONL).
	// If empty, audit logging is skipped.
	AuditLogPath string

	// ForgePlatform is the platform to resolve after base merging (e.g., "github").
	// If empty, ResolveForge is a no-op.
	ForgePlatform string

	// OrgAllowlist is the config-level allowed_remote_resources from the
	// repository's layered .fullsend config (config.yaml over
	// config.base.yaml), or the built-in defaults when no config is present.
	// Base URLs and agent source URLs must match a prefix in this list.
	OrgAllowlist []string

	// TreeFetcher fetches all files under a path in a remote repository.
	// When nil, defaults to gitfetch.FetchTree (git sparse checkout).
	TreeFetcher gitfetch.TreeFetchFunc

	// GitToken is an optional token for authenticating git fetches.
	// Empty means unauthenticated (sufficient for public repos).
	GitToken string

	// SourceURL is the URL from which the harness was fetched (e.g., via
	// FetchAgentHarness for config-registered agents). When set and the harness
	// has no base: field, LoadWithBase resolves relative resource paths (agent,
	// policy, skills, scripts) against this URL using the same infrastructure
	// as base composition (ADR-0045). If empty, no URL resolution is performed
	// for no-base harnesses.
	SourceURL string

	// Event is the normalized event data for CEL overlay resolution (ADR 0088).
	// When nil, ResolveOverlays substitutes an empty map so overlays conditioned
	// on runtime.forge or config can still evaluate and match (CLI flows without
	// event context).
	Event map[string]any

	// Config is the per-repo config (from config.yaml) exposed to overlay
	// CEL when expressions as the config variable (ADR 0088).
	Config map[string]any

	// SkipUnmatchedOverlays leaves the files of overlays that do not match
	// Event, ForgePlatform and Config unfetched. ResolveOverlays discards
	// those overlays with the same inputs, so the composed harness is the
	// same, and a run on one forge does not fail on another forge's files.
	// Set it to load a harness for one known event, or to read only fields no
	// overlay sets. Lock, an online lint and the Jira poller leave it false:
	// they need every overlay's files, whatever the event.
	SkipUnmatchedOverlays bool

	// RunnerSecretNames are the names the run's FULLSEND_GITHUB_RUNNER_SECRETS
	// object carries (ADR 0136). An overlay that references one of them is
	// refused unless its when: reads only runtime.forge and config. Nil or
	// empty disables the check.
	RunnerSecretNames map[string]bool

	// LockedPins maps a remote URL to the pin that the harness's lock.yaml
	// entry records for it (#8979). A relative file of a URL base or
	// URL-sourced harness whose URL is pinned here resolves to the pinned
	// content instead of the cache URL index entry, and content fetched for
	// it must match the pin. A single-file fetch with a directory pin is
	// served from the pinned tree; a script tree fetch with a file pin falls
	// back to a single-file fetch of the pinned content; skill and plugin
	// tree fetches ignore a file pin. Keys are URLs exactly as the lock
	// records them, never cache paths. Nil disables pinning.
	LockedPins map[string]LockedPin

	// Blocks are the harness: blocks of the agent's agents: entry, outermost
	// config layer first (config.AgentEntry.HarnessBlocks). LoadWithBase
	// composes them on the agent's harness as child layers (ADR 0162).
	Blocks []*config.AgentHarness
	// Agent names the agent in errors about Blocks.
	Agent string

	// LockUpdateCommand is the command pin-mismatch and offline-miss errors
	// advise, naming the harness (`fullsend lock <name> --update`, with
	// --fullsend-dir when the dir is not the default) so it succeeds as
	// written. Empty keeps the generic `fullsend lock --update`.
	LockUpdateCommand string

	// BypassURLIndex makes URL resolution skip the URL index's cached
	// mappings and re-resolve every URL from its source, so
	// `fullsend lock --update` records upstream changes on the cache that
	// wrote the lock instead of re-recording the index's old copy. Lock
	// pins still win: a pinned URL resolves to its pinned content
	// regardless.
	BypassURLIndex bool

	// ResolvedKeys, when not nil, is the set of URL index keys this
	// invocation has already re-resolved from the source, shared across
	// every pass of lock's per-forge compose loop (lock runs LoadWithBase
	// once per platform from lockForgePlatforms): BypassURLIndex skips a
	// key's index entry only until the pass that re-resolved it wrote
	// the fresh one, so a URL shared by several forge platforms is
	// fetched once per invocation, not once per platform. nil keeps every
	// key bypassed on every pass.
	ResolvedKeys map[string]bool

	// allowSelfAllowlist permits using the child harness's own AllowedRemoteResources
	// when OrgAllowlist is empty. This is for testing only; production callers should
	// always provide OrgAllowlist from config.yaml. Unexported to prevent misuse.
	allowSelfAllowlist bool
}

// defaultTreeFetchFn is used when ComposeOpts.TreeFetcher is nil.
// Override in tests to keep the nil-TreeFetcher path hermetic (see #7723).
var defaultTreeFetchFn gitfetch.TreeFetchFunc = gitfetch.FetchTree

// parseRawURL describes a directory resource URL, through opts.ParseRawURL
// when set, else forge.ParseRawContentURLOnHost with opts.GitHubURL, so raw-content
// URLs on the configured GitHub host parse without a hook.
func (opts ComposeOpts) parseRawURL(rawURL string) (*forge.ForgeURLInfo, error) {
	if opts.ParseRawURL != nil {
		return opts.ParseRawURL(rawURL)
	}
	return forge.ParseRawContentURLOnHost(rawURL, opts.GitHubURL)
}

// overlaysToFetch returns the indexes of h's overlays whose files must be
// fetched: all of them, or with SkipUnmatchedOverlays those ResolveOverlays
// will merge. An overlay whose when: fails to evaluate does not match there
// either.
func (opts ComposeOpts) overlaysToFetch(h *Harness) []int {
	event := opts.Event
	if event == nil {
		event = map[string]any{}
	}
	var idx []int
	for i, o := range h.Overlays {
		if opts.SkipUnmatchedOverlays {
			if ok, err := EvaluateOverlay(o.When, event, opts.ForgePlatform, opts.Config); err != nil || !ok {
				continue
			}
		}
		idx = append(idx, i)
	}
	return idx
}

func resolveTreeFetcher(opts ComposeOpts) gitfetch.TreeFetchFunc {
	if opts.TreeFetcher != nil {
		return opts.TreeFetcher
	}
	return defaultTreeFetchFn
}

// LockedPin is one lock.yaml dependency pin: the content hash and the
// dependency type the lock recorded ("directory" for a tree hash; "",
// "file" or any other type for a single-file hash).
type LockedPin struct {
	SHA256 string
	Type   string
}

// IsDir reports whether p pins a directory tree.
func (p LockedPin) IsDir() bool { return p.Type == "directory" }

// lockedFilePin returns the single-file hash opts.LockedPins pins for
// rawURL, or "" when rawURL has no file pin.
func (opts ComposeOpts) lockedFilePin(rawURL string) (string, bool) {
	pin := opts.LockedPins[rawURL]
	if pin.SHA256 == "" || pin.IsDir() {
		return "", false
	}
	return pin.SHA256, true
}

// lockedDirPin returns the tree hash opts.LockedPins pins for rawURL, or ""
// when rawURL has no directory pin.
func (opts ComposeOpts) lockedDirPin(rawURL string) (string, bool) {
	pin := opts.LockedPins[rawURL]
	if pin.SHA256 == "" || !pin.IsDir() {
		return "", false
	}
	return pin.SHA256, true
}

// errLockedSingleFilePin is returned by fetchBaseScriptDirTree when the lock
// pins the script's single-file hash and the fetched script matches it. The
// matching file has been cached; the caller serves it via fetchBaseFile.
var errLockedSingleFilePin = errors.New("lock pins a single-file fetch of this script")

// lockUpdateCommand returns the command lock-advice errors quote: the
// caller's `fullsend lock <name> --update` (with --fullsend-dir when the dir
// is not the default) when set, else the generic short form.
func (opts ComposeOpts) lockUpdateCommand() string {
	if opts.LockUpdateCommand == "" {
		return "fullsend lock --update"
	}
	return opts.LockUpdateCommand
}

// skipURLIndex reports whether URL resolution must skip the URL index's
// cached mappings: `fullsend lock --update` re-resolves every URL from its
// source — but only when fetching is allowed. Offline there is nothing to
// fetch, so `--update` re-pins from the index cache instead of failing (as
// on main). Lock pins still win either way.
func (opts ComposeOpts) skipURLIndex() bool {
	return opts.BypassURLIndex && !opts.FetchPolicy.Offline
}

// bypassIndexKey reports whether the URL index entry for key must be
// skipped: `fullsend lock --update` re-resolves from the source, but only
// until this invocation has re-resolved the key and written the fresh
// index entry (opts.ResolvedKeys, marked at the urlIndexPut sites) —
// later forge passes use that entry, so a URL shared by several platforms
// is fetched once per invocation, not once per platform. Offline there is
// nothing to fetch (see skipURLIndex).
func (opts ComposeOpts) bypassIndexKey(key string) bool {
	return opts.skipURLIndex() && !opts.ResolvedKeys[key]
}

// markIndexResolved records that key's fresh index entry was just written
// by this invocation's re-resolve, so later forge passes take the index
// hit instead of re-fetching. Called only after a successful urlIndexPut.
func (opts ComposeOpts) markIndexResolved(key string) {
	if opts.ResolvedKeys != nil {
		opts.ResolvedKeys[key] = true
	}
}

// offlineMissAdvice is the advice a non-locked offline cache miss appends:
// the command that re-pins, or — under BypassURLIndex (`fullsend lock
// --update`), which re-resolves from the source — a note that
// re-resolution needs the network, since advising the lock command the
// user just ran would be self-referential.
func (opts ComposeOpts) offlineMissAdvice() string {
	if opts.BypassURLIndex {
		return "re-resolving from the source requires network access; rerun without --offline"
	}
	return fmt.Sprintf("run %s first", opts.lockUpdateCommand())
}

// lockedNotCachedError reports a locked URL whose pinned content is not in
// the cache while offline mode forbids fetching it. Restoring the pinned
// content needs a network fetch the lock checks (rerun without --offline);
// `fullsend lock --update` re-pins to whatever the source now serves, so it
// is named only as that.
func (opts ComposeOpts) lockedNotCachedError(field, rawURL, hash string) error {
	return fmt.Errorf("base %s: URL %s is pinned in the lock file with sha256=%s, but that content is not in cache and offline mode is enabled (rerun without --offline to fetch the pinned content, or run %s to re-pin to its source)", field, rawURL, hash, opts.lockUpdateCommand())
}

// checkLockedHash returns an error when pin is set and differs from got,
// the hash of the content just fetched for rawURL.
func (opts ComposeOpts) checkLockedHash(field, rawURL, pin, got string) error {
	if pin == "" || pin == got {
		return nil
	}
	return fmt.Errorf("base %s: content fetched from %s has sha256=%s, but the lock file pins sha256=%s (run %s to re-pin)", field, rawURL, got, pin, opts.lockUpdateCommand())
}

// LoadError wraps a harness load failure that occurred after the raw
// harness's field-type diagnostics were captured (#8723). Diags carries
// that snapshot — the same diagnostics Lint() reports on a successful
// load — so a failed load does not silently drop declared field-type
// violations: fullsend lint reports them alongside the load error, each
// invalid path-typed field once at its declared position. Consumers that
// cannot report diagnostics (run, lock, dispatch) treat a *LoadError as
// any other load error: Error and Unwrap expose the underlying failure
// unchanged.
type LoadError struct {
	Err   error
	Diags []Diagnostic
}

func (e *LoadError) Error() string { return e.Err.Error() }

func (e *LoadError) Unwrap() error { return e.Err }

// LoadWithBase loads a harness with base composition and conditional
// configuration resolution (forge blocks and CEL-guarded overlays).
// If the harness has a `base` field, the base chain is recursively loaded
// and merged before the child's own conditional config is resolved.
// Returns the merged harness and a list of dependencies for any URL
// bases that were fetched.
//
// Pipeline:
//  1. LoadRaw(path) — preserves forge map
//  2. If base absent: resolve URL-sourced resources → compose opts.Blocks
//     (step 5) → ResolveForge → ResolveOverlays → Validate → return
//  3. If base present: loadBaseChain recursively (each base layer resolves its
//     own forge/overlays via resolveBaseForgeAndOverlays before merging into
//     the next layer), then mergeBaseIntoChild with the flat base
//  4. Resolve remaining URL-sourced resources and scripts (child's own relative paths)
//  5. Compose opts.Blocks, the harness: blocks of the agent's agents: entry,
//     as further child layers (composeAgentBlocks, ADR 0162)
//  6. ResolveForge and ResolveOverlays on the result's own forge/overlay blocks
//  7. Validate
//
// When base is absent and opts.Blocks is empty, this behaves identically to
// LoadWithOpts.
//
// On failure the returned harness is nil. When the failure happened after
// the raw parse captured field-type diagnostics (step 1), the returned
// error is a *LoadError carrying them, so a load failure does not hide
// declared field-type violations (#8723).
func LoadWithBase(ctx context.Context, path string, opts ComposeOpts) (*Harness, []Dependency, error) {
	child, deps, err := loadWithBase(ctx, path, opts)
	if err != nil {
		if child != nil && len(child.fieldTypeDiags) > 0 {
			err = &LoadError{Err: err, Diags: child.lintFieldTypes()}
		}
		return nil, nil, err
	}
	return child, deps, nil
}

// loadWithBase is the pipeline body of LoadWithBase. Unlike the exported
// wrapper, it returns the partially composed child alongside an error so
// the wrapper can attach the captured field-type diagnostics.
func loadWithBase(ctx context.Context, path string, opts ComposeOpts) (*Harness, []Dependency, error) {
	childDir := filepath.Dir(path)

	child, err := LoadRaw(path)
	if err != nil {
		return nil, nil, err
	}
	// Snapshot the declared field values before composition rewrites them
	// (skill sources absolutized below, URL fetches replacing scripts and
	// resources with cache paths): Lint() must judge the declared values,
	// not the resolved ones (#8723).
	child.captureFieldTypeViolations()
	// A local harness's relative skill paths are resolved against the
	// workspace root now, so every merge below compares declared names;
	// ResolveRelativeTo later finds them absolute. The root comes from the
	// caller, never from the process working directory. A URL-sourced
	// harness's skills are fetched instead, below.
	if opts.SourceURL == "" && opts.WorkspaceRoot != "" {
		if err := child.resolveSkillSourcesWithin(opts.WorkspaceRoot); err != nil {
			return child, nil, err
		}
	}

	if child.Base == "" {
		// No base — resolve URL-sourced resources if the harness was
		// fetched from a URL (ADR-0045). Config-registered agents fetched
		// via FetchAgentHarness have relative paths that must be resolved
		// against the source URL before validation.
		var deps []Dependency
		if opts.SourceURL != "" {
			scriptDeps, err := resolveBaseScripts(ctx, child, opts.SourceURL, opts.OrgAllowlist, opts)
			if err != nil {
				return child, nil, fmt.Errorf("resolving URL-sourced scripts: %w", err)
			}
			deps = append(deps, scriptDeps...)

			resourceDeps, err := resolveBaseResources(ctx, child, opts.SourceURL, opts.OrgAllowlist, opts)
			if err != nil {
				return child, nil, fmt.Errorf("resolving URL-sourced resources: %w", err)
			}
			deps = append(deps, resourceDeps...)

			hostFileDeps, err := resolveBaseHostFiles(ctx, child, opts.SourceURL, opts.OrgAllowlist, opts)
			if err != nil {
				return child, nil, fmt.Errorf("resolving URL-sourced host_files: %w", err)
			}
			deps = append(deps, hostFileDeps...)

			profileDeps, err := resolveBaseProfiles(ctx, child, opts.SourceURL, opts.OrgAllowlist, opts)
			if err != nil {
				return child, nil, fmt.Errorf("resolving URL-sourced profiles: %w", err)
			}
			deps = append(deps, profileDeps...)

			providerDeps, err := resolveBaseProviders(ctx, child, opts.SourceURL, opts.OrgAllowlist, opts)
			if err != nil {
				return child, nil, fmt.Errorf("resolving URL-sourced providers: %w", err)
			}
			deps = append(deps, providerDeps...)

			pluginDeps, err := resolveBasePlugins(ctx, child, opts.SourceURL, opts.OrgAllowlist, opts)
			if err != nil {
				return child, nil, fmt.Errorf("resolving URL-sourced plugins: %w", err)
			}
			deps = append(deps, pluginDeps...)
		}

		child, err = composeAgentBlocks(child, opts)
		if err != nil {
			return child, nil, err
		}
		if err := child.validateForge(); err != nil {
			return child, nil, fmt.Errorf("invalid harness: %w", err)
		}
		if err := child.validateOverlays(); err != nil {
			return child, nil, fmt.Errorf("invalid harness: %w", err)
		}
		if err := ValidateOverlayRunnerSecretRefs(child.Overlays, opts.RunnerSecretNames); err != nil {
			return child, nil, fmt.Errorf("invalid harness: %w", err)
		}
		// Capture forge presence before ResolveForge nils the map so Lint()
		// can emit the forge deprecation warning; LoadWithOpts does the same.
		// OR semantics: composeAgentBlocks may have carried the marker from
		// the agent's harness to a block.
		if child.Forge != nil {
			child.hadForgeBeforeResolve = true
		}
		if err := child.ResolveForge(opts.ForgePlatform); err != nil {
			return child, nil, fmt.Errorf("resolving forge config: %w", err)
		}
		if err := child.ResolveOverlays(opts.Event, opts.ForgePlatform, opts.Config); err != nil {
			return child, nil, fmt.Errorf("resolving overlays: %w", err)
		}
		if err := child.Validate(); err != nil {
			return child, nil, fmt.Errorf("invalid harness: %w", err)
		}
		child.restoreUnresolvedForge()
		return child, deps, nil
	}

	// The config-level allowlist is the authority for URL bases.
	// Reject URL bases when no config-level allowlist is configured to prevent
	// self-authorization (child harness declaring its own allowed URLs).
	allowlist := opts.OrgAllowlist
	if len(allowlist) == 0 && IsURL(child.Base) && !opts.allowSelfAllowlist {
		return child, nil, fmt.Errorf("URL base requires config-level allowed_remote_resources")
	}
	// For testing, allowSelfAllowlist permits using the child's own list.
	if opts.allowSelfAllowlist && len(allowlist) == 0 {
		allowlist = child.AllowedRemoteResources
	}

	visited := make(map[string]bool)
	absPath, err := filepath.Abs(path)
	if err != nil {
		return child, nil, fmt.Errorf("resolving absolute path: %w", err)
	}
	visited[absPath] = true // Mark child as visited to detect self-reference

	base, deps, err := loadBaseChain(ctx, child.Base, childDir, allowlist, opts, visited, 1)
	if err != nil {
		return child, nil, fmt.Errorf("loading base chain: %w", err)
	}

	// A URL-sourced child's relative skill paths are resolved before the
	// merge so mergeSkills reads their declared names: left relative, a child
	// skills/issue-labels/github is keyed by its basename and cannot replace a
	// base skill that declares name: issue-labels (#7830). Only the skill list
	// moves; agent, policy and the rest resolve after the merge as before.
	// resolveBaseResources rewrites the entries in place.
	if opts.SourceURL != "" {
		skillDeps, err := resolveBaseResources(ctx, &Harness{Skills: child.Skills}, opts.SourceURL, allowlist, opts)
		if err != nil {
			return child, nil, fmt.Errorf("resolving URL-sourced skills before base composition: %w", err)
		}
		deps = append(deps, skillDeps...)
	}

	// Reject mixed-version composition before the merge runs (design D3,
	// ADR 0127 Decision 1): the child and its base must declare compatible
	// effective schema versions (absent = 1). child.Base still names the
	// base reference for the error label; it is cleared below. A failure
	// here fails the load, so no merge runs.
	if err := checkSchemaVersionsCompose(base, child, child.Base); err != nil {
		return child, nil, err
	}

	// Merge base into child (child overrides base)
	if err := mergeBaseIntoChild(base, child); err != nil {
		return child, nil, fmt.Errorf("merging base harness %s: %w", child.Base, err)
	}

	// Clear the base field (consumed)
	child.Base = ""

	// When the harness was fetched from a URL, the child may still have
	// relative resource paths (including scripts, agent, policy, skills,
	// host_files, profiles, providers, and plugins)
	// that originated in the child harness — not the base. After merge,
	// base resources are absolute cache paths but the child's own relative
	// paths remain unresolved. Resolve them against the SourceURL now,
	// the same way the no-base path does.
	//
	// Without this, relative paths like "skills/pr-review" or
	// "scripts/pre.sh" would be resolved against the local workspace by
	// ResolveRelativeTo, missing companion files (sub-agents/,
	// meta-prompt.md) that only exist at the source URL. See #5305.
	//
	// All resolve functions skip cache paths and URLs, so they are safe
	// to call on the merged harness where base-inherited fields are
	// already resolved to cache paths.
	if opts.SourceURL != "" {
		scriptDeps, err := resolveBaseScripts(ctx, child, opts.SourceURL, allowlist, opts)
		if err != nil {
			return child, nil, fmt.Errorf("resolving URL-sourced scripts after base composition: %w", err)
		}
		deps = append(deps, scriptDeps...)

		resourceDeps, err := resolveBaseResources(ctx, child, opts.SourceURL, allowlist, opts)
		if err != nil {
			return child, nil, fmt.Errorf("resolving URL-sourced resources after base composition: %w", err)
		}
		deps = append(deps, resourceDeps...)

		hostFileDeps, err := resolveBaseHostFiles(ctx, child, opts.SourceURL, allowlist, opts)
		if err != nil {
			return child, nil, fmt.Errorf("resolving URL-sourced host_files after base composition: %w", err)
		}
		deps = append(deps, hostFileDeps...)

		profileDeps, err := resolveBaseProfiles(ctx, child, opts.SourceURL, allowlist, opts)
		if err != nil {
			return child, nil, fmt.Errorf("resolving URL-sourced profiles after base composition: %w", err)
		}
		deps = append(deps, profileDeps...)

		providerDeps, err := resolveBaseProviders(ctx, child, opts.SourceURL, allowlist, opts)
		if err != nil {
			return child, nil, fmt.Errorf("resolving URL-sourced providers after base composition: %w", err)
		}
		deps = append(deps, providerDeps...)

		pluginDeps, err := resolveBasePlugins(ctx, child, opts.SourceURL, allowlist, opts)
		if err != nil {
			return child, nil, fmt.Errorf("resolving URL-sourced plugins after base composition: %w", err)
		}
		deps = append(deps, pluginDeps...)
	}

	child, err = composeAgentBlocks(child, opts)
	if err != nil {
		return child, nil, err
	}

	// ResolveForge and ResolveOverlays once on the merged result
	if err := child.validateForge(); err != nil {
		return child, nil, fmt.Errorf("invalid harness: %w", err)
	}
	if err := child.validateOverlays(); err != nil {
		return child, nil, fmt.Errorf("invalid harness: %w", err)
	}
	if err := ValidateOverlayRunnerSecretRefs(child.Overlays, opts.RunnerSecretNames); err != nil {
		return child, nil, fmt.Errorf("invalid harness: %w", err)
	}
	// mergeBaseIntoChild already propagated the base chain's marker; capture
	// the child's own forge presence before ResolveForge nils the map.
	if child.Forge != nil {
		child.hadForgeBeforeResolve = true
	}
	if err := child.ResolveForge(opts.ForgePlatform); err != nil {
		return child, nil, fmt.Errorf("resolving forge config: %w", err)
	}
	if err := child.ResolveOverlays(opts.Event, opts.ForgePlatform, opts.Config); err != nil {
		return child, nil, fmt.Errorf("resolving overlays: %w", err)
	}
	if err := child.Validate(); err != nil {
		return child, nil, fmt.Errorf("invalid harness: %w", err)
	}
	child.restoreUnresolvedForge()

	return child, deps, nil
}

// loadBaseChain recursively loads a base harness and its ancestors.
// Returns the fully-merged base harness and any URL dependencies.
func loadBaseChain(
	ctx context.Context,
	baseRef string,
	childDir string,
	allowlist []string,
	opts ComposeOpts,
	visited map[string]bool,
	depth int,
) (*Harness, []Dependency, error) {
	if depth > MaxBaseDepth {
		return nil, nil, fmt.Errorf("exceeded maximum base depth of %d", MaxBaseDepth)
	}

	var base *Harness
	var deps []Dependency
	var baseDir string

	// Reject non-HTTPS URLs before they get treated as local paths
	if strings.HasPrefix(baseRef, "http://") {
		return nil, nil, fmt.Errorf("base URL scheme must be https, got http://")
	}

	if IsURL(baseRef) {
		// Check for cycle before fetching to avoid wasted network round-trips
		cleanURL, _, _ := ParseIntegrityHash(baseRef)
		if visited[cleanURL] {
			return nil, nil, fmt.Errorf("circular base reference: %s", cleanURL)
		}
		visited[cleanURL] = true

		// URL base — fetch, verify, cache
		dep, content, err := fetchBaseURL(ctx, baseRef, allowlist, opts)
		if err != nil {
			return nil, nil, err
		}
		deps = append(deps, dep)

		// Parse the fetched content
		base, err = parseHarnessContent(content)
		if err != nil {
			return nil, nil, fmt.Errorf("parsing base harness from %s: %w", cleanURL, err)
		}
		// Snapshot the base's declared field values before the fetch steps
		// below rewrite them to cache paths or clear agent_input: Lint()
		// must judge the declared values, not the resolved ones (#8723).
		base.captureFieldTypeViolations()
		// A URL base is upstream content the linted repo cannot edit, so its
		// findings are warnings: they must not fail every consumer's lint
		// (#10191). A local base stays at error severity.
		base.markFieldTypeDiagsUpstream()

		// Resolve script fields in the base by fetching them from the base's
		// source URL. Must run before resolveBaseForgeAndOverlays, which nils
		// base.Forge — these functions access base.Forge to resolve forge-level
		// script/resource/host-file paths into cache paths.
		// This extends ADR-0038: standalone script URL references
		// (pre_script: https://...) remain rejected, but scripts inherited
		// through base: composition are fetched using the same integrity and
		// allowlist infrastructure. After resolution, all script paths are
		// local cache paths, so ValidateResourceTypes still passes.
		scriptDeps, err := resolveBaseScripts(ctx, base, baseRef, allowlist, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving base scripts from %s: %w", cleanURL, err)
		}
		deps = append(deps, scriptDeps...)

		// Declarative resources (agent, policy, skills) inherited from a
		// URL base are fetched and cached locally so they don't resolve
		// against the child's directory where they may not exist.
		resourceDeps, err := resolveBaseResources(ctx, base, baseRef, allowlist, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving base resources from %s: %w", cleanURL, err)
		}
		deps = append(deps, resourceDeps...)

		// host_files with relative src paths need the same fetch-cache-rewrite
		// treatment as scripts and resources. Entries using ${VAR} expansion
		// are left unchanged — they resolve at bootstrap time on the host.
		hostFileDeps, err := resolveBaseHostFiles(ctx, base, baseRef, allowlist, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving base host_files from %s: %w", cleanURL, err)
		}
		deps = append(deps, hostFileDeps...)

		profileDeps, err := resolveBaseProfiles(ctx, base, baseRef, allowlist, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving base profiles from %s: %w", cleanURL, err)
		}
		deps = append(deps, profileDeps...)

		providerDeps, err := resolveBaseProviders(ctx, base, baseRef, allowlist, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving base providers from %s: %w", cleanURL, err)
		}
		deps = append(deps, providerDeps...)

		pluginDeps, err := resolveBasePlugins(ctx, base, baseRef, allowlist, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving base plugins from %s: %w", cleanURL, err)
		}
		deps = append(deps, pluginDeps...)

		baseDir = childDir
	} else {
		// Local path base
		basePath := baseRef
		if !filepath.IsAbs(basePath) {
			basePath = filepath.Join(childDir, basePath)
		}

		// Canonicalize for cycle detection
		absBasePath, err := filepath.Abs(basePath)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving base path: %w", err)
		}
		absBasePath = filepath.Clean(absBasePath)

		// Directory containment check: base must be within workspace root.
		// Default to child's directory if WorkspaceRoot is not set.
		containmentRoot := opts.WorkspaceRoot
		if containmentRoot == "" {
			containmentRoot = childDir
		}
		absWorkspace, err := filepath.Abs(containmentRoot)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving containment root: %w", err)
		}
		absWorkspace = filepath.Clean(absWorkspace)
		unresolvedWorkspace := absWorkspace
		absWorkspace, err = filepath.EvalSymlinks(absWorkspace)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving containment root symlinks: %w", err)
		}
		// Preserve the lexical base reference relative to the referencing harness
		// directory. This distinguishes explicit traversal from an intermediate
		// symlink escape without being confused by workspace-root aliases.
		lexicalRel, lexicalRelErr := filepath.Rel(childDir, absBasePath)
		lexicallyEscapes := lexicalRelErr != nil || strings.HasPrefix(lexicalRel, "..")
		// Resolve existing paths before comparing so workspace aliases such as
		// macOS's /var and /private/var forms compare consistently.
		resolvedBasePath, resolveErr := filepath.EvalSymlinks(absBasePath)
		if resolveErr != nil {
			// The base file may not exist yet, but its parent should still be
			// canonicalized so workspace aliases compare consistently.
			resolvedBaseDir, dirErr := filepath.EvalSymlinks(filepath.Dir(absBasePath))
			if dirErr != nil {
				// The workspace and child paths may use different forms of the same
				// alias. Reject only when neither form contains the unresolved base.
				unresolvedRel, unresolvedRelErr := filepath.Rel(unresolvedWorkspace, absBasePath)
				resolvedRel, resolvedRelErr := filepath.Rel(absWorkspace, absBasePath)
				unresolvedEscapes := unresolvedRelErr != nil || strings.HasPrefix(unresolvedRel, "..")
				resolvedEscapes := resolvedRelErr != nil || strings.HasPrefix(resolvedRel, "..")
				if unresolvedEscapes && resolvedEscapes {
					return nil, nil, fmt.Errorf("base path %q escapes workspace root", baseRef)
				}
				return nil, nil, fmt.Errorf("resolving base path symlinks: %w", dirErr)
			}
			resolvedBasePath = filepath.Join(resolvedBaseDir, filepath.Base(absBasePath))
		}
		rel, err := filepath.Rel(absWorkspace, resolvedBasePath)
		if err != nil || strings.HasPrefix(rel, "..") {
			if lexicallyEscapes {
				return nil, nil, fmt.Errorf("base path %q escapes workspace root", baseRef)
			}
			return nil, nil, fmt.Errorf("base path %q escapes workspace root via symlink", baseRef)
		}

		if visited[resolvedBasePath] {
			return nil, nil, fmt.Errorf("circular base reference: %s", resolvedBasePath)
		}
		visited[resolvedBasePath] = true

		base, err = LoadRaw(resolvedBasePath)
		if err != nil {
			return nil, nil, fmt.Errorf("loading base harness %s: %w", resolvedBasePath, err)
		}
		// Snapshot the base's declared field values before its skill sources
		// are absolutized against the workspace root below: Lint() must
		// judge the declared values, not the resolved ones (#8723).
		base.captureFieldTypeViolations()
		// Same root as the child's skills: a local base's relative skill
		// paths resolve against the workspace root after the merge.
		if opts.WorkspaceRoot != "" {
			if err := base.resolveSkillSourcesWithin(opts.WorkspaceRoot); err != nil {
				return nil, nil, fmt.Errorf("base harness %s: %w", resolvedBasePath, err)
			}
		}

		baseDir = filepath.Dir(absBasePath)
	}

	// If base has its own base, recurse
	if base.Base != "" {
		ancestorBase, ancestorDeps, err := loadBaseChain(ctx, base.Base, baseDir, allowlist, opts, visited, depth+1)
		if err != nil {
			return nil, nil, err
		}
		deps = append(deps, ancestorDeps...)

		// Reject mixed-version composition before the merge runs (design
		// D3, ADR 0127 Decision 1): this layer and its ancestor must
		// declare compatible effective schema versions (absent = 1).
		// base.Base still names the ancestor reference for the error
		// label; it is cleared below. A failure here fails the whole
		// chain's load, so no merge runs.
		if err := checkSchemaVersionsCompose(ancestorBase, base, base.Base); err != nil {
			return nil, nil, err
		}

		// Merge ancestor into base. The recursive call already resolved
		// the ancestor's forge/overlays, so ancestorBase is flat (no
		// forge or overlay blocks remain).
		if err := mergeBaseIntoChild(ancestorBase, base); err != nil {
			return nil, nil, fmt.Errorf("base harness %s: %w", baseRef, err)
		}
		base.Base = ""
	}

	// Resolve this base layer's forge and overlays before returning to
	// the caller. This ensures the base is flat: forge/overlay values
	// are consumed into top-level fields, so mergeBaseIntoChild on the
	// caller side only sees top-level values. Without this, base forge
	// values leak into the child's forge map via mergeForgeBlocks and
	// then override the child's top-level values during the final
	// ResolveForge — which is the bug described in #6798.
	if err := resolveBaseForgeAndOverlays(base, opts); err != nil {
		return nil, nil, err
	}

	return base, deps, nil
}

// resolveBaseForgeAndOverlays validates and resolves a base layer's forge and
// overlay blocks in place, flattening them into top-level harness fields.
// After this call, base.Forge is nil and base.Overlays is nil — the base is
// "flat" and safe to merge into a child via mergeBaseIntoChild without forge
// or overlay values leaking into the child's own blocks.
//
// Unlike the final ResolveForge call on the child harness, a missing platform
// key is not an error here: the base may define forge blocks for platforms the
// child doesn't use (e.g., a base with both github and gitlab forge blocks
// used by a child that runs on github only). The non-matching platform's
// config is simply discarded when the forge map is niled.
func resolveBaseForgeAndOverlays(base *Harness, opts ComposeOpts) error {
	return resolveLayerForgeAndOverlays(base, opts, true)
}

// resolveLayerForgeAndOverlays is resolveBaseForgeAndOverlays for any
// layer a child composes on: a base: ancestor (isBase), or the agent's own
// harness beneath an agents: entry's harness: block (ADR 0162), whose
// errors read as they do without a block.
func resolveLayerForgeAndOverlays(base *Harness, opts ComposeOpts, isBase bool) error {
	invalid, resolving, forge := "invalid harness", "resolving overlays", "resolving forge config"
	if isBase {
		invalid, resolving, forge = "invalid base harness", "resolving base overlays", "invalid base harness"
	}
	// Record this layer's declared env names before its non-matching
	// forge: blocks and overlays are discarded below (ADR 0162).
	base.recordDeclaredEnv()
	// Capture forge presence before the map is niled below so the
	// deprecation marker survives for Lint(); mergeBaseIntoChild propagates
	// it up the chain. OR semantics: an ancestor's marker may already be
	// set via the recursive merge in loadBaseChain.
	if base.Forge != nil {
		base.hadForgeBeforeResolve = true
	}
	// Likewise record this layer's GITHUB_ISSUE_URL diagnostics while its
	// forge and overlay blocks are still present (#8742). No-op when an
	// ancestor merge in loadBaseChain already captured them.
	base.captureDeprecatedIssueURL()
	base.captureFieldTypeViolations()
	// Record this layer's forge keys before the map is niled below so
	// callers can still see which platforms the base chain configures
	// (fullsend lock locks each of them; #8988). mergeBaseIntoChild
	// propagates them up the chain.
	for key := range base.Forge {
		if base.baseForgePlatforms == nil {
			base.baseForgePlatforms = make(map[string]bool)
		}
		base.baseForgePlatforms[key] = true
	}
	// Validate forge and overlays before resolving. Validation must run
	// while both are still present so mutual-exclusion checks fire.
	if base.Forge != nil {
		if err := base.validateForge(); err != nil {
			return fmt.Errorf("%s: %w", invalid, err)
		}
	}
	if len(base.Overlays) > 0 {
		if err := base.validateOverlays(); err != nil {
			return fmt.Errorf("%s: %w", invalid, err)
		}
	}

	// Resolve forge: merge the matching platform's config into top-level
	// fields, then nil the forge map. If the platform is absent (base
	// defines different platforms than the child uses), skip the merge
	// but still nil the map so it doesn't leak into mergeBaseIntoChild.
	// When ForgePlatform is empty (e.g., CLI validate paths), no forge
	// block can match; the map is still niled. This intentionally
	// discards unresolvable base forge config — the child's own
	// ResolveForge("") would also be a no-op, and keeping the base's
	// forge map around would violate the mergeBaseIntoChild precondition.
	if base.Forge != nil && opts.ForgePlatform != "" {
		// Unlike a base, the agent's own harness must configure the
		// platform, as ResolveForge requires of it without a block.
		if !isBase {
			if _, err := base.forgeConfigFor(opts.ForgePlatform); err != nil {
				return fmt.Errorf("%s: %w", forge, err)
			}
		}
		if fc, ok := base.Forge[opts.ForgePlatform]; ok && fc != nil {
			if err := mergeForgeConfig(base, fc); err != nil {
				return fmt.Errorf("%s: forge.%s: %w", forge, opts.ForgePlatform, err)
			}
		}
	}
	base.Forge = nil

	// Resolve overlays: evaluate CEL conditions and merge matching
	// entries into top-level fields.
	if len(base.Overlays) > 0 {
		if err := ValidateOverlayRunnerSecretRefs(base.Overlays, opts.RunnerSecretNames); err != nil {
			return fmt.Errorf("%s: %w", invalid, err)
		}
		if err := base.ResolveOverlays(opts.Event, opts.ForgePlatform, opts.Config); err != nil {
			return fmt.Errorf("%s: %w", resolving, err)
		}
	}
	base.Overlays = nil

	return nil
}

// fetchBaseURL fetches a URL-referenced base harness using the ADR-0038 infrastructure.
func fetchBaseURL(ctx context.Context, rawURL string, allowlist []string, opts ComposeOpts) (Dependency, []byte, error) {
	cleanURL, expectedHash, hasHash := ParseIntegrityHash(rawURL)
	if !hasHash {
		return Dependency{}, nil, fmt.Errorf("base URL must include #sha256=... integrity hash: %s", cleanURL)
	}
	if !strings.HasPrefix(cleanURL, "https://") {
		return Dependency{}, nil, fmt.Errorf("base URL scheme must be https: %s", cleanURL)
	}

	// Check allowlist
	allowedBy := matchingAllowedPrefix(cleanURL, allowlist)
	if allowedBy == "" {
		return Dependency{}, nil, fmt.Errorf("base URL %q is not in allowed_remote_resources", cleanURL)
	}

	// Check cache
	content, entry, err := fetch.CacheGet(opts.WorkspaceRoot, expectedHash)
	if err != nil {
		return Dependency{}, nil, fmt.Errorf("cache lookup for base: %w", err)
	}

	cacheHit := content != nil
	fetchedAt := time.Now().UTC()

	if content == nil {
		// Offline mode check
		if opts.FetchPolicy.Offline {
			return Dependency{}, nil, fmt.Errorf("base URL %s not in cache and offline mode is enabled", cleanURL)
		}

		// Fetch
		content, err = fetch.FetchURL(ctx, cleanURL, opts.FetchPolicy)
		if err != nil {
			return Dependency{}, nil, fmt.Errorf("fetching base from %s: %w", cleanURL, err)
		}

		// Verify integrity
		actualHash := fetch.ComputeSHA256(content)
		if actualHash != expectedHash {
			return Dependency{}, nil, fmt.Errorf("base integrity check failed for %s: expected %s, got %s", cleanURL, expectedHash, actualHash)
		}

		// Cache
		if err := fetch.CachePut(opts.WorkspaceRoot, cleanURL, content); err != nil {
			return Dependency{}, nil, fmt.Errorf("caching base: %w", err)
		}
	} else {
		fetchedAt = entry.FetchTime
	}

	// Audit log
	if opts.AuditLogPath != "" {
		if err := fetch.AppendFetchAudit(opts.AuditLogPath, fetch.FetchAuditEntry{
			TraceID:   opts.TraceID,
			FetchTime: fetchedAt,
			URL:       cleanURL,
			SHA256:    expectedHash,
			FetchType: "static",
			AllowedBy: allowedBy,
			CacheHit:  cacheHit,
		}); err != nil {
			return Dependency{}, nil, fmt.Errorf("writing fetch audit log: %w", err)
		}
	}

	// Compute local path
	cachePath, err := fetch.CachePath(opts.WorkspaceRoot, expectedHash)
	if err != nil {
		return Dependency{}, nil, fmt.Errorf("computing cache path: %w", err)
	}
	localPath := filepath.Join(cachePath, "content")

	dep := Dependency{
		Field:     "base",
		URL:       cleanURL,
		LocalPath: localPath,
		SHA256:    expectedHash,
		FetchedAt: fetchedAt,
		CacheHit:  cacheHit,
		Type:      "file",
	}

	return dep, content, nil
}

// parseHarnessContent parses harness YAML content without validation. It
// delegates to parseRaw so URL-fetched base layers pass the same
// schema_version check as every other parse path (ADR 0127 Decision 1);
// loadBaseChain wraps the returned error with the base reference.
func parseHarnessContent(content []byte) (*Harness, error) {
	return parseRaw(content)
}

// matchingAllowedPrefix checks if a URL matches any prefix in the allowlist.
// Returns the matching prefix or "" if none match.
func matchingAllowedPrefix(rawURL string, allowlist []string) string {
	return MatchingAllowedPrefixInList(rawURL, allowlist)
}

// mergeBaseIntoChild merges base harness fields into child harness.
// Child values override base values following ADR-0045 merge rules:
//   - Scalars: child overrides if non-zero
//   - Slices (skills, plugins, providers, api_servers): base +
//     child (concatenated; plugins must still have distinct basenames,
//     which Validate enforces after the merge)
//   - Maps (runner_env, privilege_levels): base merged with child; child keys win
//   - Pointer struct (validation_loop): field-level merge; child non-zero wins
//   - Pointer struct (security): child replaces if non-nil
//   - host_files: concatenated with last-writer-wins dedup by Dest
//   - allowed_remote_resources: NOT merged (security; child must declare its own)
//
// Precondition: base.Forge and base.Overlays must be nil (already resolved
// by resolveBaseForgeAndOverlays in loadBaseChain). This ensures base forge
// and overlay values participate in the merge as top-level fields, not as
// forge/overlay blocks that would compete with the child's own forge/overlay
// values during the final ResolveForge/ResolveOverlays (#6798).
//
// It returns mergeSkills' error for a map-form child skill that matches
// more than one pinned-URL base skill.
func mergeBaseIntoChild(base, child *Harness) error {
	// Enforce precondition: base must be flat (forge/overlays resolved).
	if base.Forge != nil || base.Overlays != nil {
		panic("mergeBaseIntoChild: base.Forge and base.Overlays must be nil (call resolveBaseForgeAndOverlays first)")
	}

	// Propagate the forge deprecation marker: the base chain's layers had
	// their forge maps consumed by resolveBaseForgeAndOverlays, so the
	// marker is the only trace left for Lint().
	if base.hadForgeBeforeResolve {
		child.hadForgeBeforeResolve = true
	}
	child.mergeDeclaredEnv(base)

	// GITHUB_ISSUE_URL diagnostics (#8742): record the child's own before
	// base fields are merged into its top level, then append the base's
	// under a "base." prefix. The base was flattened, so its snapshot is
	// the only trace of its forge variants and overlays, and the prefix
	// keeps its overlay indices distinct from the child's.
	child.captureDeprecatedIssueURL()
	for _, d := range base.lintDeprecatedIssueURL() {
		d.Field = "base." + d.Field
		child.issueURLDiags = append(child.issueURLDiags, d)
	}
	for key := range base.baseForgePlatforms {
		if child.baseForgePlatforms == nil {
			child.baseForgePlatforms = make(map[string]bool)
		}
		child.baseForgePlatforms[key] = true
	}

	// Field-type violations (ADR 0127 Decision 3, #8723): the same split —
	// the child's own capture before base fields are merged into its top
	// level, then the base's snapshot appended under a "base." prefix,
	// which keeps its overlay indices distinct from the child's.
	child.captureFieldTypeViolations()
	for _, d := range base.lintFieldTypes() {
		d.Field = "base." + d.Field
		child.fieldTypeDiags = append(child.fieldTypeDiags, d)
	}

	// Scalars: child overrides if non-zero
	if child.Agent == "" {
		child.Agent = base.Agent
	}
	if child.Doc == "" {
		child.Doc = base.Doc
	}
	if child.Description == "" {
		child.Description = base.Description
	}
	if child.Role == "" {
		child.Role = base.Role
	}
	if child.Slug == "" {
		child.Slug = base.Slug
	}
	// SchemaVersion (ADR 0127): deliberately not inherited. The merged
	// harness keeps the child's own declaration — an absent child stays
	// absent, which spells version 1, the same effective version
	// checkSchemaVersionsCompose (already run at both merge sites,
	// LoadWithBase and loadBaseChain) required the base to match. ADR 0127
	// Decision 1 defers cross-version behavior to an explicit compatibility
	// rule, so an explicit base declaration is never copied onto an absent
	// child. Forge-path counterpart check (harness-composition invariant):
	// schema_version is top-level only and not a ForgeConfig field — the
	// same asymmetry as privilege_levels — so mergeForgeConfig needs no
	// matching slot.
	if child.Image == "" {
		child.Image = base.Image
	}
	if child.Policy == "" {
		child.Policy = base.Policy
	}
	if child.Model == "" {
		child.Model = base.Model
	}
	if child.Effort == "" {
		child.Effort = base.Effort
	}
	if child.Trigger == "" {
		child.Trigger = base.Trigger
	}
	// InputSource (#9509) inherits only when the base declares external, so
	// a base keeps its children external unless they say otherwise, but a
	// base that declares maintainer cannot override FULLSEND_INPUT_SOURCE
	// for a child that leaves the field unset. Top level only, not a
	// ForgeConfig field, so mergeForgeConfig needs no matching slot.
	if child.InputSource == "" && base.InputSource == InputSourceExternal {
		child.InputSource = base.InputSource
	}
	if child.PreScript == "" {
		child.PreScript = base.PreScript
	}
	if child.PostScript == "" {
		child.PostScript = base.PostScript
	}
	if strings.TrimSpace(child.PreflightCheck) == "" {
		child.PreflightCheck = base.PreflightCheck
	}
	if child.AgentInput == "" {
		child.AgentInput = base.AgentInput
	}
	if child.TimeoutMinutes == 0 {
		child.TimeoutMinutes = base.TimeoutMinutes
	}
	if child.SandboxTimeoutSeconds == 0 {
		child.SandboxTimeoutSeconds = base.SandboxTimeoutSeconds
	}
	// ReadonlyRepo inherits like the other scalars, so a base that makes the
	// checkout read-only keeps it read-only (#7360). It is a pointer so that
	// a child's explicit false is a value that wins, not an unset field.
	if child.ReadonlyRepo == nil {
		child.ReadonlyRepo = base.ReadonlyRepo
	}

	// Skills: base + child with child-overrides-base by skill identity
	// (declared SKILL.md name, else basename). A child skill whose identity
	// matches a base skill replaces the base entry. This allows child
	// harnesses to override built-in skills via base: composition.
	if base.Skills != nil || child.Skills != nil {
		skills, err := mergeSkills(base.Skills, child.Skills)
		if err != nil {
			return err
		}
		child.Skills = skills
	}
	if base.Plugins != nil {
		merged := make([]PluginSpec, 0, len(base.Plugins)+len(child.Plugins))
		merged = append(merged, base.Plugins...)
		merged = append(merged, child.Plugins...)
		child.Plugins = merged
	}
	if base.Providers != nil {
		merged := make([]string, 0, len(base.Providers)+len(child.Providers))
		merged = append(merged, base.Providers...)
		merged = append(merged, child.Providers...)
		child.Providers = merged
	}
	if base.OpenShell != nil && len(base.OpenShell.Profiles) > 0 {
		if child.OpenShell == nil {
			child.OpenShell = &OpenShellConfig{}
		}
		merged := make([]string, 0, len(base.OpenShell.Profiles)+len(child.OpenShell.Profiles))
		merged = append(merged, base.OpenShell.Profiles...)
		merged = append(merged, child.OpenShell.Profiles...)
		child.OpenShell.Profiles = merged
	}
	// AllowedRemoteResources, AllowRuntimeFetch, and MaxRuntimeFetches are
	// NOT merged from base harnesses to prevent privilege escalation: a base
	// cannot inject arbitrary URL prefixes or enable runtime fetching in the
	// child. The child must declare its own allowlist and fetch settings.
	// AllowForgeWrite (#9509) is not merged for the same reason: a base
	// cannot grant an external-input child a forge-write provider.
	// AllowCIVariableCredential is not merged either, so a base cannot
	// silence the GitLab CI/CD-variable credential warning.
	if base.APIServers != nil {
		merged := make([]APIServer, 0, len(base.APIServers)+len(child.APIServers))
		merged = append(merged, base.APIServers...)
		merged = append(merged, child.APIServers...)
		child.APIServers = merged
	}

	// HostFiles: concatenated with last-writer-wins dedup by Dest
	if base.HostFiles != nil {
		child.HostFiles = mergeHostFiles(base.HostFiles, child.HostFiles)
	}

	// RunnerEnv: merge maps, child keys win
	if base.RunnerEnv != nil {
		merged := make(map[string]string, len(base.RunnerEnv)+len(child.RunnerEnv))
		for k, v := range base.RunnerEnv {
			merged[k] = v
		}
		for k, v := range child.RunnerEnv {
			merged[k] = v
		}
		child.RunnerEnv = merged
	}

	// PrivilegeLevels: merge maps, child keys win. A child can override a
	// single stage (e.g. runtime: read) while inheriting the base default.
	if base.PrivilegeLevels != nil {
		merged := make(map[string]string, len(base.PrivilegeLevels)+len(child.PrivilegeLevels))
		for k, v := range base.PrivilegeLevels {
			merged[k] = v
		}
		for k, v := range child.PrivilegeLevels {
			merged[k] = v
		}
		child.PrivilegeLevels = merged
	}

	// Env: merge sub-maps independently, child keys win (ADR 0055)
	if base.Env != nil {
		if child.Env == nil {
			child.Env = &EnvConfig{}
		}
		child.Env.mergeEnvFrom(base.Env, false)
	}

	// ValidationLoop: field-level merge (child non-zero wins, base fills
	// gaps). A child that sets only schema still inherits script,
	// max_iterations, feedback_mode, and preflight_check from the base.
	child.ValidationLoop = mergeValidationLoop(base.ValidationLoop, child.ValidationLoop)
	// Security: child inherits base's config if nil. Note that a base harness
	// (even integrity-pinned) could set fail_mode: open. Child authors must
	// explicitly set their own security block to prevent inheriting a weaker posture.
	if child.Security == nil {
		child.Security = base.Security
	}
	return nil
}

// isFullsendCachePath reports whether p is a path already inside fullsend's
// own content-addressed cache (<workspaceRoot>/.fullsend-cache/...), as
// opposed to a path written directly into untrusted harness content. Used by
// resolveBaseScripts, resolveBaseResources, and resolveBaseHostFiles to
// decide which values are safe to skip (already resolved by an earlier step)
// versus which must still be rejected by validateBaseRelPath: an arbitrary
// host path in an exec field runs on the host via exec.Command, and one in
// agent/policy/host_files is read on the host and becomes the literal agent
// definition, sandbox policy, or an uploaded sandbox file — letting either
// come from an untrusted path is a code-execution or disclosure risk, not
// just a resolution bug.
//
// Both p and workspaceRoot are resolved to absolute paths before comparison
// so that cache paths are recognized regardless of whether WorkspaceRoot was
// absolute or relative. When WorkspaceRoot is relative (e.g., "." in dispatch),
// CachePath returns a relative path like ".fullsend-cache/resources/sha256/
// <hash>/content"; without absolute resolution the old filepath.IsAbs guard
// would reject it, causing a spurious re-fetch attempt against the SourceURL.
func isFullsendCachePath(p, workspaceRoot string) bool {
	if p == "" || workspaceRoot == "" {
		return false
	}
	absP, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	absCache, err := filepath.Abs(filepath.Join(workspaceRoot, ".fullsend-cache"))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absCache, absP)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveBaseScripts fetches script fields from a URL-referenced base harness.
// For each script field (pre_script, post_script, validation_loop.script,
// api_servers[].script) that is a non-empty relative path, the script's
// containing directory is fetched (via git sparse checkout) so that companion
// files are co-located at the BASH_SOURCE-relative path. When the URL cannot
// be parsed for directory-level fetching (e.g., non-raw.githubusercontent.com
// URLs), the script is fetched as a single file via fetchBaseFile as a
// fallback. validation_loop.schema is always fetched as a single file via
// fetchBaseFile. Forge-level scripts are also resolved. agent_input is
// excluded because runtime treats it as a directory (uploaded recursively).
//
// A field is skipped (left unchanged) when it's a URL or already resolved to
// a path inside fullsend's own cache (see isFullsendCachePath) — both cases
// mean an earlier step already handled it. Any other absolute path is
// untrusted and is rejected by validateBaseRelPath, since these fields run or
// are planned to run on the host, not just read as data.
//
// Returns additional dependencies for the fetched scripts.
func resolveBaseScripts(ctx context.Context, base *Harness, baseURL string, allowlist []string, opts ComposeOpts) ([]Dependency, error) {
	// Script paths in harness YAMLs are relative to the scaffold root (the
	// parent of the harness/ directory), not the YAML file. Use
	// urlParentDirPrefix to match the local resolution behavior where
	// ResolveRelativeTo is called with absFullsendDir (the workspace root).
	baseURLDir := urlParentDirPrefix(baseURL)
	if baseURLDir == "" {
		return nil, fmt.Errorf("cannot determine directory from base URL")
	}

	var deps []Dependency

	// agent_input is excluded: runtime treats it as a directory (uploaded
	// recursively), so single-file fetch is not appropriate.
	type scriptField struct {
		name string
		ptr  *string
	}
	scriptFields := []scriptField{
		{"pre_script", &base.PreScript},
		{"post_script", &base.PostScript},
	}
	// Top-level API server scripts are planned to run on the host like
	// pre_script, so they get the same fetch treatment. Without this the
	// merged harness keeps the relative path, which ResolveRelativeTo then
	// resolves against the local .fullsend directory instead of the base's
	// source.
	for i := range base.APIServers {
		scriptFields = append(scriptFields, scriptField{
			fmt.Sprintf("api_servers[%d].script", i), &base.APIServers[i].Script,
		})
	}

	for _, f := range scriptFields {
		if *f.ptr == "" || IsURL(*f.ptr) || isFullsendCachePath(*f.ptr, opts.WorkspaceRoot) {
			continue
		}
		if err := validateBaseRelPath(f.name, *f.ptr); err != nil {
			return nil, err
		}
		dep, cachePath, err := fetchBaseScriptOrDir(ctx, f.name, baseURLDir, *f.ptr, allowlist, opts)
		if err != nil {
			return nil, err
		}
		*f.ptr = cachePath
		deps = append(deps, dep)
	}

	if base.ValidationLoop != nil && base.ValidationLoop.Script != "" && !IsURL(base.ValidationLoop.Script) && !isFullsendCachePath(base.ValidationLoop.Script, opts.WorkspaceRoot) {
		if err := validateBaseRelPath("validation_loop.script", base.ValidationLoop.Script); err != nil {
			return nil, err
		}
		dep, cachePath, err := fetchBaseScriptOrDir(ctx, "validation_loop.script", baseURLDir, base.ValidationLoop.Script, allowlist, opts)
		if err != nil {
			return nil, err
		}
		base.ValidationLoop.Script = cachePath
		deps = append(deps, dep)
	}
	if base.ValidationLoop != nil && base.ValidationLoop.Schema != "" && !IsURL(base.ValidationLoop.Schema) && !isFullsendCachePath(base.ValidationLoop.Schema, opts.WorkspaceRoot) {
		if err := validateBaseRelPath("validation_loop.schema", base.ValidationLoop.Schema); err != nil {
			return nil, err
		}
		dep, cachePath, err := fetchBaseFile(ctx, "validation_loop.schema", baseURLDir, base.ValidationLoop.Schema, allowlist, opts, "resource", false)
		if err != nil {
			return nil, err
		}
		base.ValidationLoop.Schema = cachePath
		deps = append(deps, dep)
	}

	if fc := base.Forge[opts.ForgePlatform]; fc != nil {
		platform := opts.ForgePlatform
		forgeScripts := []struct {
			name string
			ptr  *string
		}{
			{fmt.Sprintf("forge.%s.pre_script", platform), &fc.PreScript},
			{fmt.Sprintf("forge.%s.post_script", platform), &fc.PostScript},
		}
		for _, f := range forgeScripts {
			if *f.ptr == "" || IsURL(*f.ptr) || isFullsendCachePath(*f.ptr, opts.WorkspaceRoot) {
				continue
			}
			if err := validateBaseRelPath(f.name, *f.ptr); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseScriptOrDir(ctx, f.name, baseURLDir, *f.ptr, allowlist, opts)
			if err != nil {
				return nil, err
			}
			*f.ptr = cachePath
			deps = append(deps, dep)
		}
		if fc.Policy != "" && !IsURL(fc.Policy) && !isFullsendCachePath(fc.Policy, opts.WorkspaceRoot) {
			fieldName := fmt.Sprintf("forge.%s.policy", platform)
			if err := validateBaseRelPath(fieldName, fc.Policy); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, fc.Policy, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			fc.Policy = cachePath
			deps = append(deps, dep)
		}
		if fc.ValidationLoop != nil && fc.ValidationLoop.Script != "" && !IsURL(fc.ValidationLoop.Script) && !isFullsendCachePath(fc.ValidationLoop.Script, opts.WorkspaceRoot) {
			fieldName := fmt.Sprintf("forge.%s.validation_loop.script", platform)
			if err := validateBaseRelPath(fieldName, fc.ValidationLoop.Script); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseScriptOrDir(ctx, fieldName, baseURLDir, fc.ValidationLoop.Script, allowlist, opts)
			if err != nil {
				return nil, err
			}
			fc.ValidationLoop.Script = cachePath
			deps = append(deps, dep)
		}
		if fc.ValidationLoop != nil && fc.ValidationLoop.Schema != "" && !IsURL(fc.ValidationLoop.Schema) && !isFullsendCachePath(fc.ValidationLoop.Schema, opts.WorkspaceRoot) {
			fieldName := fmt.Sprintf("forge.%s.validation_loop.schema", platform)
			if err := validateBaseRelPath(fieldName, fc.ValidationLoop.Schema); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, fc.ValidationLoop.Schema, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			fc.ValidationLoop.Schema = cachePath
			deps = append(deps, dep)
		}
	}

	// Overlay-level scripts: same fetch treatment as forge-level scripts.
	// Each overlay entry embeds a ForgeConfig whose script, policy, and
	// validation_loop fields may contain relative paths from the base URL.
	for _, i := range opts.overlaysToFetch(base) {
		oc := &base.Overlays[i].ForgeConfig
		overlayScripts := []struct {
			name string
			ptr  *string
		}{
			{fmt.Sprintf("overlays[%d].pre_script", i), &oc.PreScript},
			{fmt.Sprintf("overlays[%d].post_script", i), &oc.PostScript},
		}
		for _, f := range overlayScripts {
			if *f.ptr == "" || IsURL(*f.ptr) || isFullsendCachePath(*f.ptr, opts.WorkspaceRoot) {
				continue
			}
			if err := validateBaseRelPath(f.name, *f.ptr); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseScriptOrDir(ctx, f.name, baseURLDir, *f.ptr, allowlist, opts)
			if err != nil {
				return nil, err
			}
			*f.ptr = cachePath
			deps = append(deps, dep)
		}
		if oc.Policy != "" && !IsURL(oc.Policy) && !isFullsendCachePath(oc.Policy, opts.WorkspaceRoot) {
			fieldName := fmt.Sprintf("overlays[%d].policy", i)
			if err := validateBaseRelPath(fieldName, oc.Policy); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, oc.Policy, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			oc.Policy = cachePath
			deps = append(deps, dep)
		}
		if oc.ValidationLoop != nil && oc.ValidationLoop.Script != "" && !IsURL(oc.ValidationLoop.Script) && !isFullsendCachePath(oc.ValidationLoop.Script, opts.WorkspaceRoot) {
			fieldName := fmt.Sprintf("overlays[%d].validation_loop.script", i)
			if err := validateBaseRelPath(fieldName, oc.ValidationLoop.Script); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseScriptOrDir(ctx, fieldName, baseURLDir, oc.ValidationLoop.Script, allowlist, opts)
			if err != nil {
				return nil, err
			}
			oc.ValidationLoop.Script = cachePath
			deps = append(deps, dep)
		}
		if oc.ValidationLoop != nil && oc.ValidationLoop.Schema != "" && !IsURL(oc.ValidationLoop.Schema) && !isFullsendCachePath(oc.ValidationLoop.Schema, opts.WorkspaceRoot) {
			fieldName := fmt.Sprintf("overlays[%d].validation_loop.schema", i)
			if err := validateBaseRelPath(fieldName, oc.ValidationLoop.Schema); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, oc.ValidationLoop.Schema, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			oc.ValidationLoop.Schema = cachePath
			deps = append(deps, dep)
		}
	}

	// agent_input is a directory at runtime (uploaded recursively) and cannot
	// be fetched as a single file from a URL. Clear it so it doesn't resolve
	// against the child's local directory where it won't exist.
	if base.AgentInput != "" {
		base.AgentInput = ""
	}

	return deps, nil
}

// resolveBaseResources fetches declarative resource fields (agent, policy,
// skills) from a URL-referenced base harness. For agent and policy (single
// files), the file is fetched, cached content-addressed, and the field is
// rewritten to the local cache path. For skills (directories), SKILL.md is
// fetched and cached as a directory via CachePutDir, and the field is
// rewritten to the cache tree directory. Fields that are already URLs or
// already resolved to a path inside fullsend's own cache (see
// isFullsendCachePath) are left unchanged — an earlier step already handled
// them. Any other absolute path is untrusted and is rejected by
// validateBaseRelPath: agent/policy content is read on the host and used as
// the literal agent definition / sandbox policy, so an arbitrary host path
// here is a disclosure risk, not just a resolution bug.
func resolveBaseResources(ctx context.Context, base *Harness, baseURL string, allowlist []string, opts ComposeOpts) ([]Dependency, error) {
	baseURLDir := urlParentDirPrefix(baseURL)
	if baseURLDir == "" {
		return nil, fmt.Errorf("cannot determine directory from base URL")
	}

	var deps []Dependency

	fileFields := []struct {
		name string
		ptr  *string
	}{
		{"agent", &base.Agent},
		{"policy", &base.Policy},
	}

	for _, f := range fileFields {
		if *f.ptr == "" || IsURL(*f.ptr) || isFullsendCachePath(*f.ptr, opts.WorkspaceRoot) {
			continue
		}
		if err := validateBaseRelPath(f.name, *f.ptr); err != nil {
			return nil, err
		}
		dep, cachePath, err := fetchBaseFile(ctx, f.name, baseURLDir, *f.ptr, allowlist, opts, "resource", false)
		if err != nil {
			return nil, err
		}
		*f.ptr = cachePath
		deps = append(deps, dep)
	}

	for i, skill := range base.Skills {
		if skill.Source != "" && !IsURL(skill.Source) && !isFullsendCachePath(skill.Source, opts.WorkspaceRoot) {
			fieldName := fmt.Sprintf("skills[%d]", i)
			if err := validateBaseRelPath(fieldName, skill.Source); err != nil {
				return nil, err
			}
			dep, localDir, err := fetchBaseSkill(ctx, fieldName, baseURLDir, skill.Source, allowlist, opts)
			if err != nil {
				return nil, err
			}
			base.Skills[i].Source = localDir
			deps = append(deps, dep)
		}

		for key, val := range skill.Overrides {
			if val == nil || *val == "" || IsURL(*val) || isFullsendCachePath(*val, opts.WorkspaceRoot) {
				continue
			}
			overrideField := fmt.Sprintf("skills[%d].overrides[%s]", i, key)
			if err := validateBaseRelPath(overrideField, *val); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, overrideField, baseURLDir, *val, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			resolved := cachePath
			base.Skills[i].Overrides[key] = &resolved
			deps = append(deps, dep)
		}
	}

	// Forge-specific skills: same fetch treatment as top-level skills.
	// resolveBaseScripts already handles forge scripts and forge policy;
	// skills are directories (fetched via fetchBaseSkill) and belong here.
	if fc := base.Forge[opts.ForgePlatform]; fc != nil {
		platform := opts.ForgePlatform
		for i, skill := range fc.Skills {
			if skill.Source != "" && !IsURL(skill.Source) && !isFullsendCachePath(skill.Source, opts.WorkspaceRoot) {
				fieldName := fmt.Sprintf("forge.%s.skills[%d]", platform, i)
				if err := validateBaseRelPath(fieldName, skill.Source); err != nil {
					return nil, err
				}
				dep, localDir, err := fetchBaseSkill(ctx, fieldName, baseURLDir, skill.Source, allowlist, opts)
				if err != nil {
					return nil, err
				}
				fc.Skills[i].Source = localDir
				deps = append(deps, dep)
			}

			for key, val := range skill.Overrides {
				if val == nil || *val == "" || IsURL(*val) || isFullsendCachePath(*val, opts.WorkspaceRoot) {
					continue
				}
				overrideField := fmt.Sprintf("forge.%s.skills[%d].overrides[%s]", platform, i, key)
				if err := validateBaseRelPath(overrideField, *val); err != nil {
					return nil, err
				}
				dep, cachePath, err := fetchBaseFile(ctx, overrideField, baseURLDir, *val, allowlist, opts, "resource", false)
				if err != nil {
					return nil, err
				}
				resolved := cachePath
				fc.Skills[i].Overrides[key] = &resolved
				deps = append(deps, dep)
			}
		}
	}

	// Overlay-specific skills: same fetch treatment as forge-specific skills.
	for _, i := range opts.overlaysToFetch(base) {
		oc := &base.Overlays[i].ForgeConfig
		for j, skill := range oc.Skills {
			if skill.Source != "" && !IsURL(skill.Source) && !isFullsendCachePath(skill.Source, opts.WorkspaceRoot) {
				fieldName := fmt.Sprintf("overlays[%d].skills[%d]", i, j)
				if err := validateBaseRelPath(fieldName, skill.Source); err != nil {
					return nil, err
				}
				dep, localDir, err := fetchBaseSkill(ctx, fieldName, baseURLDir, skill.Source, allowlist, opts)
				if err != nil {
					return nil, err
				}
				oc.Skills[j].Source = localDir
				deps = append(deps, dep)
			}

			for key, val := range skill.Overrides {
				if val == nil || *val == "" || IsURL(*val) || isFullsendCachePath(*val, opts.WorkspaceRoot) {
					continue
				}
				overrideField := fmt.Sprintf("overlays[%d].skills[%d].overrides[%s]", i, j, key)
				if err := validateBaseRelPath(overrideField, *val); err != nil {
					return nil, err
				}
				dep, cachePath, err := fetchBaseFile(ctx, overrideField, baseURLDir, *val, allowlist, opts, "resource", false)
				if err != nil {
					return nil, err
				}
				resolved := cachePath
				oc.Skills[j].Overrides[key] = &resolved
				deps = append(deps, dep)
			}
		}
	}

	return deps, nil
}

// resolveBaseHostFiles fetches host_files with relative src paths from a
// URL-referenced base harness. For each host_files entry whose src is a
// non-empty relative path (not a ${VAR} reference, URL, or a path already
// resolved into fullsend's own cache — see isFullsendCachePath), the file is
// fetched from the base URL's directory, cached content-addressed, and the
// src field is rewritten to the local cache path. This ensures host_files
// inherited through base: composition resolve correctly at sandbox setup
// time, the same way scripts and resources do. Any other absolute src is
// untrusted and rejected: host_files are read on the host and uploaded into
// the sandbox, so an arbitrary host path here is a disclosure risk.
func resolveBaseHostFiles(ctx context.Context, base *Harness, baseURL string, allowlist []string, opts ComposeOpts) ([]Dependency, error) {
	baseURLDir := urlParentDirPrefix(baseURL)
	if baseURLDir == "" {
		return nil, fmt.Errorf("cannot determine directory from base URL")
	}

	var deps []Dependency

	for i := range base.HostFiles {
		src := base.HostFiles[i].Src
		if src == "" || strings.Contains(src, "${") || IsURL(src) || isFullsendCachePath(src, opts.WorkspaceRoot) {
			continue
		}
		fieldName := fmt.Sprintf("host_files[%d].src", i)
		if err := validateBaseRelPath(fieldName, src); err != nil {
			return nil, err
		}
		dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, src, allowlist, opts, "resource", false)
		if err != nil {
			return nil, err
		}
		base.HostFiles[i].Src = cachePath
		deps = append(deps, dep)
	}

	// Forge-specific host_files: same fetch treatment as top-level
	// host_files. Entries with ${VAR} expansion are left unchanged
	// (resolved at bootstrap time on the host).
	if fc := base.Forge[opts.ForgePlatform]; fc != nil {
		platform := opts.ForgePlatform
		for i := range fc.HostFiles {
			src := fc.HostFiles[i].Src
			if src == "" || strings.Contains(src, "${") || IsURL(src) || isFullsendCachePath(src, opts.WorkspaceRoot) {
				continue
			}
			fieldName := fmt.Sprintf("forge.%s.host_files[%d].src", platform, i)
			if err := validateBaseRelPath(fieldName, src); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, src, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			fc.HostFiles[i].Src = cachePath
			deps = append(deps, dep)
		}
	}

	// Overlay-specific host_files: same fetch treatment as forge-specific
	// host_files. Entries with ${VAR} expansion are left unchanged.
	for _, i := range opts.overlaysToFetch(base) {
		oc := &base.Overlays[i].ForgeConfig
		for j := range oc.HostFiles {
			src := oc.HostFiles[j].Src
			if src == "" || strings.Contains(src, "${") || IsURL(src) || isFullsendCachePath(src, opts.WorkspaceRoot) {
				continue
			}
			fieldName := fmt.Sprintf("overlays[%d].host_files[%d].src", i, j)
			if err := validateBaseRelPath(fieldName, src); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, src, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			oc.HostFiles[j].Src = cachePath
			deps = append(deps, dep)
		}
	}

	return deps, nil
}

// resolveBaseProfiles fetches profile files with relative paths from a
// URL-referenced base harness. For each openshell.profiles entry that is a
// non-empty relative path (not a URL or already-cached path), the file is
// fetched from the base URL's directory, cached content-addressed, and the
// entry is rewritten to the local cache path.
func resolveBaseProfiles(ctx context.Context, base *Harness, baseURL string, allowlist []string, opts ComposeOpts) ([]Dependency, error) {
	hasTopLevel := base.OpenShell != nil && len(base.OpenShell.Profiles) > 0
	hasForge := false
	if fc := base.Forge[opts.ForgePlatform]; fc != nil && fc.OpenShell != nil && len(fc.OpenShell.Profiles) > 0 {
		hasForge = true
	}
	hasOverlay := false
	for _, oe := range base.Overlays {
		if oe.OpenShell != nil && len(oe.OpenShell.Profiles) > 0 {
			hasOverlay = true
			break
		}
	}
	if !hasTopLevel && !hasForge && !hasOverlay {
		return nil, nil
	}

	baseURLDir := urlParentDirPrefix(baseURL)
	if baseURLDir == "" {
		return nil, fmt.Errorf("cannot determine directory from base URL")
	}

	var deps []Dependency

	if base.OpenShell != nil {
		for i, p := range base.OpenShell.Profiles {
			if p == "" || IsURL(p) || isFullsendCachePath(p, opts.WorkspaceRoot) {
				continue
			}
			fieldName := fmt.Sprintf("openshell.profiles[%d]", i)
			if err := validateBaseRelPath(fieldName, p); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, p, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			base.OpenShell.Profiles[i] = cachePath
			deps = append(deps, dep)
		}
	}

	// Forge-specific profiles: same fetch treatment as top-level profiles.
	if fc := base.Forge[opts.ForgePlatform]; fc != nil && fc.OpenShell != nil {
		platform := opts.ForgePlatform
		for i, p := range fc.OpenShell.Profiles {
			if p == "" || IsURL(p) || isFullsendCachePath(p, opts.WorkspaceRoot) {
				continue
			}
			fieldName := fmt.Sprintf("forge.%s.openshell.profiles[%d]", platform, i)
			if err := validateBaseRelPath(fieldName, p); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, p, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			fc.OpenShell.Profiles[i] = cachePath
			deps = append(deps, dep)
		}
	}

	// Overlay-specific profiles: same fetch treatment as forge-specific profiles.
	for _, i := range opts.overlaysToFetch(base) {
		oc := &base.Overlays[i].ForgeConfig
		if oc.OpenShell == nil {
			continue
		}
		for j, p := range oc.OpenShell.Profiles {
			if p == "" || IsURL(p) || isFullsendCachePath(p, opts.WorkspaceRoot) {
				continue
			}
			fieldName := fmt.Sprintf("overlays[%d].openshell.profiles[%d]", i, j)
			if err := validateBaseRelPath(fieldName, p); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, p, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			oc.OpenShell.Profiles[j] = cachePath
			deps = append(deps, dep)
		}
	}

	return deps, nil
}

// resolveBaseProviders fetches provider files with relative paths from a
// URL-referenced base harness. For each providers entry that is a non-empty
// relative path (not a URL, already-cached path, or bare provider name),
// the file is fetched from the base URL's directory, cached
// content-addressed, and the entry is rewritten to the local cache path.
func resolveBaseProviders(ctx context.Context, base *Harness, baseURL string, allowlist []string, opts ComposeOpts) ([]Dependency, error) {
	hasTopLevel := len(base.Providers) > 0
	hasForge := false
	if fc := base.Forge[opts.ForgePlatform]; fc != nil && len(fc.Providers) > 0 {
		hasForge = true
	}
	hasOverlay := false
	for _, oe := range base.Overlays {
		if len(oe.Providers) > 0 {
			hasOverlay = true
			break
		}
	}
	if !hasTopLevel && !hasForge && !hasOverlay {
		return nil, nil
	}

	baseURLDir := urlParentDirPrefix(baseURL)
	if baseURLDir == "" {
		return nil, fmt.Errorf("cannot determine directory from base URL")
	}

	var deps []Dependency

	for i, p := range base.Providers {
		if p == "" || IsURL(p) || isFullsendCachePath(p, opts.WorkspaceRoot) {
			continue
		}
		if !IsProviderPath(p) {
			continue
		}
		fieldName := fmt.Sprintf("providers[%d]", i)
		if err := validateBaseRelPath(fieldName, p); err != nil {
			return nil, err
		}
		dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, p, allowlist, opts, "resource", false)
		if err != nil {
			return nil, err
		}
		base.Providers[i] = cachePath
		deps = append(deps, dep)
	}

	// Forge-specific providers: same fetch treatment as top-level providers.
	if fc := base.Forge[opts.ForgePlatform]; fc != nil {
		platform := opts.ForgePlatform
		for i, p := range fc.Providers {
			if p == "" || IsURL(p) || isFullsendCachePath(p, opts.WorkspaceRoot) {
				continue
			}
			if !IsProviderPath(p) {
				continue
			}
			fieldName := fmt.Sprintf("forge.%s.providers[%d]", platform, i)
			if err := validateBaseRelPath(fieldName, p); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, p, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			fc.Providers[i] = cachePath
			deps = append(deps, dep)
		}
	}

	// Overlay-specific providers: same fetch treatment as forge-specific providers.
	for _, i := range opts.overlaysToFetch(base) {
		oc := &base.Overlays[i].ForgeConfig
		for j, p := range oc.Providers {
			if p == "" || IsURL(p) || isFullsendCachePath(p, opts.WorkspaceRoot) {
				continue
			}
			if !IsProviderPath(p) {
				continue
			}
			fieldName := fmt.Sprintf("overlays[%d].providers[%d]", i, j)
			if err := validateBaseRelPath(fieldName, p); err != nil {
				return nil, err
			}
			dep, cachePath, err := fetchBaseFile(ctx, fieldName, baseURLDir, p, allowlist, opts, "resource", false)
			if err != nil {
				return nil, err
			}
			oc.Providers[j] = cachePath
			deps = append(deps, dep)
		}
	}

	return deps, nil
}

// resolveBasePlugins fetches plugin directories with relative paths from a
// URL-referenced base harness, following the same pattern as
// resolveBaseResources. Plugins are directories (fetched via
// fetchBasePlugin) rather than single files, and the fetched tree must be
// in one of the two runtime formats (pluginformat.DetectTree) — the same
// rule ValidateFilesExist applies to a local directory.
func resolveBasePlugins(ctx context.Context, base *Harness, baseURL string, allowlist []string, opts ComposeOpts) ([]Dependency, error) {
	if len(base.Plugins) == 0 {
		return nil, nil
	}

	baseURLDir := urlParentDirPrefix(baseURL)
	if baseURLDir == "" {
		return nil, fmt.Errorf("cannot determine directory from base URL")
	}

	var deps []Dependency

	for i, e := range base.Plugins {
		p := e.Path
		if p == "" || IsURL(p) || isFullsendCachePath(p, opts.WorkspaceRoot) {
			continue
		}
		fieldName := fmt.Sprintf("plugins[%d]", i)
		if err := validateBaseRelPath(fieldName, p); err != nil {
			return nil, err
		}
		if baseName := filepath.Base(p); !ValidPluginBasename(baseName) {
			return nil, fmt.Errorf("base %s path %q does not end in a valid plugin basename (allowed: a-z, A-Z, 0-9, _, -)", fieldName, p)
		}
		dep, localDir, err := fetchBasePlugin(ctx, fieldName, baseURLDir, p, allowlist, opts)
		if err != nil {
			return nil, err
		}
		base.Plugins[i].Path = localDir
		deps = append(deps, dep)
	}

	return deps, nil
}

// validateBaseRelPath validates that a relative path inherited from a URL base
// is safe to resolve. Rejects null bytes, query/fragment markers, URLs,
// absolute paths, and path traversal segments.
func validateBaseRelPath(field, val string) error {
	if strings.ContainsRune(val, 0) {
		return fmt.Errorf("base %s must not contain null bytes (got %q)", field, val)
	}
	if strings.ContainsAny(val, "?#") {
		return fmt.Errorf("base %s must not contain query or fragment markers (got %q)", field, val)
	}
	if IsURL(val) {
		return fmt.Errorf("base %s must be a relative path, not a URL (got %q)", field, val)
	}
	if filepath.IsAbs(val) {
		return fmt.Errorf("base %s must be a relative path, not an absolute path (got %q)", field, val)
	}
	for _, seg := range strings.Split(val, "/") {
		if seg == ".." {
			return fmt.Errorf("base %s must not contain path traversal segments (got %q)", field, val)
		}
	}
	return nil
}

// fetchBaseFile fetches a single file from a URL derived from the base
// harness's directory and the file's relative path. The file is cached
// content-addressed and the local cache path is returned. When executable
// is true, the cached file is chmod'd to 0o755. depType sets the audit log
// FetchType ("script" or "resource") and the Dependency.Type, except that a
// file served from a directory pin returns Type "directory" with the tree
// hash, so the lock keeps the pin it came from.
func fetchBaseFile(ctx context.Context, field, baseURLDir, relPath string, allowlist []string, opts ComposeOpts, depType string, executable bool) (Dependency, string, error) {
	fileURL := baseURLDir + relPath

	allowedBy := matchingAllowedPrefix(fileURL, allowlist)
	if allowedBy == "" {
		return Dependency{}, "", fmt.Errorf("base %s: URL %q is not in allowed_remote_resources", field, fileURL)
	}

	// A locked URL resolves to the content its lock entry pins, never to
	// whatever the URL index currently points at (#8979).
	if treePin, ok := opts.lockedDirPin(fileURL); ok {
		return fetchBaseFileFromPinnedTree(ctx, field, baseURLDir, relPath, allowedBy, allowlist, opts, depType, treePin, executable)
	}
	hash, indexHit := urlIndexLookup(opts.WorkspaceRoot, fileURL)
	if opts.bypassIndexKey(fileURL) {
		// --update re-resolves from the source, not the index (offline it
		// re-pins from the cache instead; see skipURLIndex); the fresh
		// entry this pass writes lets later forge passes take the hit
		// (bypassIndexKey).
		indexHit = false
	}
	lockedHash, locked := opts.lockedFilePin(fileURL)
	if locked {
		hash, indexHit = lockedHash, true
	}
	if indexHit {
		content, entry, err := fetch.CacheGet(opts.WorkspaceRoot, hash)
		if err == nil && content != nil {
			cachePath, cpErr := fetch.CachePath(opts.WorkspaceRoot, hash)
			if cpErr != nil {
				return Dependency{}, "", fmt.Errorf("base %s: computing cache path: %w", field, cpErr)
			}
			contentPath := filepath.Join(cachePath, "content")

			if executable {
				if chErr := os.Chmod(contentPath, 0o755); chErr != nil {
					return Dependency{}, "", fmt.Errorf("base %s: setting executable permission on cached file: %w", field, chErr)
				}
			}

			// Preserve the original file extension in the cache path so
			// downstream validators (e.g., Validate for openshell.profiles)
			// see the expected extension instead of bare "content".
			if ext := path.Ext(relPath); ext != "" {
				named, symErr := fetch.CacheNamedSymlink(contentPath, "content"+ext)
				if symErr != nil {
					return Dependency{}, "", fmt.Errorf("base %s: creating extension symlink: %w", field, symErr)
				}
				contentPath = named
			}

			if aErr := auditBaseFetch(opts, fileURL, hash, allowedBy, true, entry.FetchTime, depType); aErr != nil {
				return Dependency{}, "", aErr
			}

			return Dependency{
				Field:     field,
				URL:       fileURL,
				LocalPath: contentPath,
				SHA256:    hash,
				FetchedAt: entry.FetchTime,
				CacheHit:  true,
				Type:      depType,
			}, contentPath, nil
		}
	}

	if opts.FetchPolicy.Offline {
		if locked {
			return Dependency{}, "", opts.lockedNotCachedError(field, fileURL, lockedHash)
		}
		return Dependency{}, "", fmt.Errorf("base %s: URL %s not in cache and offline mode is enabled (%s)", field, fileURL, opts.offlineMissAdvice())
	}

	fetchFile := opts.FetchFile
	if fetchFile == nil {
		fetchFile = func(ctx context.Context, rawURL string) ([]byte, error) {
			return fetch.FetchURL(ctx, rawURL, opts.FetchPolicy)
		}
	}
	content, err := fetchFile(ctx, fileURL)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: fetching %s: %w", field, fileURL, err)
	}

	hash = fetch.ComputeSHA256(content)
	if err := opts.checkLockedHash(field, fileURL, lockedHash, hash); err != nil {
		return Dependency{}, "", err
	}

	if err := fetch.CachePut(opts.WorkspaceRoot, fileURL, content); err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: caching: %w", field, err)
	}

	cachePath, err := fetch.CachePath(opts.WorkspaceRoot, hash)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: computing cache path: %w", field, err)
	}
	contentPath := filepath.Join(cachePath, "content")

	if executable {
		if chErr := os.Chmod(contentPath, 0o755); chErr != nil {
			return Dependency{}, "", fmt.Errorf("base %s: setting executable permission: %w", field, chErr)
		}
	}

	// Preserve the original file extension (see cache-hit path above).
	if ext := path.Ext(relPath); ext != "" {
		named, symErr := fetch.CacheNamedSymlink(contentPath, "content"+ext)
		if symErr != nil {
			return Dependency{}, "", fmt.Errorf("base %s: creating extension symlink: %w", field, symErr)
		}
		contentPath = named
	}

	if iErr := urlIndexPut(opts.WorkspaceRoot, fileURL, hash); iErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: updating URL index: %w", field, iErr)
	}
	// The fresh entry is in: later forge passes take the hit (bypassIndexKey).
	opts.markIndexResolved(fileURL)

	fetchedAt := time.Now().UTC()
	if aErr := auditBaseFetch(opts, fileURL, hash, allowedBy, false, fetchedAt, depType); aErr != nil {
		return Dependency{}, "", aErr
	}

	return Dependency{
		Field:     field,
		URL:       fileURL,
		LocalPath: contentPath,
		SHA256:    hash,
		FetchedAt: fetchedAt,
		CacheHit:  false,
		Type:      depType,
	}, contentPath, nil
}

// fetchBaseFileFromPinnedTree serves relPath from the script directory tree
// its URL is pinned to. The lock keeps one entry per URL, so a file that is
// also a directory-fetched script carries the script's tree pin (#8979).
func fetchBaseFileFromPinnedTree(ctx context.Context, field, baseURLDir, relPath, allowedBy string, allowlist []string, opts ComposeOpts, depType, treeHash string, executable bool) (Dependency, string, error) {
	fileURL := baseURLDir + relPath
	dir, name := path.Dir(relPath), path.Base(relPath)

	treePath, entry, err := fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
	cacheHit := err == nil && treePath != ""
	if !cacheHit {
		if opts.FetchPolicy.Offline {
			return Dependency{}, "", opts.lockedNotCachedError(field, fileURL, treeHash)
		}
		_, parseErr := opts.parseRawURL(baseURLDir + dir)
		if dir == "." || parseErr != nil {
			return Dependency{}, "", fmt.Errorf("base %s: URL %s is pinned in the lock file to directory sha256=%s, which cannot be fetched from this URL (run %s to re-pin)", field, fileURL, treeHash, opts.lockUpdateCommand())
		}
		// fetchBaseScriptDirTree verifies the fetched tree against the pin.
		if _, _, err := fetchBaseScriptDirTree(ctx, field, baseURLDir+dir, fileURL, name, allowedBy, allowlist, opts); err != nil {
			return Dependency{}, "", err
		}
		treePath, entry, err = fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
		if err != nil {
			return Dependency{}, "", fmt.Errorf("base %s: reading directory sha256=%s for %s from cache: %w", field, treeHash, fileURL, err)
		}
		if treePath == "" {
			return Dependency{}, "", fmt.Errorf("base %s: directory sha256=%s for %s missing from cache after fetch", field, treeHash, fileURL)
		}
	}
	if dir != "." {
		if treePath, err = fetch.CacheNamedSymlink(treePath, path.Base(dir)); err != nil {
			return Dependency{}, "", fmt.Errorf("base %s: %w", field, err)
		}
	}
	contentPath := filepath.Join(treePath, name)
	if _, err := os.Stat(contentPath); err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: directory sha256=%s pinned for %s has no %s (run %s to re-pin)", field, treeHash, fileURL, name, opts.lockUpdateCommand())
	}
	if executable {
		if chErr := os.Chmod(contentPath, 0o755); chErr != nil {
			return Dependency{}, "", fmt.Errorf("base %s: setting executable permission on cached file: %w", field, chErr)
		}
	}
	if aErr := auditBaseFetch(opts, fileURL, treeHash, allowedBy, cacheHit, entry.FetchTime, depType); aErr != nil {
		return Dependency{}, "", aErr
	}
	return Dependency{
		Field:     field,
		URL:       fileURL,
		LocalPath: contentPath,
		SHA256:    treeHash,
		FetchedAt: entry.FetchTime,
		CacheHit:  cacheHit,
		Type:      "directory",
	}, contentPath, nil
}

// fetchBaseScriptOrDir attempts directory-level fetching for a script from a
// URL base so that companion files (helper scripts, Python tools, etc.) are
// co-located at the BASH_SOURCE-relative path. When the URL is a
// raw.githubusercontent.com URL, the script's containing directory is fetched
// via git sparse checkout. When the URL cannot be parsed for tree-level
// fetching, the function falls back to single-file fetching via fetchBaseFile.
func fetchBaseScriptOrDir(ctx context.Context, field, baseURLDir, relPath string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	fileURL := baseURLDir + relPath
	scriptDir := path.Dir(relPath)
	scriptName := path.Base(relPath)

	// Only attempt directory-level fetch when the script has a directory
	// component (e.g., "scripts/pre-code.sh", not just "pre-code.sh").
	if scriptDir != "." && scriptDir != "" {
		scriptDirURL := baseURLDir + scriptDir

		// Check directory cache — first via the directory key, then via the
		// file URL key (which also maps to the tree hash when directory-fetched).
		// The second lookup handles offline mode when the scriptdir: key was
		// evicted but the per-file URL index entry persists. A script URL
		// with a directory pin is looked up by that hash only, and one with
		// a file pin is served by the single-file path (#8979).
		var treeHashes []string
		dirPin, dirLocked := opts.lockedDirPin(fileURL)
		filePin, fileLocked := opts.lockedFilePin(fileURL)
		switch {
		case dirLocked:
			treeHashes = []string{dirPin}
		case fileLocked:
		default:
			// --update re-resolves from the source, not the index (offline
			// it re-pins from the cache instead; see skipURLIndex); the
			// fresh entries this pass writes let later forge passes take
			// the hits (bypassIndexKey).
			for _, cacheKey := range []string{"scriptdir:" + scriptDirURL, fileURL} {
				if opts.bypassIndexKey(cacheKey) {
					continue
				}
				if treeHash, indexHit := urlIndexLookup(opts.WorkspaceRoot, cacheKey); indexHit {
					treeHashes = append(treeHashes, treeHash)
				}
			}
		}
		for _, treeHash := range treeHashes {
			treePath, entry, err := fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
			if err != nil || treePath == "" {
				continue
			}
			treePath, err = fetch.CacheNamedSymlink(treePath, filepath.Base(scriptDir))
			if err != nil {
				return Dependency{}, "", fmt.Errorf("base %s: %w", field, err)
			}
			contentPath := filepath.Join(treePath, scriptName)
			if _, statErr := os.Stat(contentPath); statErr != nil {
				continue
			}
			allowedBy := matchingAllowedPrefix(fileURL, allowlist)
			if allowedBy == "" {
				return Dependency{}, "", fmt.Errorf("base %s: URL %q is not in allowed_remote_resources", field, fileURL)
			}
			if chErr := os.Chmod(contentPath, 0o755); chErr != nil {
				return Dependency{}, "", fmt.Errorf("base %s: setting executable permission on cached file: %w", field, chErr)
			}
			if aErr := auditBaseFetch(opts, fileURL, treeHash, allowedBy, true, entry.FetchTime, "script"); aErr != nil {
				return Dependency{}, "", aErr
			}
			return Dependency{
				Field:     field,
				URL:       fileURL,
				LocalPath: contentPath,
				SHA256:    treeHash,
				FetchedAt: entry.FetchTime,
				CacheHit:  true,
				Type:      "directory",
			}, contentPath, nil
		}

		// A file pin whose content is cached needs no directory fetch.
		pinnedFileCached := false
		if fileLocked {
			content, _, err := fetch.CacheGet(opts.WorkspaceRoot, filePin)
			pinnedFileCached = err == nil && content != nil
		}

		if !opts.FetchPolicy.Offline && !pinnedFileCached {
			// Probe whether the URL is parseable for directory-level fetching.
			if _, parseErr := opts.parseRawURL(scriptDirURL); parseErr == nil {
				allowedBy := matchingAllowedPrefix(fileURL, allowlist)
				if allowedBy == "" {
					return Dependency{}, "", fmt.Errorf("base %s: URL %q is not in allowed_remote_resources", field, fileURL)
				}
				dep, contentPath, err := fetchBaseScriptDirTree(ctx, field, scriptDirURL, fileURL, scriptName, allowedBy, allowlist, opts)
				if err == nil {
					return dep, contentPath, nil
				}
				if dirLocked || (!isTransientFetchError(err) && !errors.Is(err, errLockedSingleFilePin)) {
					return Dependency{}, "", err
				}
				// Transient tree-fetch failure, or the lock pins this script's
				// single-file hash and that file is now cached — fall through
				// to single-file fetch.
			}
			// ParseRawContentURL failed — not a raw.githubusercontent.com URL.
			// Fall through to single-file fetch.
		}

		// The single-file path cannot satisfy a directory pin.
		if dirLocked {
			if opts.FetchPolicy.Offline {
				return Dependency{}, "", opts.lockedNotCachedError(field, fileURL, dirPin)
			}
			return Dependency{}, "", fmt.Errorf("base %s: URL %s is pinned in the lock file to directory sha256=%s, which cannot be fetched from this URL (run %s to re-pin)", field, fileURL, dirPin, opts.lockUpdateCommand())
		}
	}

	// Fall back to single-file fetch for scripts without a directory
	// component, for non-raw.githubusercontent.com URLs, for offline mode
	// when the directory cache missed, and for transient tree-fetch errors.
	return fetchBaseFile(ctx, field, baseURLDir, relPath, allowlist, opts, "script", true)
}

// fetchBaseScriptDirTree fetches the full directory containing a script via git
// sparse checkout, analogous to fetchBaseSkillDir for skills. All files in the
// directory are cached together so that companion files (helper scripts, Python
// tools, etc.) are available at the BASH_SOURCE-relative path. Only the target
// script is made executable (chmod 0o755), matching fetchBaseFile behavior.
func fetchBaseScriptDirTree(ctx context.Context, field, scriptDirURL, scriptFileURL, scriptName, allowedBy string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	dirPrefix := scriptDirURL + "/"
	if ab := matchingAllowedPrefix(dirPrefix, allowlist); ab == "" {
		return Dependency{}, "", fmt.Errorf("base %s: script directory URL %q is not in allowed_remote_resources", field, dirPrefix)
	}

	forgeInfo, err := opts.parseRawURL(scriptDirURL)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: parsing raw URL for script directory fetch: %w", field, err)
	}

	fetcher := resolveTreeFetcher(opts)

	files, err := fetcher(ctx, forgeInfo.CloneURL(), forgeInfo.Path, forgeInfo.Ref, opts.GitToken)
	if err != nil {
		if opts.GitToken == "" {
			return Dependency{}, "", fmt.Errorf("base %s: fetching script directory %s: %w (hint: set GH_TOKEN or GITHUB_TOKEN for private repos)", field, forgeInfo.Path, err)
		}
		return Dependency{}, "", fmt.Errorf("base %s: fetching script directory %s: %w", field, forgeInfo.Path, err)
	}

	if _, ok := files[scriptName]; !ok {
		return Dependency{}, "", fmt.Errorf("base %s: script %s not found in directory %s", field, scriptName, forgeInfo.Path)
	}

	treeHash, err := fetch.CachePutDir(opts.WorkspaceRoot, scriptFileURL, files, fetch.DirCachePutOpts{FullListing: true})
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: caching script directory %s: %w", field, forgeInfo.Path, err)
	}
	dirPin, _ := opts.lockedDirPin(scriptFileURL)
	if err := opts.checkLockedHash(field, scriptFileURL, dirPin, treeHash); err != nil {
		return Dependency{}, "", err
	}
	// A file pin comes from a lock taken when the script fell back to a
	// single-file fetch: cache the script for that path when it matches.
	if filePin, ok := opts.lockedFilePin(scriptFileURL); ok {
		got := fetch.ComputeSHA256(files[scriptName])
		if err := opts.checkLockedHash(field, scriptFileURL, filePin, got); err != nil {
			return Dependency{}, "", err
		}
		if pErr := fetch.CachePut(opts.WorkspaceRoot, scriptFileURL, files[scriptName]); pErr != nil {
			return Dependency{}, "", fmt.Errorf("base %s: caching: %w", field, pErr)
		}
		return Dependency{}, "", errLockedSingleFilePin
	}

	treePath, _, err := fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: reading cached script directory %s: %w", field, forgeInfo.Path, err)
	}

	// Create a symlink named after the script directory so downstream
	// consumers see the real directory name instead of "tree".
	treePath, err = fetch.CacheNamedSymlink(treePath, filepath.Base(forgeInfo.Path))
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: %w", field, err)
	}

	contentPath := filepath.Join(treePath, scriptName)
	if chErr := os.Chmod(contentPath, 0o755); chErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: setting executable permission on %s: %w", field, scriptName, chErr)
	}

	// Update URL index: both per-file and per-directory keys.
	if iErr := urlIndexPut(opts.WorkspaceRoot, scriptFileURL, treeHash); iErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: updating URL index: %w", field, iErr)
	}
	if iErr := urlIndexPut(opts.WorkspaceRoot, "scriptdir:"+scriptDirURL, treeHash); iErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: updating URL index for script dir: %w", field, iErr)
	}
	// The fresh entries are in: later forge passes take the hits (bypassIndexKey).
	opts.markIndexResolved(scriptFileURL)
	opts.markIndexResolved("scriptdir:" + scriptDirURL)

	fetchedAt := time.Now().UTC()
	if aErr := auditBaseFetch(opts, scriptFileURL, treeHash, allowedBy, false, fetchedAt, "script"); aErr != nil {
		return Dependency{}, "", aErr
	}

	return Dependency{
		Field:     field,
		URL:       scriptFileURL,
		LocalPath: contentPath,
		SHA256:    treeHash,
		FetchedAt: fetchedAt,
		CacheHit:  false,
		Type:      "directory",
	}, contentPath, nil
}

// fetchBaseSkill fetches a skill directory from a URL-referenced base harness.
// It uses git sparse checkout (via TreeFetcher) to fetch the full directory
// tree (SKILL.md plus companion files like sub-agents/, scripts/, meta-prompts/).
func fetchBaseSkill(ctx context.Context, field, baseURLDir, skillPath string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	skillDirURL := baseURLDir + skillPath
	skillFileURL := skillDirURL + "/SKILL.md"

	allowedBy := matchingAllowedPrefix(skillFileURL, allowlist)
	if allowedBy == "" {
		return Dependency{}, "", fmt.Errorf("base %s: URL %q is not in allowed_remote_resources", field, skillFileURL)
	}

	// Check cache first (keyed by SKILL.md URL for backward compat). A
	// locked skill URL resolves to its pinned tree, never to the URL index,
	// and its pinned tree is served as is (#8979).
	hash, indexHit := urlIndexLookup(opts.WorkspaceRoot, skillFileURL)
	if opts.bypassIndexKey(skillFileURL) {
		// --update re-resolves from the source, not the index (offline it
		// re-pins from the cache instead; see skipURLIndex); the fresh
		// entry this pass writes lets later forge passes take the hit
		// (bypassIndexKey).
		indexHit = false
	}
	lockedHash, locked := opts.lockedDirPin(skillFileURL)
	if locked {
		indexHit = true
	}
	var staleFallback *Dependency
	var staleFallbackPath string
	if indexHit {
		treeHash, ok := urlIndexLookup(opts.WorkspaceRoot, "skill:"+skillFileURL)
		if locked {
			treeHash, ok = lockedHash, true
		}
		if ok {
			treePath, entry, err := fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
			if err == nil && treePath != "" {
				// Apply the same symlink renaming as fetchBaseSkillDir so
				// cache-hit paths carry the skill's directory name, not "tree".
				treePath, err = fetch.CacheNamedSymlink(treePath, filepath.Base(skillPath))
				if err != nil {
					return Dependency{}, "", fmt.Errorf("base %s: %w", field, err)
				}
				cachedDep := Dependency{
					Field:     field,
					URL:       skillFileURL,
					LocalPath: treePath,
					SHA256:    treeHash,
					FetchedAt: entry.FetchTime,
					CacheHit:  true,
					Type:      "directory",
				}
				if !entry.FullListing && !opts.FetchPolicy.Offline && !locked {
					staleFallback = &cachedDep
					staleFallbackPath = treePath
				} else {
					if aErr := auditBaseFetch(opts, skillFileURL, treeHash, allowedBy, true, entry.FetchTime, "skill"); aErr != nil {
						return Dependency{}, "", aErr
					}
					return cachedDep, treePath, nil
				}
			}
		}
		_ = hash
	}

	if opts.FetchPolicy.Offline {
		if staleFallback != nil {
			return *staleFallback, staleFallbackPath, nil
		}
		if locked {
			return Dependency{}, "", opts.lockedNotCachedError(field, skillFileURL, lockedHash)
		}
		return Dependency{}, "", fmt.Errorf("base %s: URL %s not in cache and offline mode is enabled (%s)", field, skillFileURL, opts.offlineMissAdvice())
	}

	dep, dirPath, err := fetchBaseSkillDir(ctx, field, skillDirURL, skillFileURL, skillPath, allowedBy, allowlist, opts)
	if err != nil && staleFallback != nil {
		if !isTransientFetchError(err) {
			return Dependency{}, "", err
		}
		staleFallback.Warning = fmt.Sprintf("using stale cached content (re-fetch failed: %s)", err)
		return *staleFallback, staleFallbackPath, nil
	}
	return dep, dirPath, err
}

// isTransientFetchError returns true for errors that indicate a temporary
// network issue where serving stale cached content is appropriate.
func isTransientFetchError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var transient *gitfetch.TransientError
	return errors.As(err, &transient)
}

// fetchBaseSkillDir fetches the full skill directory via git sparse checkout.
func fetchBaseSkillDir(ctx context.Context, field, skillDirURL, skillFileURL, skillPath, allowedBy string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	dirPrefix := skillDirURL + "/"
	if ab := matchingAllowedPrefix(dirPrefix, allowlist); ab == "" {
		return Dependency{}, "", fmt.Errorf("base %s: skill directory URL %q is not in allowed_remote_resources", field, dirPrefix)
	}

	forgeInfo, err := opts.parseRawURL(skillDirURL)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: parsing raw URL for skill directory fetch: %w", field, err)
	}

	fetcher := resolveTreeFetcher(opts)

	files, err := fetcher(ctx, forgeInfo.CloneURL(), forgeInfo.Path, forgeInfo.Ref, opts.GitToken)
	if err != nil {
		if opts.GitToken == "" {
			return Dependency{}, "", fmt.Errorf("base %s: fetching skill directory %s: %w (hint: set GH_TOKEN or GITHUB_TOKEN for private repos)", field, skillPath, err)
		}
		return Dependency{}, "", fmt.Errorf("base %s: fetching skill directory %s: %w", field, skillPath, err)
	}

	if _, ok := files["SKILL.md"]; !ok {
		return Dependency{}, "", fmt.Errorf("base %s: skill directory %s has no SKILL.md", field, skillPath)
	}

	treeHash, err := fetch.CachePutDir(opts.WorkspaceRoot, skillFileURL, files, fetch.DirCachePutOpts{FullListing: true})
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: caching skill directory: %w", field, err)
	}
	pin, _ := opts.lockedDirPin(skillFileURL)
	if err := opts.checkLockedHash(field, skillFileURL, pin, treeHash); err != nil {
		return Dependency{}, "", err
	}

	treePath, _, err := fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: reading cached skill directory: %w", field, err)
	}

	// Create a symlink named after the skill directory so logging and the
	// basename fallback of skill.SandboxName see the directory name instead
	// of "tree"; the sandbox destination is the declared SKILL.md name when
	// it is valid.
	treePath, err = fetch.CacheNamedSymlink(treePath, filepath.Base(forgeInfo.Path))
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: %w", field, err)
	}

	if iErr := urlIndexPut(opts.WorkspaceRoot, skillFileURL, treeHash); iErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: updating URL index: %w", field, iErr)
	}
	if iErr := urlIndexPut(opts.WorkspaceRoot, "skill:"+skillFileURL, treeHash); iErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: updating URL index for skill tree: %w", field, iErr)
	}
	// The fresh entries are in: later forge passes take the hits (bypassIndexKey).
	opts.markIndexResolved(skillFileURL)
	opts.markIndexResolved("skill:" + skillFileURL)

	fetchedAt := time.Now().UTC()
	if aErr := auditBaseFetch(opts, skillFileURL, treeHash, allowedBy, false, fetchedAt, "skill"); aErr != nil {
		return Dependency{}, "", aErr
	}

	return Dependency{
		Field:     field,
		URL:       skillFileURL,
		LocalPath: treePath,
		SHA256:    treeHash,
		FetchedAt: fetchedAt,
		CacheHit:  false,
		Type:      "directory",
	}, treePath, nil
}

// baseDirKind parameterises the directory fetch used for base-composed
// plugin directories: what the directory is called in errors and audit
// entries, which URL the cache index and allowlist checks key on, and what
// makes a fetched tree acceptable.
type baseDirKind struct {
	label string
	// keyFile is appended to the directory URL to form the index/audit key.
	// It is "/" because a plugin entry has no one marker file any more: a
	// Claude plugin carries plugin.json, a pi extension carries whatever
	// entry point pi resolves.
	keyFile  string
	validate func(field, dirPath string, files map[string][]byte) error
}

var basePluginKind = baseDirKind{
	label:   "plugin",
	keyFile: "/",
	validate: func(field, dirPath string, files map[string][]byte) error {
		// Same rule ValidateFilesExist applies to a local directory.
		if kind, problem := pluginformat.DetectTree(files); kind == "" {
			return pluginNotLoadableError("base "+field, dirPath, problem)
		}
		return nil
	},
}

// fetchBasePlugin fetches a plugin directory from a URL-referenced base
// harness: the cached tree when the URL index has it, else a fresh sparse
// checkout via fetchBaseDirTree.
func fetchBasePlugin(ctx context.Context, field, baseURLDir, pluginPath string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	return fetchBaseDir(ctx, basePluginKind, field, baseURLDir, pluginPath, allowlist, opts)
}

// fetchBasePluginDir is fetchBaseDirTree for plugins (kept for the tests
// that drive the tree fetch directly).
func fetchBasePluginDir(ctx context.Context, field, pluginDirURL, pluginFileURL, pluginPath, allowedBy string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	return fetchBaseDirTree(ctx, basePluginKind, field, pluginDirURL, pluginFileURL, pluginPath, allowedBy, allowlist, opts)
}

// fetchBaseDir fetches a plugin directory from
// a URL-referenced base harness. It mirrors fetchBaseSkill: the cached
// tree is served when the URL index has it under kind's key, else the tree
// is fetched via fetchBaseDirTree; a stale partial listing is re-fetched
// with the cached copy as a fallback on transient errors.
func fetchBaseDir(ctx context.Context, kind baseDirKind, field, baseURLDir, dirPath string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	dirURL := baseURLDir + dirPath
	keyURL := dirURL + kind.keyFile

	allowedBy := matchingAllowedPrefix(keyURL, allowlist)
	if allowedBy == "" {
		return Dependency{}, "", fmt.Errorf("base %s: URL %q is not in allowed_remote_resources", field, keyURL)
	}

	// A locked directory URL resolves to its pinned tree, never to the URL
	// index, and its pinned tree is served as is (#8979).
	hash, indexHit := urlIndexLookup(opts.WorkspaceRoot, keyURL)
	if opts.bypassIndexKey(keyURL) {
		// --update re-resolves from the source, not the index (offline it
		// re-pins from the cache instead; see skipURLIndex); the fresh
		// entry this pass writes lets later forge passes take the hit
		// (bypassIndexKey).
		indexHit = false
	}
	lockedHash, locked := opts.lockedDirPin(keyURL)
	if locked {
		indexHit = true
	}
	indexKey := keyURL
	if !indexHit && !opts.bypassIndexKey(keyURL) {
		// Indexes written before the plugins key carried pi entries were
		// keyed on the Claude marker file. Honour those so an offline run
		// against an existing cache does not fail until it can re-lock.
		if legacyKey := dirURL + "/plugin.json"; legacyKey != keyURL {
			if h, ok := urlIndexLookup(opts.WorkspaceRoot, legacyKey); ok {
				hash, indexHit, indexKey = h, true, legacyKey
			}
		}
	}
	var staleFallback *Dependency
	var staleFallbackPath string
	if indexHit {
		treeHash, ok := urlIndexLookup(opts.WorkspaceRoot, kind.label+":"+indexKey)
		if locked {
			treeHash, ok = lockedHash, true
		}
		if ok {
			treePath, entry, err := fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
			if err == nil && treePath != "" {
				treePath, err = fetch.CacheNamedSymlink(treePath, filepath.Base(dirPath))
				if err != nil {
					return Dependency{}, "", fmt.Errorf("base %s: %w", field, err)
				}
				cachedDep := Dependency{
					Field:     field,
					URL:       keyURL,
					LocalPath: treePath,
					SHA256:    treeHash,
					FetchedAt: entry.FetchTime,
					CacheHit:  true,
					Type:      "directory",
				}
				if !entry.FullListing && !opts.FetchPolicy.Offline && !locked {
					staleFallback = &cachedDep
					staleFallbackPath = treePath
				} else {
					if aErr := auditBaseFetch(opts, keyURL, treeHash, allowedBy, true, entry.FetchTime, kind.label); aErr != nil {
						return Dependency{}, "", aErr
					}
					if cErr := ChmodPluginDir(treePath); cErr != nil {
						return Dependency{}, "", fmt.Errorf("base %s: setting %s permissions: %w", field, kind.label, cErr)
					}
					return cachedDep, treePath, nil
				}
			}
		}
		_ = hash
	}

	if opts.FetchPolicy.Offline {
		// staleFallback is only set when Offline=false (line above), so it
		// is always nil here; skip the nil guard and go straight to the
		// cache-miss error.
		if locked {
			return Dependency{}, "", opts.lockedNotCachedError(field, keyURL, lockedHash)
		}
		return Dependency{}, "", fmt.Errorf("base %s: URL %s not in cache and offline mode is enabled (%s)", field, keyURL, opts.offlineMissAdvice())
	}

	dep, dirPath, err := fetchBaseDirTree(ctx, kind, field, dirURL, keyURL, dirPath, allowedBy, allowlist, opts)
	if err != nil && staleFallback != nil {
		if !isTransientFetchError(err) {
			return Dependency{}, "", err
		}
		staleFallback.Warning = fmt.Sprintf("using stale cached content (re-fetch failed: %s)", err)
		if cErr := ChmodPluginDir(staleFallbackPath); cErr != nil {
			return Dependency{}, "", fmt.Errorf("base %s: setting %s permissions: %w", field, kind.label, cErr)
		}
		return *staleFallback, staleFallbackPath, nil
	}
	return dep, dirPath, err
}

// fetchBaseDirTree fetches the full directory via git sparse checkout,
// validates the tree per kind, caches it content-addressed and records
// the URL index entries a later fetchBaseDir call looks up.
func fetchBaseDirTree(ctx context.Context, kind baseDirKind, field, dirURL, keyURL, dirPath, allowedBy string, allowlist []string, opts ComposeOpts) (Dependency, string, error) {
	dirPrefix := dirURL + "/"
	if ab := matchingAllowedPrefix(dirPrefix, allowlist); ab == "" {
		return Dependency{}, "", fmt.Errorf("base %s: %s directory URL %q is not in allowed_remote_resources", field, kind.label, dirPrefix)
	}

	forgeInfo, err := opts.parseRawURL(dirURL)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: parsing raw URL for %s directory fetch: %w", field, kind.label, err)
	}

	fetcher := resolveTreeFetcher(opts)

	files, err := fetcher(ctx, forgeInfo.CloneURL(), forgeInfo.Path, forgeInfo.Ref, opts.GitToken)
	if err != nil {
		if opts.GitToken == "" {
			return Dependency{}, "", fmt.Errorf("base %s: fetching %s directory %s: %w (hint: set GH_TOKEN or GITHUB_TOKEN for private repos)", field, kind.label, dirPath, err)
		}
		return Dependency{}, "", fmt.Errorf("base %s: fetching %s directory %s: %w", field, kind.label, dirPath, err)
	}

	if err := kind.validate(field, dirPath, files); err != nil {
		return Dependency{}, "", err
	}

	treeHash, err := fetch.CachePutDir(opts.WorkspaceRoot, keyURL, files, fetch.DirCachePutOpts{FullListing: true})
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: caching %s directory: %w", field, kind.label, err)
	}
	pin, _ := opts.lockedDirPin(keyURL)
	if err := opts.checkLockedHash(field, keyURL, pin, treeHash); err != nil {
		return Dependency{}, "", err
	}

	treePath, _, err := fetch.CacheGetDir(opts.WorkspaceRoot, treeHash)
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: reading cached %s directory: %w", field, kind.label, err)
	}

	treePath, err = fetch.CacheNamedSymlink(treePath, filepath.Base(forgeInfo.Path))
	if err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: %w", field, err)
	}

	if iErr := urlIndexPut(opts.WorkspaceRoot, keyURL, treeHash); iErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: updating URL index: %w", field, iErr)
	}
	if iErr := urlIndexPut(opts.WorkspaceRoot, kind.label+":"+keyURL, treeHash); iErr != nil {
		return Dependency{}, "", fmt.Errorf("base %s: updating URL index for %s tree: %w", field, kind.label, iErr)
	}
	// The fresh entries are in: later forge passes take the hits (bypassIndexKey).
	opts.markIndexResolved(keyURL)
	opts.markIndexResolved(kind.label + ":" + keyURL)

	fetchedAt := time.Now().UTC()
	if aErr := auditBaseFetch(opts, keyURL, treeHash, allowedBy, false, fetchedAt, kind.label); aErr != nil {
		return Dependency{}, "", aErr
	}

	if err := ChmodPluginDir(treePath); err != nil {
		return Dependency{}, "", fmt.Errorf("base %s: setting %s permissions: %w", field, kind.label, err)
	}

	return Dependency{
		Field:     field,
		URL:       keyURL,
		LocalPath: treePath,
		SHA256:    treeHash,
		FetchedAt: fetchedAt,
		CacheHit:  false,
		Type:      "directory",
	}, treePath, nil
}

// auditBaseFetch appends a fetch audit log entry for a base composition fetch.
func auditBaseFetch(opts ComposeOpts, fileURL, hash, allowedBy string, cacheHit bool, fetchedAt time.Time, fetchType string) error {
	if opts.AuditLogPath == "" {
		return nil
	}
	return fetch.AppendFetchAudit(opts.AuditLogPath, fetch.FetchAuditEntry{
		TraceID:   opts.TraceID,
		FetchTime: fetchedAt,
		URL:       fileURL,
		SHA256:    hash,
		FetchType: "base_" + fetchType,
		AllowedBy: allowedBy,
		CacheHit:  cacheHit,
	})
}

// urlDirPrefix returns the directory portion of a URL (everything up to and
// including the last "/" before the filename). The integrity hash fragment
// is stripped first. Returns "" if the URL cannot be parsed.
func urlDirPrefix(rawURL string) string {
	cleanURL, _, _ := ParseIntegrityHash(rawURL)
	parsed, err := url.Parse(cleanURL)
	if err != nil {
		return ""
	}
	dir := path.Dir(parsed.Path)
	if dir == "." || dir == "" {
		return ""
	}
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	parsed.Path = dir
	parsed.RawPath = ""
	parsed.Fragment = ""
	return parsed.String()
}

// urlParentDirPrefix returns the parent of the directory containing the URL's
// file. Script paths in harness YAMLs are relative to the scaffold root (the
// parent of the harness/ directory), not the YAML file itself. This matches
// local resolution where ResolveRelativeTo uses absFullsendDir (the workspace
// root), which is the parent of the harness/ directory.
func urlParentDirPrefix(rawURL string) string {
	cleanURL, _, _ := ParseIntegrityHash(rawURL)
	parsed, err := url.Parse(cleanURL)
	if err != nil {
		return ""
	}
	dir := path.Dir(path.Dir(parsed.Path))
	if dir == "." || dir == "" {
		return ""
	}
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	parsed.Path = dir
	parsed.RawPath = ""
	parsed.Fragment = ""
	return parsed.String()
}

// urlIndexPath returns the path to the URL-to-hash index file.
func urlIndexPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".fullsend-cache", "url-index.json")
}

// urlIndexLookup reads the URL-to-hash index and returns the SHA256 for the
// given URL. Returns ("", false) on miss or read error.
func urlIndexLookup(workspaceRoot, rawURL string) (string, bool) {
	if workspaceRoot == "" {
		return "", false
	}
	data, err := os.ReadFile(urlIndexPath(workspaceRoot))
	if err != nil {
		return "", false
	}
	var index map[string]string
	if err := json.Unmarshal(data, &index); err != nil {
		return "", false
	}
	hash, ok := index[rawURL]
	return hash, ok
}

// urlIndexPut records a URL→SHA256 mapping in the index file.
func urlIndexPut(workspaceRoot, rawURL, hash string) error {
	if workspaceRoot == "" {
		return nil
	}
	idxPath := urlIndexPath(workspaceRoot)
	if err := os.MkdirAll(filepath.Dir(idxPath), 0o700); err != nil {
		return err
	}

	var index map[string]string
	data, err := os.ReadFile(idxPath)
	if err == nil {
		_ = json.Unmarshal(data, &index)
	}
	if index == nil {
		index = make(map[string]string)
	}
	index[rawURL] = hash

	out, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(idxPath, out, 0o600)
}

// mergeSkills concatenates base and child skill entries, with child entries
// overriding base entries that share a skill identity. Identity is
// skill.SandboxName: a valid SKILL.md name when the directory is on disk,
// otherwise filepath.Base. Child-vs-base override by that identity is how a
// child harness replaces a built-in skill via base: composition (#5408);
// LoadWithBase resolves relative entries before the merge, so the basename
// is the key only for a path nothing resolved. Nested forge skills that
// share a leaf directory (skills/issue-labels/github vs
// skills/pr-review/github) keep distinct identities, and only a *base*
// entry is an override target. True destination collisions fail at bootstrap via
// uploadHarnessSkills (duplicateNameError) rather than silently dropping a
// skill (#7830). Two child entries with one identity are both kept, whether
// or not a base entry shares it, so the same bootstrap check rejects them.
// When a child replaces a base entry whose directory basename differs (i.e.
// the match came from the declared SKILL.md name), the replacement is
// logged so it is not silent.
//
// A map-form child entry (one with an overrides map) whose source is an
// absolute path with no SKILL.md keeps the base entry's resolved source and
// only adds its overrides: the child overlays files on the base skill
// rather than replacing it (#6158). Such a child that matches no base key
// can still match the one pinned-URL base skill of its name. When two or
// more pinned-URL base skills match that name, mergeSkills returns an error
// naming them all rather than guessing (#8973); the child must use the full
// base URL as its map key.
// mergeForgeConfig shares this function, so the rule holds there too.
func mergeSkills(base, child []SkillEntry) ([]SkillEntry, error) {
	baseIndex := make(map[string]int, len(base))
	result := make([]SkillEntry, 0, len(base)+len(child))

	for _, s := range base {
		name := skill.SandboxName(s.Source)
		baseIndex[name] = len(result)
		result = append(result, s)
	}

	// Child entries override base slots only, never other child entries.
	for _, s := range child {
		name := skill.SandboxName(s.Source)
		inherit := s.Overrides != nil && !skillSourcePresent(s.Source)
		if _, exists := baseIndex[name]; !exists && inherit {
			switch keys := pinnedURLMatches(baseIndex, result, name); len(keys) {
			case 0:
			case 1:
				name = keys[0]
			default:
				sources := make([]string, len(keys))
				for i, key := range keys {
					sources[i] = strconv.Quote(result[baseIndex[key]].Source)
				}
				return nil, fmt.Errorf("skill %q has no SKILL.md and its name %q matches %d base skills pinned by URL: %s; "+
					"write the full base URL as the map key instead of the short name",
					s.Source, name, len(keys), strings.Join(sources, ", "))
			}
		}
		if idx, exists := baseIndex[name]; exists {
			source := s.Source
			if inherit {
				source = result[idx].Source
				log.Printf("harness: skill %q has no SKILL.md; applying its file overrides to base skill %q",
					s.Source, source)
			} else if filepath.Base(result[idx].Source) != filepath.Base(s.Source) {
				log.Printf("harness: skill %q (%q) replaces base skill at %q: both declare the skill name %q",
					s.Source, filepath.Base(s.Source), result[idx].Source, name)
			}
			merged := SkillEntry{
				Source:    source,
				Overrides: mergeOverrides(result[idx].Overrides, s.Overrides),
			}
			result[idx] = merged
			delete(baseIndex, name)
		} else {
			result = append(result, s)
		}
	}

	return result, nil
}

// pinnedURLMatches returns, in base order, the base keys that are pinned
// URLs whose name, without its #fragment or ?query, is name. It is used
// only for a map-form child with no skill of its own: one match is
// inherited, and more than one is an error in mergeSkills.
func pinnedURLMatches(baseIndex map[string]int, result []SkillEntry, name string) []string {
	var found []string
	for key, idx := range baseIndex {
		src := result[idx].Source
		if !IsURL(src) {
			continue
		}
		bare := src
		if i := strings.IndexAny(bare, "?#"); i >= 0 {
			bare = bare[:i]
		}
		if path.Base(strings.TrimRight(bare, "/")) != name {
			continue
		}
		found = append(found, key)
	}
	sort.Slice(found, func(i, j int) bool { return baseIndex[found[i]] < baseIndex[found[j]] })
	return found
}

// skillSourcePresent reports whether a child skill source can stand on its
// own. URLs (fetched later) and relative paths (not yet resolved, so not
// checkable here) count as present; an absolute path must hold a skill
// marker file.
func skillSourcePresent(src string) bool {
	if src == "" || IsURL(src) || !filepath.IsAbs(src) {
		return true
	}
	for _, marker := range skill.MarkerNames {
		if info, err := os.Stat(filepath.Join(src, marker)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// mergeHostFiles concatenates base and child host files, with child entries
// overriding base entries that have the same Dest path.
func mergeHostFiles(base, child []HostFile) []HostFile {
	destIndex := make(map[string]int)
	result := make([]HostFile, 0, len(base)+len(child))

	// Add base entries
	for _, hf := range base {
		destIndex[hf.Dest] = len(result)
		result = append(result, hf)
	}

	// Add/override with child entries
	for _, hf := range child {
		if idx, exists := destIndex[hf.Dest]; exists {
			result[idx] = hf // override
		} else {
			destIndex[hf.Dest] = len(result)
			result = append(result, hf)
		}
	}

	return result
}

// mergeForgeBlocks merges forge maps key-by-key.
// For each platform key present in both, the ForgeConfig fields are merged
// using the same rules as mergeForgeConfig.
//
// Deprecated: no longer called in production. Since #6798, base forge blocks
// are resolved by resolveBaseForgeAndOverlays before mergeBaseIntoChild runs.
// Retained for test coverage only.
func mergeForgeBlocks(base, child map[string]*ForgeConfig) (map[string]*ForgeConfig, error) {
	if child == nil {
		child = make(map[string]*ForgeConfig)
	}

	for key, baseFC := range base {
		if childFC, exists := child[key]; exists && childFC != nil {
			// Merge per-platform ForgeConfig
			if err := mergeForgeConfigInto(baseFC, childFC); err != nil {
				return nil, fmt.Errorf("forge.%s: %w", key, err)
			}
		} else if !exists {
			// Child doesn't have this platform — inherit from base
			child[key] = baseFC
		}
		// If child[key] exists but is nil, child explicitly nulls out this platform
	}

	return child, nil
}

// mergeForgeConfigInto merges base ForgeConfig fields into child.
// Similar to mergeForgeConfig in forge.go but prepends base skills and host files
// (base + child order) rather than appending forge values to harness values.
//
// Deprecated: no longer called in production. See mergeForgeBlocks deprecation
// note above.
func mergeForgeConfigInto(base, child *ForgeConfig) error {
	if base == nil {
		return nil
	}

	// Scalars: child overrides if non-empty
	if child.Policy == "" {
		child.Policy = base.Policy
	}
	if child.PreScript == "" {
		child.PreScript = base.PreScript
	}
	if child.PostScript == "" {
		child.PostScript = base.PostScript
	}

	// Skills: base + child with child-overrides-base by skill identity
	if base.Skills != nil || child.Skills != nil {
		skills, err := mergeSkills(base.Skills, child.Skills)
		if err != nil {
			return err
		}
		child.Skills = skills
	}

	// Providers: base + child (concatenated)
	if base.Providers != nil {
		merged := make([]string, 0, len(base.Providers)+len(child.Providers))
		merged = append(merged, base.Providers...)
		merged = append(merged, child.Providers...)
		child.Providers = merged
	}

	// OpenShell.Profiles: base + child (concatenated)
	if base.OpenShell != nil && len(base.OpenShell.Profiles) > 0 {
		if child.OpenShell == nil {
			child.OpenShell = &OpenShellConfig{}
		}
		merged := make([]string, 0, len(base.OpenShell.Profiles)+len(child.OpenShell.Profiles))
		merged = append(merged, base.OpenShell.Profiles...)
		merged = append(merged, child.OpenShell.Profiles...)
		child.OpenShell.Profiles = merged
	}

	// HostFiles: concatenated with last-writer-wins dedup by Dest
	if base.HostFiles != nil {
		child.HostFiles = mergeHostFiles(base.HostFiles, child.HostFiles)
	}

	// RunnerEnv: merge, child keys win
	if base.RunnerEnv != nil {
		if child.RunnerEnv == nil {
			child.RunnerEnv = make(map[string]string, len(base.RunnerEnv))
		}
		for k, v := range base.RunnerEnv {
			if _, exists := child.RunnerEnv[k]; !exists {
				child.RunnerEnv[k] = v
			}
		}
	}

	// Env: merge sub-maps, child keys win (ADR 0055)
	if base.Env != nil {
		if child.Env == nil {
			child.Env = &EnvConfig{}
		}
		child.Env.mergeEnvFrom(base.Env, false)
	}

	// ValidationLoop: field-level merge (child non-zero wins, base fills gaps).
	child.ValidationLoop = mergeValidationLoop(base.ValidationLoop, child.ValidationLoop)
	return nil
}

// FetchAgentHarness fetches a URL-sourced agent harness using the same
// infrastructure as base composition (ADR 0038). It downloads the content,
// verifies the integrity hash, caches it, and returns the local cache path
// so the caller can pass it to LoadWithBase.
func FetchAgentHarness(ctx context.Context, rawURL string, opts ComposeOpts) (localPath string, dep Dependency, err error) {
	dep, _, err = fetchBaseURL(ctx, rawURL, opts.OrgAllowlist, opts)
	if err != nil {
		return "", Dependency{}, fmt.Errorf("fetching agent harness %s: %w", rawURL, err)
	}
	return dep.LocalPath, dep, nil
}
