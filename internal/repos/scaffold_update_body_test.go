package repos

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const (
	testShimOld = "name: fullsend\n" +
		"on:\n  pull_request_target:\n    types: [opened]\n  issue_comment:\n" +
		"permissions:\n  contents: read\n" +
		"jobs:\n  dispatch:\n" +
		"    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@0123456789abcdef0123456789abcdef01234567  # v0.25.0\n"
	testShimNew = "name: fullsend\n" +
		"on:\n  pull_request:\n    types: [opened]\n  issue_comment:\n" +
		"permissions:\n  contents: read\n" +
		"jobs:\n  dispatch:\n    permissions:\n      id-token: write\n" +
		"    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@89abcdef0123456789abcdef0123456789abcdef  # v0.26.0\n"
	testCallerOld = "name: triage\non: workflow_call\n" +
		"jobs:\n  run:\n    uses: fullsend-ai/fullsend/.github/workflows/reusable-triage.yml@0123456789abcdef0123456789abcdef01234567  # v0.25.0\n"
	testCallerNew = "name: triage\non: workflow_call\n" +
		"jobs:\n  run:\n    uses: fullsend-ai/fullsend/.github/workflows/reusable-triage.yml@89abcdef0123456789abcdef0123456789abcdef  # v0.26.0\n"
)

func treeFile(path, content string) forge.TreeFile {
	return forge.TreeFile{Path: path, Content: []byte(content)}
}

