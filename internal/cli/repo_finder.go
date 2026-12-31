package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/gitfetch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/repofinder"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// repoFinderTimeout bounds each host step of repo-finder.
const repoFinderTimeout = 10 * time.Minute

// newRepoFinderCmd holds the host steps of the repo-finder agent of shared
// Jira projects (ADR 0186 item 6), which its pre- and post-script call. It
// stays hidden until the shared_jira setting is wired.
func newRepoFinderCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "repo-finder",
		Short:  "Host steps of the repo-finder agent for shared Jira projects",
		Hidden: true,
	}
	cmd.AddCommand(newRepoFinderSnapshotCmd(), newRepoFinderApplyCmd())
	return cmd
}

// repoFinderFlags are the flags both host steps share.
type repoFinderFlags struct {
	fullsendDir string
	issue       string
}

func (f *repoFinderFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.fullsendDir, "fullsend-dir", os.Getenv("FULLSEND_DIR"), fullsendDirFlagUsage)
	cmd.Flags().StringVar(&f.issue, "issue", "", "Jira issue key of the step (FULLSEND_WORK_ITEM_KEY)")
	_ = cmd.MarkFlagRequired("issue")
}

// jiraConnection resolves the Jira connection of the fullsend config.
func (f *repoFinderFlags) jiraConnection() (jiraConn, error) {
	ec, err := loadEntityConfig(f.fullsendDir, nil)
	if err != nil {
		return jiraConn{}, fmt.Errorf("loading config: %w", err)
	}
	return lookupJiraConnFromModel(ec), nil
}

func newRepoFinderSnapshotCmd() *cobra.Command {
	var f repoFinderFlags
	var out, repoDir string
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Read the step's candidate repositories into a workspace; fullsend run does this itself for repo-finder",
		Long: "Read the step's candidate repositories into a workspace. fullsend run does this itself for the repo-finder agent; " +
			"this command is for inspection. Its mint route needs GitHub Actions OIDC credentials, which no host-side script receives, " +
			"so run from a script it reads private candidates as unreadable.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), repoFinderTimeout)
			defer cancel()
			jc, err := f.jiraConnection()
			if err != nil {
				return err
			}
			conn, err := jc.get()
			if err != nil {
				return err
			}
			env := runRepoFinderEnv(os.Getenv)
			target, err := env.target()
			if err != nil {
				return err
			}
			m, err := takeRepoFinderSnapshot(ctx, conn, env, target, f.issue, jirapoll.RunTurn{}, out, repoDir)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "repo-finder: "+snapshotSummary(m, out))
			return nil
		},
	}
	f.register(cmd)
	cmd.Flags().StringVar(&out, "out", "", "directory to write the candidates manifest and snapshots into")
	cmd.Flags().StringVar(&repoDir, "repo-dir", firstEnv(os.Getenv, "GITHUB_WORKSPACE", "CI_PROJECT_DIR"), "this repository's checkout")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

// takeRepoFinderSnapshot reads the candidates of the repo-finder step on
// issueKey that turn leads into out, and records turn in the manifest for
// apply to confirm. A zero turn, for inspection, reads the step the poller
// recorded for target, and its manifest cannot be applied.
func takeRepoFinderSnapshot(ctx context.Context, conn config.ResolvedConnection, env repoFinderEnv, target jirapoll.RunTarget, issueKey string, turn jirapoll.RunTurn, out, repoDir string) (repofinder.Manifest, error) {
	client, err := newJiraLeaseClient(conn)
	if err != nil {
		return repofinder.Manifest{}, err
	}
	candidates, err := jirapoll.StepCandidates(ctx, client, target, issueKey, repofinder.Agent, turn.Request)
	if err != nil {
		return repofinder.Manifest{}, err
	}
	src, err := repoFinderSources(ctx, env, target, repoDir)
	if err != nil {
		return repofinder.Manifest{}, err
	}
	return repofinder.Snapshot(ctx, issueKey, turn, candidates, src, out)
}

// snapshotSummary says how many candidates a snapshot read.
func snapshotSummary(m repofinder.Manifest, out string) string {
	readable := 0
	for _, c := range m.Candidates {
		if c.Readable {
			readable++
		}
	}
	return fmt.Sprintf("read %d of %d candidate repositories into %s", readable, len(m.Candidates), out)
}

