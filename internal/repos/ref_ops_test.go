package repos

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

func TestReplaceShimRef(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		newRef   string
		newTag   string
		wantRef  string
		wantDiff bool
	}{
		{
			name:     "simple ref replacement",
			input:    "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0\n",
			newRef:   "v2.3.0",
			wantRef:  "@v2.3.0",
			wantDiff: true,
		},
		{
			name:     "ref with tag comment",
			input:    "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v2.1.0\n",
			newRef:   "v2.3.0",
			wantRef:  "@v2.3.0",
			wantDiff: true,
		},
		{
			name:     "new ref with tag",
			input:    "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0\n",
			newRef:   "def456",
			newTag:   "v2.3.0",
			wantRef:  "@def456  # v2.3.0",
			wantDiff: true,
		},
		{
			name:     "same ref no change",
			input:    "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.3.0\n",
			newRef:   "v2.3.0",
			wantRef:  "@v2.3.0",
			wantDiff: false,
		},
		{
			name:     "no matching uses line",
			input:    "    uses: actions/checkout@v4\n",
			newRef:   "v2.3.0",
			wantDiff: false,
		},
		{
			name: "multiple uses lines",
			input: `    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0
    uses: fullsend-ai/fullsend/.github/actions/mint-token@v2.1.0
`,
			newRef:   "v2.3.0",
			wantRef:  "@v2.3.0",
			wantDiff: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, changed := replaceShimRef([]byte(tt.input), tt.newRef, tt.newTag, GitHubForgeConfig(), ForgeGitHub)
			if changed != tt.wantDiff {
				t.Errorf("changed = %v, want %v", changed, tt.wantDiff)
			}
			if tt.wantRef != "" && changed {
				content := string(result)
				if !strings.Contains(content, tt.wantRef) {
					t.Errorf("result should contain %q, got:\n%s", tt.wantRef, content)
				}
			}
		})
	}
}

func TestCompareSemver(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"v2.1.0", "v2.3.0", -1},
		{"v2.3.0", "v2.1.0", 1},
		{"v2.3.0", "v2.3.0", 0},
		{"v1.0.0", "v2.0.0", -1},
		{"v2.0.0", "v1.0.0", 1},
		{"v2.3.1", "v2.3.0", 1},
		{"v2.3.0", "v2.3.1", -1},
		{"v10.0.0", "v2.0.0", 1},
		{"v0.1.0", "v0.2.0", -1},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s_vs_%s", tt.a, tt.b), func(t *testing.T) {
			got := compareSemver(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("compareSemver(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestIsSemver(t *testing.T) {
	tests := []struct {
		ref  string
		want bool
	}{
		{"v2.3.0", true},
		{"v0.1.0", true},
		{"v10.20.30", true},
		{"v2.3.0-rc1", true},
		{"v2.3.0-rc.1+build.2", true},
		{"v2.3.0+build", true},
		{"v1.0.0;payload", false},
		{"v1.0.0-rc;payload", false},
		{"v1.0.0+build/other", false},
		{"v1.0.0-rc..1", false},
		{"latest", false},
		{"main", false},
		{"abc123", false},
		{"v0", false},
		{"v1", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			got := isSemver(tt.ref)
			if got != tt.want {
				t.Errorf("isSemver(%q) = %v, want %v", tt.ref, got, tt.want)
			}
		})
	}
}

func TestReplaceShimRef_TagMatchesRef(t *testing.T) {
	input := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0\n"
	result, changed := replaceShimRef([]byte(input), "v2.3.0", "v2.3.0", GitHubForgeConfig(), ForgeGitHub)
	if !changed {
		t.Error("expected change")
	}
	content := string(result)
	if strings.Contains(content, "# v2.3.0") {
		t.Error("should not add comment when tag == ref")
	}
}

func TestReplaceShimRef_EmptyTag(t *testing.T) {
	input := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0\n"
	result, changed := replaceShimRef([]byte(input), "v2.3.0", "", GitHubForgeConfig(), ForgeGitHub)
	if !changed {
		t.Error("expected change")
	}
	content := string(result)
	if strings.Contains(content, "#") {
		t.Error("should not add comment when tag is empty")
	}
}

func TestReplaceShimRef_MultiWordComment(t *testing.T) {
	input := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0 # version 2.1.0\n"
	result, changed := replaceShimRef([]byte(input), "v2.3.0", "", GitHubForgeConfig(), ForgeGitHub)
	if !changed {
		t.Fatal("expected content to change")
	}
	want := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.3.0\n"
	if string(result) != want {
		t.Errorf("got %q, want %q", string(result), want)
	}
}

