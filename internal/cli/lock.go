package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/skill"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func newLockCmd() *cobra.Command {
	var fullsendDir string
	var update bool
	var forgeFlag string
	var lockAll bool
	var rFlags resolveFlags

	cmd := &cobra.Command{
		Use:   "lock [agent-name]",
		Short: "Pin remote dependencies for reproducible harness execution",
		Long: `Resolve all remote dependencies for a harness and record their URLs
and SHA256 hashes in .fullsend/lock.yaml. Subsequent fullsend run invocations
use the lock file to skip re-resolution when dependencies have not changed.

Use --all to lock every harness in the harness directory at once.

When --forge is specified, the named platform's forge overrides are applied
before locking. When --forge is omitted and the harness has a forge: section,
all forge variants are resolved and the union of dependencies is locked. When
--forge is omitted, a harness with no forge: section of its own locks its
platform-independent dependencies and every forge variant declared in the
bases it inherits.

The lock file should be committed to version control so all environments
use the same pinned dependencies.

If lock.yaml exists but cannot be parsed, or declares a version this
fullsend does not understand, the command exits with an error and leaves
the file unchanged. Delete the file to regenerate it, or upgrade fullsend
if the version is newer. A missing lock file is not an error.`,
		Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rFlags.maxDepth < 0 {
				return fmt.Errorf("--max-depth must be >= 0, got %d", rFlags.maxDepth)
			}
			if rFlags.maxResources < 1 {
				return fmt.Errorf("--max-resources must be >= 1, got %d", rFlags.maxResources)
			}
			if lockAll && len(args) > 0 {
				return fmt.Errorf("--all and a positional agent name are mutually exclusive")
			}
			if !lockAll && len(args) == 0 {
				return fmt.Errorf("must specify an agent name or use --all flag")
			}
			printer := ui.New(os.Stdout)
			if lockAll {
				return runLockAll(cmd.Context(), fullsendDir, forgeFlag, update, rFlags, printer)
			}
			agentName := args[0]
			return runLock(cmd.Context(), agentName, fullsendDir, forgeFlag, update, rFlags, printer)
		},
	}

	addFullsendDirFlag(cmd, &fullsendDir)
	cmd.Flags().BoolVar(&update, "update", false, "force re-resolve even if lock entry is current")
	cmd.Flags().BoolVar(&lockAll, "all", false, "lock all harness files in the .fullsend/harness/ directory")
	cmd.Flags().StringVar(&forgeFlag, "forge", "", `forge platform to lock (e.g. "github"); omit to lock all forge variants`)
	cmd.Flags().BoolVar(&rFlags.offline, "offline", false, "reject network fetches; only use cached remote resources")
	cmd.Flags().IntVar(&rFlags.maxDepth, "max-depth", resolve.DefaultMaxDepth, "maximum dependency depth for transitive resolution (0 disables)")
	cmd.Flags().IntVar(&rFlags.maxResources, "max-resources", resolve.DefaultMaxResources, "maximum total remote resources per harness")

	return cmd
}

// loadLockOrAbort loads path. A missing file is not an error (nil, nil).
// Any other Load error aborts before the caller can rewrite the file.
func loadLockOrAbort(path string, printer *ui.Printer) (*lock.LockFile, error) {
	lf, err := lock.Load(path)
	if err != nil {
		printer.StepFail("Could not load existing lock file")
		return nil, lockLoadError(path, err)
	}
	return lf, nil
}

func lockLoadError(path string, err error) error {
	var ver *lock.UnsupportedVersionError
	if errors.As(err, &ver) {
		if ver.Version > ver.Expected {
			return fmt.Errorf("lock file %s uses version %d; this fullsend understands version %d. Upgrade fullsend",
				path, ver.Version, ver.Expected)
		}
		return fmt.Errorf("lock file %s cannot be parsed (version %d, expected %d). Delete it if you intend to regenerate it",
			path, ver.Version, ver.Expected)
	}
	var parse *lock.ParseError
	if errors.As(err, &parse) {
		return fmt.Errorf("lock file %s cannot be parsed: %v. Delete it if you intend to regenerate it",
			path, parse.Err)
	}
	return fmt.Errorf("could not read lock file %s: %w", path, err)
}

func runLock(ctx context.Context, agentName, fullsendDir, forgeFlag string, update bool, rFlags resolveFlags, printer *ui.Printer) error {
	printer.Banner(Version())
	printer.Header("Locking dependencies: " + agentName)
	printer.Blank()

	absFullsendDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}

	if forgeFlag != "" && !harness.ValidForgePlatform(forgeFlag) {
		return fmt.Errorf("--forge: %q is not a valid forge platform (valid: %s)", forgeFlag, harness.ForgeKeyList())
	}

	lockPath := filepath.Join(absFullsendDir, "lock.yaml")

	lf, err := loadLockOrAbort(lockPath, printer)
	if err != nil {
		return err
	}

	// --update re-resolves each URL once per invocation: the set of index
	// keys already re-resolved is shared across every agent and forge
	// platform this invocation composes.
	resolvedKeys := make(map[string]bool)

	result, err := lockOneAgent(ctx, agentName, fullsendDir, absFullsendDir, forgeFlag, update, lf, rFlags, resolvedKeys, printer)
	if err != nil {
		return err
	}

	if result == nil {
		return nil
	}

	now := time.Now().UTC()
	if lf == nil {
		lf = &lock.LockFile{GeneratedAt: now}
	}
	lf.SetHarness(agentName, result.harnessLock)

	printer.StepStart("Writing lock file")
	if err := lock.Save(lockPath, lf); err != nil {
		printer.StepFail("Failed to write lock file")
		return fmt.Errorf("saving lock file: %w", err)
	}
	printer.StepDone(fmt.Sprintf("Locked %d dependencies for %s -> %s", len(result.deps), agentName, lockPath))

	printResolvedDeps(printer, result.deps)

	return nil
}

// lockResult holds the output of lockOneAgent for callers to persist.
type lockResult struct {
	harnessLock lock.HarnessLock
	deps        []resolve.Dependency
}

func printResolvedDeps(printer *ui.Printer, deps []resolve.Dependency) {
	for _, dep := range deps {
		if dep.CacheHit {
			printer.StepInfo(fmt.Sprintf("  %s: %s (cached)", dep.Field, dep.URL))
		} else {
			printer.StepInfo(fmt.Sprintf("  %s: %s (fetched)", dep.Field, dep.URL))
		}
		if dep.Warning != "" {
			printer.StepWarn(fmt.Sprintf("  %s: %s", dep.Field, dep.Warning))
		}
	}
}

// loadLockConfig loads the layered fullsend config (config.yaml over
// config.base.yaml) from the directory containing path for locking, running,
// and eval measurement. Unlike
// tryLoadOrgConfig it distinguishes an absent config (nil, nil — neither
// layer exists) from an existing config that cannot be loaded (nil, error),
// so a rejected configuration is never mistaken for the removal of its
// registered agents, and a base-only configuration (including an inherited
// empty allowed_remote_resources) is honored.
func loadLockConfig(path string) (config.ConfigWriter, error) {
	writer, err := config.LoadConfigWriter(filepath.Dir(path), config.LoadOpts{MissingOK: false})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("loading fullsend config: %w", err)
	}
	writer.SetAllowedRemoteResources(config.EnsureDefaultAllowedRemoteResources(writer.AllowedResources()))
	return writer, nil
}