func newRepoFinderApplyCmd() *cobra.Command {
	var f repoFinderFlags
	var workspace, resultPath string
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Write the targets the agent chose to the Jira issue",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), repoFinderTimeout)
			defer cancel()
			m, err := repofinder.ReadManifest(workspace)
			if err != nil {
				return err
			}
			if m.Issue != f.issue {
				return fmt.Errorf("the workspace is for %s, not %s", m.Issue, f.issue)
			}
			r, err := repofinder.ReadResult(resultPath)
			if err != nil {
				return err
			}
			jc, err := f.jiraConnection()
			if err != nil {
				return err
			}
			conn, err := jc.get()
			if err != nil {
				return err
			}
			// The workspace was handed to the agent: re-check its manifest
			// against the step's candidates and visibility as they are now.
			lc, err := newJiraLeaseClient(conn)
			if err != nil {
				return err
			}
			env := runRepoFinderEnv(os.Getenv)
			target, err := env.target()
			if err != nil {
				return err
			}
			// Nothing is written unless the run still leads the turn
			// the snapshot was taken under.
			if m.Turn.LeadAt.IsZero() {
				return errors.New("the workspace names no lead turn; only a snapshot fullsend run took can be applied")
			}
			lease, err := jirapoll.ConfirmTurn(ctx, lc, target, f.issue, repofinder.Agent, m.Turn, time.Now())
			if err != nil {
				return fmt.Errorf("cannot read the lead lease: %w", err)
			}
			if !lease.Held {
				return fmt.Errorf("the Jira lead lease is not held: %s", lease.Reason)
			}
			candidates, err := jirapoll.StepCandidates(ctx, lc, target, f.issue, repofinder.Agent, m.Turn.Request)
			if err != nil {
				return err
			}
			_, _, visibility, err := repoFinderForge(env, target)
			if err != nil {
				return err
			}
			m = repofinder.Verify(ctx, m, candidates, visibility)
			client, err := repoFinderJiraWriter(conn)
			if err != nil {
				return err
			}
			o, err := repofinder.Apply(ctx, client, m, r)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if len(o.Rejected) > 0 {
				fmt.Fprintf(w, "::warning::repo-finder chose %d target(s) that were not readable candidates; they were not set\n", len(o.Rejected))
			}
			if o.Stopped {
				fmt.Fprintf(w, "repo-finder: no target; the step waits for a person (%s)\n", jirapoll.NeedsHumanLabel(repofinder.Agent))
				return nil
			}
			fmt.Fprintf(w, "repo-finder: set %d code target(s)\n", len(o.Targets))
			return nil
		},
	}
	f.register(cmd)
	cmd.Flags().StringVar(&workspace, "workspace", "", "the directory the snapshot step wrote")
	cmd.Flags().StringVar(&resultPath, "result", "", "the agent's validated repo-finder-result.json")
	_ = cmd.MarkFlagRequired("workspace")
	_ = cmd.MarkFlagRequired("result")
	return cmd
}

// repoFinderEnv is what the host steps read from the run's environment.
type repoFinderEnv struct {
	forge     string // FULLSEND_FORGE
	repo      string // REPO_FULL_NAME, GITHUB_REPOSITORY or CI_PROJECT_PATH
	gitlabURL string
	callerOrg string // GITHUB_REPOSITORY_OWNER
	mintURL   string
}

func runRepoFinderEnv(getenv func(string) string) repoFinderEnv {
	e := repoFinderEnv{
		forge:     getenv("FULLSEND_FORGE"),
		repo:      firstEnv(getenv, "REPO_FULL_NAME", "GITHUB_REPOSITORY", "CI_PROJECT_PATH"),
		callerOrg: getenv("GITHUB_REPOSITORY_OWNER"),
		mintURL:   getenv("FULLSEND_MINT_URL"),
	}
	if e.forge == "" {
		e.forge = repos.ForgeGitHub
	}
	if e.forge == repos.ForgeGitLab {
		e.gitlabURL = jiraGitLabInstanceURL(getenv)
	}
	return e
}

