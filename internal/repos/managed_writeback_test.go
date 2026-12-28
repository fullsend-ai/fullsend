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
	target := ManagedTarget{"acme", "api", managedRevision}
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
	target := ManagedTarget{"acme", "api", managedRevision}
	latest := strings.Replace(managedOriginal, "acme/api", "Acme/API # reviewed", 1)
	plan, err := target.Reconcile([]byte(managedOriginal), []byte(managedOriginal+managedTracker), []byte(latest))
	require.NoError(t, err)
	require.Contains(t, string(plan.Content), "Acme/API # reviewed")
	require.Contains(t, string(plan.Content), "fullsend-ai/agents")
	require.Contains(t, plan.Summary, `github.repos["Acme/API"].config.tracker`)
}

func TestManagedManifestReconcileRejectsSharedTraceContext(t *testing.T) {
	target := ManagedTarget{"acme", "api", managedRevision}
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
	target := ManagedTarget{"acme", "api", managedRevision}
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

func TestManagedManifestValidation(t *testing.T) {
	target := ManagedTarget{"acme", "api", managedRevision}
	require.NoError(t, target.ValidateManifest([]byte(managedOriginal)))
	for _, data := range []string{
		managedOriginal + "---\nsecret: never-log-this\n",
		managedOriginal + "    - name: acme/second\n",
		managedOriginal + "      config_base:\n        source: https://example.invalid/preset\n",
		strings.Replace(managedOriginal, "github:", "github:\n  url: https://example.invalid", 1),
		strings.Replace(managedOriginal, "github:", "github:\n  fullsend_repo: acme/other", 1),
		strings.Replace(managedOriginal, "github:", "github:\n  inference:\n    auth: never-log-this", 1),
		strings.Replace(managedOriginal, managedRevision, "main", 1),
		strings.Repeat("x", (1<<20)+1),
	} {
		err := target.ValidateManifest([]byte(data))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "never-log-this")
	}
}

func TestManagedManifestOldAndNewValues(t *testing.T) {
	target := ManagedTarget{"acme", "api", managedRevision}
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
