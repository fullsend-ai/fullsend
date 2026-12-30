package repos

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const managedRevision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const managedOriginal = `version: 1
github:
  inference: {auth: vertex-wif}
  repos:
    - name: acme/api
      fullsend_ref: ` + managedRevision + "\n"

const managedTracker = `      config:
        tracker:
          github:
            allowed_targets:
              repos: [fullsend-ai/fullsend, fullsend-ai/agents]
`

func TestManagedManifestReconcile(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	generated := strings.Replace(managedOriginal, "github:", "github:\n  fullsend_ref: "+managedRevision, 1) + managedTracker
	current := strings.Replace(managedOriginal, "github:", "github:\n  # keep this\n  app_set: none", 1)
	plan, err := target.Reconcile([]byte(managedOriginal), []byte(generated), []byte(current))
	require.NoError(t, err)
	text := string(plan.Content)
	require.Contains(t, text, "# keep this")
	require.Contains(t, text, "app_set: none")
	require.Equal(t, 2, strings.Count(text, "fullsend_ref:"))
	require.Contains(t, text, "fullsend-ai/agents")
	require.Contains(t, plan.Summary, "`github.fullsend_ref` from _absent_ to `\""+managedRevision+"\"`")
	require.Contains(t, plan.Summary, `github.repos["acme/api"].config.tracker`)
	require.Contains(t, plan.Summary, `"repos":["fullsend-ai/fullsend","fullsend-ai/agents"]`)
	require.NotContains(t, plan.Summary, "app_set")

	// One or both values have already arrived through another reviewed PR.
	partial, err := target.Reconcile([]byte(managedOriginal), []byte(generated), []byte(managedOriginal+managedTracker))
	require.NoError(t, err)
	require.NotContains(t, partial.Summary, "tracker")
	require.Contains(t, partial.Summary, "github.fullsend_ref")
	noop, err := target.Reconcile([]byte(managedOriginal), []byte(generated), plan.Content)
	require.NoError(t, err)
	require.Empty(t, noop)
	noop, err = target.Reconcile([]byte(managedOriginal), []byte("# header\n"+managedOriginal), []byte(current))
	require.NoError(t, err)
	require.Empty(t, noop)
}

func TestManagedManifestReconcileKeepsLatestSpelling(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	latest := strings.Replace(managedOriginal, "acme/api", "Acme/API # reviewed", 1)
	plan, err := target.Reconcile([]byte(managedOriginal), []byte(managedOriginal+managedTracker), []byte(latest))
	require.NoError(t, err)
	require.Contains(t, string(plan.Content), "Acme/API # reviewed")
	require.Contains(t, string(plan.Content), "fullsend-ai/agents")
	require.Contains(t, plan.Summary, `github.repos["Acme/API"].config.tracker`)
}

func TestManagedManifestReconcileRejectsSharedTraceContext(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	generated := managedOriginal + "      config:\n" + nestedYAML(traceBlock(traceInstallA, newTraceKey(1)), 8)
	require.NoError(t, target.ValidateManifest([]byte(generated)))

	// Trace context belongs to one repository. A concurrent edit cannot
	// introduce it through a shared layer, even if the entry is unchanged.
	shared := "  config:\n" + nestedYAML(traceBlock(traceInstallB, newTraceKey(2)), 4)
	for _, latest := range []string{
		strings.Replace(managedOriginal, "github:\n", "defaults:\n"+shared+"github:\n", 1),
		strings.Replace(managedOriginal, "github:\n", "github:\n"+shared, 1),
	} {
		plan, err := target.Reconcile([]byte(managedOriginal), []byte(generated), []byte(latest))
		require.Error(t, err)
		require.Empty(t, plan)
	}
}