func TestBuildUpdateBody(t *testing.T) {
	tests := []struct {
		name        string
		installed   map[string]string
		oldVersion  string
		newVersion  string
		changes     ScaffoldChanges
		contains    []string
		notContains []string
	}{
		{
			name: "version change, workflow triggers and permissions, pin-only file counted",
			installed: map[string]string{
				".github/workflows/fullsend.yaml": testShimOld,
				".github/workflows/triage.yml":    testCallerOld,
			},
			oldVersion: "v0.25.0",
			newVersion: "v0.26.0",
			changes: ScaffoldChanges{Files: []forge.TreeFile{
				treeFile(".github/workflows/triage.yml", testCallerNew),
				treeFile(".github/workflows/fullsend.yaml", testShimNew),
			}},
			contains: []string{
				"## Version\n\nfullsend v0.25.0 → v0.26.0 ([release notes](https://github.com/fullsend-ai/fullsend/releases/tag/v0.26.0)).",
				"- `.github/workflows/fullsend.yaml`: changed; triggers: added `pull_request`, removed `pull_request_target`; " +
					"permissions: added `id-token: write (job dispatch)`\n",
				"1 file only moves the fullsend pin.",
				"run release v0.26.0.",
			},
			notContains: []string{"triage.yml", "## Configuration", "## Already applied"},
		},
		{
			name:       "unchanged version has no version line",
			installed:  map[string]string{".github/workflows/fullsend.yaml": testShimOld},
			oldVersion: "v0.25.0",
			newVersion: "v0.25.0",
			changes: ScaffoldChanges{Files: []forge.TreeFile{
				treeFile(".github/workflows/fullsend.yaml", testShimOld+"# extra\n"),
			}},
			contains: []string{
				"- `.github/workflows/fullsend.yaml`: changed\n",
				"keep running release v0.25.0",
			},
			notContains: []string{"## Version", "release notes", "triggers:", "permissions:"},
		},
		{
			name:      "trigger configuration change",
			installed: map[string]string{".github/workflows/fullsend.yaml": testShimOld},
			changes: ScaffoldChanges{Files: []forge.TreeFile{
				treeFile(".github/workflows/fullsend.yaml",
					strings.Replace(testShimOld, "types: [opened]", "types: [opened, synchronize]", 1)),
			}},
			contains: []string{"triggers: changed `pull_request_target`"},
		},
		{
			name: "config keys, added and removed files",
			installed: map[string]string{
				".fullsend/config.yaml": "version: 1\nruntime: claude\nagents:\n  - name: triage\n    enabled: true\n" +
					"roles: [triage]\n",
				".github/workflows/old.yml": "name: old\n",
			},
			oldVersion: "v0.25.0",
			newVersion: "v0.25.0",
			changes: ScaffoldChanges{Files: []forge.TreeFile{
				treeFile(".fullsend/config.yaml", "version: 1\nruntime: pi\nagents:\n  - name: triage\n    enabled: true\n"+
					"  - name: review\n    enabled: true\nmodel: x\n"),
				treeFile(".github/workflows/new.yml", "name: new\non: push\n"),
				{Path: ".github/workflows/old.yml", Delete: true},
			}},
			contains: []string{
				"- `.fullsend/config.yaml`: changed\n",
				"- `.github/workflows/new.yml`: added; triggers: added `push`\n",
				"- `.github/workflows/old.yml`: removed\n",
				"Keys that change in `.fullsend/config.yaml`:\n\n" +
					"- `agents[review]` (added)\n- `model` (added)\n- `roles` (removed)\n- `runtime` (changed)\n",
			},
			notContains: []string{"claude", "`pi`", "agents[triage]", "`version`"},
		},
		{
			name:      "new config lists its top-level keys",
			installed: map[string]string{},
			changes: ScaffoldChanges{Files: []forge.TreeFile{
				treeFile(".fullsend/config.yaml", "version: 1\nruntime: pi\n"),
			}},
			contains: []string{"- `runtime` (added)\n- `version` (added)"},
		},
		{
			name:      "unparseable config",
			installed: map[string]string{".fullsend/config.yaml": "version: 1\n"},
			changes: ScaffoldChanges{Files: []forge.TreeFile{
				treeFile(".fullsend/config.yaml", "version: [\n"),
			}},
			contains: []string{"`.fullsend/config.yaml` changes, but its keys could not be compared."},
		},
		{
			name: "variables and secrets by name only",
			changes: ScaffoldChanges{Actions: []ComponentAction{
				{Component: "var:FULLSEND_MINT_URL", Action: "update", Detail: "set FULLSEND_MINT_URL = https://mint.example.com"},
				{Component: "var:FULLSEND_GCP_REGION", Action: "add", Detail: "set FULLSEND_GCP_REGION = us-east5"},
				{Component: "var:FULLSEND_APP_SET", Action: "none"},
				{Component: "secret:FULLSEND_DISPATCH_SECRET", Action: "add", Detail: "added FULLSEND_DISPATCH_SECRET"},
				{Component: "secret:FULLSEND_DISPATCH_SECRET", Action: "add"},
				{Component: "secret:FULLSEND_OLD", Action: "error"},
				{Component: "ref", Action: "upgrade"},
			}},
			contains: []string{
				"## Already applied",
				"- Variables: `FULLSEND_GCP_REGION`, `FULLSEND_MINT_URL`\n",
				"- Secrets: `FULLSEND_DISPATCH_SECRET`\n",
			},
			notContains: []string{"mint.example.com", "us-east5", "FULLSEND_APP_SET", "FULLSEND_OLD", "## Files"},
		},
		{
			name:       "unchanged files and vendored assets",
			installed:  map[string]string{".github/workflows/fullsend.yaml": testShimOld},
			newVersion: "v0.26.0",
			changes: ScaffoldChanges{
				Files:         []forge.TreeFile{treeFile(".github/workflows/fullsend.yaml", testShimOld)},
				VendoredFiles: 3,
			},
			contains:    []string{"3 vendored fullsend files are delivered with this PR and not listed."},
			notContains: []string{"fullsend.yaml", "## Version"},
		},
		{
			name:     "no actions gives a minimal body",
			contains: []string{"This PR updates the fullsend installation in this repository.\n\n## What the merge does\n\n"},
			notContains: []string{
				"## Version", "## Files", "## Configuration", "## Already applied",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.FileContents = map[string][]byte{}
			for path, content := range tt.installed {
				fc.FileContents["acme/widget/"+path] = []byte(content)
			}
			body := buildUpdateBody(context.Background(), fc, "acme", "widget", tt.oldVersion, tt.newVersion, tt.changes)
			for _, want := range tt.contains {
				assert.Contains(t, body, want)
			}
			for _, unwanted := range tt.notContains {
				assert.NotContains(t, body, unwanted)
			}
			assert.False(t, strings.HasSuffix(body, "\n"), "body must not end with a newline")
			assert.NotContains(t, body, "\n\n\n")

			// The body is deterministic.
			again := buildUpdateBody(context.Background(), fc, "acme", "widget", tt.oldVersion, tt.newVersion, tt.changes)
			assert.Equal(t, body, again)
		})
	}
}

func TestBuildUpdateBody_AddedAndRemovedWorkflowDetails(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/old.yml": []byte("name: old\non:\n  schedule:\n    - cron: '0 0 * * *'\n" +
			"permissions:\n  contents: write\njobs:\n  j:\n    permissions:\n      id-token: write\n"),
	}
	body := buildUpdateBody(context.Background(), fc, "acme", "widget", "", "", ScaffoldChanges{
		Files: []forge.TreeFile{
			treeFile(".github/workflows/new.yml", "name: new\non: [push, issue_comment]\npermissions:\n  contents: read\n"),
			{Path: ".github/workflows/old.yml", Delete: true},
		},
	})
	assert.Contains(t, body, "- `.github/workflows/new.yml`: added; triggers: added `issue_comment`, `push`; "+
		"permissions: added `contents: read`\n")
	assert.Contains(t, body, "- `.github/workflows/old.yml`: removed; triggers: removed `schedule`; "+
		"permissions: removed `contents: write`, `id-token: write (job j)`\n")
}

