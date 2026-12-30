package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const applyPin = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const applyBase = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const applyNewer = "cccccccccccccccccccccccccccccccccccccccc"

// Exercise the real install, including its JSON recorder, local manifest
// edits and scaffold delivery. Only the mint and remote forge are fakes.
type applyForge struct {
	*forge.FakeClient
	body              string
	failPR            bool
	moveAfterCommit   bool
	afterManifestRead func()
	afterScaffold     func()
}

func (f *applyForge) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	data, err := f.FakeClient.GetFileContentAtRef(ctx, owner, repo, path, ref)
	if path == "repos.yaml" && f.afterManifestRead != nil {
		f.afterManifestRead()
	}
	return data, err
}

func (f *applyForge) CreateChangeProposal(ctx context.Context, owner, repo, title, body, head, base string) (*forge.ChangeProposal, error) {
	if strings.HasPrefix(head, "fullsend/repos-writeback-") {
		f.body = body
		if f.failPR {
			return nil, errors.New("private forge diagnostics")
		}
	} else if f.afterScaffold != nil {
		f.afterScaffold()
	}
	return f.FakeClient.CreateChangeProposal(ctx, owner, repo, title, body, head, base)
}

func (f *applyForge) CommitFilesToBranch(ctx context.Context, owner, repo, branch, msg string, files []forge.TreeFile) (bool, error) {
	if f.moveAfterCommit && strings.HasPrefix(branch, "fullsend/repos-writeback-") {
		f.BranchRefs["acme/api/main"] = applyNewer
	}
	return f.FakeClient.CommitFilesToBranch(ctx, owner, repo, branch, msg, files)
}

func applyManifest(auth string) string {
	return strings.NewReplacer(
		"v1.0.0", applyPin, "vertex-wif", auth,
		"github:\n", "github:\n  code_owners: [\"@alice\"]\n",
	).Replace(testManifestYAML)
}

// Model the merged bootstrap block using the real renderer. Keep setup
// writes on a separate fake so the apply client's write log starts empty.
func seedApplyProtection(t *testing.T, f *applyForge) {
	t.Helper()
	f.BranchRulesets["acme/api/main"] = []forge.BranchRuleset{{
		ID: 7, Name: "protect main", Enforcement: "active", CurrentUserCanBypass: "never",
		PullRequest: &forge.PullRequestRule{
			RequiredApprovingReviewCount: 1,
			RequireCodeOwnerReview:       true,
			DismissStaleReviewsOnPush:    true,
			RequireLastPushApproval:      true,
		},
	}}
	cfg := repos.InstallConfig{
		Owner: "acme", Repo: "api", Forge: repos.ForgeGitHub,
		MintURL: "https://mint.example.com", CodeOwners: []string{"@alice"},
	}
	_, err := repos.Install(t.Context(), cfg, newInstallFakeClient("acme/api"),
		func(_ context.Context, _, _ string, files []forge.TreeFile, _, _ bool) error {
			for _, file := range files {
				if file.Path == ".github/CODEOWNERS" {
					f.FileContents["acme/api/"+file.Path] = file.Content
				}
			}
			return nil
		}, nil)
	require.NoError(t, err)
	require.Contains(t, string(f.FileContents["acme/api/.github/CODEOWNERS"]), "/"+scaffold.ReposCallerPath+" @alice\n")
}

func setupApply(t *testing.T) (ManagedApply, *applyForge, InstallerClient) {
	t.Helper()
	old := upstreamRefOverride
	upstreamRefOverride = applyPin
	t.Cleanup(func() { upstreamRefOverride = old })
	t.Setenv("TMPDIR", t.TempDir())
	a := ManagedApply{
		Target:       repos.ManagedTarget{Owner: "acme", Repo: "api", Revision: applyPin},
		RepositoryID: 42, DefaultBranch: "main",
		Reviewed: []byte(applyManifest("openai-api-key")),
	}
	f := &applyForge{FakeClient: newInstallFakeClient("acme/api")}
	seedApplyProtection(t, f)
	serveInstallTemplates(f.FakeClient, applyPin)
	f.Repos[0].ID = a.RepositoryID
	f.Secrets["acme/api/"+forge.SecretOpenAIAPIKey] = true
	f.BranchRefs["acme/api/main"] = applyBase
	f.FileContentsRef["acme/api/repos.yaml@"+applyBase] = a.Reviewed
	mint := func(_ context.Context, req mintclient.MintRequest) (forge.Client, error) {
		require.Equal(t, mintclient.MintRequest{Role: "installer", Level: "write", Repos: []string{"api"}}, req)
		return f, nil
	}
	return a, f, mint
}

