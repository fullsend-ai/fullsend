package env

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// RunnerConfig holds behaviour test runner configuration from environment.
type RunnerConfig struct {
	SCM         string
	CI          string
	InstallMode string
	// Environment is the mint/infra target the suite is talking to
	// (`dev`, `stage`, `github-emulator` for a GitHub emulator at
	// BEHAVIOUR_GITHUB_URL, `forgejo-dev`, or `forgejo-ext`), from
	// ENVIRONMENT. Empty defaults to `dev` so local `make behaviour-test`
	// works without setting it. CI sets this to match the GitHub
	// Environment on the behaviour job. `forgejo-dev` and `forgejo-ext`
	// select the Forgejo SCM, CI, and install drivers.
	Environment string

	// ForgejoURL and ForgejoToken are the external Forgejo instance and
	// API token of ENVIRONMENT=forgejo-ext, from BEHAVIOUR_FORGEJO_URL
	// and BEHAVIOUR_FORGEJO_TOKEN. Other environments ignore them. The
	// token is a credential: never log it.
	ForgejoURL   string
	ForgejoToken string

	// Capabilities lists environment capabilities the runner declares,
	// from the comma-separated BEHAVIOUR_CAPABILITIES env var. Scenarios
	// tagged @requires:capability:<name> are skipped unless <name> is
	// declared — the gate for coverage of behavior that only exists past
	// a certain dependency version (e.g. an agents-repo release). The
	// environment also provides capabilities of its own (see
	// HasCapability).
	Capabilities []string
}

// Driver selections and the environment that requires them.
const (
	// EnvironmentForgejoDev is the ENVIRONMENT value that selects the
	// Forgejo drivers against a managed, disposable Forgejo stack.
	EnvironmentForgejoDev = "forgejo-dev"
	// EnvironmentForgejoExt is the ENVIRONMENT value that selects the
	// Forgejo drivers against an external Forgejo instance, given by
	// BEHAVIOUR_FORGEJO_URL and BEHAVIOUR_FORGEJO_TOKEN. The suite only
	// connects to it as a client: it never starts, stops, or resets it.
	EnvironmentForgejoExt = "forgejo-ext"
	// SCMForgejo is the BEHAVIOUR_SCM value of the Forgejo SCM driver.
	SCMForgejo = "forgejo"
	// CIForgejoActions is the BEHAVIOUR_CI value of the Forgejo Actions
	// CI driver.
	CIForgejoActions = "forgejoactions"
)

// Environment variables of ENVIRONMENT=forgejo-ext.
const (
	ForgejoURLEnv   = "BEHAVIOUR_FORGEJO_URL"
	ForgejoTokenEnv = "BEHAVIOUR_FORGEJO_TOKEN"
)

// Capabilities that every environment except the Forgejo ones provides.
// Tag a scenario @requires:capability:github when it calls live GitHub
// (or a GitHub emulator) directly, and @requires:capability:mint when it
// needs the Fullsend mint, so Forgejo runs skip it. Neither needs to be
// listed in BEHAVIOUR_CAPABILITIES.
const (
	CapabilityGitHub = "github"
	CapabilityMint   = "mint"
)

// IsForgejoEnvironment reports whether environment selects the Forgejo
// drivers.
func IsForgejoEnvironment(environment string) bool {
	return environment == EnvironmentForgejoDev || environment == EnvironmentForgejoExt
}

// LoadRunnerConfig reads the runner configuration from the environment.
// BEHAVIOUR_SCM and BEHAVIOUR_CI default to the Forgejo drivers when
// ENVIRONMENT is forgejo-dev or forgejo-ext and to the GitHub drivers
// otherwise; explicit values are kept as given, and Validate rejects a
// mix.
func LoadRunnerConfig() RunnerConfig {
	environment := stringsTrimOrDefault(os.Getenv("ENVIRONMENT"), "dev")
	defaultSCM, defaultCI := "github", "githubactions"
	if IsForgejoEnvironment(environment) {
		defaultSCM, defaultCI = SCMForgejo, CIForgejoActions
	}
	return RunnerConfig{
		SCM:          stringsTrimOrDefault(os.Getenv("BEHAVIOUR_SCM"), defaultSCM),
		CI:           stringsTrimOrDefault(os.Getenv("BEHAVIOUR_CI"), defaultCI),
		InstallMode:  stringsTrimOrDefault(os.Getenv("BEHAVIOUR_INSTALL_MODE"), "per-repo"),
		Environment:  environment,
		ForgejoURL:   strings.TrimSpace(os.Getenv(ForgejoURLEnv)),
		ForgejoToken: strings.TrimSpace(os.Getenv(ForgejoTokenEnv)),
		Capabilities: splitCapabilities(os.Getenv("BEHAVIOUR_CAPABILITIES")),
	}
}

