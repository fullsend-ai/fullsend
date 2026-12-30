package repos

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

const (
	bootstrapCommit   = "0123456789abcdef0123456789abcdef01234567"
	bootstrapProject  = "acme-inference"
	bootstrapProvider = "projects/123456789/locations/global/workloadIdentityPools/fullsend-pool/providers/github-acme"
)

// bootstrapClient returns a fake GitHub client whose fullsend-ai/fullsend
// commit holds the given workflow files.
func bootstrapClient(commit string, workflows ...string) *forge.FakeClient {
	client := forge.NewFakeClient()
	entries := []forge.DirectoryEntry{{Path: "nested", Type: "dir"}}
	for _, name := range workflows {
		entries = append(entries, forge.DirectoryEntry{Path: name, Type: "file"})
	}
	client.DirContents["fullsend-ai/fullsend/.github/workflows@"+commit] = entries
	return client
}

func completeBootstrapClient() *forge.FakeClient {
	return bootstrapClient(bootstrapCommit,
		"ci.yml",
		"reusable-repos-plan.yml",
		"reusable-repos-preview.yml",
		"reusable-repos-apply.yml",
		"reusable-repos-drift.yml",
	)
}

func vertexBootstrapInput() GitHubBootstrapInput {
	return GitHubBootstrapInput{
		Repo:              "acme/api",
		FullsendRef:       bootstrapCommit,
		VertexProject:     bootstrapProject,
		VertexWIFProvider: bootstrapProvider,
	}
}

// vertexWith returns vertexBootstrapInput changed by edit.
func vertexWith(edit func(*GitHubBootstrapInput)) GitHubBootstrapInput {
	in := vertexBootstrapInput()
	edit(&in)
	return in
}

func writeBootstrapManifest(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestPrepareGitHubBootstrapFromVertexValues(t *testing.T) {
	boot, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(), vertexBootstrapInput())
	require.NoError(t, err)

	assert.Equal(t, "acme", boot.Owner)
	assert.Equal(t, "api", boot.Repo)
	assert.Equal(t, bootstrapCommit, boot.CommitSHA)

	files := boot.Files()
	require.Len(t, files, 2)
	assert.Equal(t, BootstrapManifestPath, files[0].Path)
	assert.Equal(t, scaffold.ReposCallerPath, files[1].Path)
	for _, f := range files {
		assert.Equal(t, "100644", f.Mode)
	}

	// The generated manifest is a valid manifest that resolves the
	// prefilled values for the target repository.
	var m Manifest
	require.NoError(t, parseManifestBytes(boot.Manifest.Content, &m))
	require.NoError(t, m.Validate())
	cfg, ok := m.ResolveConfig("acme", "api")
	require.True(t, ok)
	assert.Equal(t, bootstrapCommit, cfg.FullsendRef)
	assert.Equal(t, InferenceAuthVertexWIF, cfg.InferenceAuth)
	var doc struct {
		GitHub struct {
			Repos []struct {
				Config struct {
					Inference map[string]string `yaml:"inference"`
				} `yaml:"config"`
			} `yaml:"repos"`
		} `yaml:"github"`
	}
	require.NoError(t, yaml.Unmarshal(boot.Manifest.Content, &doc))
	require.Len(t, doc.GitHub.Repos, 1)
	assert.Equal(t, map[string]string{"project": bootstrapProject, "wif_provider": bootstrapProvider}, doc.GitHub.Repos[0].Config.Inference)

	// The caller is the shared renderer's output for the pinned commit.
	want, err := scaffold.RenderReposCaller(bootstrapCommit, []string{
		".github/workflows/reusable-repos-plan.yml",
		".github/workflows/reusable-repos-preview.yml",
		".github/workflows/reusable-repos-apply.yml",
		".github/workflows/reusable-repos-drift.yml",
	})
	require.NoError(t, err)
	assert.Equal(t, want, boot.Caller)
	assert.Contains(t, string(boot.Caller.Content), "reusable-repos-apply.yml@"+bootstrapCommit)
}

func TestPrepareGitHubBootstrapFromManifestFile(t *testing.T) {
	content := `# reviewed by the platform team
version: 1
defaults:
  inference:
    auth: openai-api-key
github:
  fullsend_ref: ` + bootstrapCommit + `
  repos:
    - name: acme/api
`
	path := writeBootstrapManifest(t, content)

	for _, in := range []GitHubBootstrapInput{
		{ManifestPath: path},
		{ManifestPath: path, Repo: "Acme/API", FullsendRef: bootstrapCommit},
	} {
		boot, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(), in)
		require.NoError(t, err)
		assert.Equal(t, content, string(boot.Manifest.Content), "the pre-rendered manifest is proposed byte for byte")
		assert.Equal(t, scaffold.ReposCallerPath, boot.Caller.Path)
		assert.Equal(t, bootstrapCommit, boot.CommitSHA)
	}
}