func TestManagedApplyInstallAndWriteback(t *testing.T) {
	a, f, mint := setupApply(t)
	// With only a repository-level pin, install records the platform
	// default from the verified build alongside the other generated keys.
	manifest := strings.Replace(string(a.Reviewed), "  fullsend_ref: "+applyPin+"\n", "", 1)
	a.Reviewed = []byte(manifest + "      fullsend_ref: " + applyPin + "\n")
	f.FileContentsRef["acme/api/repos.yaml@"+applyBase] = a.Reviewed
	// A concurrent push edits an unrelated key while install is running.
	f.afterScaffold = func() {
		f.BranchRefs["acme/api/main"] = applyNewer
		f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = []byte(strings.Replace(string(a.Reviewed), "github:", "github:\n  # concurrent change\n  app_set: none", 1))
	}
	result, err := a.Run(t.Context(), mint)
	require.NoError(t, err)
	require.Empty(t, result.RecoveryPath)
	require.Empty(t, result.GeneratedPath)
	require.Len(t, f.CreatedProposals, 2)
	require.Equal(t, f.CreatedProposals[0].URL, result.ScaffoldURL)
	require.Equal(t, f.CreatedProposals[1].URL, result.WritebackURL)
	require.Contains(t, f.body, result.ScaffoldURL)
	require.Contains(t, f.body, "github.fullsend_ref")
	require.Contains(t, f.body, applyPin)
	require.Contains(t, f.body, ".config.tracker")
	require.Contains(t, f.body, ".config.trace_context")
	require.Contains(t, f.body, "from _absent_ to")
	require.NotContains(t, f.body, "app_set")
	require.Equal(t, applyNewer, f.CreatedBranchSHAs[len(f.CreatedBranchSHAs)-1].SHA)
	require.Empty(t, f.CommittedFiles, "no default branch commits")
	wb := f.CommittedFilesToBranch[len(f.CommittedFilesToBranch)-1]
	require.NotEqual(t, a.DefaultBranch, wb.Branch)
	require.Equal(t, f.CreatedProposals[1].Head, wb.Branch)
	require.Equal(t, "main", f.CreatedProposals[1].Base)
	require.Len(t, wb.Files, 1)
	require.Equal(t, "repos.yaml", wb.Files[0].Path)
	content := wb.Files[0].Content
	require.Contains(t, string(content), "# concurrent change")
	require.Contains(t, string(content), "app_set: none")
	requireNoTraceSeed(t, f.FakeClient, content)
	requireNoTraceSeed(t, f.FakeClient, []byte(f.body))
}

func TestManagedApplyRequiresOwnersBeforeMint(t *testing.T) {
	a, f, _ := setupApply(t)
	a.Reviewed = []byte(strings.Replace(string(a.Reviewed), "  code_owners: [\"@alice\"]\n", "", 1))
	// A bootstrap manifest can still be validated before owners are added.
	require.NoError(t, a.Target.ValidateManifest(a.Reviewed))
	result, err := a.Run(t.Context(), func(context.Context, mintclient.MintRequest) (forge.Client, error) {
		t.Fatal("a manifest without owners reached the mint")
		return nil, nil
	})
	require.ErrorContains(t, err, "code_owners")
	require.Empty(t, result)
	assertNoInstallWrites(t, f.FakeClient)
}

