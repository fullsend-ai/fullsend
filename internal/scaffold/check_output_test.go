package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// draft202012Schema distinguishes Draft 2020-12 from older drafts: under
// 2020-12 "prefixItems" types the first element and "items" the rest, while
// an older draft ignores "prefixItems" and applies "items" to every element.
const draft202012Schema = `{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "array",
 "prefixItems": [{"type": "string"}], "items": {"type": "integer"}}`

// runCheckOutput runs fullsend-check-output on instance against
// draft202012Schema. When pythonPath is set it is put on PYTHONPATH so a
// stub jsonschema there shadows the host's. It returns the combined output
// and the run error.
func runCheckOutput(t *testing.T, instance, pythonPath string) (string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	_, err = exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not on PATH")
	}

	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "schema.json")
	require.NoError(t, os.WriteFile(schemaPath, []byte(draft202012Schema), 0o600))
	candidate := filepath.Join(dir, "agent-result.json")
	require.NoError(t, os.WriteFile(candidate, []byte(instance), 0o600))

	cmd := exec.Command(bash, filepath.Join("fullsend-repo", "scripts", "fullsend-check-output"), candidate)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"FULLSEND_OUTPUT_SCHEMA=" + schemaPath,
		"PYTHONDONTWRITEBYTECODE=1",
	}
	if pythonPath != "" {
		cmd.Env = append(cmd.Env, "PYTHONPATH="+pythonPath)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// writeStubJSONSchema writes a stub jsonschema distribution at version into a
// new directory and returns it. The stub defines Draft202012Validator only
// when withDraft202012 is set; an empty version writes a package that fails
// to import.
func writeStubJSONSchema(t *testing.T, version string, withDraft202012 bool) string {
	t.Helper()
	site := t.TempDir()
	pkgDir := filepath.Join(site, "jsonschema")
	require.NoError(t, os.Mkdir(pkgDir, 0o700))
	initSrc := "raise ImportError('jsonschema is not installed')\n"
	if version != "" {
		initSrc = "__version__ = '" + version + "'\n"
		if withDraft202012 {
			initSrc += "Draft202012Validator = object\n"
		}
		distDir := filepath.Join(site, "jsonschema-"+version+".dist-info")
		require.NoError(t, os.Mkdir(distDir, 0o700))
		meta := "Metadata-Version: 2.1\nName: jsonschema\nVersion: " + version + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(distDir, "METADATA"), []byte(meta), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "__init__.py"), []byte(initSrc), 0o600))
	return site
}

func TestCheckOutputRequiresDraft202012JSONSchema(t *testing.T) {
	const minimum = "jsonschema 4.18.0 or later"

	t.Run("jsonschema without Draft202012Validator fails naming the minimum", func(t *testing.T) {
		out, err := runCheckOutput(t, `["a", 2]`, writeStubJSONSchema(t, "3.2.0", false))
		require.Error(t, err, out)
		assert.Contains(t, out, "FAIL: python3 jsonschema 3.2.0 is too old")
		assert.Contains(t, out, minimum)
		assert.NotContains(t, out, "PASS")
	})

	t.Run("jsonschema below the 4.18.0 floor fails naming the minimum", func(t *testing.T) {
		out, err := runCheckOutput(t, `["a", 2]`, writeStubJSONSchema(t, "4.17.3", true))
		require.Error(t, err, out)
		assert.Contains(t, out, "FAIL: python3 jsonschema 4.17.3 is too old")
		assert.Contains(t, out, minimum)
	})

	t.Run("missing jsonschema still reports it is not installed", func(t *testing.T) {
		out, err := runCheckOutput(t, `["a", 2]`, writeStubJSONSchema(t, "", false))
		require.Error(t, err, out)
		assert.Contains(t, out, "FAIL: python3 jsonschema package is not installed")
	})

	t.Run("supported jsonschema validates Draft 2020-12", func(t *testing.T) {
		probe := exec.Command("python3", "-c", `import importlib.metadata as m, re, sys, jsonschema; jsonschema.Draft202012Validator; v = re.match(r"(\d+)\.(\d+)", m.version("jsonschema")); sys.exit(0 if v and (int(v[1]), int(v[2])) >= (4, 18) else 1)`)
		if err := probe.Run(); err != nil {
			t.Skip("host python3 has no jsonschema 4.18.0 or later")
		}
		out, err := runCheckOutput(t, `["a", 2]`, "")
		require.NoError(t, err, out)
		assert.Contains(t, out, "PASS: output validated against schema")

		out, err = runCheckOutput(t, `[1]`, "")
		require.Error(t, err, out)
		assert.Contains(t, out, "FAIL:")
		assert.NotContains(t, out, "too old")
	})
}