func TestCompareSemver_BuildMetadataIgnored(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"v1.0.0-rc1+build123", "v1.0.0-rc1+build456", 0},
		{"v1.0.0+build1", "v1.0.0+build2", 0},
		{"v1.0.0-rc1+build", "v1.0.0-rc2", -1},
	}
	for _, tt := range tests {
		got := compareSemver(tt.a, tt.b)
		if got != tt.want {
			t.Errorf("compareSemver(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestCompareSemver_NonSemver(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want int
	}{
		{"a non-semver", "abc123", "v2.3.0", 0},
		{"b non-semver", "v2.3.0", "abc123", 0},
		{"both non-semver", "abc", "def", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := compareSemver(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("compareSemver(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestCompareSemver_PrereleaseHandling(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"v2.3.0", "v2.3.0-rc1", 1},
		{"v2.3.0-rc1", "v2.3.0", -1},
		{"v2.3.0-rc1", "v2.3.0-rc2", -1},
		{"v2.3.0-rc2", "v2.3.0-rc1", 1},
		{"v2.3.0-alpha", "v2.3.0-beta", -1},
		{"v2.3.0-rc1", "v2.3.0-rc1", 0},
		{"v1.0.0", "v2.0.0-rc1", -1},
		{"v2.0.0-rc1", "v1.0.0", 1},
		// semver 2.0.0 §11: numeric identifiers compared as integers
		{"v1.0.0-2", "v1.0.0-10", -1},
		{"v1.0.0-10", "v1.0.0-2", 1},
		// numeric < string
		{"v1.0.0-1", "v1.0.0-alpha", -1},
		{"v1.0.0-alpha", "v1.0.0-1", 1},
		// dot-separated: more fields is greater when prefix matches
		{"v1.0.0-alpha", "v1.0.0-alpha.1", -1},
		{"v1.0.0-alpha.1", "v1.0.0-alpha", 1},
		// dot-separated numeric comparison
		{"v1.0.0-1.2", "v1.0.0-1.10", -1},
		{"v1.0.0-1.10", "v1.0.0-1.2", 1},
		// mixed dot-separated: alpha.1 < alpha.beta (1 is numeric < string)
		{"v1.0.0-alpha.1", "v1.0.0-alpha.beta", -1},
	}
	for _, tt := range tests {
		got := compareSemver(tt.a, tt.b)
		if got != tt.want {
			t.Errorf("compareSemver(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestIsValidRef(t *testing.T) {
	tests := []struct {
		ref  string
		want bool
	}{
		{"v1.0.0", true},
		{"v2.3.0-rc1", true},
		{"main", true},
		{"abc123def", true},
		{"v1.0.0_beta", true},
		{"", false},
		{"v1.0.0$bad", false},
		{"ref with spaces", false},
		{"ref@sha", false},
		{"ref#comment", false},
		{"ref\nnewline", false},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			if got := IsValidRef(tt.ref); got != tt.want {
				t.Errorf("IsValidRef(%q) = %v, want %v", tt.ref, got, tt.want)
			}
		})
	}
}

func TestIsSHARef(t *testing.T) {
	tests := []struct {
		ref  string
		want bool
	}{
		{"abc123def456789012345678901234567890abcd", true}, // full 40-char SHA
		{"abc123d", true},  // 7-char short SHA
		{"deadbeef", true}, // 8-char hex
		{"0123456789abcdef0123456789abcdef01234567", true}, // all hex chars
		{"v2.3.0", false},       // semver tag
		{"v0", false},           // partial version
		{"main", false},         // branch name (non-hex 'm')
		{"latest", false},       // non-hex chars
		{"", false},             // empty
		{"abcde", false},        // too short (5 chars)
		{"abcdef", false},       // too short (6 chars)
		{"ABCDEF1234567", true}, // uppercase hex (case-insensitive match)
		{"abc12g", false},       // non-hex char 'g'
		{"v1.0.0-rc1", false},   // prerelease tag
	}

	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			got := isSHARef(tt.ref)
			if got != tt.want {
				t.Errorf("isSHARef(%q) = %v, want %v", tt.ref, got, tt.want)
			}
		})
	}
}

func TestSkipReasonForNoChange(t *testing.T) {
	tests := []struct {
		name       string
		currentRef string
		targetRef  string
		want       string
	}{
		{
			name:       "same tag",
			currentRef: "v2.3.0",
			targetRef:  "v2.3.0",
			want:       "already at v2.3.0",
		},
		{
			name:       "sha pinned current ref",
			currentRef: "abc123def456789012345678901234567890abcd",
			targetRef:  "v2.3.0",
			want:       "already at v2.3.0",
		},
		{
			name:       "different tags no match",
			currentRef: "v2.1.0",
			targetRef:  "v2.3.0",
			want:       "no uses: lines matched for replacement",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := skipReasonForNoChange(tt.currentRef, tt.targetRef)
			if got != tt.want {
				t.Errorf("skipReasonForNoChange(%q, %q) = %q, want %q",
					tt.currentRef, tt.targetRef, got, tt.want)
			}
		})
	}
}

func TestReplaceShimRef_StandaloneCommentPreserved(t *testing.T) {
	input := `    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0
    # This is a standalone comment on the next line
    with:
`
	result, changed := replaceShimRef([]byte(input), "v2.3.0", "", GitHubForgeConfig(), ForgeGitHub)
	if !changed {
		t.Fatal("expected content to change")
	}
	content := string(result)
	if !strings.Contains(content, "# This is a standalone comment") {
		t.Errorf("standalone comment on the next line was deleted; got:\n%s", content)
	}
	if !strings.Contains(content, "@v2.3.0") {
		t.Errorf("ref should be updated to v2.3.0; got:\n%s", content)
	}
}

func TestReplaceShimRef_DollarSignInRef(t *testing.T) {
	content := []byte("    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v1.0.0\n")
	result, changed := replaceShimRef(content, "v2.0.0$test", "", GitHubForgeConfig(), ForgeGitHub)
	if !changed {
		t.Fatal("expected content to change")
	}
	want := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.0.0$test\n"
	if string(result) != want {
		t.Errorf("got %q, want %q", string(result), want)
	}
}

func TestCollectGitLabUpgradeTemplates_IncludesPipelineWrapper(t *testing.T) {
	files, err := collectGitLabUpgradeTemplates(nil, nil, nil, "v0.1.0", "")
	if err != nil {
		t.Fatalf("collectGitLabUpgradeTemplates: %v", err)
	}
	var hasPipeline, hasDispatch, hasAgent, hasPoll bool
	for _, f := range files {
		switch f.Path {
		case fullsendPipelineInclude:
			hasPipeline = true
		case fullsendDispatchInclude:
			hasDispatch = true
		case ".gitlab/ci/fullsend-agent.yml":
			hasAgent = true
		case ".gitlab/ci/fullsend-poll.yml":
			hasPoll = true
		}
	}
	if !hasPipeline {
		t.Error("expected fullsend-pipeline.yml in upgrade templates (#7322)")
	}
	if hasDispatch {
		t.Error("upgrade templates must not include obsolete fullsend-dispatch.yml (#7707)")
	}
	if !hasAgent || !hasPoll {
		t.Error("expected agent and poll templates in upgrade set")
	}
	for _, f := range files {
		if f.Path != fullsendPipelineInclude {
			continue
		}
		body := string(f.Content)
		if !strings.Contains(body, "# fullsend-ref: v0.1.0") {
			t.Error("upgrade pipeline wrapper must carry the target version marker")
		}
	}
}

// Upgrading fullsend_ref re-renders the runner image tag in the same set of
// upgrade templates, so a ref upgrade moves the image with the CLI (#8865).
// Control jobs move the slim control image the same way (#9527).
func TestCollectGitLabUpgradeTemplates_RendersRunnerImageForTarget(t *testing.T) {
	for _, tc := range []struct{ ref, tag, controlRepo string }{
		{"v0.60.0", "0.60.0", scaffold.ControlImageRepository},
		// A target that predates the control image has none to run, so its
		// control jobs keep the runner image.
		{"v0.51.0", "0.51.0", scaffold.RunnerImageRepository},
	} {
		files, err := collectGitLabUpgradeTemplates(nil, nil, nil, "deadbeef1234567890abcdef1234567890abcdef", tc.ref)
		if err != nil {
			t.Fatalf("collectGitLabUpgradeTemplates: %v", err)
		}
		seen := 0
		for _, f := range files {
			var want string
			switch f.Path {
			case fullsendAgentTemplatePath:
				want = "name: " + scaffold.RunnerImageRepository + ":" + tc.tag + "\n"
			case fullsendPollTemplatePath, fullsendDispatcherTemplatePath:
				want = "name: " + tc.controlRepo + ":" + tc.tag + "\n"
			default:
				continue
			}
			seen++
			if !strings.Contains(string(f.Content), want) {
				t.Errorf("%s (%s): want image %q", f.Path, tc.ref, want)
			}
		}
		if seen != 3 {
			t.Errorf("expected agent, poll, and dispatcher templates, saw %d", seen)
		}
	}
}

func TestReadWorkflowContent_GitLabPrefersPipelineMarker(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("---\n# fullsend-ref: v2.6.0\n")
	fc.FileContents["acme/api/"+fullsendDispatchInclude] = []byte("---\n# fullsend-ref: v2.4.0\n")

	content, path, err := readWorkflowContent(context.Background(), fc, "acme", "api", GitLabForgeConfig())
	if err != nil {
		t.Fatalf("readWorkflowContent() error = %v", err)
	}
	if path != fullsendPipelineInclude {
		t.Errorf("path = %q, want %q", path, fullsendPipelineInclude)
	}
	if extractWorkflowRef(content, GitLabForgeConfig()) != "v2.6.0" {
		t.Errorf("ref = %q, want v2.6.0", extractWorkflowRef(content, GitLabForgeConfig()))
	}
}

func TestReadWorkflowMarker_GitLabIgnoresLeftoverDispatch(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("---\n# Fullsend CI pipeline\n")
	fc.FileContents["acme/api/"+fullsendDispatchInclude] = []byte("---\n# fullsend-ref: v2.4.0\n")

	content, path, carrier, err := readWorkflowMarker(context.Background(), fc, "acme", "api", GitLabForgeConfig())
	if err != nil {
		t.Fatalf("readWorkflowMarker() error = %v", err)
	}
	if !carrier {
		t.Fatal("carrierPresent = false, want true because the pipeline wrapper exists")
	}
	if path != fullsendPipelineInclude {
		t.Errorf("path = %q, want %q", path, fullsendPipelineInclude)
	}
	if ref := extractWorkflowRef(content, GitLabForgeConfig()); ref != "" {
		t.Errorf("ref = %q, want empty: the retired dispatch file is not read", ref)
	}
}

func TestValidateConcurrency(t *testing.T) {
	if err := validateConcurrency(1); err != nil {
		t.Errorf("expected 1 to be valid: %v", err)
	}
	if err := validateConcurrency(32); err != nil {
		t.Errorf("expected 32 to be valid: %v", err)
	}
	if err := validateConcurrency(0); err == nil {
		t.Error("expected 0 to be invalid")
	}
	if err := validateConcurrency(33); err == nil {
		t.Error("expected 33 to be invalid")
	}
}

func TestFormatRefAnnotation(t *testing.T) {
	tests := []struct {
		name, ref, tag, forge, want string
	}{
		{"github sha with tag", "def456", "v2.3.0", ForgeGitHub, "def456  # v2.3.0"},
		{"github no tag", "def456", "", ForgeGitHub, "def456"},
		{"github tag equals ref", "v2.3.0", "v2.3.0", ForgeGitHub, "v2.3.0"},
		{"gitlab sha with tag", "def456", "v2.3.0", ForgeGitLab, "def456 (v2.3.0)"},
		{"gitlab no tag", "def456", "", ForgeGitLab, "def456"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatRefAnnotation(tt.ref, tt.tag, tt.forge); got != tt.want {
				t.Errorf("formatRefAnnotation(%q, %q, %q) = %q, want %q", tt.ref, tt.tag, tt.forge, got, tt.want)
			}
		})
	}
}

// Upgrading a repo installed with the old single-space comment must rewrite
// it to the yamllint-compliant two-space form (#7902).
func TestReplaceShimRef_FixesSingleSpaceComment(t *testing.T) {
	input := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v2.1.0\n"
	want := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@def456  # v2.3.0\n"
	got, changed := replaceShimRef([]byte(input), "def456", "v2.3.0", GitHubForgeConfig(), ForgeGitHub)
	if !changed || string(got) != want {
		t.Errorf("replaceShimRef() = %q (changed=%v), want %q", got, changed, want)
	}
}

func TestReplaceShimRef_SpacingOnlyIsNotAChange(t *testing.T) {
	input := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v2.1.0\n"
	if _, changed := replaceShimRef([]byte(input), "abc123", "v2.1.0", GitHubForgeConfig(), ForgeGitHub); changed {
		t.Error("replaceShimRef() reported a change for a spacing-only difference")
	}
}