func TestManagedApplyRequiresLiveProtection(t *testing.T) {
	const branch = "acme/api/main"
	const owners = "acme/api/.github/CODEOWNERS"
	for _, tc := range []struct {
		name   string
		change func(*applyForge)
	}{
		{"no rulesets", func(f *applyForge) { delete(f.BranchRulesets, branch) }},
		{"bypass allowed", func(f *applyForge) { f.BranchRulesets[branch][0].CurrentUserCanBypass = "always" }},
		{"bypass unknown", func(f *applyForge) { f.BranchRulesets[branch][0].CurrentUserCanBypass = "" }},
		{"ruleset read failed", func(f *applyForge) { f.Errors["ListBranchRulesets"] = errors.New("private diagnostics") }},
		{"missing CODEOWNERS", func(f *applyForge) { delete(f.FileContents, owners) }},
		{"unprotected caller", func(f *applyForge) {
			entry := "/" + scaffold.ReposCallerPath + " @alice\n"
			f.FileContents[owners] = []byte(strings.Replace(string(f.FileContents[owners]), entry, "", 1))
		}},
		{"owner ineligible", func(f *applyForge) { f.CodeOwnersIneligible["@alice"] = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, f, mint := setupApply(t)
			// Change protection at the grant boundary, after local validation.
			result, err := a.Run(t.Context(), func(ctx context.Context, req mintclient.MintRequest) (forge.Client, error) {
				tc.change(f)
				return mint(ctx, req)
			})
			require.ErrorContains(t, err, "managed install failed")
			require.NotContains(t, err.Error(), "private diagnostics")
			require.Empty(t, result.ScaffoldURL)
			require.Empty(t, result.WritebackURL)
			require.Empty(t, result.GeneratedPath)
			recovered, err := os.ReadFile(result.RecoveryPath)
			require.NoError(t, err)
			require.Equal(t, a.Reviewed, recovered)
			assertNoInstallWrites(t, f.FakeClient)
			require.Empty(t, f.CreatedBranchSHAs)
		})
	}
}

