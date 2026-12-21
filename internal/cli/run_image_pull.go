package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

// ghcrRegistry is the GitHub Container Registry host. The Actions workflow
// token can read its private packages when the job grants packages: read.
const ghcrRegistry = "ghcr.io"

// ghcrAuthUsername is the user name stored beside the token in the auth
// file. ghcr.io authenticates the token, not the username.
const ghcrAuthUsername = "github-actions"

// sandboxImagePullTimeout bounds the pull, matching the OpenShell Podman
// driver's own pull timeout (OpenShell 0.1.4).
const sandboxImagePullTimeout = 10 * time.Minute

// imagePullLookPathFn locates the podman binary. Override in tests to
// simulate podman being present or missing without touching the host PATH.
var imagePullLookPathFn = exec.LookPath

// runPodmanFn runs podman with args and returns the combined output.
// Override in tests to avoid running a real podman binary.
var runPodmanFn = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "podman", args...).CombinedOutput()
}

// isGHCRImage reports whether image is a reference on ghcr.io.
func isGHCRImage(image string) bool {
	host, _, ok := strings.Cut(image, "/")
	return ok && strings.EqualFold(host, ghcrRegistry)
}

// registryCredential is a registry login used for one image pull. The
// secret is only written to a private, temporary auth file and is redacted
// from every message.
type registryCredential struct {
	registry string // auth-file key: the registry host, with any port
	username string
	secret   string
	source   string // human-readable origin, for progress messages
}

// sandboxImageCredential returns the registry credential an image is pulled
// with, and whether one applies. Each forge's CI supplies a job-scoped
// credential for its own registry:
//
//   - GitHub Actions: the workflow token for ghcr.io images (#9019).
//   - GitLab CI: CI_REGISTRY_USER and CI_REGISTRY_PASSWORD for images on
//     the instance's container registry (CI_REGISTRY).
func sandboxImageCredential(image, workflowToken string) (registryCredential, bool) {
	host, _, ok := strings.Cut(image, "/")
	if !ok {
		return registryCredential{}, false
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" && isGHCRImage(image) && workflowToken != "" {
		return registryCredential{registry: ghcrRegistry, username: ghcrAuthUsername, secret: workflowToken, source: "the workflow token"}, true
	}
	if os.Getenv("GITLAB_CI") == "true" {
		registry := os.Getenv("CI_REGISTRY")
		user, password := os.Getenv("CI_REGISTRY_USER"), os.Getenv("CI_REGISTRY_PASSWORD")
		if registry != "" && strings.EqualFold(host, registry) && user != "" && password != "" {
			return registryCredential{registry: registry, username: user, secret: password, source: "the GitLab CI registry credentials"}, true
		}
	}
	return registryCredential{}, false
}

// prePullSandboxImage pulls a private sandbox image into the runner user's
// Podman store with the CI job's registry credential
// (sandboxImageCredential), so harness images published as private
// packages can be used (#9019).
//
// At the pinned OpenShell (0.1.4) the Podman driver pulls the sandbox image
// through the libpod API without registry credentials, using the "missing"
// pull policy by default. Once the image is in the local store, that pull
// is a no-op. The token is written to an auth file in a private temporary
// directory that is removed on every return path, so no credential outlives
// the pull or reaches the runner user's shared Podman auth file. The file
// is written here rather than by `podman login`, which stores credentials
// wherever registries.conf's credential-helpers point.
//
// Known limitation: podman consults --authfile only under the default
// containers-auth.json credential helper. A registries.conf that names
// other helpers makes the pull run anonymously; it then fails for a private
// image and the warning below is the only trace.
//
// It runs only when a credential applies: on GitHub Actions for ghcr.io
// images when GH_WORKFLOW_TOKEN is set, on GitLab CI for images on CI_REGISTRY.
// Failures are warnings: the gateway still attempts its own unauthenticated
// pull, which keeps public images working as before.
func prePullSandboxImage(ctx context.Context, image string, printer *ui.Printer) {
	pullSandboxImage(ctx, image, os.Getenv(workflowTokenEnv), printer)
}

