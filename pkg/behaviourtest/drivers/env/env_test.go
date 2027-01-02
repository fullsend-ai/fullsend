package env

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadRunnerConfig_EnvironmentDefault(t *testing.T) {
	t.Setenv("ENVIRONMENT", "")

	cfg := LoadRunnerConfig()
	assert.Equal(t, "dev", cfg.Environment)
}

func TestLoadRunnerConfig_EnvironmentFromEnv(t *testing.T) {
	t.Setenv("ENVIRONMENT", "stage")

	cfg := LoadRunnerConfig()
	assert.Equal(t, "stage", cfg.Environment)
}

func TestLoadRunnerConfig_EnvironmentTrimsWhitespace(t *testing.T) {
	t.Setenv("ENVIRONMENT", "  stage  ")

	cfg := LoadRunnerConfig()
	assert.Equal(t, "stage", cfg.Environment)
}

func TestValidate_AcceptsDevStageAndGitHubEmulator(t *testing.T) {
	for _, envName := range []string{"dev", "stage", "github-emulator"} {
		t.Run(envName, func(t *testing.T) {
			cfg := RunnerConfig{
				SCM:         "github",
				CI:          "githubactions",
				InstallMode: "per-repo",
				Environment: envName,
			}
			require.NoError(t, cfg.Validate())
		})
	}
}

func TestValidate_AcceptsGitLabSCM(t *testing.T) {
	cfg := RunnerConfig{
		SCM:         "gitlab",
		CI:          "githubactions",
		InstallMode: "per-repo",
		Environment: "dev",
	}
	require.NoError(t, cfg.Validate())
}

func TestValidate_RejectsUnknownEnvironment(t *testing.T) {
	cfg := RunnerConfig{
		SCM:         "github",
		CI:          "githubactions",
		InstallMode: "per-repo",
		Environment: "prod",
	}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unsupported ENVIRONMENT "prod"`)
}

func TestValidate_RejectsEmptyEnvironment(t *testing.T) {
	cfg := RunnerConfig{
		SCM:         "github",
		CI:          "githubactions",
		InstallMode: "per-repo",
	}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unsupported ENVIRONMENT ""`)
}

func TestLoadRunnerConfig_DefaultsToGitHubDrivers(t *testing.T) {
	t.Setenv("ENVIRONMENT", "dev")
	t.Setenv("BEHAVIOUR_SCM", "")
	t.Setenv("BEHAVIOUR_CI", "")

	cfg := LoadRunnerConfig()
	assert.Equal(t, "github", cfg.SCM)
	assert.Equal(t, "githubactions", cfg.CI)
	require.NoError(t, cfg.Validate())
}

func TestLoadRunnerConfig_ForgejoDevDefaultsToForgejoDrivers(t *testing.T) {
	t.Setenv("ENVIRONMENT", "forgejo-dev")
	t.Setenv("BEHAVIOUR_SCM", "")
	t.Setenv("BEHAVIOUR_CI", "")

	cfg := LoadRunnerConfig()
	assert.Equal(t, "forgejo-dev", cfg.Environment)
	assert.Equal(t, "forgejo", cfg.SCM)
	assert.Equal(t, "forgejoactions", cfg.CI)
	require.NoError(t, cfg.Validate())
}

func TestLoadRunnerConfig_ForgejoDevKeepsExplicitSelections(t *testing.T) {
	t.Setenv("ENVIRONMENT", "forgejo-dev")
	t.Setenv("BEHAVIOUR_SCM", "github")
	t.Setenv("BEHAVIOUR_CI", "githubactions")

	cfg := LoadRunnerConfig()
	assert.Equal(t, "github", cfg.SCM, "an explicit selection is not overridden")
	assert.Equal(t, "githubactions", cfg.CI, "an explicit selection is not overridden")
	err := cfg.Validate()
	require.Error(t, err, "a GitHub selection must not run in forgejo-dev")
	assert.Contains(t, err.Error(), "ENVIRONMENT=forgejo-dev requires BEHAVIOUR_SCM=forgejo")
}