// lockOneAgent resolves dependencies for a single harness and returns the
// lock entry without writing to disk. Returns nil (no error) when the harness
// has no remote dependencies or the lock entry is already up to date.
func lockOneAgent(ctx context.Context, agentName, fullsendDir, absFullsendDir, forgeFlag string, update bool, lf *lock.LockFile, rFlags resolveFlags, resolvedKeys map[string]bool, printer *ui.Printer) (*lockResult, error) {
	// Load org config early — needed for config-driven agent resolution
	// fallback and later for allowlist validation.
	orgConfigPath := filepath.Join(absFullsendDir, "config.yaml")
	orgCfg, err := loadLockConfig(orgConfigPath)
	if err != nil {
		return nil, err
	}

	policy := fetch.DefaultPolicy
	policy.Offline = rFlags.offline

	// Try local harness path first, then fall back to config-driven resolution.
	harnessPath, agentSourceDeps, err := resolveHarnessForLock(ctx, absFullsendDir, agentName, orgCfg, rFlags, policy, printer)
	if err != nil {
		return nil, err
	}

	harnessData, err := os.ReadFile(harnessPath)
	if err != nil {
		return nil, fmt.Errorf("reading harness file: %w", err)
	}
	blocks := lockHarnessBlocks(orgCfg, absFullsendDir, agentName, harnessPath)
	harnessHash, err := lockHarnessHash(harnessData, blocks)
	if err != nil {
		return nil, err
	}

	// The subset check also covers the cached path: a fetch-capable harness
	// whose lock entry is current returns below before the harness is ever
	// composed, so the gate in the compose loop never runs for it. Validate
	// the raw declaration here, before the up-to-date return —
	// allowed_remote_resources and allow_runtime_fetch are not inherited
	// from base:, so the child's own declaration is the complete list
	// (#9291). A harness: block is one more child layer, so with blocks the
	// last block's declaration is the complete list.
	if rawH, rawErr := harness.RuntimeFetchLayer(harnessPath, agentName, blocks); rawErr == nil && shouldStartFetchService(rawH) {
		if orgCfg == nil {
			var cfgErr error
			if rawH.HasURLReferences() {
				orgCfg, cfgErr = requireOrgConfig(orgConfigPath, printer)
			} else {
				// A fetch-capable harness without URL references names its
				// own requirement when the config is missing; an unreadable
				// or unparsable config keeps its own error instead of being
				// reported as missing.
				orgCfg, cfgErr = requireOrgConfigFor(orgConfigPath, printer, "runtime fetch requires")
			}
			if cfgErr != nil {
				return nil, cfgErr
			}
		}
		if err := rawH.ValidateAllowedRemoteResources(orgCfg.AllowedResources()); err != nil {
			printer.StepFail("Remote resource allowlist validation failed")
			return nil, fmt.Errorf("validating allowed remote resources: %w", err)
		}
	}

	if !update && lf != nil {
		if entry := lf.Lookup(agentName); entry != nil && !entry.IsStale(harnessHash) {
			printer.StepDone(fmt.Sprintf("Lock entry for %s is up to date (%d dependencies)", agentName, len(entry.Dependencies)))
			return nil, nil
		}
	}

	forgePlatforms, addBasePlatforms, err := lockForgePlatforms(harnessPath, forgeFlag)
	if err != nil {
		return nil, err
	}
	// Fallback for absent config; EnsureDefaultAllowedRemoteResources
	// handles the omitted-field case when a config is present.
	orgAllowlist := config.DefaultAllowedRemoteResources()
	if orgCfg != nil {
		orgAllowlist = orgCfg.AllowedResources()
	}

	if orgCfg == nil {
		if rawH, rawErr := harness.LoadRaw(harnessPath); rawErr == nil && rawH.Base != "" && harness.IsURL(rawH.Base) {
			orgCfg, err = requireOrgConfig(orgConfigPath, printer)
			if err != nil {
				return nil, err
			}
			orgAllowlist = orgCfg.AllowedResources()
		}
	}

	// Seed dependencies with the agent source fetch (if harness was
	// resolved from a config URL rather than a local file).
	var allDeps []resolve.Dependency
	seen := make(map[string]bool)
	for _, dep := range agentSourceDeps {
		seen[dep.URL] = true
		allDeps = append(allDeps, dep)
	}
	linted := make(map[string]bool) // track reported lint diagnostics to avoid duplicates across forge variants

	composeGitToken := rFlags.gitToken
	if composeGitToken == "" {
		var tokenErr error
		composeGitToken, tokenErr = resolveToken()
		if tokenErr != nil {
			printer.StepWarn("Git token not available; private repo skill fetches may fail")
		}
	}

	// Same as runAgent: a URL-sourced harness's own relative files resolve
	// against its source URL, so the lock records them.
	var sourceURL string
	if len(agentSourceDeps) > 0 {
		sourceURL = agentSourceDeps[0].URL
	}

	// --update re-resolves each URL from its source once per invocation,
	// not once per forge platform or once per agent: the set of index keys
	// already re-resolved is created by the caller (runLock or runLockAll)
	// and shared across every LoadWithBase pass of the invocation, so a
	// later platform — and, under --all, a later agent — takes the index
	// entry the first pass wrote instead of re-fetching every shared URL
	// (and re-hitting the rate-limited tree fetcher) once per platform or
	// per agent.
	if resolvedKeys == nil {
		resolvedKeys = make(map[string]bool)
	}

	// Indexed loop: composing the empty-platform variant may append the
	// base chain's forge platforms to forgePlatforms.
	for i := 0; i < len(forgePlatforms); i++ {
		platform := forgePlatforms[i]
		h, baseDeps, loadErr := harness.LoadWithBase(ctx, harnessPath, harness.ComposeOpts{
			WorkspaceRoot: absFullsendDir,
			FetchPolicy:   policy,
			AuditLogPath:  filepath.Join(absFullsendDir, ".fullsend-cache", "fetch-audit.jsonl"),
			ForgePlatform: platform,
			OrgAllowlist:  orgAllowlist,
			TreeFetcher:   rFlags.treeFetcher,
			GitToken:      composeGitToken,
			GitHubURL:     forge.ConfiguredGitHubURL(),
			Config:        harness.BuildConfigMap(orgCfg),
			SourceURL:     sourceURL,
			Blocks:        blocks,
			Agent:         agentName,
			// --update re-resolves from the source, not the URL index, so an
			// upstream change is recorded even on the cache that wrote the
			// lock. Offline-miss errors advise the named command.
			BypassURLIndex:    update,
			ResolvedKeys:      resolvedKeys,
			LockUpdateCommand: lockUpdateHint(agentName, fullsendDir, forgeFlag, true),
		})
		if loadErr != nil {
			printer.StepFail(fmt.Sprintf("Failed to load harness (forge: %s)", platform))
			return nil, fmt.Errorf("loading harness for forge %q: %w", platform, loadErr)
		}

		// A harness without its own forge block runs on every platform its
		// base chain configures, composing that platform's base forge files.
		// Lock each of those variants too (#8988).
		if platform == "" && addBasePlatforms {
			forgePlatforms = append(forgePlatforms, h.BaseForgePlatforms()...)
		}

		// Run lint diagnostics (non-fatal), deduplicating across forge variants
		for _, diag := range append(h.Lint(), reservedSandboxEnvDiagnostics(h)...) {
			key := diag.String()
			if !linted[key] {
				linted[key] = true
				emitDiagnosticWithContext(printer, agentName, diag)
			}
		}

		if err := h.ResolveRelativeTo(absFullsendDir); err != nil {
			printer.StepFail("Path validation failed")
			return nil, fmt.Errorf("resolving paths: %w", err)
		}

		newBaseDeps := 0
		for _, bd := range baseDeps {
			if !seen[bd.URL] {
				seen[bd.URL] = true
				newBaseDeps++
				allDeps = append(allDeps, resolve.Dependency{
					Field:     bd.Field,
					URL:       bd.URL,
					LocalPath: bd.LocalPath,
					SHA256:    bd.SHA256,
					FetchedAt: bd.FetchedAt,
					CacheHit:  bd.CacheHit,
					Type:      bd.Type,
					Warning:   bd.Warning,
				})
			}
		}

		// The config-level subset check runs for URL-referencing harnesses;
		// fetch-only and bare-declaration harnesses were already validated
		// against the same org config by the raw-declaration gate above,
		// before the up-to-date return (#9291).
		if h.HasURLReferences() {
			if orgCfg == nil {
				orgCfg, err = requireOrgConfig(orgConfigPath, printer)
				if err != nil {
					return nil, err
				}
				orgAllowlist = orgCfg.AllowedResources()
			}
			if err := h.ValidateAllowedRemoteResources(orgCfg.AllowedResources()); err != nil {
				printer.StepFail("Remote resource allowlist validation failed")
				return nil, fmt.Errorf("validating allowed remote resources: %w", err)
			}
		}

		if !h.HasURLReferences() {
			switch {
			case newBaseDeps > 0:
				noun := "dependency"
				if newBaseDeps > 1 {
					noun = "dependencies"
				}
				if platform != "" {
					printer.StepDone(fmt.Sprintf("Resolved %d base %s (forge: %s)", newBaseDeps, noun, platform))
				} else {
					printer.StepDone(fmt.Sprintf("Resolved %d base %s", newBaseDeps, noun))
				}
			case len(baseDeps) > 0:
				if platform != "" {
					printer.StepInfo(fmt.Sprintf("Forge variant %q: base dependencies already resolved", platform))
				} else {
					printer.StepInfo("Base dependencies already resolved")
				}
			default:
				if platform != "" {
					printer.StepInfo(fmt.Sprintf("Forge variant %q has no remote dependencies", platform))
				}
			}
			// Base-composed plugins are already local here; hold them to
			// the same on-disk checks fullsend run applies.
			if err := h.ValidatePluginDirs(); err != nil {
				printer.StepFail("Plugin validation failed")
				return nil, err
			}
			continue
		}

		if platform != "" {
			printer.StepStart(fmt.Sprintf("Resolving dependencies (forge: %s)", platform))
		} else {
			printer.StepStart("Resolving dependencies")
		}

		resolveGitToken := rFlags.gitToken
		if resolveGitToken == "" {
			var tokenErr error
			resolveGitToken, tokenErr = resolveToken()
			if tokenErr != nil {
				printer.StepWarn("Git token not available; private repo skill fetches may fail")
			}
		}

		result, resolveErr := resolve.ResolveHarness(ctx, h, resolve.ResolveOpts{
			WorkspaceRoot: absFullsendDir,
			FetchPolicy:   policy,
			AuditLogPath:  filepath.Join(absFullsendDir, ".fullsend-cache", "fetch-audit.jsonl"),
			OrgAllowlist:  orgAllowlist,
			MaxDepth:      rFlags.maxDepth,
			MaxResources:  rFlags.maxResources,
			TreeFetcher:   rFlags.treeFetcher,
			GitToken:      resolveGitToken,
		})
		if resolveErr != nil {
			printer.StepFail("Resolution failed")
			return nil, fmt.Errorf("resolving remote resources: %w", resolveErr)
		}
		for _, dep := range result.Deps {
			if dep.Warning != "" {
				printer.StepWarn(dep.Warning)
			}
			if !seen[dep.URL] {
				seen[dep.URL] = true
				allDeps = append(allDeps, dep)
			}
		}

		printer.StepDone(fmt.Sprintf("Resolved %d dependencies", len(result.Deps)))

		// URL plugins are only format-checked once fetched; run the same
		// on-disk plugin checks fullsend run applies so a lock never
		// records an entry run would refuse.
		if err := h.ValidatePluginDirs(); err != nil {
			printer.StepFail("Plugin validation failed")
			return nil, err
		}
	}

	if len(allDeps) == 0 {
		printer.StepDone("Harness has no remote dependencies — nothing to lock")
		return nil, nil
	}

	now := time.Now().UTC()
	lockDeps := make([]lock.DependencyEntry, 0, len(allDeps))
	for _, dep := range allDeps {
		entry := lock.DependencyEntry{
			Field:     dep.Field,
			URL:       dep.URL,
			SHA256:    dep.SHA256,
			Type:      dep.Type,
			FetchedAt: dep.FetchedAt,
		}
		if dep.Type == "directory" {
			_, dirEntry, err := fetch.CacheGetDir(absFullsendDir, dep.SHA256)
			if err != nil {
				return nil, fmt.Errorf("reading cached directory for %s: %w", dep.Field, err)
			}
			if dirEntry == nil {
				return nil, fmt.Errorf("directory %s (%s) was just resolved but is missing from cache", dep.Field, dep.URL)
			}
			for _, f := range dirEntry.Files {
				entry.Files = append(entry.Files, lock.FileEntry{
					Path:   f.Path,
					SHA256: f.SHA256,
				})
			}
		}
		lockDeps = append(lockDeps, entry)
	}

	// When the harness was resolved from a config URL, harnessPath is a
	// cache-internal path (e.g. .fullsend-cache/<sha>/content) whose
	// basename is meaningless. Use the agent name to construct a stable,
	// human-readable Source identifier instead.
	source := filepath.Join("harness", filepath.Base(harnessPath))
	if len(agentSourceDeps) > 0 {
		source = filepath.Join("harness", agentName+".yaml")
	}

	return &lockResult{
		harnessLock: lock.HarnessLock{
			Source:       source,
			SHA256:       harnessHash,
			ResolvedAt:   now,
			Dependencies: lockDeps,
		},
		deps: allDeps,
	}, nil
}