// target names this repository as its poller does.
func (e repoFinderEnv) target() (jirapoll.RunTarget, error) {
	if e.repo == "" {
		return jirapoll.RunTarget{}, errors.New("no repository: set REPO_FULL_NAME")
	}
	switch e.forge {
	case repos.ForgeGitHub:
		return jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitHub, Repo: e.repo}, nil
	case repos.ForgeGitLab:
		u, err := normalizeJiraGitLabURL(e.gitlabURL)
		if err != nil {
			return jirapoll.RunTarget{}, err
		}
		return jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitLab, Repo: e.repo, GitLabURL: u}, nil
	}
	return jirapoll.RunTarget{}, fmt.Errorf("shared Jira projects do not support forge %q", e.forge)
}

// repoFinderForgeClient builds the forge client the visibility reads use;
// tests replace it.
// repoFinderAnonymousVisibility reads a repository's visibility with no
// credential; tests replace it.
var repoFinderAnonymousVisibility = anonymousVisibility

var repoFinderForgeClient = func(forgeName string) (forge.Client, error) {
	return newForgeClient(forgeName, "", "")
}

// repoFinderJiraWriter builds the Jira client the apply step writes with;
// tests replace it.
var repoFinderJiraWriter = func(conn config.ResolvedConnection) (repofinder.JiraWriter, error) {
	return newJiraLiveClient(conn)
}

// repoFinderMint mints a read token; tests replace it.
var repoFinderMint = mintclient.MintToken

// repoFinderFetch reads a repository's default branch; tests replace it.
var repoFinderFetch = func(ctx context.Context, cloneURL, token string) (map[string][]byte, error) {
	return gitfetch.FetchTree(ctx, cloneURL, "", "HEAD", token)
}

// repoFinderSources wires the routes of the snapshot step to the run: the
// forge client reads visibility on the run's own forge instance (another
// instance is unknown), the checkout in repoDir is this repository's code,
// and, on GitHub with a mint, a private candidate on the same host is read
// with a triage read token scoped to it (ADR 0083 repo-level grants decide).
func repoFinderSources(ctx context.Context, env repoFinderEnv, target jirapoll.RunTarget, repoDir string) (repofinder.Sources, error) {
	self, instance, visibility, err := repoFinderForge(env, target)
	if err != nil {
		return repofinder.Sources{}, err
	}
	src := repofinder.Sources{
		Self:        self,
		SelfPrivate: visibility(ctx, self) == jirapoll.VisibilityPrivate,
		Visibility:  visibility,
		Fetch:       repoFinderFetch,
	}
	if repoDir != "" {
		src.SelfTree = func(ctx context.Context) (map[string][]byte, error) { return checkoutTree(ctx, repoDir) }
	}
	if env.forge == repos.ForgeGitHub && env.mintURL != "" {
		src.MintRead = func(ctx context.Context, id string) (string, error) {
			owner, repo, ok := splitRepoID(id, instance, env.forge)
			if !ok {
				return "", errors.New("not a repository on the run's GitHub host")
			}
			req := mintclient.MintRequest{MintURL: env.mintURL, Role: "triage", Level: "read", Repos: []string{repo}}
			if !strings.EqualFold(owner, env.callerOrg) {
				req.TargetOrg = owner
			}
			res, err := repoFinderMint(ctx, req)
			if err != nil {
				return "", fmt.Errorf("minting a read token: %w", err)
			}
			if res == nil {
				return "", errors.New("minting a read token: no token")
			}
			maskActionsValue(res.Token)
			return res.Token, nil
		}
	}
	return src, nil
}

// splitRepoID splits an identity on the forge instance into the owner and
// repository GetRepo takes: exactly <owner>/<repo> on GitHub, and on GitLab
// the namespace and the project's last path segment.
func splitRepoID(id, instance, forgeName string) (owner, repo string, ok bool) {
	rest, found := strings.CutPrefix(id, instance+"/")
	if !found || instance == "" {
		return "", "", false
	}
	if forgeName == repos.ForgeGitLab {
		i := strings.LastIndex(rest, "/")
		if i <= 0 || i == len(rest)-1 {
			return "", "", false
		}
		return rest[:i], rest[i+1:], true
	}
	owner, repo, found = strings.Cut(rest, "/")
	if !found || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", false
	}
	return owner, repo, true
}

