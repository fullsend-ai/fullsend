package scaffold

import (
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// RenderOptions controls install-time substitution for shim and thin-caller templates.
type RenderOptions struct {
	Vendored bool
	// UpstreamRepo is the owner/repo slug that hosts the reusable workflows
	// non-vendored callers reference; empty = config.DefaultUpstreamRepo.
	UpstreamRepo string
	UpstreamRef  string // commit SHA to pin workflow refs to; empty = use DefaultUpstreamRef
	UpstreamTag  string // version tag for traceability comment (e.g. "v0.19.0")
	RunnerImage  string // GitHub Actions runner image; empty = use DefaultGHRunner
}

// RenderOptionsForInstall builds render options from the --vendor flag.
func RenderOptionsForInstall(vendored bool, upstreamRef, upstreamTag string) RenderOptions {
	return RenderOptions{Vendored: vendored, UpstreamRef: upstreamRef, UpstreamTag: upstreamTag}
}

// thinStageWorkflows lists thin caller paths and their stage markers. Keep in sync
// with the # fullsend-stage comments embedded in each workflow template.
var thinStageWorkflows = []struct {
	stage string
	path  string
}{
	{"prioritize", ".github/workflows/prioritize.yml"},
}

// RenderTemplate applies vendoring-aware substitutions to scaffold templates.
// Substitutions are fixed string replacements (not text/template), so only
// compile-time constants are injected into workflow YAML.
func RenderTemplate(path string, content []byte, opts RenderOptions) ([]byte, error) {
	out := string(content)

	switch {
	case isThinStageCaller(path):
		stage, err := thinStageName(out)
		if err != nil {
			return nil, err
		}
		out = strings.ReplaceAll(out, "__REUSABLE_WORKFLOW__", reusableWorkflowUses(stage, opts))
		// Thin callers fetched from older upstream releases may still carry the
		// removed organization-mode input. Normalize it for repository installs.
		out = strings.ReplaceAll(out, "install_mode: per-org", "install_mode: per-repo")
	case path == "templates/shim-per-repo.yaml":
		out = strings.ReplaceAll(out, "__REUSABLE_DISPATCH__", reusableDispatchUses(opts))
	}

	out = strings.ReplaceAll(out, "__FULLSEND_AI_REF__", resolvedRefWithComment(opts))
	out = strings.ReplaceAll(out, "__GH_RUNNER__", resolvedRunner(opts))

	return []byte(out), nil
}

func isThinStageCaller(path string) bool {
	for _, w := range thinStageWorkflows {
		if path == w.path {
			return true
		}
	}
	return false
}

func thinStageName(content string) (string, error) {
	for _, w := range thinStageWorkflows {
		if strings.Contains(content, "# fullsend-stage: "+w.stage) {
			return w.stage, nil
		}
	}
	return "", fmt.Errorf("could not determine thin caller stage")
}

func resolvedRunner(opts RenderOptions) string {
	if opts.RunnerImage != "" {
		return opts.RunnerImage
	}
	return config.DefaultGHRunner
}

func resolvedRef(opts RenderOptions) string {
	if opts.UpstreamRef != "" {
		return opts.UpstreamRef
	}
	return config.DefaultUpstreamRef
}

func resolvedUpstreamRepo(opts RenderOptions) string {
	if opts.UpstreamRepo != "" {
		return opts.UpstreamRepo
	}
	return config.DefaultUpstreamRepo
}

func resolvedRefWithComment(opts RenderOptions) string {
	ref := resolvedRef(opts)
	if opts.UpstreamTag != "" && opts.UpstreamTag != ref {
		return ref + "  # " + opts.UpstreamTag
	}
	return ref
}

func reusableWorkflowUses(stage string, opts RenderOptions) string {
	if opts.Vendored {
		return "./.github/workflows/reusable-" + stage + ".yml"
	}
	ref := resolvedRef(opts)
	uses := resolvedUpstreamRepo(opts) + "/.github/workflows/reusable-" + stage + ".yml@" + ref
	if opts.UpstreamTag != "" && opts.UpstreamTag != ref {
		uses += "  # " + opts.UpstreamTag
	}
	return uses
}

func reusableDispatchUses(opts RenderOptions) string {
	if opts.Vendored {
		return "./.github/workflows/reusable-dispatch.yml"
	}
	ref := resolvedRef(opts)
	uses := resolvedUpstreamRepo(opts) + "/.github/workflows/reusable-dispatch.yml@" + ref
	if opts.UpstreamTag != "" && opts.UpstreamTag != ref {
		uses += "  # " + opts.UpstreamTag
	}
	return uses
}