// runLockAll locks all harness files in the harness directory.
func runLockAll(ctx context.Context, fullsendDir, forgeFlag string, update bool, rFlags resolveFlags, printer *ui.Printer) error {
	printer.Banner(Version())
	printer.Header("Locking all harnesses")
	printer.Blank()

	absFullsendDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}

	if forgeFlag != "" && !harness.ValidForgePlatform(forgeFlag) {
		return fmt.Errorf("--forge: %q is not a valid forge platform (valid: %s)", forgeFlag, harness.ForgeKeyList())
	}

	harnessDir := filepath.Join(absFullsendDir, "harness")
	agentNames, err := discoverHarnessNames(harnessDir)
	if err != nil {
		return err
	}

	// Merge config-registered agent names so --all covers agents
	// resolved from config entries (not just local harness files).
	orgConfigPath := filepath.Join(absFullsendDir, "config.yaml")
	orgCfg, err := loadLockConfig(orgConfigPath)
	if err != nil {
		return err
	}
	if orgCfg != nil {
		// Fail before touching lock.yaml: continuing with only the local
		// harness names would make the prune step below treat every
		// config-registered agent as removed and delete its lock entry.
		registered, regErr := harness.RegisteredAgents(orgCfg)
		if regErr != nil {
			return fmt.Errorf("discovering config-registered agents: %w", regErr)
		}
		localSet := make(map[string]bool, len(agentNames))
		for _, n := range agentNames {
			localSet[n] = true
		}
		for _, ra := range registered {
			if !localSet[ra.Name] {
				localSet[ra.Name] = true
				agentNames = append(agentNames, ra.Name)
			}
		}
		sort.Strings(agentNames)
	}

	if len(agentNames) == 0 {
		printer.StepWarn("No harness files found locally or in config")
		return nil
	}

	lockPath := filepath.Join(absFullsendDir, "lock.yaml")
	lf, err := loadLockOrAbort(lockPath, printer)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	if lf == nil {
		lf = &lock.LockFile{GeneratedAt: now}
	}

	var locked []string
	var upToDate int
	var pruned []string

	// --update re-resolves each URL once per invocation, shared across
	// every agent: agents that share a base take the index entries the
	// first agent's compose passes wrote instead of re-fetching them.
	resolvedKeys := make(map[string]bool)

	for _, name := range agentNames {
		printer.Header("Locking dependencies: " + name)
		printer.Blank()

		result, lockErr := lockOneAgent(ctx, name, fullsendDir, absFullsendDir, forgeFlag, update, lf, rFlags, resolvedKeys, printer)
		if lockErr != nil {
			if len(locked) > 0 {
				printer.StepStart("Writing partial lock file (preserving progress)")
				if saveErr := lock.Save(lockPath, lf); saveErr != nil {
					printer.StepWarn("Failed to save partial progress: " + saveErr.Error())
				} else {
					printer.StepDone(fmt.Sprintf("Saved %d harnesses before failure: %s", len(locked), strings.Join(locked, ", ")))
				}
			}
			return fmt.Errorf("%s: %w", name, lockErr)
		}
		if result != nil {
			printResolvedDeps(printer, result.deps)
			lf.SetHarness(name, result.harnessLock)
			locked = append(locked, name)
		} else if entry := lf.Lookup(name); entry != nil {
			if isHarnessUpToDate(absFullsendDir, name, entry, orgCfg, printer) {
				upToDate++
			} else {
				delete(lf.Harnesses, name)
				pruned = append(pruned, name)
				printer.StepInfo(fmt.Sprintf("Pruned stale lock entry for %s (no longer has remote dependencies)", name))
			}
		}
	}

	// Prune lock entries for harnesses removed from the directory.
	for _, name := range lf.HarnessNames() {
		if !slices.Contains(agentNames, name) && !slices.Contains(locked, name) {
			delete(lf.Harnesses, name)
			pruned = append(pruned, name)
			printer.StepInfo(fmt.Sprintf("Pruned lock entry for removed harness %s", name))
		}
	}

	dirty := len(locked) > 0 || len(pruned) > 0
	if !dirty {
		if upToDate > 0 {
			printer.StepDone(fmt.Sprintf("All %d harnesses already up to date", upToDate))
		} else {
			printer.StepDone("No harnesses have remote dependencies — nothing to lock")
		}
		return nil
	}

	printer.StepStart("Writing lock file")
	if err := lock.Save(lockPath, lf); err != nil {
		printer.StepFail("Failed to write lock file")
		return fmt.Errorf("saving lock file: %w", err)
	}

	var summary []string
	if len(locked) > 0 {
		summary = append(summary, fmt.Sprintf("locked %d: %s", len(locked), strings.Join(locked, ", ")))
	}
	if len(pruned) > 0 {
		summary = append(summary, fmt.Sprintf("pruned %d: %s", len(pruned), strings.Join(pruned, ", ")))
	}
	printer.StepDone(strings.Join(summary, "; "))

	return nil
}

// errHarnessNotFound is returned by resolveHarnessPath when neither
// <agent>.yaml nor <agent>.yml exists in the harness directory.
var errHarnessNotFound = errors.New("harness file not found")

// localHarnessPaths returns where agentName's harness file may live in the
// local harness directory: the .yaml path, which wins, and the .yml path.
func localHarnessPaths(dir, agentName string) (yamlPath, ymlPath string) {
	return filepath.Join(dir, "harness", agentName+".yaml"), filepath.Join(dir, "harness", agentName+".yml")
}

// resolveHarnessPath finds the harness file for agentName, preferring .yaml
// over .yml. Warns via printer when both extensions exist.
func resolveHarnessPath(dir, agentName string, printer *ui.Printer) (string, error) {
	yamlPath, ymlPath := localHarnessPaths(dir, agentName)
	if _, err := os.Stat(yamlPath); err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("checking harness file: %w", err)
		}
		if _, ymlErr := os.Stat(ymlPath); ymlErr != nil {
			if !os.IsNotExist(ymlErr) {
				return "", fmt.Errorf("checking harness file: %w", ymlErr)
			}
			return "", fmt.Errorf("%w: tried %s.yaml and %s.yml", errHarnessNotFound, agentName, agentName)
		}
		return ymlPath, nil
	}
	if _, ymlErr := os.Stat(ymlPath); ymlErr == nil {
		printer.StepWarn(fmt.Sprintf("Both %s.yaml and %s.yml exist; using .yaml", agentName, agentName))
	}
	return yamlPath, nil
}

// resolveHarnessForLock finds the harness for agentName, trying the local
// harness directory first and falling back to config-driven resolution
// when no local file exists. Returns the local filesystem path and any
// fetch dependencies from URL-based agent resolution.
func resolveHarnessForLock(ctx context.Context, absFullsendDir, agentName string, orgCfg config.ConfigReader, rFlags resolveFlags, policy fetch.FetchPolicy, printer *ui.Printer) (string, []resolve.Dependency, error) {
	harnessPath, localErr := resolveHarnessPath(absFullsendDir, agentName, printer)
	if localErr == nil {
		return harnessPath, nil, nil
	}

	// Only fall back to config when the harness file was not found.
	// Permission errors and other I/O failures should propagate directly.
	if !errors.Is(localErr, errHarnessNotFound) {
		return "", nil, localErr
	}

	// Local file not found — try config-driven resolution.
	if orgCfg == nil {
		return "", nil, fmt.Errorf("agent %q: harness file not found locally and no config.yaml for fallback resolution", agentName)
	}

	if config.IsAgentExplicitlyDisabled(orgCfg.AgentEntries(), agentName) {
		return "", nil, fmt.Errorf("agent %q is explicitly disabled in config", agentName)
	}

	entry := findConfigAgentEntry(orgCfg.AgentEntries(), agentName)
	if entry == nil {
		return "", nil, fmt.Errorf("agent %q not found in local harness directory or config", agentName)
	}

	composeGitToken := rFlags.gitToken
	if composeGitToken == "" {
		var tokenErr error
		composeGitToken, tokenErr = resolveToken()
		if tokenErr != nil {
			printer.StepWarn("Git token not available; private repo agent fetches may fail")
		}
	}

	if harness.IsURL(entry.Source) {
		printer.StepStart(fmt.Sprintf("Fetching agent harness: %s", agentName))
	}
	resolved, resolveErr := harness.ResolveRegisteredPath(ctx, absFullsendDir, *entry, orgCfg.AllowedResources(), harness.ComposeOpts{
		WorkspaceRoot: absFullsendDir,
		FetchPolicy:   policy,
		TreeFetcher:   rFlags.treeFetcher,
		GitToken:      composeGitToken,
		GitHubURL:     forge.ConfiguredGitHubURL(),
	})
	if resolveErr != nil {
		if harness.IsURL(entry.Source) {
			printer.StepFail("Failed to fetch agent harness")
		}
		return "", nil, fmt.Errorf("resolving config agent %q: %w", agentName, resolveErr)
	}

	if harness.IsURL(entry.Source) {
		printer.StepDone(fmt.Sprintf("Agent %s resolved from config (URL)", agentName))
		dep := resolve.Dependency{
			Field:     "agent_source",
			URL:       resolved.Dep.URL,
			LocalPath: resolved.Dep.LocalPath,
			SHA256:    resolved.Dep.SHA256,
			FetchedAt: resolved.Dep.FetchedAt,
			CacheHit:  resolved.Dep.CacheHit,
			Type:      resolved.Dep.Type,
			Warning:   resolved.Dep.Warning,
		}
		return resolved.Path, []resolve.Dependency{dep}, nil
	}
	printer.StepDone(fmt.Sprintf("Agent %s resolved from config (local path)", agentName))
	return resolved.Path, nil, nil
}

// discoverHarnessNames returns sorted agent names from *.yaml and *.yml files
// in the given directory.
func discoverHarnessNames(dir string) ([]string, error) {
	var names []string
	seen := make(map[string]bool)

	for _, pattern := range []string{"*.yaml", "*.yml"} {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return nil, fmt.Errorf("globbing harness files: %w", err)
		}
		for _, path := range matches {
			base := filepath.Base(path)
			ext := filepath.Ext(base)
			name := strings.TrimSuffix(base, ext)
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}

	sort.Strings(names)
	return names, nil
}

// isHarnessUpToDate checks whether a lock entry's hash matches the current
// harness file on disk and the agent's harness: blocks. Used by runLockAll
// to distinguish "already locked" from "re-evaluated with no remote deps"
// when lockOneAgent returns nil.
func isHarnessUpToDate(absFullsendDir, name string, entry *lock.HarnessLock, orgCfg config.ConfigReader, printer *ui.Printer) bool {
	harnessPath, err := resolveHarnessPath(absFullsendDir, name, printer)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Cannot stat harness for %s: %v; preserving lock entry", name, err))
		return true
	}
	data, err := os.ReadFile(harnessPath)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Cannot read %s: %v; preserving lock entry", harnessPath, err))
		return true
	}
	hash, err := lockHarnessHash(data, lockHarnessBlocks(orgCfg, absFullsendDir, name, harnessPath))
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Cannot hash the harness: blocks of %s: %v; preserving lock entry", name, err))
		return true
	}
	return !entry.IsStale(hash)
}