// repoFinderForge returns this repository's identity, the instance part
// that every identity on its forge shares (as the poller derives its own),
// and a visibility lookup on that forge. Without a forge client it fails,
// since every candidate would read as unknown. The lookup asks once per
// repository and step, so every answer about one repository agrees. A
// repository it cannot answer for, on another instance or after a failed
// read, is public only when an anonymous read on its own host says so, and
// otherwise unknown.
func repoFinderForge(env repoFinderEnv, target jirapoll.RunTarget) (string, string, func(context.Context, string) jirapoll.Visibility, error) {
	self, instance, err := repoIdentityInstance(target)
	if err != nil {
		return "", "", nil, err
	}
	fc, err := repoFinderForgeClient(env.forge)
	if err != nil {
		return "", "", nil, fmt.Errorf("a %s client to read repository visibility: %w", env.forge, err)
	}
	read := forgeVisibility(fc, instance, env.forge)
	lookup := func(ctx context.Context, id string) jirapoll.Visibility {
		v, _ := read(ctx, id)
		return v
	}
	var mu sync.Mutex
	seen := map[string]jirapoll.Visibility{}
	visibility := func(ctx context.Context, id string) jirapoll.Visibility {
		mu.Lock()
		defer mu.Unlock()
		v, ok := seen[id]
		if !ok {
			v = lookup(ctx, id)
			seen[id] = v
		}
		return v
	}
	return self, instance, visibility, nil
}

// repoIdentityInstance returns target's coordination identity and the
// instance part that every identity on its forge shares, as the poller
// derives them.
func repoIdentityInstance(target jirapoll.RunTarget) (self, instance string, err error) {
	self, err = jirapoll.RepositoryIdentity(target)
	if err != nil {
		return "", "", err
	}
	return self, strings.TrimSuffix(self, "/"+strings.ToLower(strings.Trim(target.Repo, "/"))), nil
}

// forgeVisibility returns a lookup of a repository's visibility, by its
// coordination identity, on forge fc of instance. A repository on another
// instance or a failed read is unknown with the reason, and a visibility
// other than public or private is unknown; unknown counts as private (ADR
// 0186 item 7).
func forgeVisibility(fc forge.Client, instance, forgeName string) func(context.Context, string) (jirapoll.Visibility, error) {
	own := ownForgeVisibility(fc, instance, forgeName)
	// A repository this forge cannot answer for, such as one on another
	// forge, is public only when an anonymous read on its own host says so
	// (ADR 0186 item 7); otherwise the forge's answer stands.
	return func(ctx context.Context, id string) (jirapoll.Visibility, error) {
		v, err := own(ctx, id)
		if v == jirapoll.VisibilityUnknown && repoFinderAnonymousVisibility(ctx, id) == jirapoll.VisibilityPublic {
			return jirapoll.VisibilityPublic, nil
		}
		return v, err
	}
}

// ownForgeVisibility reads a repository's visibility with fc, for
// repositories on instance only.
func ownForgeVisibility(fc forge.Client, instance, forgeName string) func(context.Context, string) (jirapoll.Visibility, error) {
	return func(ctx context.Context, id string) (jirapoll.Visibility, error) {
		owner, repo, ok := splitRepoID(id, instance, forgeName)
		if !ok {
			return jirapoll.VisibilityUnknown, fmt.Errorf("not a repository on %s", instance)
		}
		r, err := fc.GetRepo(ctx, owner, repo)
		if err != nil {
			return jirapoll.VisibilityUnknown, err
		}
		if r == nil {
			return jirapoll.VisibilityUnknown, errors.New("no repository returned")
		}
		switch strings.ToLower(r.Visibility) {
		case "public":
			return jirapoll.VisibilityPublic, nil
		case "private":
			return jirapoll.VisibilityPrivate, nil
		}
		return jirapoll.VisibilityUnknown, nil
	}
}

// checkoutTree reads the files git tracks in the checkout at dir.
func checkoutTree(ctx context.Context, dir string) (map[string][]byte, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "ls-files", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("listing the checkout: %w", err)
	}
	files := map[string][]byte{}
	for _, name := range bytes.Split(bytes.TrimRight(out, "\x00"), []byte{0}) {
		if len(name) == 0 {
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(string(name)))
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.Size() > repofinder.MaxFileBytes {
			continue // symlinks, submodules, deleted and oversized files are left out
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		files[string(name)] = data
	}
	return files, nil
}

// firstEnv returns the first non-empty value of keys.
func firstEnv(getenv func(string) string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}
