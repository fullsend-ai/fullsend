package agentnew

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
)

//go:embed all:templates
var templates embed.FS

// yamlIndent matches the indentation the fleet harnesses use. yaml.v3
// defaults to 4, which would make a generated harness look unlike every
// hand-written one next to it.
const yamlIndent = 2

// agentNamePlaceholder and dryRunPlaceholder are replaced by fixed string
// substitution, never by a template engine. The only user-supplied value that
// reaches a generated shell script is the agent name, and it has already
// passed harness.ValidAgentBasename by the time Render is called.
const (
	agentNamePlaceholder = "__AGENT_NAME__"
	dryRunPlaceholder    = "__DRY_RUN_VAR__"
)

// checkOutputPath is where the runner installs fullsend-check-output on
// every runtime. Generated agents call it by this absolute path: codex runs do
// not have /sandbox/workspace/bin on PATH, so the bare name exits 127 there
// (#9943), and pi's Bash allowlist accepts a path only when it is listed as
// written. OpenCode is the exception (checkOutputCommand).
const checkOutputPath = sandbox.SandboxWorkspace + "/bin/fullsend-check-output"

// checkOutputCommand is how the generated agent names fullsend-check-output.
// OpenCode's Bash allowlist accepts only bare program names, and its hook
// adapter appends /sandbox/workspace/bin to the tool PATH, so OpenCode agents
// use the bare name.
func checkOutputCommand(runtime string) string {
	if runtime == "opencode" {
		return "fullsend-check-output"
	}
	return checkOutputPath
}

// File is one generated file. Shared is true for scaffold assets that are
// written only when absent and are never overwritten, even with --force:
// they are shared between every agent in the directory.
type File struct {
	Path   string
	Data   []byte
	Mode   uint32
	Shared bool
}

// Render produces the full set of files for one agent. It performs no I/O
// beyond reading the embedded templates, so every branch is unit-testable
// without a filesystem.
func Render(opts Options) ([]File, error) {
	role, err := LookupRole(opts.Role)
	if err != nil {
		return nil, err
	}

	h, err := buildHarness(opts, role)
	if err != nil {
		return nil, err
	}
	harnessYAML, err := marshalHarness(h, opts.Name)
	if err != nil {
		return nil, err
	}
	if opts.Runtime == "pi" && !opts.UsesVertex() {
		block, blockErr := vertexSubagentBlock()
		if blockErr != nil {
			return nil, blockErr
		}
		harnessYAML = append(harnessYAML, block...)
	}

	agentMD, err := renderAgentDefinition(opts)
	if err != nil {
		return nil, err
	}
	schemaJSON, err := renderSchema(opts.Name)
	if err != nil {
		return nil, err
	}
	postScript, err := renderPostScript(opts.Name)
	if err != nil {
		return nil, err
	}

	files := []File{
		{Path: "harness/" + opts.Name + ".yaml", Data: harnessYAML, Mode: 0o644},
		{Path: "agents/" + opts.Name + ".md", Data: agentMD, Mode: 0o644},
		{Path: "schemas/" + opts.Name + "-result.schema.json", Data: schemaJSON, Mode: 0o644},
		{Path: "scripts/post-" + opts.Name + ".sh", Data: postScript, Mode: 0o755},
	}

	shared, err := sharedAssets(opts.ValidationLoop)
	if err != nil {
		return nil, err
	}
	return append(files, shared...), nil
}