func TestManagedApplyWritebackMergeIsNoOp(t *testing.T) {
	a, f, _ := setupApply(t)
	// Exercise the real OIDC and mint client against localhost. The first
	// request models the current protection gate. Grant only in this mock.
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oidc":
			assert.Equal(t, "bearer mock-request", r.Header.Get("Authorization"))
			assert.Equal(t, "fullsend-mint", r.URL.Query().Get("audience"))
			_, _ = io.WriteString(w, `{"value":"mock-oidc"}`)
		case "/v1/token":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "Bearer mock-oidc", r.Header.Get("Authorization"))
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{"role": "installer", "level": "write", "repos": []any{"api"}}, body)
			if requests.Add(1) == 1 {
				http.Error(w, "write withheld", http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `{"token":"mock-installation"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", server.URL+"/oidc")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "mock-request")
	issue := func(ctx context.Context, r mintclient.MintRequest) (forge.Client, error) {
		r.MintURL = server.URL
		res, err := mintclient.MintToken(ctx, r)
		if err != nil {
			return nil, err
		}
		require.Equal(t, "mock-installation", res.Token)
		return f, nil
	}
	denied, err := a.Run(t.Context(), issue)
	require.ErrorContains(t, err, "installer/write was not granted")
	require.Empty(t, denied)
	assertNoInstallWrites(t, f.FakeClient)

	// Even a grant on the same push cannot replace a live protection check.
	// Restore the inherited rule before retrying the exact same revision.
	rule := &f.BranchRulesets["acme/api/main"][0]
	rule.SourceType, rule.Source = "Organization", "acme"
	rule.PullRequest.RequireLastPushApproval = false
	_, err = a.Run(t.Context(), issue)
	require.ErrorContains(t, err, "managed install failed")
	assertNoInstallWrites(t, f.FakeClient)
	rule.PullRequest.RequireLastPushApproval = true
	first, err := a.Run(t.Context(), issue)
	require.NoError(t, err)
	require.NotEmpty(t, first.WritebackURL)
	require.NotContains(t, f.body, "mock-installation")
	// Model a reviewed merge of both proposals. FakeClient already exposes
	// the committed scaffold content through GetFileContent.
	a.Reviewed = f.FileContents["acme/api/repos.yaml"]
	f.BranchRefs["acme/api/main"] = applyNewer
	f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = a.Reviewed
	vars, err := f.ListRepoVariables(t.Context(), "acme", "api")
	require.NoError(t, err)
	secrets := maps.Clone(f.Secrets)
	writes := len(f.CreatedSecrets)
	f.CreatedProposals = nil
	f.CommittedFilesToBranch = nil
	second, err := a.Run(t.Context(), issue)
	require.NoError(t, err)
	require.Equal(t, int32(4), requests.Load())
	require.Empty(t, second)
	require.Empty(t, f.CreatedProposals)
	require.Empty(t, f.CommittedFilesToBranch)
	require.Equal(t, a.Reviewed, f.FileContents["acme/api/repos.yaml"])
	now, err := f.ListRepoVariables(t.Context(), "acme", "api")
	require.NoError(t, err)
	require.Equal(t, vars, now)
	require.Equal(t, secrets, f.Secrets)
	require.Len(t, f.CreatedSecrets, writes)
}

func TestManagedApplyVertexWriteback(t *testing.T) {
	a, f, mint := setupApply(t)
	const provider = "projects/42/locations/global/workloadIdentityPools/pool/providers/declared"
	manifest := applyManifest("vertex-wif") + `      config:
        inference:
          project: declared-project
          region: europe-west1
`
	a.Reviewed = []byte(manifest)
	f.FileContentsRef["acme/api/repos.yaml@"+applyBase] = a.Reviewed
	// With no provider, managed install must not fall back to a runner's
	// Google credentials to derive the project number.
	failed, err := a.Run(t.Context(), mint)
	require.ErrorContains(t, err, "managed install failed")
	require.FileExists(t, failed.RecoveryPath)
	require.Empty(t, f.CreatedProposals)
	require.Empty(t, f.CreatedSecrets)

	a.Reviewed = []byte(manifest + "          wif_provider: " + provider + "\n")
	f.FileContentsRef["acme/api/repos.yaml@"+applyBase] = a.Reviewed
	first, err := a.Run(t.Context(), mint)
	require.NoError(t, err)
	require.NotEmpty(t, first.WritebackURL)
	require.NotContains(t, f.body, provider)
	require.NotContains(t, f.body, "declared-project")
	a.Reviewed = f.FileContents["acme/api/repos.yaml"]
	f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = a.Reviewed
	f.BranchRefs["acme/api/main"] = applyNewer
	f.CreatedProposals = nil
	f.CommittedFilesToBranch = nil
	variables := maps.Clone(f.VariableValues)
	values := map[string]string{}
	for _, secret := range f.CreatedSecrets {
		values[secret.Name] = secret.Value
	}
	require.Equal(t, "declared-project", values[forge.SecretGCPProjectID])
	require.Equal(t, provider, values[forge.SecretGCPWIFProvider])
	initial := len(f.CreatedSecrets)
	second, err := a.Run(t.Context(), mint)
	require.NoError(t, err)
	require.Empty(t, second)
	require.Empty(t, f.CreatedProposals)
	require.Empty(t, f.CommittedFilesToBranch)
	require.Equal(t, a.Reviewed, f.FileContents["acme/api/repos.yaml"])
	require.Equal(t, variables, f.VariableValues)
	for _, secret := range f.CreatedSecrets[initial:] {
		require.Contains(t, []string{forge.SecretGCPProjectID, forge.SecretGCPWIFProvider}, secret.Name)
		require.True(t, values[secret.Name] == secret.Value, "the declared value changed")
	}
}

func TestManagedApplyUpgrade(t *testing.T) {
	a, f, mint := setupApply(t)
	first, err := a.Run(t.Context(), mint)
	require.NoError(t, err)
	require.NotEmpty(t, first.WritebackURL)

	// Start from the installed files and the merged generated values. A
	// reviewed upgrade changes only the pin and the matching CLI build.
	const upgrade = "dddddddddddddddddddddddddddddddddddddddd"
	upstreamRefOverride = upgrade
	a.Target.Revision = upgrade
	serveInstallTemplates(f.FakeClient, upgrade)
	a.Reviewed = []byte(strings.Replace(string(f.FileContents["acme/api/repos.yaml"]), applyPin, upgrade, 1))
	f.BranchRefs["acme/api/main"] = applyNewer
	f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = a.Reviewed
	f.CreatedProposals = nil
	f.CommittedFilesToBranch = nil

	next, err := a.Run(t.Context(), mint)
	require.NoError(t, err)
	require.NotEmpty(t, next.ScaffoldURL)
	require.Empty(t, next.WritebackURL)
	require.Len(t, f.CreatedProposals, 1)
	require.Equal(t, f.CreatedProposals[0].URL, next.ScaffoldURL)
	require.Len(t, f.CommittedFilesToBranch, 1)
	var pinned bool
	for _, file := range f.CommittedFilesToBranch[0].Files {
		require.NotEqual(t, "repos.yaml", file.Path)
		pinned = pinned || strings.Contains(string(file.Content), upgrade)
	}
	require.True(t, pinned)
}

func TestManagedApplyStopsBeforeInstall(t *testing.T) {
	for _, scenario := range []string{"denied", "missing client", "stale", "wrong build", "target changed", "unavailable", "fork", "different branch", "invalid manifest"} {
		t.Run(scenario, func(t *testing.T) {
			a, f, mint := setupApply(t)
			called := false
			switch scenario {
			case "wrong build":
				upstreamRefOverride = applyBase
			case "invalid manifest":
				a.Reviewed = []byte("version: 1")
			}
			result, err := a.Run(t.Context(), func(ctx context.Context, req mintclient.MintRequest) (forge.Client, error) {
				called = true
				switch scenario {
				case "denied":
					return nil, errors.New("403 private mint diagnostics")
				case "missing client":
					return nil, nil
				case "stale":
					f.FileContentsRef["acme/api/repos.yaml@"+applyBase] = []byte("new")
				case "target changed":
					f.Repos[0].ID++
				case "fork":
					f.Repos[0].Fork = true
				case "different branch":
					f.Repos[0].DefaultBranch = "new"
				case "unavailable":
					f.Errors["GetFileContentAtRef"] = errors.New("failed")
				}
				return mint(ctx, req)
			})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			require.Equal(t, scenario != "wrong build" && scenario != "invalid manifest", called)
			require.Empty(t, result)
			require.Empty(t, f.CreatedProposals)
			require.Empty(t, f.CreatedBranches)
			require.Empty(t, f.CreatedSecrets)
			require.Empty(t, f.Variables)
		})
	}
}

func TestManagedApplyRejectsUnsupportedTargetsBeforeMint(t *testing.T) {
	for _, tc := range []struct{ name, repo, extra string }{
		{"question mark", "ap?", ""},
		{"character class", "ap[i]", ""},
		{"wildcard", "ap*", ""},
		{"vendored install", "api", "      vendor: true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := setupApply(t)
			a.Target.Repo = tc.repo
			a.Reviewed = []byte(strings.Replace(string(a.Reviewed), "acme/api", "acme/"+tc.repo, 1) + tc.extra)
			result, err := a.Run(t.Context(), func(context.Context, mintclient.MintRequest) (forge.Client, error) {
				t.Fatal("unsupported target reached the mint")
				return nil, nil
			})
			require.Error(t, err)
			require.Empty(t, result)
		})
	}
}

func TestManagedApplyRequiresAuthBeforeMint(t *testing.T) {
	a, _, _ := setupApply(t)
	withoutAuth := strings.Replace(string(a.Reviewed), "defaults:\n  inference:\n    auth: openai-api-key\n", "", 1)
	require.NotEqual(t, string(a.Reviewed), withoutAuth)
	for _, extra := range []string{"", "      config:\n        inference:\n          gateway:\n            url: https://gateway.example.org\n"} {
		a.Reviewed = []byte(withoutAuth + extra)
		result, err := a.Run(t.Context(), func(context.Context, mintclient.MintRequest) (forge.Client, error) {
			t.Fatal("missing inference authentication reached the mint")
			return nil, nil
		})
		require.Error(t, err)
		require.Empty(t, result)
	}
}

func TestManagedApplyRechecksHeadAfterRead(t *testing.T) {
	a, f, mint := setupApply(t)
	// GitHub returns the requested immutable blob even if a newer push
	// replaces the default branch while that request is in flight.
	f.afterManifestRead = func() {
		f.BranchRefs["acme/api/main"] = applyNewer
		f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = []byte("superseded")
	}
	result, err := a.Run(t.Context(), mint)
	require.ErrorContains(t, err, "superseded")
	require.Empty(t, result)
	require.Empty(t, f.CreatedProposals)
	require.Empty(t, f.CreatedBranches)
	require.Empty(t, f.CreatedSecrets)
	require.Empty(t, f.VariableValues)
}

func TestManagedApplySnapshotStability(t *testing.T) {
	for _, scenario := range []string{"unrelated push", "keeps moving", "recheck failed"} {
		t.Run(scenario, func(t *testing.T) {
			a, f, _ := setupApply(t)
			f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = a.Reviewed
			reads := 0
			f.afterManifestRead = func() {
				reads++
				f.BranchRefs["acme/api/main"] = applyNewer
				if scenario == "keeps moving" && reads == 2 {
					f.BranchRefs["acme/api/main"] = applyBase
				}
				if scenario == "recheck failed" {
					f.Errors["GetBranchRef"] = errors.New("private diagnostics")
				}
			}
			head, data, err := a.snapshot(t.Context(), f)
			switch scenario {
			case "unrelated push":
				require.NoError(t, err)
				require.Equal(t, applyNewer, head)
				require.Equal(t, a.Reviewed, data)
				require.Equal(t, 2, reads)
			case "keeps moving":
				require.ErrorContains(t, err, "kept moving")
				require.Equal(t, 2, reads)
			case "recheck failed":
				require.ErrorContains(t, err, "cannot recheck")
				require.NotContains(t, err.Error(), "private")
				require.Equal(t, 1, reads)
			}
		})
	}
}

func TestManagedApplyRecoveryIncludesConcurrentEdits(t *testing.T) {
	a, f, mint := setupApply(t)
	f.afterScaffold = func() {
		f.BranchRefs["acme/api/main"] = applyNewer
		f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = []byte(strings.Replace(string(a.Reviewed), "github:", "github:\n  # keep this change\n  app_set: none", 1))
	}
	f.failPR = true
	result, err := a.Run(t.Context(), mint)
	require.ErrorContains(t, err, "could not open")
	require.NotEmpty(t, result.ScaffoldURL)
	require.Empty(t, result.WritebackURL)
	recovery, err := os.ReadFile(result.RecoveryPath)
	require.NoError(t, err)
	require.Contains(t, string(recovery), "# keep this change")
	require.Contains(t, string(recovery), "app_set: none")
	require.Contains(t, string(recovery), "trace_context")
	requireNoTraceSeed(t, f.FakeClient, recovery)
	require.NotEqual(t, result.RecoveryPath, result.GeneratedPath)
	source, err := os.ReadFile(result.GeneratedPath)
	require.NoError(t, err)
	requireNoTraceSeed(t, f.FakeClient, source)
	require.Contains(t, string(source), "trace_context")
	require.NotContains(t, string(source), "app_set: none")
	originalInfo, err := os.Stat(result.GeneratedPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), originalInfo.Mode().Perm())
	commit := f.CommittedFilesToBranch[len(f.CommittedFilesToBranch)-1]
	require.Equal(t, commit.Files[0].Content, recovery)
	info, err := os.Stat(result.RecoveryPath)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&0o077)

	// Never fall back to treating the reconciled file as installer output.
	require.NoError(t, os.Remove(result.GeneratedPath))
	_, err = a.writeBack(t.Context(), f, result)
	require.ErrorContains(t, err, "original install output")
	intact, err := os.ReadFile(result.RecoveryPath)
	require.NoError(t, err)
	require.Equal(t, recovery, intact)
}

func TestManagedApplyRetryWriteback(t *testing.T) {
	a, f, mint := setupApply(t)
	// A concurrent change must survive in the proposal but must never
	// become an apparent installer edit on either type of retry.
	f.afterScaffold = func() {
		f.BranchRefs["acme/api/main"] = applyNewer
		f.FileContentsRef["acme/api/repos.yaml@"+applyNewer] = []byte(strings.Replace(
			string(a.Reviewed), "github:", "github:\n  # concurrent\n  app_set: none", 1))
	}
	f.failPR = true
	result, err := a.Run(t.Context(), mint)
	require.ErrorContains(t, err, "could not open")
	first := f.CommittedFilesToBranch[len(f.CommittedFilesToBranch)-1]
	require.True(t, strings.HasPrefix(first.Branch, "fullsend/repos-writeback-"))
	// The commit succeeded, but there is no PR. Retry only the proposal
	// from the saved file. Never trust or change the abandoned branch.
	f.failPR = false
	f.ExistingBranches = map[string]bool{"acme/api/" + first.Branch: true}
	retry := func() (string, error) {
		return a.writeBack(t.Context(), f, result)
	}
	url, err := retry()
	require.NoError(t, err)
	require.NotEmpty(t, url)
	second := f.CommittedFilesToBranch[len(f.CommittedFilesToBranch)-1]
	require.NotEqual(t, first.Branch, second.Branch)
	require.Equal(t, first.Files, second.Files)
	require.Contains(t, string(second.Files[0].Content), "# concurrent")
	require.Contains(t, string(second.Files[0].Content), "app_set: none")
	require.Equal(t, applyNewer, f.CreatedBranchSHAs[len(f.CreatedBranchSHAs)-1].SHA)
	require.Empty(t, f.DeletedBranches)

	// The response might also have been lost after GitHub opened the PR.
	// Only return a fully verified single-file proposal for this base.
	const repo, key = "acme/api", "acme/api/22"
	f.PullRequests = map[string][]forge.ChangeProposal{
		repo: {
			{Number: 20, Head: "unrelated", HeadRepo: repo, Base: "main"},
			{Number: 21, Head: second.Branch, HeadRepo: "fork/api", Base: "main"},
			// GitHub returns a null head repository after the fork is deleted.
			{Number: 23, Head: second.Branch, HeadRepo: "", Base: "main"},
			{Number: 22, Head: second.Branch, HeadRepo: repo, Base: "main"},
		},
	}
	info := forge.PullRequestInfo{
		Number: 22, HeadRepo: repo, BaseRepo: repo, HeadRef: second.Branch, BaseRef: "main",
		HeadSHA: "dddddddddddddddddddddddddddddddddddddddd", BaseSHA: applyNewer, ChangedFiles: 1, HTMLURL: url,
	}
	f.PullRequestInfos = map[string]forge.PullRequestInfo{
		repo + "/23": {Number: 23, IsFork: true},
		key:          info,
	}
	f.PullRequestHeadSHA = info.HeadSHA
	f.PRFiles = map[string][]string{key: {"repos.yaml"}}
	f.FileContentsRef[repo+"/repos.yaml@"+info.HeadSHA] = second.Files[0].Content
	branches := len(f.CreatedBranches)
	actual, err := retry()
	require.NoError(t, err)
	require.Equal(t, url, actual)
	for _, scenario := range []string{"extra file", "fork", "different base", "unexpected file", "different content", "moved head", "list failed"} {
		t.Run(scenario, func(t *testing.T) {
			changed := info
			delete(f.Errors, "ListRepoPullRequests")
			f.PullRequestHeadSHA = info.HeadSHA
			f.PRFiles[key] = []string{"repos.yaml"}
			f.FileContentsRef[repo+"/repos.yaml@"+info.HeadSHA] = second.Files[0].Content
			switch scenario {
			case "extra file":
				changed.ChangedFiles++
			case "fork":
				changed.HeadRepo = "fork/api"
			case "different base":
				changed.BaseSHA = applyPin
			case "unexpected file":
				f.PRFiles[key] = []string{"other.yaml"}
			case "different content":
				f.FileContentsRef[repo+"/repos.yaml@"+info.HeadSHA] = a.Reviewed
			case "moved head":
				f.PullRequestHeadSHA = applyPin
			case "list failed":
				f.Errors["ListRepoPullRequests"] = errors.New("unavailable")
			}
			f.PullRequestInfos[key] = changed
			got, err := retry()
			require.Error(t, err)
			require.Empty(t, got)
		})
	}
	require.Len(t, f.CreatedBranches, branches)
	require.Len(t, f.CreatedProposals, 2)
	require.Empty(t, f.DeletedBranches)
}

func TestManagedApplyRetainsManifestOnFailure(t *testing.T) {
	for _, scenario := range []string{"create PR", "branch collision", "commit", "moved", "unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			a, f, mint := setupApply(t)
			switch scenario {
			case "create PR":
				f.failPR = true
			case "branch collision":
				f.afterScaffold = func() { f.Errors["CreateBranchFromSHA"] = forge.ErrAlreadyExists }
			case "commit":
				f.afterScaffold = func() { f.Errors["CommitFilesToBranch"] = errors.New("failed") }
			case "moved":
				f.moveAfterCommit = true
			case "unreadable":
				f.afterScaffold = func() { f.Errors["GetBranchRef"] = errors.New("failed") }
			}
			result, err := a.Run(t.Context(), mint)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private forge diagnostics")
			require.Len(t, f.CreatedProposals, 1)
			require.Empty(t, result.WritebackURL)
			require.NotEmpty(t, result.ScaffoldURL)
			require.Equal(t, "repos.yaml", filepath.Base(result.RecoveryPath))
			data, readErr := os.ReadFile(result.RecoveryPath)
			require.NoError(t, readErr)
			require.Contains(t, string(data), "trace_context")
			requireNoTraceSeed(t, f.FakeClient, data)
			require.Empty(t, f.DeletedBranches)
		})
	}
}