// Managed Apply rejects a config_base preset, vendor: true and a manifest
// with a second YAML document, so bootstrap must not propose them. A preset
// or vendor setting that resolves to nothing for the repository is fine.
func TestPrepareGitHubBootstrapMatchesManagedApply(t *testing.T) {
	const (
		head = "version: 1\n"
		auth = "  inference:\n    auth: vertex-wif\n"
		tail = "github:\n  fullsend_ref: " + bootstrapCommit + "\n  repos:\n    - name: acme/api\n"
	)
	prepare := func(t *testing.T, manifest string) error {
		t.Helper()
		path := writeBootstrapManifest(t, manifest)
		_, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(), GitHubBootstrapInput{ManifestPath: path})
		return err
	}

	rejected := []struct {
		name, manifest, want string
	}{
		{"remote preset", head + "defaults:\n" + auth + "  config_base:\n    source: https://example.com/preset.yaml\n" + tail, "does not support config_base"},
		{"local preset", head + "defaults:\n" + auth + "  config_base:\n    source: preset.yaml\n" + tail, "does not support config_base"},
		{"repository preset", head + "defaults:\n" + auth + tail + "      config_base:\n        source: https://example.com/preset.yaml\n", "does not support config_base"},
		{"vendor default", head + "defaults:\n" + auth + "  vendor: true\n" + tail, "does not support vendor: true"},
		{"vendor repository", head + "defaults:\n" + auth + tail + "      vendor: true\n", "does not support vendor: true"},
		{"second document", head + "defaults:\n" + auth + tail + "---\nversion: 1\n", "single YAML document, got 2"},
	}
	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			err := prepare(t, tt.manifest)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}

	accepted := []struct{ name, manifest string }{
		{"disabled preset", head + "defaults:\n" + auth + "  config_base:\n    source: https://example.com/preset.yaml\n" + tail + "      config_base:\n        source: none\n"},
		{"vendor false", head + "defaults:\n" + auth + "  vendor: true\n" + tail + "      vendor: false\n"},
		{"leading document marker", "---\n" + head + "defaults:\n" + auth + tail},
	}
	for _, tt := range accepted {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, prepare(t, tt.manifest))
		})
	}
}

// Managed Apply rejects a manifest whose github.url names a different
// server than the one it runs on, so bootstrap checks it up front.
func TestPrepareGitHubBootstrapChecksGitHubServer(t *testing.T) {
	const enterprise = "https://ghe.example.com"
	manifestFor := func(t *testing.T, githubURL string) string {
		t.Helper()
		body := "version: 1\ndefaults:\n  inference:\n    auth: vertex-wif\ngithub:\n"
		if githubURL != "" {
			body += "  url: " + githubURL + "\n"
		}
		body += "  fullsend_ref: " + bootstrapCommit + "\n  repos:\n    - name: acme/api\n"
		return writeBootstrapManifest(t, body)
	}
	prepare := func(t *testing.T, githubURL, server string) error {
		t.Helper()
		_, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(),
			GitHubBootstrapInput{ManifestPath: manifestFor(t, githubURL), ServerURL: server})
		return err
	}

	accepted := []struct{ name, githubURL, server string }{
		{"default server", "", ""},
		{"explicit github.com", "https://github.com", ""},
		{"github.com with slash", "https://github.com/", "https://github.com"},
		{"matching Enterprise server", enterprise, enterprise},
		{"Enterprise host case", "https://GHE.example.com", enterprise},
		{"Enterprise port", "https://ghe.example.com:8443", "https://ghe.example.com:8443"},
	}
	for _, tt := range accepted {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, prepare(t, tt.githubURL, tt.server))
		})
	}

	rejected := []struct{ name, githubURL, server string }{
		{"Enterprise manifest on github.com", enterprise, ""},
		{"github.com manifest on Enterprise", "", enterprise},
		{"different host", "https://ghe.other.example.com", enterprise},
		{"different port", "https://ghe.example.com:8443", enterprise},
		{"port missing from manifest", enterprise, "https://ghe.example.com:8443"},
	}
	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			err := prepare(t, tt.githubURL, tt.server)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "does not match the GitHub server")
		})
	}

	for _, server := range []string{"http://ghe.example.com", "ghe.example.com", "https://ghe.example.com/path", "https://user@ghe.example.com"} {
		t.Run("invalid server "+server, func(t *testing.T) {
			err := prepare(t, "", server)
			require.Error(t, err)
		})
	}

	t.Run("generated manifest declares the Enterprise server", func(t *testing.T) {
		boot, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(),
			vertexWith(func(in *GitHubBootstrapInput) { in.ServerURL = enterprise + "/" }))
		require.NoError(t, err)
		var m Manifest
		require.NoError(t, parseManifestBytes(boot.Manifest.Content, &m))
		require.NoError(t, m.Validate())
		assert.Equal(t, enterprise, m.GitHub.URL)
	})

	t.Run("generated manifest leaves github.com implicit", func(t *testing.T) {
		boot, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(), vertexBootstrapInput())
		require.NoError(t, err)
		assert.NotContains(t, string(boot.Manifest.Content), "url:")
	})
}