// buildHarness assembles the Harness value that becomes the generated YAML.
// Building the real struct rather than formatting text means the generator
// cannot emit a field the validator does not know about.
func buildHarness(opts Options, role Role) (*harness.Harness, error) {
	// No GH_TOKEN (#7883): the github providers declare it, so OpenShell
	// gives gh a placeholder; the raw value stays in env.runner for the
	// post-script.
	sandboxEnv := map[string]string{
		"ISSUE_URL": "${FULLSEND_WORK_ITEM_URL}",
		// ISSUE_NUMBER / REPO_FULL_NAME are the fetch arguments the
		// generated prompt uses. A github.com URL in a `gh` command is
		// blocked by the SSRF PreToolUse hook: the sandbox cannot
		// resolve github.com, and github-ro allowlists api.github.com
		// only. gh itself talks to the API; the HTML URL is only an
		// argument it never fetches. #7563.
		"ISSUE_NUMBER":   "${ISSUE_NUMBER}",
		"REPO_FULL_NAME": "${REPO_FULL_NAME}",
		"FULLSEND_FORGE": "github",
	}
	var hostFiles []harness.HostFile
	providers := append([]string(nil), role.Providers...)
	// GCP credentials and the Vertex env block are load-bearing for claude
	// and for pi on a Vertex model, and a hard failure for an agent that
	// calls only OpenAI: every ${VAR} in env.sandbox must be set on the
	// host before the sandbox is created, so an unset
	// ANTHROPIC_VERTEX_PROJECT_ID refuses an agent that never calls Vertex
	// (#7264, #7971). Such an agent declares no Vertex provider either.
	if opts.UsesVertex() {
		hostFiles = vertexHostFiles(true)
		for k, v := range vertexSandboxEnv() {
			sandboxEnv[k] = v
		}
		if opts.Runtime == "opencode" {
			// OPENCODE_CONFIG_CONTENT carries the Vertex provider registration
			// and the global tool-permission policy. Bootstrap validates it on
			// startup and fails closed when it is absent or has no permission
			// block. The value is supplied by the operator via --env-file.
			sandboxEnv["OPENCODE_CONFIG_CONTENT"] = "${OPENCODE_CONFIG_CONTENT}"
		}
	} else {
		providers = slices.DeleteFunc(providers, func(p string) bool { return p == vertexProvider })
	}

	h := &harness.Harness{
		Agent:          "agents/" + opts.Name + ".md",
		Description:    opts.Description,
		Role:           role.Name,
		Slug:           opts.Slug,
		Image:          opts.Image,
		Policy:         "policies/base.yaml",
		Providers:      providers,
		HostFiles:      hostFiles,
		Model:          opts.Model,
		Effort:         opts.Effort,
		PostScript:     "scripts/post-" + opts.Name + ".sh",
		TimeoutMinutes: opts.TimeoutMinutes,
		Trigger:        opts.Trigger,
		Env: &harness.EnvConfig{
			Runner: map[string]string{
				"ISSUE_URL":      "${FULLSEND_WORK_ITEM_URL}",
				"GH_TOKEN":       "${GH_TOKEN}",
				"FULLSEND_FORGE": "github",
			},
			Sandbox: sandboxEnv,
		},
	}
	// Set only when true, so other roles get no readonly_repo line.
	if role.ReadonlyRepo {
		h.ReadonlyRepo = &role.ReadonlyRepo
	}
	if opts.ValidationLoop {
		h.ValidationLoop = &harness.ValidationLoop{
			Script:         "scripts/validate-output-schema.sh",
			Schema:         "schemas/" + opts.Name + "-result.schema.json",
			MaxIterations:  2,
			PreflightCheck: `python3 -c "import jsonschema"`,
		}
		// The validation script hard-fails when python3 or the jsonschema
		// package is missing, and it does so only after the agent has
		// already run. preflight_check is evaluated before sandbox
		// creation, so the same missing dependency is reported up front
		// instead of costing a full inference run. Both fields carry the
		// check during the migration window (ADR 0129 Decision 5): the
		// nested field keeps harnesses safe under older pinned CLIs that
		// ignore the top-level key, until every pinned consumer runs a
		// CLI that executes the top-level field.
		h.PreflightCheck = `python3 -c "import jsonschema"`
	}
	return h, nil
}

// vertexHostFiles mounts the GCP credentials file and the CI OIDC token.
// The OIDC token is only present in CI, so it is always optional.
func vertexHostFiles(gacOptional bool) []harness.HostFile {
	return []harness.HostFile{
		{Src: "${GOOGLE_APPLICATION_CREDENTIALS}", Dest: "/tmp/.gcp-credentials.json", Optional: gacOptional},
		{Src: "${GCP_OIDC_TOKEN_FILE}", Dest: "/sandbox/workspace/.gcp-oidc-token", Optional: true},
	}
}

// vertexSandboxEnv is the sandbox environment a Vertex model needs. The
// scaffold ships no env/ directory and nothing in fullsend sets
// CLAUDE_CODE_USE_VERTEX, so the variables the fleet delivers via
// host_files: env/gcp-vertex.env are set here.
func vertexSandboxEnv() map[string]string {
	return map[string]string{
		"CLAUDE_CODE_USE_VERTEX":         "1",
		"ANTHROPIC_VERTEX_PROJECT_ID":    "${ANTHROPIC_VERTEX_PROJECT_ID}",
		"CLOUD_ML_REGION":                "${CLOUD_ML_REGION}",
		"GOOGLE_APPLICATION_CREDENTIALS": "/tmp/.gcp-credentials.json",
	}
}