func TestValidate_AcceptsForgejoDev(t *testing.T) {
	cfg := RunnerConfig{
		SCM:         "forgejo",
		CI:          "forgejoactions",
		InstallMode: "per-repo",
		Environment: "forgejo-dev",
	}
	require.NoError(t, cfg.Validate())
}

func TestValidate_RejectsMixedForgejoSelections(t *testing.T) {
	tests := []struct {
		name        string
		scm         string
		ci          string
		environment string
		wantErr     string
	}{
		{
			name: "forgejo-dev with GitHub SCM", scm: "github", ci: "forgejoactions", environment: "forgejo-dev",
			wantErr: `ENVIRONMENT=forgejo-dev requires BEHAVIOUR_SCM=forgejo, got "github"`,
		},
		{
			name: "forgejo-dev with GitLab SCM", scm: "gitlab", ci: "forgejoactions", environment: "forgejo-dev",
			wantErr: `ENVIRONMENT=forgejo-dev requires BEHAVIOUR_SCM=forgejo, got "gitlab"`,
		},
		{
			name: "forgejo-dev with GitHub Actions CI", scm: "forgejo", ci: "githubactions", environment: "forgejo-dev",
			wantErr: `ENVIRONMENT=forgejo-dev requires BEHAVIOUR_CI=forgejoactions, got "githubactions"`,
		},
		{
			name: "Forgejo SCM in dev", scm: "forgejo", ci: "githubactions", environment: "dev",
			wantErr: `BEHAVIOUR_SCM=forgejo requires ENVIRONMENT=forgejo-dev or forgejo-ext, got "dev"`,
		},
		{
			name: "Forgejo Actions CI in stage", scm: "github", ci: "forgejoactions", environment: "stage",
			wantErr: `BEHAVIOUR_CI=forgejoactions requires ENVIRONMENT=forgejo-dev or forgejo-ext, got "stage"`,
		},
		{
			name: "Forgejo SCM and CI in dev", scm: "forgejo", ci: "forgejoactions", environment: "dev",
			wantErr: `BEHAVIOUR_SCM=forgejo requires ENVIRONMENT=forgejo-dev or forgejo-ext, got "dev"`,
		},
		{
			name: "forgejo-ext with GitHub SCM", scm: "github", ci: "forgejoactions", environment: "forgejo-ext",
			wantErr: `ENVIRONMENT=forgejo-ext requires BEHAVIOUR_SCM=forgejo, got "github"`,
		},
		{
			name: "forgejo-ext with GitHub Actions CI", scm: "forgejo", ci: "githubactions", environment: "forgejo-ext",
			wantErr: `ENVIRONMENT=forgejo-ext requires BEHAVIOUR_CI=forgejoactions, got "githubactions"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := RunnerConfig{
				SCM:         tt.scm,
				CI:          tt.ci,
				InstallMode: "per-repo",
				Environment: tt.environment,
			}
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidate_RejectsUnknownDriverValues(t *testing.T) {
	scmErr := RunnerConfig{SCM: "svn", CI: "forgejoactions", InstallMode: "per-repo", Environment: "forgejo-dev"}.Validate()
	require.Error(t, scmErr)
	assert.Contains(t, scmErr.Error(), `unsupported BEHAVIOUR_SCM "svn"`)

	ciErr := RunnerConfig{SCM: "forgejo", CI: "tekton", InstallMode: "per-repo", Environment: "forgejo-dev"}.Validate()
	require.Error(t, ciErr)
	assert.Contains(t, ciErr.Error(), `unsupported BEHAVIOUR_CI "tekton"`)

	envErr := RunnerConfig{SCM: "forgejo", CI: "forgejoactions", InstallMode: "per-repo", Environment: "forgejo-prod"}.Validate()
	require.Error(t, envErr)
	assert.Contains(t, envErr.Error(), `unsupported ENVIRONMENT "forgejo-prod"`)
}

func TestLoadRunnerConfig_ForgejoExt(t *testing.T) {
	t.Setenv("ENVIRONMENT", "forgejo-ext")
	t.Setenv("BEHAVIOUR_SCM", "")
	t.Setenv("BEHAVIOUR_CI", "")
	t.Setenv("BEHAVIOUR_FORGEJO_URL", " https://git.example.com/forgejo/ ")
	t.Setenv("BEHAVIOUR_FORGEJO_TOKEN", " tok ")

	cfg := LoadRunnerConfig()
	assert.Equal(t, "forgejo-ext", cfg.Environment)
	assert.Equal(t, "forgejo", cfg.SCM)
	assert.Equal(t, "forgejoactions", cfg.CI)
	assert.Equal(t, "https://git.example.com/forgejo/", cfg.ForgejoURL)
	assert.Equal(t, "tok", cfg.ForgejoToken)
	require.NoError(t, cfg.Validate())
}

func TestValidate_ForgejoExtInstance(t *testing.T) {
	base := RunnerConfig{SCM: "forgejo", CI: "forgejoactions", InstallMode: "per-repo", Environment: "forgejo-ext"}
	tests := []struct {
		name    string
		url     string
		token   string
		wantErr string
	}{
		{name: "valid", url: "http://127.0.0.1:3917/", token: "secret-token"},
		{name: "missing URL", token: "secret-token", wantErr: "ENVIRONMENT=forgejo-ext requires BEHAVIOUR_FORGEJO_URL"},
		{name: "missing token", url: "https://git.example.com", wantErr: "ENVIRONMENT=forgejo-ext requires BEHAVIOUR_FORGEJO_TOKEN"},
		{name: "bad scheme", url: "ftp://git.example.com", token: "secret-token", wantErr: "BEHAVIOUR_FORGEJO_URL must be an http or https base URL"},
		{name: "no host", url: "https:///path", token: "secret-token", wantErr: "BEHAVIOUR_FORGEJO_URL must be an http or https base URL"},
		{name: "userinfo", url: "https://user:pw@git.example.com", token: "secret-token", wantErr: "without credentials"},
		{name: "query", url: "https://git.example.com/?a=b", token: "secret-token", wantErr: "without credentials, query"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base
			cfg.ForgejoURL = tt.url
			cfg.ForgejoToken = tt.token
			err := cfg.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), "secret-token", "the token never appears in errors")
		})
	}
}

func TestValidate_ForgejoDevIgnoresExternalInstance(t *testing.T) {
	cfg := RunnerConfig{SCM: "forgejo", CI: "forgejoactions", InstallMode: "per-repo", Environment: "forgejo-dev"}
	require.NoError(t, cfg.Validate(), "forgejo-dev starts its own stack and needs no URL or token")
}

func TestHasCapability_EnvironmentProvided(t *testing.T) {
	for _, envName := range []string{"dev", "stage", "github-emulator"} {
		cfg := RunnerConfig{Environment: envName}
		assert.True(t, cfg.HasCapability(CapabilityGitHub), envName)
		assert.True(t, cfg.HasCapability(CapabilityMint), envName)
		assert.False(t, cfg.HasCapability("runtime-pi"), envName)
	}
	for _, envName := range []string{"forgejo-dev", "forgejo-ext"} {
		cfg := RunnerConfig{Environment: envName, Capabilities: []string{"runtime-pi"}}
		assert.False(t, cfg.HasCapability(CapabilityGitHub), envName)
		assert.False(t, cfg.HasCapability(CapabilityMint), envName)
		assert.True(t, cfg.HasCapability("runtime-pi"), envName)
	}
	assert.True(t, IsForgejoEnvironment("forgejo-ext"))
	assert.True(t, IsForgejoEnvironment("forgejo-dev"))
	assert.False(t, IsForgejoEnvironment("dev"))
}