func TestPrepareGitHubBootstrapRejectsInputs(t *testing.T) {
	manifest := func(body string) string { return writeBootstrapManifest(t, body) }
	valid := "version: 1\ndefaults:\n  inference:\n    auth: vertex-wif\ngithub:\n  fullsend_ref: " + bootstrapCommit + "\n  repos:\n    - name: acme/api\n"

	tests := []struct {
		name string
		in   GitHubBootstrapInput
		want string
	}{
		{"no source", GitHubBootstrapInput{Repo: "acme/api"}, "supply a pre-rendered manifest"},
		{"both sources", GitHubBootstrapInput{ManifestPath: manifest(valid), VertexProject: bootstrapProject, VertexWIFProvider: bootstrapProvider}, "not both"},
		{"project alone", GitHubBootstrapInput{Repo: "acme/api", FullsendRef: bootstrapCommit, VertexProject: bootstrapProject}, "must be used together"},
		{"provider alone", GitHubBootstrapInput{Repo: "acme/api", FullsendRef: bootstrapCommit, VertexWIFProvider: bootstrapProvider}, "must be used together"},
		{"invalid project", vertexWith(func(in *GitHubBootstrapInput) { in.VertexProject = "Acme Project" }), "--vertex-project must be a GCP project ID"},
		{"partial provider", vertexWith(func(in *GitHubBootstrapInput) {
			in.VertexWIFProvider = "projects/123456789/locations/global/workloadIdentityPools/fullsend-pool"
		}), "--vertex-wif-provider must be a full WIF provider resource name"},
		{"missing repo", vertexWith(func(in *GitHubBootstrapInput) { in.Repo = "" }), "owner/repo) is required"},
		{"malformed repo", vertexWith(func(in *GitHubBootstrapInput) { in.Repo = "acme/api/extra" }), "invalid repository"},
		{"tag instead of commit", vertexWith(func(in *GitHubBootstrapInput) { in.FullsendRef = "v1.2.3" }), "full lowercase commit SHA"},
		{"short commit", vertexWith(func(in *GitHubBootstrapInput) { in.FullsendRef = bootstrapCommit[:12] }), "full lowercase commit SHA"},
		{"missing manifest file", GitHubBootstrapInput{ManifestPath: filepath.Join(t.TempDir(), "absent.yaml")}, "reading manifest file"},
		{"invalid manifest", GitHubBootstrapInput{ManifestPath: manifest("version: 1\ngithub:\n  repos:\n    - name: acme\n")}, "invalid bootstrap manifest"},
		{"two repositories", GitHubBootstrapInput{ManifestPath: manifest(valid + "    - name: acme/web\n")}, "exactly one repository"},
		{"no github section", GitHubBootstrapInput{ManifestPath: manifest("version: 1\n")}, "exactly one repository"},
		{"gitlab section", GitHubBootstrapInput{ManifestPath: manifest(valid + "gitlab:\n  url: https://gitlab.example.com\n  repos:\n    - name: group/project\n")}, "remove the gitlab and forgejo sections"},
		{"glob entry", GitHubBootstrapInput{ManifestPath: manifest(strings.Replace(valid, "acme/api", "acme/*", 1))}, "not the glob"},
		{"other repository", GitHubBootstrapInput{ManifestPath: manifest(valid), Repo: "acme/web"}, `not the requested "acme/web"`},
		{"no inference auth", GitHubBootstrapInput{ManifestPath: manifest(strings.Replace(valid, "defaults:\n  inference:\n    auth: vertex-wif\n", "", 1))}, "no inference authentication selected"},
		{"tag fullsend_ref", GitHubBootstrapInput{ManifestPath: manifest(strings.Replace(valid, bootstrapCommit, "v1.2.3", 1))}, "full lowercase commit SHA"},
		{"unset fullsend_ref", GitHubBootstrapInput{ManifestPath: manifest(strings.Replace(valid, "  fullsend_ref: "+bootstrapCommit+"\n", "", 1))}, "full lowercase commit SHA"},
		{"different commit", GitHubBootstrapInput{ManifestPath: manifest(valid), FullsendRef: strings.Repeat("a", 40)}, "not the requested"},
		{"fork workflows", GitHubBootstrapInput{ManifestPath: manifest(strings.Replace(valid, "  repos:\n", "  fullsend_repo: acme/fullsend\n  repos:\n", 1))}, "resolves fullsend_repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := completeBootstrapClient()
			boot, err := PrepareGitHubBootstrap(context.Background(), client, tt.in)
			require.Error(t, err)
			assert.Nil(t, boot)
			assert.Contains(t, err.Error(), tt.want)
			assert.Empty(t, client.CreatedFiles, "validation writes nothing")
			assert.Empty(t, client.CommittedFiles)
			assert.Empty(t, client.CommittedFilesToBranch)
		})
	}
}