// lockHarnessBlocks returns the harness: blocks lock composes on harnessPath:
// those of agentName's agents: entry when harnessPath is that entry's
// harness. lock prefers a local harness/<name> file, but fullsend run
// composes the blocks on the entry's source or on the built-in agent, so a
// local file the entry does not name is locked without them.
func lockHarnessBlocks(orgCfg config.ConfigReader, absFullsendDir, agentName, harnessPath string) []*config.AgentHarness {
	if orgCfg == nil {
		return nil
	}
	entries := orgCfg.AgentEntries()
	entry, ok := config.AgentSettingsFor(entries, agentName)
	if !ok {
		return nil
	}
	if entry.Source == "" || harness.IsURL(entry.Source) {
		// lock resolved this entry's harness unless a local file took its place.
		if yamlPath, ymlPath := localHarnessPaths(absFullsendDir, agentName); harnessPath == yamlPath || harnessPath == ymlPath {
			return nil
		}
	} else if !sameFile(filepath.Join(absFullsendDir, entry.Source), harnessPath) {
		return nil
	}
	return config.HarnessBlocksFor(entries, agentName)
}

// sameFile reports whether two paths name one existing file.
func sameFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// lockHarnessHash is the hash a lock entry records for an agent's harness:
// the harness file's, or, when the agent's agents: entry carries harness:
// blocks (ADR 0162), the hash of the file followed by each block, so a
// change to a block makes the entry stale like a change to the file. An
// agent without blocks keeps the file hash existing entries record.
func lockHarnessHash(harnessData []byte, blocks []*config.AgentHarness) (string, error) {
	if len(blocks) == 0 {
		return fetch.ComputeSHA256(harnessData), nil
	}
	buf := bytes.NewBuffer(slices.Clone(harnessData))
	for _, b := range blocks {
		data, err := yaml.Marshal(b)
		if err != nil {
			return "", fmt.Errorf("serializing harness: block: %w", err)
		}
		buf.WriteString("\n--- agents entry harness: block\n")
		buf.Write(data)
	}
	return fetch.ComputeSHA256(buf.Bytes()), nil
}

// lockForgePlatforms determines which forge platform(s) to lock. When a
// specific platform is requested, returns just that one. When empty,
// loads the raw harness to discover forge keys and returns all of them.
// If the harness has no forge section, returns a single empty string
// (lock the harness as-is).
//
// addBasePlatforms reports that the harness declares no forge block at
// all, so it runs on any platform with whatever the base chain configures
// for it. Those platforms are only known once the chain is composed; the
// caller adds them after composing the empty-platform variant. A harness
// with its own forge block cannot run on a platform it does not list, so
// its keys are the complete set.
func lockForgePlatforms(harnessPath, forgePlatform string) (platforms []string, addBasePlatforms bool, err error) {
	if forgePlatform != "" {
		return []string{forgePlatform}, false, nil
	}

	h, err := harness.LoadRaw(harnessPath)
	if err != nil {
		return nil, false, fmt.Errorf("loading harness for forge discovery: %w", err)
	}

	if len(h.Forge) == 0 {
		return []string{""}, h.Forge == nil, nil
	}

	platforms = make([]string, 0, len(h.Forge))
	for key := range h.Forge {
		if !harness.ValidForgePlatform(key) {
			return nil, false, fmt.Errorf("forge: unrecognized key %q in harness (valid: %s)", key, harness.ForgeKeyList())
		}
		platforms = append(platforms, key)
	}
	sort.Strings(platforms)
	return platforms, false, nil
}

// lockCleanURLPin splits a URL into its clean form — the form lock and
// resolve key dependency URLs by, a #sha256= fragment stripped — and that
// fragment's pin, empty when the URL carries none.
func lockCleanURLPin(u string) (clean, pin string) {
	clean, pin, _ = harness.ParseIntegrityHash(u)
	if clean == "" {
		clean = u
	}
	return clean, pin
}

// lockCleanURL strips a #sha256= fragment, the form lock and resolve key
// dependency URLs by.
func lockCleanURL(u string) string {
	clean, _ := lockCleanURLPin(u)
	return clean
}

// skillOverrideReplay is one skill file override value resolveFromLock sets.
type skillOverrideReplay struct {
	skill int
	key   string
	path  string
}

// planSkillOverrideReplay works out the skill file override values a lock
// replay sets, without changing the harness.
//
// An override that names a URL gets the cached file of the lock entry for
// that URL, whatever field the entry is recorded under: runLock and resolve
// keep one entry per URL, so it may sit under agent, policy, another skill's
// override or an overlay. A URL with no entry is an error.
//
// An override that is a path is left as it is.
// A URL base's cached relative files follow the URL index, not the lock (#8979).
func planSkillOverrideReplay(h *harness.Harness, deps []resolve.Dependency) ([]skillOverrideReplay, error) {
	byURL := make(map[string]string, len(deps))
	for _, d := range deps {
		if d.Type == "directory" {
			continue
		}
		byURL[lockCleanURL(d.URL)] = d.LocalPath
	}

	var plan []skillOverrideReplay
	for i := range h.Skills {
		for key, val := range h.Skills[i].Overrides {
			if val == nil || *val == "" || !harness.IsURL(*val) {
				continue
			}
			localPath, ok := byURL[lockCleanURL(*val)]
			if !ok {
				return nil, fmt.Errorf("skills[%d]: override %q URL %s has no entry in the lock file (it may come from an overlay that did not match at lock time); resolving without the lock", i, key, *val)
			}
			plan = append(plan, skillOverrideReplay{skill: i, key: key, path: localPath})
		}
	}
	return plan, nil
}

// runLockState is what runAgent reads from lock.yaml before composition.
type runLockState struct {
	loadErr error             // lock.yaml exists but cannot be loaded
	entry   *lock.HarnessLock // agentName's entry; nil if none
	stale   bool              // entry does not match the harness file and blocks
	// pins are the current entry's pins for harness.LoadWithBase, which
	// resolves a URL base's relative files to them instead of the cache URL
	// index (#8979). Nil when there is no current entry.
	pins map[string]harness.LockedPin
}

// readRunLock reads agentName's entry in <absFullsendDir>/lock.yaml and
// checks it against the harness at harnessPath and the agent's harness:
// blocks.
func readRunLock(absFullsendDir, agentName, harnessPath string, blocks []*config.AgentHarness) (runLockState, error) {
	lf, err := lock.Load(filepath.Join(absFullsendDir, "lock.yaml"))
	if err != nil {
		return runLockState{loadErr: err}, nil
	}
	entry := lf.Lookup(agentName)
	if entry == nil {
		return runLockState{}, nil
	}
	data, err := os.ReadFile(harnessPath)
	if err != nil {
		return runLockState{}, fmt.Errorf("reading harness file for lock check: %w", err)
	}
	hash, err := lockHarnessHash(data, blocks)
	if err != nil {
		return runLockState{}, err
	}
	st := runLockState{entry: entry, stale: entry.IsStale(hash)}
	if st.stale {
		return st, nil
	}
	st.pins = make(map[string]harness.LockedPin, len(entry.Dependencies))
	for _, dep := range entry.Dependencies {
		if dep.URL != "" && dep.SHA256 != "" {
			st.pins[dep.URL] = harness.LockedPin{SHA256: dep.SHA256, Type: dep.Type}
		}
	}
	return st, nil
}

// unpinnedDeps returns the URLs of composed dependencies that pins lacks. A
// base harness is skipped: its #sha256 fragment pins it, not the lock.
func unpinnedDeps(deps []harness.Dependency, pins map[string]harness.LockedPin) []string {
	var urls []string
	seen := make(map[string]bool)
	for _, dep := range deps {
		if dep.URL == "" || dep.Field == "base" || seen[dep.URL] {
			continue
		}
		seen[dep.URL] = true
		if _, ok := pins[dep.URL]; !ok {
			urls = append(urls, dep.URL)
		}
	}
	return urls
}

