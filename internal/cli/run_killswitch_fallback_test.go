package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/repos"
)

// The action defaults to the workspace root. Its local .fullsend alias
// may not be in Git, even though the selected config is tracked.
func TestRunAgent_DefaultBranchKillSwitchWorkflowAlias(t *testing.T) {
	for _, active := range []bool{false, true} {
		state := "off"
		if active {
			state = "on"
		}
		t.Run(state, func(t *testing.T) {
			alias := setupDefaultBranchRun(t)
			root := filepath.Dir(alias)
			require.NoError(t, os.Rename(alias, filepath.Join(root, "cfg")))
			require.NoError(t, os.Symlink("cfg", alias))

			files := map[string]string{"cfg/config.yaml": "kill_switch: false\n"}
			if active {
				files["cfg/config.yaml"] = "kill_switch: true\n"
			}
			client := &recordingContentsClient{FakeClient: newDefaultBranchFake(files)}
			// Stop just past the check, before harness discovery can use the network.
			t.Setenv("FULLSEND_GITHUB_RUNNER_SECRETS", "{")
			var out bytes.Buffer
			err := runDefaultBranchAgent(t, root, resolveFlags{checkKillSwitch: fakeKillSwitchCheck(client)}, statusOpts{}, &out)
			require.NotErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
			assert.Contains(t, client.paths, "cfg/config.yaml")
			assert.NotContains(t, client.paths, "cfg/.fullsend/config.yaml")
			if active {
				require.ErrorContains(t, err, "kill switch active")
				assert.NotContains(t, out.String(), "Invalid runner secrets bundle")
			} else {
				assert.Contains(t, out.String(), "Invalid runner secrets bundle")
			}
		})
	}
}

func TestCheckDefaultBranchKillSwitch_WorkflowFallback(t *testing.T) {
	const on, off = "kill_switch: true\n", "kill_switch: false\n"
	for _, tt := range []struct {
		name       string
		localBase  bool
		files      map[string]string
		links      map[string]string
		active     bool
		unreadable bool
	}{
		{name: "base-only fallback", localBase: true, files: map[string]string{"cfg/config.base.yaml": on}, active: true},
		{name: "overlay beats requested base", files: map[string]string{"config.base.yaml": off, "cfg/config.yaml": on}, active: true},
		{name: "requested base wins over fallback base", files: map[string]string{"config.base.yaml": off, "cfg/config.base.yaml": "invalid: ["}},
		{name: "requested overlay wins", files: map[string]string{"config.yaml": off, "cfg/config.yaml": on}},
		{name: "remote link retargeted", files: map[string]string{"new/config.yaml": on, "cfg/config.yaml": off}, links: map[string]string{".fullsend": "new"}, active: true},
		{name: "old target still active", files: map[string]string{"new/config.yaml": off, "cfg/config.yaml": on}, links: map[string]string{".fullsend": "new"}, active: true},
		{name: "alias target is itself a remote link", files: map[string]string{"new/config.yaml": on}, links: map[string]string{"cfg": "new"}, active: true},
		{name: "no config at either path", unreadable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := newWorkspace(t)
			require.NoError(t, os.Mkdir(filepath.Join(root, "cfg"), 0o755))
			require.NoError(t, os.Symlink("cfg", filepath.Join(root, ".fullsend")))
			name := "config.yaml"
			if tt.localBase {
				name = "config.base.yaml"
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "cfg", name), []byte(off), 0o600))
			local, err := loadRunConfig(filepath.Join(root, "config.yaml"))
			require.NoError(t, err)
			require.NotNil(t, local.perRepo)
			client := &symlinkContentsClient{FakeClient: newDefaultBranchFake(tt.files), links: tt.links}
			active, err := fakeKillSwitchCheck(client)(context.Background(), repos.ForgeGitHub, root, "ghs_job", killSwitchActionsEnv(root), killSwitchReadOptions{hasLocalConfig: true, localSource: local.source})
			if tt.unreadable {
				require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.active, active)
		})
	}
}

func TestCheckDefaultBranchKillSwitch_RejectsForeignFallback(t *testing.T) {
	root := newWorkspace(t)
	nested := filepath.Join(root, "nested")
	newCheckoutDir(t, nested, "https://github.com/acme/repo.git")
	for _, target := range []string{newWorkspace(t), nested} {
		t.Run(filepath.Base(target), func(t *testing.T) {
			link := filepath.Join(root, ".fullsend")
			require.NoError(t, os.Symlink(target, link))
			t.Cleanup(func() { require.NoError(t, os.Remove(link)) })
			check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(nil))
			_, err := check(context.Background(), repos.ForgeGitHub, root, "ghs_job", killSwitchActionsEnv(root), killSwitchReadOptions{hasLocalConfig: true, localSource: filepath.Join(link, "config.yaml")})
			require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
			assert.ErrorContains(t, err, "verified checkout")
			assert.Empty(t, *tokens)
		})
	}
}