func TestManagedManifestReconcilePreservesConcurrentChanges(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	old := managedOriginal
	generated := old + managedTracker
	other := strings.Replace(generated, "fullsend-ai/agents", "acme/other", 1)
	inherited := strings.Replace(old, "github:", `defaults:
  config:
    tracker:
      github:
        allowed_targets:
          repos: [acme/other]
github:`, 1)
	for _, tc := range []struct{ name, before, after, latest string }{
		{"bad reviewed", "invalid", generated, old},
		{"bad output", old, "invalid", old},
		{"removed during install", old, generated, ""},
		{"changed target", old, generated, strings.Replace(old, "acme/api", "acme/other", 1)},
		{"new upstream revision", old, generated, strings.Replace(old, managedRevision, "main", 1)},
		{"wrong generated platform pin masked by repo pin", old, strings.Replace(generated, "github:", "github:\n  fullsend_ref: main", 1), old},
		{"overlapping tracker", old, generated, other},
		{"new inherited tracker", old, generated, inherited},
		{"unexpected install edit", old, strings.Replace(generated, "github:", "github:\n  app_set: none", 1), old},
		{"removed tracker", generated, old, generated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := target.Reconcile([]byte(tc.before), []byte(tc.after), []byte(tc.latest))
			require.Error(t, err)
			require.Empty(t, got)
		})
	}
}

func TestManagedManifestReconcileRejectsMergeKey(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	// The manifest is valid, but inserting a config next to a merge key
	// could shadow inherited values. The editor must refuse the proposal.
	latest := []byte(managedOriginal + "      <<: {config: {runtime: pi}}\n")
	require.NoError(t, target.ValidateManifest(latest))
	plan, err := target.Reconcile([]byte(managedOriginal), []byte(managedOriginal+managedTracker), latest)
	require.ErrorContains(t, err, "cannot reconcile")
	require.Empty(t, plan)
}

func TestManagedManifestReviewValueEscapesBackticks(t *testing.T) {
	require.Equal(t, "`\"before\\u0060after\"`", reviewValue("before`after"))
}

func TestManagedManifestValidation(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	require.NoError(t, target.ValidateManifest([]byte(managedOriginal)))
	inherited := strings.Replace(managedOriginal, "github:", "defaults:\n  vendor: true\ngithub:", 1)
	for _, data := range []string{
		managedOriginal + "      vendor: true\n",
		inherited,
		managedOriginal + "---\nsecret: never-log-this\n",
		managedOriginal + "    - name: acme/second\n",
		managedOriginal + "      config_base:\n        source: https://example.invalid/preset\n",
		strings.Replace(managedOriginal, "github:", "github:\n  url: https://example.invalid", 1),
		strings.Replace(managedOriginal, "github:", "github:\n  fullsend_repo: acme/other", 1),
		strings.Replace(managedOriginal, "vertex-wif", "never-log-this", 1),
		strings.Replace(managedOriginal, managedRevision, "main", 1),
		strings.Repeat("x", (1<<20)+1),
	} {
		err := target.ValidateManifest([]byte(data))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "never-log-this")
	}
	require.NoError(t, target.ValidateManifest([]byte(inherited+"      vendor: false\n")))
}

func TestManagedManifestApplyOwners(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	require.ErrorContains(t, target.ValidateApplyManifest([]byte(managedOriginal)), "code_owners")
	for _, manifest := range []string{
		"defaults:\n  code_owners: [\"@alice\"]\n" + managedOriginal,
		strings.Replace(managedOriginal, "github:", "github:\n  code_owners: [\"@alice\"]", 1),
		managedOriginal + "      code_owners: [\"@alice\"]\n",
	} {
		require.NoError(t, target.ValidateApplyManifest([]byte(manifest)))
		wrongPin := strings.Replace(manifest, managedRevision, "main", 1)
		require.Error(t, target.ValidateApplyManifest([]byte(wrongPin)))
	}
}