// resolveFromLock resolves harness dependencies using a lock file entry instead
// of fetching from the network. For each pinned dependency, it verifies the
// content exists in the local cache and replaces the harness URL field with the
// cache path. Returns an error if any pinned dependency is missing from cache,
// except a base's overlay file. The lock pins the files of every overlay, but
// a run fetches only those of the overlays that match
// (harness.ComposeOpts.SkipUnmatchedOverlays), and it has done so before it
// calls resolveFromLock. An overlay file that is still missing is one this run
// does not use, so its entry is left out of the result.
//
// Its cache-miss, allowlist and missing-lock-entry errors advise
// lockUpdateCommand (the caller's `fullsend lock <name> --update`), so the
// advice names the harness and succeeds as written. The cache-miss advice is
// worded for the run's mode (offline, the caller's fetch policy): only an
// offline run is told to rerun without --offline to fetch the pinned content;
// an online run is already falling back to normal resolution, which re-fetches
// the pinned content and verifies it against the lock.
//
// transitive is false when the run disables transitive resolution
// (--max-depth 0); replay then adds no skill dependencies.
//
// All changes are made on a working copy of target (lockReplayCopy), which
// replaces *target only when replay succeeds. Any error therefore leaves
// target exactly as it was passed in, and the caller can safely fall back to
// network-based resolution with it. Cache-side effects (named symlinks, file
// permissions) may still have been applied.
func resolveFromLock(target *harness.Harness, entry *lock.HarnessLock, lockUpdateCommand, workspaceRoot string, orgAllowlist []string, offline, transitive bool, printer *ui.Printer) (resolve.ResolveResult, error) {
	h := lockReplayCopy(target)

	// The cache-miss advice names what the run's mode can actually do: an
	// offline run is the one that can be told to rerun without --offline to
	// fetch the pinned content; an online run is already falling back to
	// normal resolution, which re-fetches the pinned content and verifies it
	// against the lock.
	cacheMissAdvice := "an online run re-fetches and verifies it (run falls back to normal resolution)"
	if offline {
		cacheMissAdvice = "rerun without --offline to fetch the pinned content (run falls back to normal resolution)"
	}

	type mutation struct {
		field     string
		url       string
		localPath string
		sha256    string
	}

	var mutations []mutation
	var deps []resolve.Dependency
	var profiles []resolve.ResolvedProfile
	var providers []resolve.ResolvedProvider

	for _, lockDep := range entry.Dependencies {
		// Agent source URLs are validated against the config-level allowlist
		// during lock creation, not the harness's own AllowedRemoteResources.
		// Skip both harness-level and config-level allowlist checks for
		// agent_source entries — they were validated at lock creation time.
		if lockDep.Field != "agent_source" &&
			h.MatchingAllowedPrefix(lockDep.URL) == "" &&
			harness.MatchingAllowedPrefixInList(lockDep.URL, orgAllowlist) == "" {
			return resolve.ResolveResult{}, fmt.Errorf(
				"locked dependency %s (%s) is no longer in allowed_remote_resources — run %s to update",
				lockDep.Field, lockDep.URL, lockUpdateCommand)
		}

		var localPath string
		var cachedContent []byte
		isOverlayFile := strings.HasPrefix(lockDep.Field, "overlays[")

		if lockDep.Type == "directory" {
			treePath, _, err := fetch.CacheGetDir(workspaceRoot, lockDep.SHA256)
			if err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("dir cache integrity check failed for %s: %w", lockDep.Field, err)
			}
			if treePath == "" {
				if isOverlayFile {
					continue
				}
				return resolve.ResolveResult{}, fmt.Errorf("dependency %s (%s) is pinned in lock file with sha256=%s but not in cache — %s, or run %s to re-pin to its source", lockDep.Field, lockDep.URL, lockDep.SHA256, cacheMissAdvice, lockUpdateCommand)
			}
			localPath = treePath
			if isScriptLockField(lockDep.Field) {
				scriptName := path.Base(lockDep.URL)
				dirName := path.Base(path.Dir(lockDep.URL))
				namedPath, symlinkErr := fetch.CacheNamedSymlink(treePath, dirName)
				if symlinkErr != nil {
					return resolve.ResolveResult{}, fmt.Errorf("naming cached script dir for %s: %w", lockDep.Field, symlinkErr)
				}
				localPath = filepath.Join(namedPath, scriptName)
			} else if isTreeLockField(lockDep.Field) {
				dirName, dirErr := lockTreeDirName(lockDep.Field, lockDep.URL)
				if dirErr != nil {
					return resolve.ResolveResult{}, dirErr
				}
				if strings.HasPrefix(lockDep.Field, "plugins[") && !harness.ValidPluginBasename(dirName) {
					return resolve.ResolveResult{}, fmt.Errorf("%s: cached basename %q contains invalid characters (allowed: a-z, A-Z, 0-9, _, -)", lockDep.Field, dirName)
				}
				namedPath, symlinkErr := fetch.CacheNamedSymlink(treePath, dirName)
				if symlinkErr != nil {
					return resolve.ResolveResult{}, fmt.Errorf("naming cached dir for %s: %w", lockDep.Field, symlinkErr)
				}
				localPath = namedPath
			}
		} else {
			content, _, err := fetch.CacheGet(workspaceRoot, lockDep.SHA256)
			if err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("cache integrity check failed for %s: %w", lockDep.Field, err)
			}
			if content == nil {
				if isOverlayFile {
					continue
				}
				return resolve.ResolveResult{}, fmt.Errorf("dependency %s (%s) is pinned in lock file with sha256=%s but not in cache — %s, or run %s to re-pin to its source", lockDep.Field, lockDep.URL, lockDep.SHA256, cacheMissAdvice, lockUpdateCommand)
			}
			cachedContent = content
			cachePath, err := fetch.CachePath(workspaceRoot, lockDep.SHA256)
			if err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("computing cache path for %s: %w", lockDep.Field, err)
			}
			localPath = filepath.Join(cachePath, "content")
		}

		depType := lockDep.Type
		if depType == "" {
			depType = "file"
		}
		if strings.HasPrefix(lockDep.Field, "plugins[") {
			var idx int
			if _, err := fmt.Sscanf(lockDep.Field, "plugins[%d]", &idx); err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("lock file entry %q: cannot parse plugin index: %w", lockDep.Field, err)
			}
			if idx < 0 || idx >= len(h.Plugins) {
				return resolve.ResolveResult{}, fmt.Errorf("lock file entry %q: plugin index %d out of range (have %d plugins)", lockDep.Field, idx, len(h.Plugins))
			}
			if depType != "directory" {
				return resolve.ResolveResult{}, fmt.Errorf("lock file entry %q: plugins must be directory-type, got %q", lockDep.Field, depType)
			}
		}
		// For openshell.profiles[...] this captures the pre-rename "content"
		// path (the .yaml rename happens below), but that is safe: the profile
		// mutation case is a deliberate no-op — profiles are consumed via the
		// ResolvedProfile list, not by mutating a harness field. Keep it a
		// no-op if that switch ever grows a profile case, or move this append
		// after the rename.
		mutations = append(mutations, mutation{field: lockDep.Field, url: lockDep.URL, localPath: localPath, sha256: lockDep.SHA256})
		dep := resolve.Dependency{
			Field:     lockDep.Field,
			URL:       lockDep.URL,
			LocalPath: localPath,
			SHA256:    lockDep.SHA256,
			FetchedAt: lockDep.FetchedAt,
			CacheHit:  true,
			Type:      depType,
		}

		// Reconstruct ResolvedProfile/ResolvedProvider from cached content
		// (reuses bytes already loaded by CacheGet above).
		// Profiles and providers are always file-type; skip for directories.
		if cachedContent == nil {
			deps = append(deps, dep)
			continue
		}
		if strings.HasPrefix(lockDep.Field, "openshell.profiles[") ||
			(strings.HasPrefix(lockDep.Field, "forge.") && strings.Contains(lockDep.Field, ".openshell.profiles[")) ||
			(strings.HasPrefix(lockDep.Field, "overlays[") && strings.Contains(lockDep.Field, ".openshell.profiles[")) {
			// A lock entry for a platform other than the run's must not
			// become an imported profile (#8988).
			selected, err := lockForgeEntrySelected(lockDep, localPath, h.OpenShellProfiles())
			if err != nil {
				return resolve.ResolveResult{}, err
			}
			if !selected {
				deps = append(deps, dep)
				continue
			}
			id, err := resolve.ParseProfileID(cachedContent)
			if err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("cached profile %s: %w", lockDep.Field, err)
			}
			// Create a named symlink so openshell sees a .yaml extension
			// instead of the extensionless cache-internal "content" filename.
			namedPath, symlinkErr := fetch.CacheNamedSymlink(localPath, id+".yaml")
			if symlinkErr != nil {
				return resolve.ResolveResult{}, fmt.Errorf("naming cached profile %s: %w", lockDep.Field, symlinkErr)
			}
			localPath = namedPath
			dep.LocalPath = namedPath
			profiles = append(profiles, resolve.ResolvedProfile{ID: id, LocalPath: localPath, FromURL: true})
		} else if strings.HasPrefix(lockDep.Field, "providers[") ||
			(strings.HasPrefix(lockDep.Field, "forge.") && strings.Contains(lockDep.Field, ".providers[")) ||
			(strings.HasPrefix(lockDep.Field, "overlays[") && strings.Contains(lockDep.Field, ".providers[")) {
			// A lock entry for a platform other than the run's must not
			// attach its provider, and the credential scope it carries, to
			// this run's sandbox (#8988).
			selected, err := lockForgeEntrySelected(lockDep, localPath, h.Providers)
			if err != nil {
				return resolve.ResolveResult{}, err
			}
			if !selected {
				deps = append(deps, dep)
				continue
			}
			var def harness.ProviderDef
			if err := yaml.Unmarshal(cachedContent, &def); err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("parsing cached provider %s: %w", lockDep.Field, err)
			}
			if def.Name == "" {
				return resolve.ResolveResult{}, fmt.Errorf("cached provider %s has no name", lockDep.Field)
			}
			if !resolve.ValidIdentifier(def.Name) {
				return resolve.ResolveResult{}, fmt.Errorf("cached provider %s: name %q contains invalid characters", lockDep.Field, def.Name)
			}
			if def.Type == "" {
				return resolve.ResolveResult{}, fmt.Errorf("cached provider %s has no type", lockDep.Field)
			}
			if !resolve.ValidIdentifier(def.Type) {
				return resolve.ResolveResult{}, fmt.Errorf("cached provider %s: type %q contains invalid characters", lockDep.Field, def.Type)
			}
			if w := resolve.WarnLiteralCredentials(def.Name, def.Credentials); w != "" {
				dep.Warning = w
			}
			providers = append(providers, resolve.ResolvedProvider{Def: def, LocalPath: localPath, FromURL: true})
		}
		deps = append(deps, dep)
	}

	// Pre-validate plugin URL entries before applying any mutations,
	// preserving the collect-then-apply contract: a validation failure
	// here returns with the harness unchanged.
	resolvedURLs := make(map[string]string, len(deps))
	for _, d := range deps {
		resolvedURLs[d.URL] = d.LocalPath
	}
	for i, e := range h.Plugins {
		if p := e.Path; harness.IsURL(p) {
			cleanURL, _, _ := harness.ParseIntegrityHash(p)
			if cleanURL == "" {
				cleanURL = p
			}
			if _, ok := resolvedURLs[cleanURL]; !ok {
				return resolve.ResolveResult{}, fmt.Errorf("plugins[%d] (%s) has no entry in the lock file — run %s to update", i, p, lockUpdateCommand)
			}
			forgeInfo, parseErr := forge.ParseForgeURL(cleanURL)
			if parseErr == nil {
				dirName := filepath.Base(forgeInfo.Path)
				if !harness.ValidPluginBasename(dirName) {
					return resolve.ResolveResult{}, fmt.Errorf("plugins[%d]: basename %q contains invalid characters (allowed: a-z, A-Z, 0-9, _, -)", i, dirName)
				}
			}
		}
	}

	// A URL entry in a list field (skills, providers, openshell.profiles)
	// that the lock has no entry for, or that is pinned to another revision
	// than the lock entry for the same URL, is an overlay that matched only
	// at run time: the lock is composed without an event, so it recorded the
	// no-event composition. Replaying would silently run the locked revision
	// or drop the entry, so fail naming the field and URL — before any
	// mutation, leaving the harness unchanged for the caller's fallback to
	// normal resolution. The pin-mismatch arm is worded like the guards the
	// base already has (the policy guard and the skills replay guard), so
	// every replay refusal reads the same. The entry's role is checked too:
	// replay rebuilds providers, profiles and skills from each lock entry's
	// own field, so a URL the lock records only under a different list role
	// (an overlay-added provider URL the lock holds only as a profile, a
	// skills URL it holds only as a plugin) would pass a URL-and-pin check
	// and still be stripped by the cleanup below without being rebuilt.
	lockedPins := make(map[string]string, len(deps))
	lockedFields := make(map[string][]string, len(deps))
	for _, d := range deps {
		lockedPins[d.URL] = d.SHA256
		if !slices.Contains(lockedFields[d.URL], d.Field) {
			lockedFields[d.URL] = append(lockedFields[d.URL], d.Field)
		}
	}
	// A direct skill URL the lock names only as the parent of a
	// skills[<parentURL>:dep<N>] transitive field and holds no entry of
	// its own is not overlay-added: replay covers it through the transitive
	// dep selected by parent. A parent that does hold an entry keeps that
	// entry's pin checked like any other URL: the later guards cover only
	// directory dependencies and the slot the lock recorded, so a re-pinned
	// file-type parent whose slot an overlay shifted would otherwise be
	// dropped silently.
	lockedParents := make(map[string]bool, len(deps))
	for _, d := range deps {
		if parent, ok := transitiveSkillParentURL(d.Field); ok {
			lockedParents[parent] = true
		}
	}
	checkListEntry := func(field, role, value string) error {
		cleanURL, pin := lockCleanURLPin(value)
		locked, ok := lockedPins[cleanURL]
		if !ok {
			return fmt.Errorf("%s (%s) has no entry in the lock file (it may come from an overlay that did not match at lock time); resolving without the lock", field, value)
		}
		if pin != "" && pin != locked {
			return fmt.Errorf("%s (%s) is pinned to another revision than the lock file records (the lock records sha256=%s; it may come from an overlay that matched only at run time); resolving without the lock", field, value, locked)
		}
		for _, recorded := range lockedFields[cleanURL] {
			if lockFieldRole(recorded) == role {
				return nil
			}
		}
		return fmt.Errorf("%s (%s) is recorded in the lock file only as %s, which replay cannot rebuild in this list (it may come from an overlay that did not match at lock time); resolving without the lock",
			field, value, strings.Join(lockedFields[cleanURL], ", "))
	}
	for i, s := range h.Skills {
		if !harness.IsURL(s.Source) {
			continue
		}
		if clean, _ := lockCleanURLPin(s.Source); lockedParents[clean] {
			// Exempted only while it has no entry of its own.
			if _, ok := lockedPins[clean]; !ok {
				continue
			}
		}
		if err := checkListEntry(fmt.Sprintf("skills[%d]", i), "skill", s.Source); err != nil {
			return resolve.ResolveResult{}, err
		}
	}
	for i, p := range h.Providers {
		if harness.IsURL(p) {
			if err := checkListEntry(fmt.Sprintf("providers[%d]", i), "provider", p); err != nil {
				return resolve.ResolveResult{}, err
			}
		}
	}
	if h.OpenShell != nil {
		for i, p := range h.OpenShell.Profiles {
			if harness.IsURL(p) {
				if err := checkListEntry(fmt.Sprintf("openshell.profiles[%d]", i), "profile", p); err != nil {
					return resolve.ResolveResult{}, err
				}
			}
		}
	}

	replayTransitive, declaredSkillURLs, err := selectedTransitiveSkillFields(h.Skills, deps, transitive)
	if err != nil {
		return resolve.ResolveResult{}, err
	}

	overrideReplay, err := planSkillOverrideReplay(h, deps)
	if err != nil {
		return resolve.ResolveResult{}, err
	}

	// Snapshot the fields the apply loop and the override replay mutate (the
	// replay writes into the skills' Overrides maps, hence the map copies) so
	// a skill-override merge failure below can restore the harness and keep
	// the contract that the caller may fall back to network-based resolution
	// on the same h. Unlike the replay plan above, the merge cannot run
	// earlier: the entry it keeps may be a transitive skill the loop appends.
	origHarness := *h
	origSkills := make([]harness.SkillEntry, len(h.Skills))
	for i, s := range h.Skills {
		origSkills[i] = s
		if s.Overrides != nil {
			origSkills[i].Overrides = make(map[string]*string, len(s.Overrides))
			for k, v := range s.Overrides {
				origSkills[i].Overrides[k] = v
			}
		}
	}
	origPlugins := append([]harness.PluginSpec(nil), h.Plugins...)
	var origValidationLoop harness.ValidationLoop
	if h.ValidationLoop != nil {
		origValidationLoop = *h.ValidationLoop
	}

	// All deps confirmed in cache — apply mutations to the harness.
	//
	// A URL base records its relative resources under the same field names
	// a child uses (agent, policy, pre_script, skills[N] with N the base's
	// index, ...), and LoadWithBase has already put their cache paths on the
	// merged harness with child values winning. A dependency therefore only
	// replaces a harness field that still holds its URL; any other value was
	// resolved by LoadWithBase and is left as is (#8977).
	urlResolvedPlugins := make(map[string]bool)
	for _, m := range mutations {
		switch {
		case m.field == "agent":
			if lockFieldHolds(h.Agent, m.url) {
				h.Agent = m.localPath
			}
		case m.field == "policy":
			if lockFieldHolds(h.Policy, m.url) {
				// An overlay that matched only at run time may pin the same
				// URL to another revision than the lock recorded, and the
				// lock keys dependencies by URL alone, so forge or overlay
				// variants of one URL collapse to the first pin recorded
				// (runLock keeps the first platform's entry); replaying the
				// locked content would run that other revision's bytes and
				// report success. Refuse so the run resolves without the
				// lock, leaving the harness holding the pinned URL.
				if _, pin, _ := harness.ParseIntegrityHash(h.Policy); pin != "" && pin != m.sha256 {
					return resolve.ResolveResult{}, fmt.Errorf("policy %s is pinned to another revision than the lock file records (the lock records sha256=%s; an overlay that did not match at lock time, or forge/overlay variants whose pins the lock collapsed by URL, may have selected it); resolving without the lock", h.Policy, m.sha256)
				}
				h.Policy = m.localPath
			}
		case strings.HasPrefix(m.field, "policy["):
			// Transitive policy reference — leaf node, no harness field to set.
		case m.field == "base":
			// Base composition is already resolved by LoadWithBase before
			// resolveFromLock runs. This entry exists only for cache
			// verification.
		case m.field == "pre_script":
			if !lockFieldHolds(h.PreScript, m.url) {
				break
			}
			h.PreScript = m.localPath
			if err := os.Chmod(m.localPath, 0o755); err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("setting executable permission on cached pre_script: %w", err)
			}
		case m.field == "post_script":
			if !lockFieldHolds(h.PostScript, m.url) {
				break
			}
			h.PostScript = m.localPath
			if err := os.Chmod(m.localPath, 0o755); err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("setting executable permission on cached post_script: %w", err)
			}
		case m.field == "validation_loop.script":
			if h.ValidationLoop != nil && lockFieldHolds(h.ValidationLoop.Script, m.url) {
				h.ValidationLoop.Script = m.localPath
				if err := os.Chmod(m.localPath, 0o755); err != nil {
					return resolve.ResolveResult{}, fmt.Errorf("setting executable permission on cached validation_loop.script: %w", err)
				}
			}
		case strings.HasPrefix(m.field, "api_servers[") && strings.HasSuffix(m.field, ".script"):
			// A URL base's API server script, recorded by
			// resolveBaseScripts: same treatment as pre_script. The merged
			// list's slot N may be a different entry than the base's slot N
			// the entry was recorded for, so match the URL.
			var idx int
			if _, err := fmt.Sscanf(m.field, "api_servers[%d]", &idx); err == nil &&
				idx >= 0 && idx < len(h.APIServers) && m.field == fmt.Sprintf("api_servers[%d].script", idx) &&
				lockFieldHolds(h.APIServers[idx].Script, m.url) {
				h.APIServers[idx].Script = m.localPath
				if err := os.Chmod(m.localPath, 0o755); err != nil {
					return resolve.ResolveResult{}, fmt.Errorf("setting executable permission on cached %s: %w", m.field, err)
				}
			}
		case strings.HasPrefix(m.field, "forge.") && strings.HasSuffix(m.field, ".pre_script"):
			// Forge scripts are resolved before forge promotion; the field
			// name is informational — the actual path was already set during
			// LoadWithBase. This entry exists for cache verification.
		case strings.HasPrefix(m.field, "forge.") && strings.HasSuffix(m.field, ".post_script"):
			// Same as forge pre_script above.
		case strings.HasPrefix(m.field, "forge.") && strings.HasSuffix(m.field, ".validation_loop.script"):
			// Same as forge pre_script above.
		case strings.HasPrefix(m.field, "overlays[") && strings.HasSuffix(m.field, ".pre_script"):
			// Overlay scripts are resolved before overlay promotion; the field
			// name is informational — the actual path was already set during
			// LoadWithBase. This entry exists for cache verification.
		case strings.HasPrefix(m.field, "overlays[") && strings.HasSuffix(m.field, ".post_script"):
			// Same as overlay pre_script above.
		case strings.HasPrefix(m.field, "overlays[") && strings.HasSuffix(m.field, ".validation_loop.script"):
			// Same as overlay pre_script above.
		case m.field == "validation_loop.schema":
			if h.ValidationLoop != nil && lockFieldHolds(h.ValidationLoop.Schema, m.url) {
				h.ValidationLoop.Schema = m.localPath
			}
		case strings.HasPrefix(m.field, "forge.") && strings.HasSuffix(m.field, ".validation_loop.schema"):
			// Same as forge pre_script above.
		case strings.HasPrefix(m.field, "forge.") && strings.HasSuffix(m.field, ".policy"):
			// Same as forge pre_script above.
		case strings.HasPrefix(m.field, "overlays[") && strings.HasSuffix(m.field, ".validation_loop.schema"):
			// Same as overlay pre_script above.
		case strings.HasPrefix(m.field, "overlays[") && strings.HasSuffix(m.field, ".policy"):
			// Same as overlay pre_script above.
		case strings.HasPrefix(m.field, "openshell.profiles["):
			// Profiles don't mutate harness fields — they're consumed via
			// the ResolvedProfile list built above.
		case strings.HasPrefix(m.field, "providers["):
			// Providers are consumed via ResolvedProvider list; URL entries
			// are stripped from h.Providers below.
		case m.field == "agent_source":
			// Agent source is informational — the harness is already loaded
			// from the resolved path. This entry exists for cache verification
			// and lock-file completeness; no harness mutation needed.
		case strings.Contains(m.field, "host_files[") && strings.HasSuffix(m.field, "].src"):
			// LoadWithBase already set host_files[].src to the cached path
			// (top-level, forge and overlay variants); verification only.
		case strings.HasPrefix(m.field, "plugins["):
			var idx int
			// Index was validated during collection; Sscanf is safe here.
			fmt.Sscanf(m.field, "plugins[%d]", &idx)
			// Only the path is replaced: the entry's env and pi options are
			// the harness author's and survive resolution. A nested base's
			// plugins[N] may name a different merged slot, so match the URL.
			if idx >= 0 && idx < len(h.Plugins) && lockFieldHolds(h.Plugins[idx].Path, m.url) {
				h.Plugins[idx].Path = m.localPath
				urlResolvedPlugins[m.localPath] = true
			}
		case strings.HasPrefix(m.field, "forge.") && strings.Contains(m.field, ".skills["):
			// Forge-scoped skills are resolved during LoadWithBase and merged
			// into h.Skills by ResolveForge before resolveFromLock runs; the
			// correctly named path is already in place. This entry exists for
			// cache verification only — appending it via the default case
			// would duplicate the skill under the cache's internal tree name.
		case strings.HasPrefix(m.field, "forge.") && strings.Contains(m.field, ".providers["):
		case strings.HasPrefix(m.field, "forge.") && strings.Contains(m.field, ".openshell.profiles["):
		case strings.HasPrefix(m.field, "overlays[") && strings.Contains(m.field, ".skills["):
			// Overlay-scoped skills are resolved during LoadWithBase and merged
			// into h.Skills by ResolveForge before resolveFromLock runs; the
			// correctly named path is already in place. This entry exists for
			// cache verification only — appending it via the default case
			// would duplicate the skill under the cache's internal tree name.
		case strings.HasPrefix(m.field, "overlays[") && strings.Contains(m.field, ".providers["):
		case strings.HasPrefix(m.field, "overlays[") && strings.Contains(m.field, ".openshell.profiles["):
		case strings.Contains(m.field, ".overrides["):
			// Skill file overrides are set by URL after this loop
			// (planSkillOverrideReplay), not by the field's index.
		default:
			var idx int
			if _, err := fmt.Sscanf(m.field, "skills[%d]", &idx); err == nil && idx >= 0 && idx < len(h.Skills) && m.field == fmt.Sprintf("skills[%d]", idx) {
				// The merged list's slot N may be a different skill from
				// the base's slot N the entry was recorded for.
				if lockFieldHolds(h.Skills[idx].Source, m.url) {
					// As for policy: variants of one URL collapse to the
					// first pin the lock recorded.
					if _, pin, _ := harness.ParseIntegrityHash(h.Skills[idx].Source); pin != "" && pin != m.sha256 {
						return resolve.ResolveResult{}, fmt.Errorf("skill %s is pinned to another revision than the lock file records (the lock records sha256=%s); resolving without the lock", h.Skills[idx].Source, m.sha256)
					}
					h.Skills[idx].Source = m.localPath
				}
			} else if replayTransitive[m.field] && !slices.ContainsFunc(h.Skills, func(s harness.SkillEntry) bool { return s.Source == m.localPath }) {
				// Transitive skill dependency of a selected skill — append
				// as additional skill unless the run already holds it. Those
				// of a skill the run did not select (another forge variant's)
				// stay verification-only.
				h.Skills = append(h.Skills, harness.SkillEntry{Source: m.localPath})
			}
			// Any other field has no harness slot to update: its cache
			// entry was verified above, and it must not become a skill.
		}
	}

	// The lock keeps one field per URL, so a skill another forge variant
	// recorded first sits at that variant's field: a skills[N] slot that holds
	// another skill here, or a field with no slot. Place the run's own URL
	// skills by URL, then append the dependencies its skills declare that no
	// entry holds yet (#8988).
	heldPaths := make(map[string]bool, len(h.Skills))
	for _, s := range h.Skills {
		heldPaths[s.Source] = true
	}
	skillPaths := make(map[string]string, len(deps))
	for _, d := range deps {
		if d.Type == "directory" && isTreeLockField(d.Field) && !strings.HasPrefix(d.Field, "plugins[") {
			skillPaths[d.URL] = d.LocalPath
		}
	}
	// A file-type skills[N] entry is consumed by slot alone, and an overlay
	// that matched only at run time can insert another locked skill ahead of
	// it and shift that slot: the recorded slot then holds another skill, so
	// slot-indexed application misses it and the trailing URL filter would
	// drop a kept-pin entry the list guard passed. Place those by URL too,
	// like directory entries, so the shifted skill is rebuilt from the
	// locked content instead of vanishing while replay reports success.
	for _, d := range deps {
		var idx int
		if d.Type == "directory" || d.URL == "" {
			continue
		}
		if n, err := fmt.Sscanf(d.Field, "skills[%d]", &idx); err != nil || n != 1 ||
			d.Field != fmt.Sprintf("skills[%d]", idx) {
			continue
		}
		if _, taken := skillPaths[d.URL]; !taken {
			skillPaths[d.URL] = d.LocalPath
		}
	}
	for i, s := range h.Skills {
		if !harness.IsURL(s.Source) {
			continue
		}
		clean, _, _ := harness.ParseIntegrityHash(s.Source)
		if p, ok := skillPaths[clean]; ok && !heldPaths[p] {
			h.Skills[i].Source = p
			heldPaths[p] = true
		}
	}
	for _, d := range deps {
		if p, ok := skillPaths[d.URL]; !ok || p != d.LocalPath || !declaredSkillURLs[d.URL] || heldPaths[p] {
			continue
		}
		heldPaths[d.LocalPath] = true
		h.Skills = append(h.Skills, harness.SkillEntry{Source: d.LocalPath})
	}

	// Set skill file overrides. The loop above only appends to h.Skills,
	// so the planned indices still hold.
	for _, o := range overrideReplay {
		resolved := o.path
		h.Skills[o.skill].Overrides[o.key] = &resolved
	}

	// Remove any remaining URL entries from skills. In diamond dependency
	// scenarios (same URL referenced both transitively and directly), the
	// lock file deduplicates by URL, so the direct reference has no lock
	// entry. The transitive dep was appended above; the direct URL is
	// redundant and must be filtered out, mirroring resolve.ResolveHarness.
	// Its file overrides (including URL-valued ones mapped back above) move
	// onto the kept entry for the same skill first.
	dupSkillPaths := make(map[int]string)
	for i, s := range h.Skills {
		if harness.IsURL(s.Source) {
			cleanURL, _, _ := harness.ParseIntegrityHash(s.Source)
			if cleanURL == "" {
				cleanURL = s.Source
			}
			dupSkillPaths[i] = resolvedURLs[cleanURL]
		}
	}
	if err := harness.MergeDuplicateSkillOverrides(h.Skills, dupSkillPaths); err != nil {
		*h = origHarness
		h.Skills = origSkills
		h.Plugins = origPlugins
		if origHarness.ValidationLoop != nil {
			vl := origValidationLoop
			h.ValidationLoop = origHarness.ValidationLoop
			*h.ValidationLoop = vl
		}
		return resolve.ResolveResult{}, err
	}
	filteredSkills := h.Skills[:0]
	for _, s := range h.Skills {
		if !harness.IsURL(s.Source) {
			filteredSkills = append(filteredSkills, s)
		}
	}
	h.Skills = filteredSkills

	// Resolve plugins that still hold URLs because the lock file
	// deduplicated them under another field (e.g. skills[0]).
	// URL entries were pre-validated above; lookups are guaranteed to succeed.
	for i, e := range h.Plugins {
		if p := e.Path; harness.IsURL(p) {
			cleanURL, _, _ := harness.ParseIntegrityHash(p)
			if cleanURL == "" {
				cleanURL = p
			}
			h.Plugins[i].Path = resolvedURLs[cleanURL]
			urlResolvedPlugins[resolvedURLs[cleanURL]] = true
		}
	}

	// Remove any remaining URL entries from plugins, mirroring skills above.
	filteredPlugins := h.Plugins[:0]
	for _, p := range h.Plugins {
		if !harness.IsURL(p.Path) {
			filteredPlugins = append(filteredPlugins, p)
		}
	}
	h.Plugins = filteredPlugins

	// De-duplicate plugins by resolved path and set executable permissions.
	// Two entries on one tree with different env/pi options are a conflict
	// (resolve.ResolveHarness refuses them); here the lock replay keeps the
	// first and warns rather than silently dropping the second's options.
	seen := make(map[string]int, len(h.Plugins))
	deduped := h.Plugins[:0]
	for _, p := range h.Plugins {
		if prev, ok := seen[p.Path]; ok {
			if kept := deduped[prev]; !kept.SameOptions(p) {
				fmt.Fprintf(os.Stderr, "WARNING: plugin %q is listed twice with different env/pi options; keeping the first entry\n", p.Path)
			}
			continue
		}
		seen[p.Path] = len(deduped)
		deduped = append(deduped, p)
	}
	h.Plugins = deduped
	for _, p := range h.Plugins {
		if urlResolvedPlugins[p.Path] {
			if err := chmodDirFiles(p.Path); err != nil {
				return resolve.ResolveResult{}, fmt.Errorf("setting plugin permissions: %w", err)
			}
		}
	}

	// Strip URL entries from providers and profiles — URL-resolved entries
	// are in the ResolvedProvider/ResolvedProfile lists from lock deps.
	// Keep path entries (both absolute from base composition and local from
	// ResolveRelativeTo) so the second ResolveHarness pass can process them;
	// duplicates from lock deps are handled by dedup in run.go.
	remainingProviders := h.Providers[:0]
	for _, p := range h.Providers {
		if !harness.IsURL(p) {
			remainingProviders = append(remainingProviders, p)
		}
	}
	h.Providers = remainingProviders
	if h.OpenShell != nil {
		remaining := h.OpenShell.Profiles[:0]
		for _, p := range h.OpenShell.Profiles {
			if !harness.IsURL(p) {
				remaining = append(remaining, p)
			}
		}
		h.OpenShell.Profiles = remaining
	}

	// The lock records a URL once. When an overlay's file is that entry, nothing
	// above replaces the same URL in the harness's own agent or policy.
	if h.HasURLReferences() {
		return resolve.ResolveResult{}, fmt.Errorf("a URL the harness itself uses has no entry of its own in the lock file; resolving without the lock")
	}

	*target = *h
	return resolve.ResolveResult{
		Deps:      deps,
		Profiles:  profiles,
		Providers: providers,
	}, nil
}