func TestPrepareGitHubBootstrapChecksWorkflowsAtCommit(t *testing.T) {
	t.Run("missing workflow", func(t *testing.T) {
		client := bootstrapClient(bootstrapCommit,
			"reusable-repos-plan.yml", "reusable-repos-preview.yml", "reusable-repos-apply.yml")
		_, err := PrepareGitHubBootstrap(context.Background(), client, vertexBootstrapInput())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing .github/workflows/reusable-repos-drift.yml at "+bootstrapCommit)
	})

	t.Run("workflow only in a subdirectory", func(t *testing.T) {
		client := bootstrapClient(bootstrapCommit,
			"reusable-repos-plan.yml", "reusable-repos-preview.yml", "reusable-repos-apply.yml")
		client.DirContents["fullsend-ai/fullsend/.github/workflows@"+bootstrapCommit] = append(
			client.DirContents["fullsend-ai/fullsend/.github/workflows@"+bootstrapCommit],
			forge.DirectoryEntry{Path: "reusable-repos-drift.yml", Type: "dir"})
		_, err := PrepareGitHubBootstrap(context.Background(), client, vertexBootstrapInput())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing .github/workflows/reusable-repos-drift.yml")
	})

	t.Run("unknown commit", func(t *testing.T) {
		client := bootstrapClient(strings.Repeat("b", 40), "reusable-repos-plan.yml")
		_, err := PrepareGitHubBootstrap(context.Background(), client, vertexBootstrapInput())
		require.Error(t, err)
		assert.True(t, forge.IsNotFound(err))
		assert.Contains(t, err.Error(), "check that the commit exists")
	})

	t.Run("listing fails", func(t *testing.T) {
		client := completeBootstrapClient()
		boom := errors.New("rate limited")
		client.Errors = map[string]error{"ListDirectoryContents": boom}
		_, err := PrepareGitHubBootstrap(context.Background(), client, vertexBootstrapInput())
		require.ErrorIs(t, err, boom)
		assert.Contains(t, err.Error(), "listing .github/workflows at fullsend-ai/fullsend@"+bootstrapCommit)
	})
}

// The final manifest is checked with the validator managed Apply runs after
// merge. These manifests pass every other bootstrap check, so only that
// validator rejects them.
func TestPrepareGitHubBootstrapUsesManagedValidator(t *testing.T) {
	const (
		head = "version: 1\ndefaults:\n  inference:\n    auth: vertex-wif\n"
		tail = "github:\n  fullsend_ref: " + bootstrapCommit + "\n  repos:\n    - name: acme/api\n"
	)
	prepare := func(t *testing.T, manifest string) error {
		t.Helper()
		_, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(),
			GitHubBootstrapInput{ManifestPath: writeBootstrapManifest(t, manifest)})
		return err
	}

	t.Run("legacy issue-tracking keys", func(t *testing.T) {
		err := prepare(t, head+"  config:\n    create_issues:\n      allow_targets:\n        orgs: [acme]\n"+tail)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "would be rejected by managed apply")
	})

	t.Run("accepted manifest also passes the managed validator", func(t *testing.T) {
		boot, err := PrepareGitHubBootstrap(context.Background(), completeBootstrapClient(), vertexBootstrapInput())
		require.NoError(t, err)
		managed := ManagedTarget{Owner: boot.Owner, Repo: boot.Repo, Revision: boot.CommitSHA}
		require.NoError(t, managed.ValidateManifest(boot.Manifest.Content))
	})
}
