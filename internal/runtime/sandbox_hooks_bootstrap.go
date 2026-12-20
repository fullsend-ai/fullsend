package runtime

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
)

// SandboxHooksBootstrap is an optional BootstrapInput extension carrying the
// runtime-neutral sandbox tool hook configuration (Tirith, SSRF, canary,
// secret redaction, ...). Runtimes type-assert for it in Bootstrap and, when
// present, install the hook scripts from security.HookFiles and wire them
// through their native mechanism (Claude Code: settings.json; other runtimes:
// their own plugin/extension) following security.HookPlan. Runtimes that do
// not implement it install no sandbox tool hooks — see docs/runtimes.md.
type SandboxHooksBootstrap interface {
	SandboxHookConfig() security.SandboxHookConfig
}

// hookScriptMode is the mode each hook script was left with when it was
// staged in a temp file, uploaded and then chmod +x'd one at a time.
const hookScriptMode = sandbox.StagedFileMode | 0o111

// installHookScripts creates hooksDir inside the sandbox, uploads every
// enabled hook script into it and marks each executable. It is
// runtime-neutral: callers pass the directory their runtime will invoke the
// scripts from. All scripts go up in one archive with their executable mode
// already set (see sandbox.UploadFiles), so the cost does not grow with the
// number of enabled hooks.
func installHookScripts(sandboxName, hooksDir string, hooks security.SandboxHookConfig) error {
	files := security.HookFiles(hooks)
	if len(files) == 0 {
		mkdirCmd := "mkdir -p " + shellQuote(hooksDir)
		if _, _, _, err := sandbox.Exec(sandboxName, mkdirCmd, 10*time.Second); err != nil {
			return fmt.Errorf("creating hooks dir %s: %w", hooksDir, err)
		}
		return nil
	}
	uploads := make([]sandbox.FileUpload, 0, len(files))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		uploads = append(uploads, sandbox.FileUpload{
			Data:       files[name],
			RemotePath: hooksDir + "/" + name,
			Mode:       hookScriptMode,
		})
	}
	if err := sandbox.UploadFiles(sandboxName, uploads); err != nil {
		return fmt.Errorf("copying hook scripts to sandbox %s: %w", hooksDir, err)
	}
	return nil
}

// appendEnvVar appends a single "echo 'export K=V'" fragment to buf,
// escaping single quotes in the value.
func appendEnvVar(buf *strings.Builder, key, value string) {
	escaped := strings.ReplaceAll(value, "'", "'\\''")
	if buf.Len() > 0 {
		buf.WriteString(" && ")
	}
	fmt.Fprintf(buf, "echo 'export %s=%s' >> %s/.env", key, escaped, sandbox.SandboxWorkspace)
}

// appendHookEnv appends the hook-related environment (TIRITH_FAIL_ON,
// TIRITH_REQUIRED, FULLSEND_EGRESS_ALLOWLIST) to the sandbox workspace
// .env so the scripts see it regardless of which runtime invokes them.
// All env vars are written in a single sandbox exec call.
//
// When the CLI layer resolves a forge egress entry (e.g. the GitLab
// forge host:port), it is automatically merged into the egress allowlist
// so the SSRF pre-tool hook defers to the L7 proxy for the forge API
// (internal DNS is unavailable inside the sandbox). See #6615.
func appendHookEnv(sandboxName string, hooks security.SandboxHookConfig) error {
	var buf strings.Builder
	if failOn := hooks.TirithFailOn(); failOn != "" {
		appendEnvVar(&buf, "TIRITH_FAIL_ON", failOn)
	}
	if hooks.TirithRequired() {
		appendEnvVar(&buf, "TIRITH_REQUIRED", "1")
	}
	allowlist := hooks.SSRFEgressAllowlist()
	// Merge the forge egress entry (resolved by the CLI layer) into the
	// allowlist so the SSRF pre-tool hook defers to the L7 proxy for the
	// forge's API when DNS resolution fails inside the sandbox (#6615).
	if entry := hooks.ForgeEgressEntry(); entry != "" {
		if allowlist == "" {
			allowlist = entry
		} else {
			// ParseEgressAllowlist deduplicates via map, so appending
			// a duplicate entry from the user config is harmless.
			allowlist = allowlist + "," + entry
		}
	}
	if allowlist != "" {
		appendEnvVar(&buf, "FULLSEND_EGRESS_ALLOWLIST", allowlist)
	}
	if buf.Len() == 0 {
		return nil
	}
	if _, _, _, err := sandbox.Exec(sandboxName, buf.String(), 10*time.Second); err != nil {
		return fmt.Errorf("appending hook env: %w", err)
	}
	return nil
}
