package steps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// laggingSCM answers reads the way GitHub can right after a commit: with the
// version that was current lag commits ago.
type laggingSCM struct {
	fakeURLSCM
	lag      int
	versions map[string][][]byte
}

func (l *laggingSCM) CommitFile(_ context.Context, _, _, path, _ string, content []byte) error {
	l.versions[path] = append(l.versions[path], content)
	return nil
}

func (l *laggingSCM) GetFileContent(_ context.Context, _, _, path string) ([]byte, error) {
	i := len(l.versions[path]) - 1 - l.lag
	if path == testConfigPath {
		i = max(i, 0) // the install committed it before the scenario began
	}
	if i < 0 {
		return nil, forge.ErrNotFound
	}
	return l.versions[path][i], nil
}

func (l *laggingSCM) latest(path string) []byte {
	return l.versions[path][len(l.versions[path])-1]
}

const (
	testConfigPath     = ".fullsend/config.yaml"
	testBaseConfigPath = ".fullsend/config.base.yaml"
)

func newLaggingWorld(lag int) (*laggingSCM, *world.World) {
	l := &laggingSCM{lag: lag, versions: map[string][][]byte{
		testConfigPath: {[]byte("version: \"1\"\nruntime: dummy\nagents: []\n")},
	}}
	return l, &world.World{Org: "org", RepoName: "repo", SCM: l}
}

// Steps that change config.yaml run back to back, so each must keep what the
// earlier ones added even when the forge still answers with an older version.
func TestConfigSteps_KeepEarlierChangesWhenReadsLag(t *testing.T) {
	const doc = "role: triage"
	for name, lag := range map[string]int{"current": 0, "one commit behind": 1, "always the installed version": 100} {
		t.Run(name, func(t *testing.T) {
			l, w := newLaggingWorld(lag)
			for _, step := range []func() error{
				func() error { return givenCustomHarness(w, "one", doc) },
				func() error { return givenDisabledCustomHarness(w, "two", doc) },
				func() error { return givenRepositoryRuntime(w, "claude") },
				func() error { return givenCustomHarnessWithLocalBase(w, "three", "one", doc) },
				func() error { return givenRepositoryAllowsRemoteResources(w, "https://example.com/x/") },
				func() error { return givenOwnersAuthEnabled(w) },
				func() error { return givenReactionsEnabled(w) },
				func() error { return givenRepositoryAgentSettings(w, "one:\n  model: opus") },
				func() error { return givenKillSwitchActive(w) },
				func() error { return commitInferenceGateway(w, map[string]any{"url": "https://gw.example"}) },
				func() error { return givenCustomHarness(w, "four", doc) },
			} {
				require.NoError(t, step())
			}

			cfg, err := config.ParsePerRepoConfigWriter(l.latest(testConfigPath))
			require.NoError(t, err)
			var agents []string
			for _, a := range cfg.AgentEntries() {
				agents = append(agents, a.DerivedName())
			}
			assert.Equal(t, []string{"one", "two", "three", "four"}, agents)
			assert.Equal(t, "opus", cfg.AgentEntries()[0].Model)
			assert.Equal(t, "claude", cfg.(config.PerRepoConfigWriter).ConfigRuntime())
			assert.Contains(t, cfg.AllowedResources(), "https://example.com/x/")
			assert.True(t, cfg.IsOwnersFileAuthEnabled())
			assert.NotNil(t, cfg.StatusNotifications())
			assert.True(t, cfg.IsKillSwitchActive())
			assert.Contains(t, string(l.latest(testConfigPath)), "https://gw.example")

			// Cleanup reads and commits the same file back to back.
			ctx := context.Background()
			require.NoError(t, restoreGatewayConfig(ctx, w))
			require.NoError(t, RestoreRuntime(ctx, w))
			require.NoError(t, RestoreAgents(ctx, w))
			require.NoError(t, DeactivateKillSwitch(ctx, w))
			assert.NotContains(t, string(l.latest(testConfigPath)), "https://gw.example", "cleanup does not bring the gateway back")
			cfg, err = config.ParsePerRepoConfigWriter(l.latest(testConfigPath))
			require.NoError(t, err)
			assert.Empty(t, cfg.AgentEntries())
			assert.False(t, cfg.IsKillSwitchActive())
			assert.Equal(t, "dummy", cfg.(config.PerRepoConfigWriter).ConfigRuntime())
		})
	}
}

// config.base.yaml does not exist before the scenario, so the old answer is
// a 404.
func TestBaseConfigStep_KeepsFileWhenReadsLag(t *testing.T) {
	l, w := newLaggingWorld(1)
	require.NoError(t, givenFullsendFile(w, "config.base.yaml", "runtime: claude"))
	require.NoError(t, givenKillSwitchActiveViaConfigBase(w))
	assert.Contains(t, string(l.latest(testBaseConfigPath)), "runtime: claude")
	assert.Contains(t, string(l.latest(testBaseConfigPath)), "kill_switch: true")
}

func TestReadRepoFile_Errors(t *testing.T) {
	_, w := newLaggingWorld(0)
	_, err := readRepoFile(context.Background(), w, testBaseConfigPath)
	assert.True(t, forge.IsNotFound(err), "a file the scenario never committed stays missing")

	// A commit that failed is not remembered.
	boom := errors.New("boom")
	w.SCM = &fakeURLSCM{commitFileErr: boom}
	require.ErrorIs(t, commitRepoFile(context.Background(), w, testBaseConfigPath, "msg", []byte("x")), boom)
	assert.Empty(t, w.CommittedFiles)
}

// A config commit that bypasses commitRepoFile leaves the remembered version
// behind, so the next step would undo it.
func TestConfigFiles_OnlyThroughRepoFileHelpers(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	require.NoError(t, err)
	direct := regexp.MustCompile(`\.(GetFileContent|CommitFile)\([^{]*(cfgPath|[cC]onfigPath|config\.(base\.)?yaml|(Overlay|Base)ConfigFile)`)
	for _, src := range sources {
		// ValidateSlotClean, in cleanup.go, checks the slot when it is leased.
		if strings.HasSuffix(src, "_test.go") || src == "cleanup.go" {
			continue
		}
		data, err := os.ReadFile(src)
		require.NoError(t, err)
		assert.Empty(t, direct.FindAllString(string(data), -1), "%s: use readRepoFile and commitRepoFile", src)
	}
}