// lockReplayCopy returns a copy of h that resolveFromLock can change without
// changing h. It shares nothing with h that the replay writes: the skills
// slice and each skill's override map, the plugins, providers and api_servers
// slices, and the openshell and validation_loop structs are copied. Scalar
// fields are copied by value. Anything else is shared, so a field the replay
// starts to write must be copied here too.
func lockReplayCopy(h *harness.Harness) *harness.Harness {
	c := *h
	if h.Skills != nil {
		c.Skills = make([]harness.SkillEntry, len(h.Skills))
		for i, s := range h.Skills {
			s.Overrides = maps.Clone(s.Overrides)
			c.Skills[i] = s
		}
	}
	c.Plugins = slices.Clone(h.Plugins)
	c.APIServers = slices.Clone(h.APIServers)
	c.Providers = slices.Clone(h.Providers)
	if h.OpenShell != nil {
		openShell := *h.OpenShell
		openShell.Profiles = slices.Clone(h.OpenShell.Profiles)
		c.OpenShell = &openShell
	}
	if h.ValidationLoop != nil {
		validationLoop := *h.ValidationLoop
		c.ValidationLoop = &validationLoop
	}
	return &c
}

// lockForgeEntrySelected reports whether a provider or profile lock entry
// belongs to the composed harness and may be rebuilt on replay. A lock without
// --forge records every forge variant, and a base chain's absolute-URL
// provider or profile is recorded as providers[N] or openshell.profiles[N]
// with no platform prefix, so membership in selected (the run's provider or
// profile list, by URL or cache path) is what tells the run's entries from
// another platform's. Unselected entries are still verified against the cache.
// A declared #sha256 pin that differs from the locked hash is an error.
func lockForgeEntrySelected(lockDep lock.DependencyEntry, localPath string, selected []string) (bool, error) {
	for _, s := range selected {
		if s == localPath {
			return true, nil
		}
		clean, pin, _ := harness.ParseIntegrityHash(s)
		if lockDep.URL == "" || clean != lockDep.URL {
			continue
		}
		if pin != "" && pin != lockDep.SHA256 {
			return false, fmt.Errorf("%s %s is pinned to another revision than the lock file records (sha256=%s); resolving without the lock", lockDep.Field, s, lockDep.SHA256)
		}
		return true, nil
	}
	return false, nil
}