// vertexSubagentHeader is the one line above the commented-out block.
const vertexSubagentHeader = "# To dispatch Vertex sub-agents (e.g. sonnet), uncomment this overlay, which is merged on top of the settings above; GOOGLE_APPLICATION_CREDENTIALS is then required.\n"

// vertexSubagentBlock renders, commented out, the overlay that adds every
// Vertex setting to a pi agent on an openai/ model, so its prompt can
// dispatch sub-agents on Vertex models. An overlay keeps the settings in one
// block a user uncomments as a whole, instead of lines scattered across
// providers, profiles, host_files and env. It is marshalled from the real
// struct, so uncommenting it yields a harness the loader accepts.
//
// The credentials mount is required, not optional as in a Vertex harness:
// a missing file then fails the run up front, where an optional mount
// would let it start and refuse each Vertex child at dispatch.
func vertexSubagentBlock() ([]byte, error) {
	overlay := struct {
		Overlays []harness.OverlayEntry `yaml:"overlays"`
	}{Overlays: []harness.OverlayEntry{{
		When: "true",
		ForgeConfig: harness.ForgeConfig{
			Providers: []string{vertexProvider},
			HostFiles: vertexHostFiles(false),
			Env:       &harness.EnvConfig{Sandbox: vertexSandboxEnv()},
		},
	}}}
	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(yamlIndent)
	if err := enc.Encode(overlay); err != nil {
		return nil, fmt.Errorf("marshalling the Vertex sub-agent block: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("marshalling the Vertex sub-agent block: %w", err)
	}
	var buf bytes.Buffer
	buf.WriteString("\n" + vertexSubagentHeader)
	for _, line := range strings.SplitAfter(strings.TrimSuffix(body.String(), "\n"), "\n") {
		buf.WriteString("# " + line)
	}
	buf.WriteString("\n")
	return buf.Bytes(), nil
}

func marshalHarness(h *harness.Harness, name string) ([]byte, error) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "---\n# Generated by `fullsend agent new %s`. Edit freely — nothing\n", name)
	buf.WriteString("# regenerates this file.\n#\n")
	buf.WriteString("# `image:` is the container image this agent runs inside, recorded as\n")
	buf.WriteString("# an exact digest so every run uses the same one. Pass --image to\n")
	buf.WriteString("# choose a different one.\n#\n")
	buf.WriteString("# This agent handles GitHub only. To add GitLab or Jira, see\n")
	buf.WriteString("# docs/guides/user/bring-your-own-agent.md.\n")

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(yamlIndent)
	if err := enc.Encode(h); err != nil {
		return nil, fmt.Errorf("marshalling harness: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("marshalling harness: %w", err)
	}
	return buf.Bytes(), nil
}

// agentFrontmatter is the YAML block at the top of an agent definition. It is
// marshalled rather than interpolated: a --description containing a colon,
// a leading ">" or a newline would otherwise produce a broken document.
type agentFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Tools       string `yaml:"tools"`
	Model       string `yaml:"model"`
}