// localPull is what pullSandboxImage did for an image. It describes only this
// host's Podman store, never the OpenShell gateway's image store: the
// gateway pulls into its own store when it creates a sandbox.
type localPull int

const (
	localPullNone   localPull = iota // no credential applied; nothing was pulled
	localPullCached                  // already in the local Podman store
	localPullPulled                  // pulled into the local Podman store
	localPullFailed                  // could not pull; a warning was printed
)

// pullSandboxImage is prePullSandboxImage with the workflow token supplied
// by the caller, and reports what it did. fullsend prepare shares it with
// fullsend run, so both pull with the same credential, auth file and
// redaction.
func pullSandboxImage(ctx context.Context, image, workflowToken string, printer *ui.Printer) localPull {
	cred, ok := sandboxImageCredential(image, workflowToken)
	if !ok {
		return localPullNone
	}
	token := cred.secret
	if _, err := imagePullLookPathFn("podman"); err != nil {
		printer.StepWarn("podman not found; the sandbox gateway will pull " + image + " without registry credentials")
		return localPullFailed
	}

	ctx, cancel := context.WithTimeout(ctx, sandboxImagePullTimeout)
	defer cancel()

	// Already present: the gateway's default pull policy reuses it too.
	if _, err := runPodmanFn(ctx, "image", "exists", image); err == nil {
		return localPullCached
	}

	warn := func(step string, out []byte, err error) {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		printer.StepWarn(fmt.Sprintf("%s failed: %s; the sandbox gateway will pull %s without registry credentials",
			step, strings.ReplaceAll(detail, token, "***"), image))
	}

	dir, err := os.MkdirTemp("", "fullsend-registry-auth-")
	if err != nil {
		warn("creating registry auth directory", nil, err)
		return localPullFailed
	}
	defer os.RemoveAll(dir)
	authFile := filepath.Join(dir, "auth.json")

	auth := base64.StdEncoding.EncodeToString([]byte(cred.username + ":" + token))
	authJSON := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, cred.registry, auth)
	if err := os.WriteFile(authFile, []byte(authJSON), 0o600); err != nil {
		warn("writing registry auth file", nil, err)
		return localPullFailed
	}

	printer.StepStart("Pulling sandbox image with " + cred.source + ": " + image)
	if out, err := runPodmanFn(ctx, "pull", "--quiet", "--authfile", authFile, image); err != nil {
		warn("pulling "+image, out, err)
		return localPullFailed
	}
	printer.StepDone("Pulled sandbox image " + image)
	return localPullPulled
}

// pullSandboxImageAnonymously pulls image into this host's Podman store
// without a job registry credential: it passes no --authfile, so only
// podman's own configuration applies, which for a public image means an
// anonymous pull. fullsend prepare uses it when sandboxImageCredential finds
// no credential (#10537), so a public image is warmed before the preflight
// instead of inside the gateway's sandbox-create wait. fullsend run does not
// use it. Failures are warnings: the gateway still pulls the image itself.
func pullSandboxImageAnonymously(ctx context.Context, image string, printer *ui.Printer) localPull {
	if _, err := imagePullLookPathFn("podman"); err != nil {
		printer.StepWarn("podman not found; the sandbox gateway will pull " + image + " into its own image store")
		return localPullFailed
	}

	ctx, cancel := context.WithTimeout(ctx, sandboxImagePullTimeout)
	defer cancel()

	if _, err := runPodmanFn(ctx, "image", "exists", image); err == nil {
		return localPullCached
	}

	printer.StepStart("Pulling sandbox image without a registry credential: " + image)
	if out, err := runPodmanFn(ctx, "pull", "--quiet", image); err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		printer.StepWarn(fmt.Sprintf("pulling %s without a registry credential failed: %s; the sandbox gateway will pull it into its own image store",
			image, detail))
		return localPullFailed
	}
	printer.StepDone("Pulled sandbox image " + image)
	return localPullPulled
}