// lockFieldHolds reports whether a harness field value is the URL a lock
// dependency was recorded for, compared with the "#" fragment stripped.
// Local and cache paths never match, so values LoadWithBase already resolved
// (the child's own and a URL base's alike) are not replaced on replay.
func lockFieldHolds(value, lockURL string) bool {
	if lockURL == "" {
		return false
	}
	if i := strings.LastIndex(value, "#"); i >= 0 {
		value = value[:i]
	}
	return value == lockURL
}

// isTransitiveSkillLockField reports whether a lock dependency field names a
// transitive skill dependency, recorded by resolveSkillTransitiveDeps in
// internal/resolve as skills[<parentURL>:dep<N>].
func isTransitiveSkillLockField(field string) bool {
	_, ok := transitiveSkillParentURL(field)
	return ok
}

// transitiveSkillParentURL returns the URL of the skill whose SKILL.md
// declared the transitive dependency named by a skills[<parentURL>:dep<N>]
// lock field.
func transitiveSkillParentURL(field string) (string, bool) {
	if !strings.HasPrefix(field, "skills[") || !strings.HasSuffix(field, "]") {
		return "", false
	}
	inner := field[len("skills[") : len(field)-1]
	i := strings.LastIndex(inner, ":dep")
	if i <= 0 {
		return "", false
	}
	n := inner[i+len(":dep"):]
	if n == "" {
		return "", false
	}
	for _, c := range n {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return inner[:i], true
}

// selectedTransitiveSkillFields returns the transitive skill lock fields
// (skills[<parentURL>:dep<N>]) that belong to the composed harness's skill
// graph, since a lock without --forge records every forge variant's. A skill
// is selected when h.Skills holds its URL or cache path, or when a selected
// skill's recorded parent field or cached SKILL.md names it. Only URL skills
// and their dependencies are expanded, as resolve.ResolveHarness does; the
// SKILL.md rule
// matters because the lock keeps one field per URL, so a dependency two
// variants share is recorded under the first variant's parent only.
//
// It also returns every URL a selected SKILL.md declares, so the caller can
// replay one the lock recorded under another variant's direct skills[N]
// field. A selected skill or dependency whose #sha256 pin differs from the
// locked hash, or an unreadable SKILL.md, is an error: the caller resolves
// without the lock. When transitive is false, nothing beyond the run's own
// skills is selected.
func selectedTransitiveSkillFields(skills []harness.SkillEntry, deps []resolve.Dependency, transitive bool) (map[string]bool, map[string]bool, error) {
	// Only directory entries can hold a SKILL.md.
	localPaths := make(map[string]string, len(deps))
	lockedHashes := make(map[string]string, len(deps))
	for _, d := range deps {
		if d.Type == "directory" {
			localPaths[d.URL] = d.LocalPath
			lockedHashes[d.URL] = d.SHA256
		}
	}
	selectedURLs := make(map[string]bool)
	expanded := make(map[string]bool)
	for _, sk := range skills {
		if harness.IsURL(sk.Source) {
			clean, pin, _ := harness.ParseIntegrityHash(sk.Source)
			if clean == "" {
				clean = sk.Source
			}
			// Expanding the locked SKILL.md of another revision would select
			// that revision's dependencies.
			if locked, ok := lockedHashes[clean]; ok && pin != "" && pin != locked {
				return nil, nil, fmt.Errorf("skill %s is pinned to another revision than the lock file records (the lock records sha256=%s); resolving without the lock", sk.Source, locked)
			}
			selectedURLs[clean] = true
			continue
		}
		// A skill composed to a cache path (from a base) had no dependencies
		// resolved, so its SKILL.md is not expanded here either.
		for _, d := range deps {
			if d.LocalPath == sk.Source {
				selectedURLs[d.URL] = true
				expanded[d.URL] = true
			}
		}
	}
	replay := make(map[string]bool)
	declared := make(map[string]bool)
	// With transitive resolution off (--max-depth 0), resolve adds no
	// dependencies, so replay adds none either.
	if !transitive {
		return replay, declared, nil
	}
	for changed := true; changed; {
		changed = false
		// Add the dependencies each selected skill's SKILL.md declares.
		for _, u := range slices.Sorted(maps.Keys(selectedURLs)) {
			if expanded[u] {
				continue
			}
			expanded[u] = true
			dir, ok := localPaths[u]
			if !ok {
				continue
			}
			content, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, nil, fmt.Errorf("reading SKILL.md of locked skill %s: %w", u, err)
			}
			meta, err := skill.ParseFrontmatter(content)
			if err != nil {
				return nil, nil, fmt.Errorf("locked skill %s: %w", u, err)
			}
			if meta == nil {
				continue
			}
			for _, ref := range meta.Dependencies {
				resolved, err := resolve.ResolveRelativeURL(u, ref)
				if err != nil {
					return nil, nil, fmt.Errorf("resolving dependency ref %q of locked skill %s: %w", ref, u, err)
				}
				if clean, pin, _ := harness.ParseIntegrityHash(resolved); clean != "" {
					resolved = clean
					if locked, ok := lockedHashes[clean]; ok && pin != "" && pin != locked {
						return nil, nil, fmt.Errorf("skill %q of locked skill %s is pinned to another revision than the lock file records (the lock records sha256=%s; forge variants whose pins the lock collapsed by URL may have selected it); resolving without the lock", ref, u, locked)
					}
				}
				declared[resolved] = true
				if !selectedURLs[resolved] {
					selectedURLs[resolved] = true
					changed = true
				}
			}
		}
		for _, d := range deps {
			parent, ok := transitiveSkillParentURL(d.Field)
			if !ok || replay[d.Field] || (!selectedURLs[parent] && !selectedURLs[d.URL]) {
				continue
			}
			replay[d.Field] = true
			if !selectedURLs[d.URL] {
				selectedURLs[d.URL] = true
			}
			changed = true
		}
	}
	return replay, declared, nil
}