func renderAgentDefinition(opts Options) ([]byte, error) {
	body, err := templates.ReadFile("templates/agent-body.md.tmpl")
	if err != nil {
		return nil, fmt.Errorf("reading agent template: %w", err)
	}

	var buf bytes.Buffer
	buf.WriteString("---\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(yamlIndent)
	if err := enc.Encode(agentFrontmatter{
		Name:        opts.Name,
		Description: opts.Description,
		// Must cover what the generated body actually instructs, and no
		// more (fullsend-ai/agents#992). The body runs `gh` and `jq`,
		// reads files to resolve links, and writes one JSON result — so
		// Write is required, and under the pi runtime the Bash list is a
		// hard first-token allowlist rather than a hint.
		Tools: toolsFor(opts),
		Model: opts.Model,
	}); err != nil {
		return nil, fmt.Errorf("marshalling agent frontmatter: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("marshalling agent frontmatter: %w", err)
	}
	buf.WriteString("---\n\n")
	buf.Write(bytes.ReplaceAll(body, []byte(agentNamePlaceholder), []byte(opts.Name)))

	// The in-sandbox self-check reads FULLSEND_OUTPUT_SCHEMA, which the
	// runner only exports when validation_loop.schema is set (or via the
	// deprecated runner_env, which this generator will not emit). Telling
	// the agent to run it without that is telling it to run a command that
	// always fails, so the instruction is rendered only when it will work.
	if opts.ValidationLoop {
		buf.WriteString("\nBefore you finish, run " +
			"`" + checkOutputCommand(opts.Runtime) + " \"$FULLSEND_OUTPUT_DIR/agent-result.json\"`\n" +
			"to catch schema violations while you can still fix them.\n")
	}
	return buf.Bytes(), nil
}

func renderSchema(name string) ([]byte, error) {
	// encoding/json sorts map keys, so the emitted document is
	// alphabetical rather than in the order written here. That is stable
	// and diffable, which is what matters for a generated file; the golden
	// fixtures pin the exact bytes.
	schema := map[string]any{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		// Absolute: JSON Schema 2020-12 requires $id to resolve to an
		// absolute URI, and a file-local schema has no base to resolve a
		// bare relative reference against.
		"$id":                  "https://fullsend.sh/schemas/" + name + "-result.schema.json",
		"title":                name + " Agent Result",
		"description":          "Structured output from the " + name + " agent, consumed by scripts/post-" + name + ".sh.",
		"type":                 "object",
		"additionalProperties": false,
		// comment is required only when there is something to post: an ok
		// result posts nothing new, so an agent may omit it or leave it
		// empty. Draft 2020-12 if/then keeps it required, and non-empty,
		// for findings and error.
		"required": []string{"status", "summary"},
		"if": map[string]any{
			"required":   []string{"status"},
			"properties": map[string]any{"status": map[string]any{"enum": []string{"findings", "error"}}},
		},
		"then": map[string]any{
			"required":   []string{"comment"},
			"properties": map[string]any{"comment": map[string]any{"minLength": 1}},
		},
		"properties": map[string]any{
			"status": map[string]any{"type": "string", "enum": []string{"ok", "findings", "error"}},
			// pattern, not just maxLength: the generated post-script refuses
			// a multi-line summary (it is interpolated into a bold heading),
			// and without this the validation loop would pass it and the
			// failure would surface only after the agent had finished.
			"summary": map[string]any{
				"type": "string", "minLength": 1, "maxLength": 200,
				"pattern": `^[^\r\n]*$`,
			},
			"comment": map[string]any{"type": "string", "maxLength": 16384},
		},
	}
	data, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshalling schema: %w", err)
	}
	return append(data, '\n'), nil
}

func renderPostScript(name string) ([]byte, error) {
	tmpl, err := templates.ReadFile("templates/post.sh.tmpl")
	if err != nil {
		return nil, fmt.Errorf("reading post-script template: %w", err)
	}
	out := bytes.ReplaceAll(tmpl, []byte(agentNamePlaceholder), []byte(name))
	out = bytes.ReplaceAll(out, []byte(dryRunPlaceholder), []byte(DryRunEnvVar(name)))
	return out, nil
}

// toolsFor returns the frontmatter tools list matching the rendered body.
// fullsend-check-output is only instructed when the validation loop is on,
// so it only appears in the Bash allowlist then, named as the body names it.
func toolsFor(opts Options) string {
	bash := "gh,jq"
	if opts.ValidationLoop {
		bash = "gh,jq," + checkOutputCommand(opts.Runtime)
	}
	// codex has no Read, Grep or Glob tool: it does that work through its
	// shell, so on codex those entries would only print a "no codex tool"
	// notice on every run, and Bash still covers what the body instructs.
	// The Bash allowlist stays even though codex records it without
	// enforcing it, so it still applies if the agent later moves to pi.
	if opts.Runtime == "codex" {
		return "Bash(" + bash + "), Write"
	}
	return "Bash(" + bash + "), Read, Grep, Glob, Write"
}

// DryRunEnvVar is the environment variable that makes a generated
// post-script print instead of commenting. Derived from the agent name,
// which has already passed harness.ValidAgentBasename, so the result is always a
// valid shell identifier.
func DryRunEnvVar(name string) string {
	return "POST_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_DRY_RUN"
}