func TestOnlyPinMoves(t *testing.T) {
	const sha1 = "0123456789abcdef0123456789abcdef01234567"
	const sha2 = "89abcdef0123456789abcdef0123456789abcdef"
	shim := func(sha, ver string) string {
		return "uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@" + sha + "  # " + ver + "\n"
	}
	wf := ".github/workflows/fullsend.yaml"

	assert.True(t, onlyPinMoves(wf, []byte(shim(sha1, "v0.25.0")), []byte(shim(sha2, "v0.26.0"))))
	assert.True(t, onlyPinMoves(wf, []byte("uses: fullsend-ai/fullsend/.github/workflows/a.yml@v0.25.0\n"),
		[]byte("uses: fullsend-ai/fullsend/.github/workflows/a.yml@v0.26.0\n")))

	// A version-valued trigger filter is not a pin.
	assert.False(t, onlyPinMoves(wf, []byte("on:\n  push:\n    tags: [v1.0.0]\n"),
		[]byte("on:\n  push:\n    tags: [v2.0.0]\n")))
	// Neither is a third-party action pin, even beside a fullsend pin move.
	assert.False(t, onlyPinMoves(wf,
		[]byte(shim(sha1, "v0.25.0")+"uses: actions/checkout@"+sha1+"\n"),
		[]byte(shim(sha2, "v0.26.0")+"uses: actions/checkout@"+sha2+"\n")))
	// GitLab ref: lines count only in the pipeline wrapper.
	gl := ".gitlab/ci/fullsend-pipeline.yml"
	assert.True(t, onlyPinMoves(gl, []byte("# fullsend-ref: "+sha1+" (v0.25.0)\n"),
		[]byte("# fullsend-ref: "+sha2+" (v0.26.0)\n")))
	assert.False(t, onlyPinMoves(wf, []byte("ref: "+sha1+"\n"), []byte("ref: "+sha2+"\n")))
}

func TestBuildUpdateBody_TriggerVersionChangeIsListed(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/release.yml": []byte("on:\n  push:\n    tags: [v1.0.0]\n"),
	}
	body := buildUpdateBody(context.Background(), fc, "acme", "widget", "", "", ScaffoldChanges{
		Files: []forge.TreeFile{treeFile(".github/workflows/release.yml", "on:\n  push:\n    tags: [v2.0.0]\n")},
	})
	assert.Contains(t, body, "- `.github/workflows/release.yml`: changed; triggers: changed `push`\n")
	assert.NotContains(t, body, "only moves the fullsend pin")
}

func TestInlineCode(t *testing.T) {
	assert.Equal(t, "`a.b`", inlineCode("a.b"))
	assert.Equal(t, "``a`b``", inlineCode("a`b"))
	assert.Equal(t, "`` `x` ``", inlineCode("`x`"))
	assert.Equal(t, "`a # h b`", inlineCode("a\n# h\rb"))
	assert.Equal(t, "`a b`", inlineCode("a\u2028b"))
}

func TestBuildUpdateBody_EscapesRepositoryContent(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.fullsend/config.yaml": []byte("version: 1\n"),
	}
	cfg := "version: 1\n\"evil`\\n# Heading\": true\n"
	body := buildUpdateBody(context.Background(), fc, "acme", "widget", "", "", ScaffoldChanges{
		Files: []forge.TreeFile{
			treeFile(".fullsend/config.yaml", cfg),
			treeFile(".github/workflows/we`ird.yml", "name: x\n"),
		},
		Actions: []ComponentAction{{Component: "var:A`B\n## Injected", Action: "add"}},
	})
	assert.Contains(t, body, "- ``evil` # Heading`` (added)\n")
	assert.Contains(t, body, "- ``.github/workflows/we`ird.yml``: added\n")
	assert.Contains(t, body, "- Variables: ``A`B ## Injected``\n")
	assert.NotContains(t, body, "\n## Injected")
	assert.NotContains(t, body, "\n# Heading")
}

func TestBuildUpdateBody_UnreadableInstalledFile(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.GetFileContentErrors = map[string]error{
		"acme/widget/.github/workflows/fullsend.yaml": errors.New("boom"),
	}
	body := buildUpdateBody(context.Background(), fc, "acme", "widget", "", "", ScaffoldChanges{
		Files: []forge.TreeFile{
			treeFile(".github/workflows/fullsend.yaml", testShimNew),
			{Path: ".fullsend/bin/fullsend", LocalPath: "/nonexistent/fullsend"},
		},
	})
	assert.Contains(t, body, "- `.fullsend/bin/fullsend`: added or changed\n")
	assert.Contains(t, body, "- `.github/workflows/fullsend.yaml`: added or changed\n")
	assert.Contains(t, body, "run the files in this PR.")
}