// lockFieldRole classifies a lock dependency field by the list role replay
// can consume its entry in: replay rebuilds providers, profiles and skills
// from each entry's own field, and a plugins entry places no skill, so the
// recorded role decides which list requests the entry can satisfy. Fields
// with no list role (agent, policy, scripts, bases, api_servers, and skill
// file overrides — an overrides entry pins a file inside a skill, not a
// list slot replay can rebuild) are "other".
func lockFieldRole(field string) string {
	switch {
	case strings.Contains(field, ".overrides["):
		return "other"
	case strings.HasPrefix(field, "openshell.profiles[") || strings.Contains(field, ".openshell.profiles["):
		return "profile"
	case strings.HasPrefix(field, "providers[") || strings.Contains(field, ".providers["):
		return "provider"
	case strings.HasPrefix(field, "plugins["):
		return "plugin"
	case isTreeLockField(field):
		return "skill"
	default:
		return "other"
	}
}

// isTreeLockField reports whether a lock dependency field names a cached
// directory tree whose local basename must be derived from the recorded URL:
// skills[N] and plugins[N] slots, plus forge-scoped skills
// (forge.<platform>.skills[N], see resolveBaseResources in
// internal/harness/compose.go), plus overlay-scoped skills
// (overlays[N].skills[M]). ForgeConfig has no plugins field.
func isTreeLockField(field string) bool {
	return strings.HasPrefix(field, "skills[") ||
		strings.HasPrefix(field, "plugins[") ||
		(strings.HasPrefix(field, "forge.") && strings.Contains(field, ".skills[")) ||
		(strings.HasPrefix(field, "overlays[") && strings.Contains(field, ".skills["))
}

// lockTreeDirName derives the local directory basename for a tree lock
// dependency (see isTreeLockField) from its recorded URL. Direct URL entries
// use forge tree URLs whose deepest path segment is the directory name.
// Base-composed entries (see fetchBaseSkill/fetchBasePlugin in
// internal/harness/compose.go) record raw.githubusercontent.com URLs. Skills
// point at the SKILL.md marker; current plugins point at their directory.
// Legacy pre-#6754 plugin locks point at plugin.json, so both marker names are
// stripped. Any other raw URL keeps its last segment as the directory name.
// Raw URLs on the configured GitHub host (forge.ConfiguredGitHubURL) are
// parsed the same way, matching fetchBaseSkillDir, so a GHES SKILL.md marker
// names its skill directory rather than "SKILL.md".
func lockTreeDirName(field, lockURL string) (string, error) {
	if forgeInfo, err := forge.ParseForgeURL(lockURL); err == nil {
		if forgeInfo.Path == "" {
			return "", fmt.Errorf("%s: URL must point to a directory inside the repo, not the repo root", field)
		}
		return filepath.Base(forgeInfo.Path), nil
	}
	if rawInfo, err := forge.ParseRawContentURLOnHost(lockURL, forge.ConfiguredGitHubURL()); err == nil {
		if last := path.Base(rawInfo.Path); last == "SKILL.md" || last == "plugin.json" {
			dir := path.Dir(rawInfo.Path)
			if dir == "." {
				return "", fmt.Errorf("%s: URL must point to a marker file inside a directory, not the repo root", field)
			}
			return filepath.Base(dir), nil
		}
		return path.Base(rawInfo.Path), nil
	}
	return path.Base(lockURL), nil
}

func isScriptLockField(field string) bool {
	switch {
	case field == "pre_script" || field == "post_script" || field == "validation_loop.script":
		return true
	case strings.HasPrefix(field, "api_servers[") && strings.HasSuffix(field, ".script"):
		return true
	case strings.HasPrefix(field, "forge.") &&
		(strings.HasSuffix(field, ".pre_script") || strings.HasSuffix(field, ".post_script") || strings.HasSuffix(field, ".validation_loop.script")):
		return true
	case strings.HasPrefix(field, "overlays[") &&
		(strings.HasSuffix(field, ".pre_script") || strings.HasSuffix(field, ".post_script") || strings.HasSuffix(field, ".validation_loop.script")):
		return true
	default:
		return false
	}
}

// chmodDirFiles sets all regular files in dir to 0755 so that scripts
// and binaries within a fetched plugin directory are executable.
// Uses 0755 for consistency with pre_script/post_script permissions.
func chmodDirFiles(dir string) error {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	return filepath.Walk(resolved, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		return os.Chmod(path, 0o755)
	})
}