// HasCapability reports whether the runner declared the named capability
// or the environment provides it: every environment except forgejo-dev
// and forgejo-ext provides CapabilityGitHub and CapabilityMint.
func (c RunnerConfig) HasCapability(name string) bool {
	if (name == CapabilityGitHub || name == CapabilityMint) && !IsForgejoEnvironment(c.Environment) {
		return true
	}
	for _, declared := range c.Capabilities {
		if declared == name {
			return true
		}
	}
	return false
}

func splitCapabilities(raw string) []string {
	var caps []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			caps = append(caps, p)
		}
	}
	return caps
}

func (c RunnerConfig) Validate() error {
	if c.InstallMode != "per-repo" {
		return fmt.Errorf("behaviour tests v1 only support BEHAVIOUR_INSTALL_MODE=per-repo, got %q", c.InstallMode)
	}
	if c.SCM != "github" && c.SCM != "gitlab" && c.SCM != SCMForgejo {
		return fmt.Errorf("unsupported BEHAVIOUR_SCM %q", c.SCM)
	}
	if c.CI != "githubactions" && c.CI != CIForgejoActions {
		return fmt.Errorf("unsupported BEHAVIOUR_CI %q", c.CI)
	}
	if c.Environment != "dev" && c.Environment != "stage" && c.Environment != "github-emulator" && !IsForgejoEnvironment(c.Environment) {
		return fmt.Errorf("unsupported ENVIRONMENT %q (want dev, stage, github-emulator, %s, or %s)",
			c.Environment, EnvironmentForgejoDev, EnvironmentForgejoExt)
	}
	// The Forgejo drivers run only together and only in a Forgejo
	// environment, so a Forgejo selection never mixes with GitHub or
	// GitLab drivers.
	forgejoEnv := IsForgejoEnvironment(c.Environment)
	if forgejoEnv && c.SCM != SCMForgejo {
		return fmt.Errorf("ENVIRONMENT=%s requires BEHAVIOUR_SCM=%s, got %q", c.Environment, SCMForgejo, c.SCM)
	}
	if forgejoEnv && c.CI != CIForgejoActions {
		return fmt.Errorf("ENVIRONMENT=%s requires BEHAVIOUR_CI=%s, got %q", c.Environment, CIForgejoActions, c.CI)
	}
	if !forgejoEnv && c.SCM == SCMForgejo {
		return fmt.Errorf("BEHAVIOUR_SCM=%s requires ENVIRONMENT=%s or %s, got %q", SCMForgejo, EnvironmentForgejoDev, EnvironmentForgejoExt, c.Environment)
	}
	if !forgejoEnv && c.CI == CIForgejoActions {
		return fmt.Errorf("BEHAVIOUR_CI=%s requires ENVIRONMENT=%s or %s, got %q", CIForgejoActions, EnvironmentForgejoDev, EnvironmentForgejoExt, c.Environment)
	}
	if c.Environment == EnvironmentForgejoExt {
		return c.validateForgejoExt()
	}
	return nil
}

// validateForgejoExt checks the external instance settings of
// ENVIRONMENT=forgejo-ext. Errors never include the token.
func (c RunnerConfig) validateForgejoExt() error {
	if c.ForgejoURL == "" {
		return fmt.Errorf("ENVIRONMENT=%s requires %s, the external Forgejo instance's base URL", EnvironmentForgejoExt, ForgejoURLEnv)
	}
	u, err := url.Parse(c.ForgejoURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must be an http or https base URL without credentials, query, or fragment", ForgejoURLEnv)
	}
	if c.ForgejoToken == "" {
		return fmt.Errorf("ENVIRONMENT=%s requires %s, an API token for %s", EnvironmentForgejoExt, ForgejoTokenEnv, ForgejoURLEnv)
	}
	return nil
}

func stringsTrimOrDefault(value, fallback string) string {
	if v := strings.TrimSpace(value); v != "" {
		return v
	}
	return fallback
}