func TestManagedManifestPreflight(t *testing.T) {
	target := ManagedTarget{Owner: "Acme", Repo: "API", Revision: managedRevision}
	noAuth := strings.Replace(managedOriginal, "  inference: {auth: vertex-wif}\n", "", 1)
	gateway := noAuth + "      config:\n        inference:\n          gateway:\n            url: https://gateway.example.org\n"
	for _, tc := range []struct {
		name, manifest string
		valid          bool
	}{
		{"missing auth", noAuth, false},
		{"incomplete gateway", gateway, false},
		{"complete gateway", gateway + "            audience: fullsend-gateway\n", true},
		{"inherited auth", "defaults:\n  inference: {auth: vertex-wif}\n" + noAuth, true},
		{"repository auth", noAuth + "      inference: {auth: openai-api-key}\n", true},
		{"upstream casing", managedOriginal + "      fullsend_repo: Fullsend-AI/Fullsend\n", true},
		{"another upstream", managedOriginal + "      fullsend_repo: another/fullsend\n", false},
		{"pin casing", strings.Replace(managedOriginal, managedRevision, strings.ToUpper(managedRevision), 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := target.ValidateManifest([]byte(tc.manifest))
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestManagedManifestResolvesConfigBase(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	const disabled = "      config_base: {source: none}\n"
	preset := strings.Replace(managedOriginal, "github:", "defaults:\n  config_base: {source: https://example.org/base.yaml}\ngithub:", 1)
	require.Error(t, target.ValidateManifest([]byte(preset)))
	require.NoError(t, target.ValidateManifest([]byte(managedOriginal+disabled)))
	require.NoError(t, target.ValidateManifest([]byte(preset+disabled)))
}

func TestManagedManifestBindsGitHubServer(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	const enterprise = "https://github.example.org"
	withServer := func(url string) []byte {
		return []byte(strings.Replace(managedOriginal, "github:", "github:\n  url: "+url, 1))
	}
	require.NoError(t, target.ValidateManifest(withServer(DefaultGitHubURL+"/")))
	require.NoError(t, target.ValidateManifest(withServer("https://GitHub.com")))
	require.Error(t, target.ValidateManifest(withServer(DefaultGitHubURL+":8443")))
	require.Error(t, target.ValidateManifest(withServer(DefaultGitHubURL+"/extra")))
	require.Error(t, target.ValidateManifest(withServer(enterprise)))
	target.ServerURL = enterprise + "/"
	require.NoError(t, target.ValidateManifest(withServer(enterprise)))
	require.Error(t, target.ValidateManifest([]byte(managedOriginal)))
	require.Error(t, target.ValidateManifest(withServer(DefaultGitHubURL)))
	require.Error(t, target.ValidateManifest(withServer(enterprise+".other.org")))
	target.ServerURL = "https://GitHub.example.org:8443/"
	require.NoError(t, target.ValidateManifest(withServer(enterprise+":8443")))
	require.Error(t, target.ValidateManifest(withServer(enterprise)))
}

func TestManagedManifestOldAndNewValues(t *testing.T) {
	target := ManagedTarget{Owner: "acme", Repo: "api", Revision: managedRevision}
	// The explicit repo pin remains in effect while the platform default changes.
	withRef := func(ref string) []byte {
		return []byte(strings.Replace(managedOriginal, "github:", "github:\n  fullsend_ref: "+ref, 1))
	}
	plan, err := target.Reconcile(withRef("v1.0.0"), withRef(managedRevision), withRef("v1.0.0"))
	require.NoError(t, err)
	require.Contains(t, plan.Summary, "from `\"v1.0.0\"` to `\""+managedRevision+"\"`")
	_, err = target.Reconcile(withRef("v1.0.0"), withRef(managedRevision), withRef("v2.0.0"))
	require.ErrorContains(t, err, "concurrent edit")
}

func TestManagedManifestSaveRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(managedOriginal), 0o600))
	require.Error(t, (ManifestWriteback{}).SaveRecovery(path))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, managedOriginal, string(got))

	w := ManifestWriteback{Content: []byte(managedOriginal + managedTracker)}
	require.NoError(t, w.SaveRecovery(path))
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, w.Content, got)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestManagedManifestSaveRecoveryAlwaysPrivate(t *testing.T) {
	for _, name := range []string{"new file", "replace readable file"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "repos.yaml")
			if name == "replace readable file" {
				require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
				require.NoError(t, os.Chmod(path, 0o644))
			}
			w := ManifestWriteback{Content: []byte(managedOriginal)}
			require.NoError(t, w.SaveRecovery(path))
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, w.Content, got)
		})
	}
}