func TestWorkflowChanges_EmptyPermissions(t *testing.T) {
	for _, tc := range []struct {
		name, inherited, disabled, label string
	}{
		{"workflow", "on: push\n", "on: push\npermissions: {}\n", "none"},
		{"job", "jobs:\n  build: {}\n", "jobs:\n  build:\n    permissions: {}\n", "none (job build)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, "permissions: added `"+tc.label+"`", workflowChanges([]byte(tc.inherited), []byte(tc.disabled)))
			assert.Equal(t, "permissions: removed `"+tc.label+"`", workflowChanges([]byte(tc.disabled), []byte(tc.inherited)))
			assert.Empty(t, workflowChanges([]byte(tc.disabled), []byte(tc.disabled)))
		})
	}
}

func TestWorkflowChanges(t *testing.T) {
	assert.Equal(t, "", workflowChanges([]byte("on: [\n"), []byte("on: push\n")))
	assert.Equal(t, "triggers: added `pull_request`",
		workflowChanges([]byte("on: [push]\n"), []byte("on: [push, pull_request]\n")))
	assert.Equal(t, "permissions: added `write-all`, removed `read-all`",
		workflowChanges([]byte("on: push\npermissions: read-all\n"), []byte("on: push\npermissions: write-all\n")))
	assert.Equal(t, "permissions: added `contents: write`, removed `contents: read`",
		workflowChanges([]byte("on: push\npermissions:\n  contents: read\n"),
			[]byte("on: push\npermissions:\n  contents: write\n")))
}

func TestConfigKeyChanges_ListsWithoutUniqueNames(t *testing.T) {
	// Lists that are not keyed by a unique name are compared whole.
	got := configKeyChanges([]byte("roles: [a]\nagents:\n  - name: x\n  - name: x\n"),
		[]byte("roles: [a, b]\nagents:\n  - name: x\n"))
	assert.Equal(t, []string{"`agents` (changed)", "`roles` (changed)"}, got)
}

func TestBuildScaffoldPRMetadata_UpgradeWithChanges(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/fullsend.yaml": []byte(testShimOld),
	}
	installed := true
	files := []forge.TreeFile{treeFile(".github/workflows/fullsend.yaml", testShimNew)}
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.27.0",
		ScaffoldMetadataOpts{
			GuardInstalled: &installed,
			DeliveredFiles: files,
			Changes: &ScaffoldChanges{
				Files:   files,
				Actions: []ComponentAction{{Component: "secret:FULLSEND_DISPATCH_SECRET", Action: "add"}},
			},
		})

	// The new version comes from the delivered shim, not the CLI tag.
	assert.Equal(t, "chore: bump fullsend from v0.25.0 to v0.26.0", meta.PRTitle)
	assert.Contains(t, meta.PRBody, "fullsend v0.25.0 → v0.26.0")
	assert.Contains(t, meta.PRBody, "removed `pull_request_target`")
	assert.Contains(t, meta.PRBody, "- Secrets: `FULLSEND_DISPATCH_SECRET`")
	assert.NotContains(t, meta.PRBody, "v0.27.0")
}

func TestBuildScaffoldPRMetadata_FreshInstallIgnoresChanges(t *testing.T) {
	fc := forge.NewFakeClient()
	notInstalled := false
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{
			GuardInstalled: &notInstalled,
			Changes:        &ScaffoldChanges{Actions: []ComponentAction{{Component: "var:X", Action: "add"}}},
		})
	assert.Contains(t, meta.PRBody, "adds the fullsend scaffold files")
	assert.NotContains(t, meta.PRBody, "Already applied")
}

func TestScaffoldActionsFromContext(t *testing.T) {
	assert.Nil(t, ScaffoldActionsFromContext(context.Background()))
	actions := []ComponentAction{{Component: "var:X", Action: "add"}}
	assert.Equal(t, actions, ScaffoldActionsFromContext(withScaffoldActions(context.Background(), actions)))
}

// Converge passes the actions it computed before an installed repository's
// scaffold commit to the commit callback, so the update PR body can name
// the variables already written.
func TestConverge_PassesActionsToInstalledScaffoldCommit(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	fc.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://old-mint.example.com"

	var (
		mu       sync.Mutex
		captured [][]ComponentAction
	)
	commit := func(ctx context.Context, _, _ string, _ []forge.TreeFile, _ bool, installed bool) error {
		mu.Lock()
		defer mu.Unlock()
		if installed {
			captured = append(captured, ScaffoldActionsFromContext(ctx))
		}
		return nil
	}

	cfg := convergeCfgWithDefaults(newConvergeManifest(repoNames...))
	_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commit, noopProgress)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, captured, 1, "expected one installed scaffold commit")
	vars, _ := writtenVariablesAndSecrets(captured[0])
	assert.Contains(t, vars, "FULLSEND_MINT_URL")
}
