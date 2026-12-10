package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/layers"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestValidateVendorFlags(t *testing.T) {
	require.NoError(t, validateVendorFlags(false, "", ""))
	require.NoError(t, validateVendorFlags(true, "", ""))
	require.NoError(t, validateVendorFlags(true, "/tmp/fullsend", ""))
	require.NoError(t, validateVendorFlags(true, "", "/tmp/src"))

	err := validateVendorFlags(false, "/tmp/fullsend", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--fullsend-binary requires --vendor")

	err = validateVendorFlags(false, "", "/tmp/src")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--fullsend-source requires --vendor")
}

func TestInstallCmd_HasFullsendBinaryFlag(t *testing.T) {
	cmd := newInstallCmd()
	flag := cmd.Flags().Lookup("fullsend-binary")
	require.NotNil(t, flag, "expected --fullsend-binary flag")
	assert.Equal(t, "", flag.DefValue)
}

func TestGitHubSetupCmd_HasFullsendBinaryFlag(t *testing.T) {
	cmd := newGitHubSetupCmd()
	flag := cmd.Flags().Lookup("fullsend-binary")
	require.NotNil(t, flag, "expected --fullsend-binary flag")
}

func TestVendorDryRunMessage(t *testing.T) {
	msg := vendorDryRunMessage("/tmp/fullsend", "", layers.VendoredBinaryPathPerRepo)
	assert.Contains(t, msg, "/tmp/fullsend")
	assert.Contains(t, msg, layers.VendoredBinaryPathPerRepo)

	msg = vendorDryRunMessage("/tmp/fullsend", "/tmp/src", layers.VendoredBinaryPathPerRepo)
	assert.Contains(t, msg, "content from /tmp/src")

	msg = vendorDryRunMessage("", "/tmp/src", layers.VendoredBinaryPathPerRepo)
	assert.Contains(t, msg, "Would cross-compile from /tmp/src")

	msg = vendorDryRunMessage("", "", layers.VendoredBinaryPathPerRepo)
	assert.True(t, strings.Contains(msg, "Would cross-compile and upload") ||
		strings.Contains(msg, "Would download release") ||
		strings.Contains(msg, "Would fail: dev CLI"))
}

func TestNopCleanup(t *testing.T) {
	nopCleanup()
}

func TestAppendVendorTreeFiles_Disabled(t *testing.T) {
	files := []forge.TreeFile{{Path: "shim.yaml", Content: []byte("x")}}
	out, count, cleanup, err := appendVendorTreeFiles(context.Background(), forge.NewFakeClient(), ui.New(nil), "org", "my-repo", files, false, "", "")
	defer cleanup()
	require.NoError(t, err)
	assert.Equal(t, files, out)
	assert.Equal(t, 0, count)
}

func TestAppendVendorTreeFiles_Enabled(t *testing.T) {
	exe := amd64VendorBinary(t)

	files := []forge.TreeFile{{Path: "shim.yaml", Content: []byte("x")}}
	var buf strings.Builder
	out, count, cleanup, err := appendVendorTreeFiles(context.Background(), forge.NewFakeClient(), ui.New(&buf), "org", "my-repo", files, true, exe, "")
	defer cleanup()
	require.NoError(t, err)
	assert.Greater(t, len(out), len(files))
	assert.Greater(t, count, 0)
}

func TestAppendVendorTreeFiles_InvalidBinary(t *testing.T) {
	files := []forge.TreeFile{{Path: "shim.yaml", Content: []byte("x")}}
	_, _, cleanup, err := appendVendorTreeFiles(context.Background(), forge.NewFakeClient(), ui.New(&strings.Builder{}), "org", "my-repo", files, true, "/nonexistent/fullsend", "")
	defer cleanup()
	require.Error(t, err)
}

func TestApplyDeprecatedVendorBinaryFlag(t *testing.T) {
	cmd := newInstallCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--vendor-fullsend-binary"}))

	var vendor bool
	applyDeprecatedVendorBinaryFlag(cmd, &vendor)
	assert.True(t, vendor)
}

func TestPrepareVendorFiles_ExplicitBinary(t *testing.T) {
	exe := amd64VendorBinary(t)

	bundle, cleanup, err := prepareVendorFiles(context.Background(), forge.NewFakeClient(), ui.New(&strings.Builder{}), "org", "my-repo", exe, "")
	require.NoError(t, err)
	assert.Greater(t, bundle.assetCount, 0)
	assert.NotEmpty(t, bundle.files)

	var binFile *forge.TreeFile
	for i := range bundle.files {
		if bundle.files[i].Path == layers.VendoredBinaryPathPerRepo {
			binFile = &bundle.files[i]
			break
		}
	}
	require.NotNil(t, binFile, "vendored binary tree entry")
	assert.Equal(t, ".fullsend/bin/fullsend.gz", binFile.Path)
	assert.Equal(t, "100644", binFile.Mode)
	require.NotEmpty(t, binFile.LocalPath)
	assert.NotEqual(t, exe, binFile.LocalPath, "the upload must be the compressed copy, not the raw binary")
	assert.Empty(t, binFile.Content, "binary must not be buffered in TreeFile.Content")

	compressed, err := os.ReadFile(binFile.LocalPath)
	require.NoError(t, err)
	raw, err := os.ReadFile(exe)
	require.NoError(t, err)
	assert.Equal(t, raw, gunzipVendoredBinary(t, compressed), "the compressed upload must decompress to the provided binary")

	var legacyDelete bool
	for _, f := range bundle.files {
		if f.Path == layers.LegacyVendoredBinaryPathPerRepo {
			assert.True(t, f.Delete, "the legacy uncompressed binary path must only be deleted")
			legacyDelete = true
		}
	}
	assert.True(t, legacyDelete, "the bundle must delete the legacy uncompressed binary")

	manifest := findTreeFile(t, bundle.files, ".fullsend/vendor-manifest.yaml")
	assert.Contains(t, string(manifest.Content), "binary_path: .fullsend/bin/fullsend.gz")

	gzPath := binFile.LocalPath
	cleanup()
	_, statErr := os.Stat(gzPath)
	assert.True(t, os.IsNotExist(statErr), "cleanup must remove the compressed temp copy")
}

func findTreeFile(t *testing.T, files []forge.TreeFile, path string) forge.TreeFile {
	t.Helper()
	for _, f := range files {
		if f.Path == path {
			return f
		}
	}
	t.Fatalf("tree file %s not found", path)
	return forge.TreeFile{}
}

// gunzipVendoredBinary decompresses a vendored .fullsend/bin/fullsend.gz.
func gunzipVendoredBinary(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)
	return out
}

func TestPrepareVendorFiles_InvalidExplicitBinary(t *testing.T) {
	_, cleanup, err := prepareVendorFiles(context.Background(), forge.NewFakeClient(), ui.New(&strings.Builder{}), "org", "my-repo", "/nonexistent/fullsend", "")
	require.Error(t, err)
	cleanup()
	assert.Contains(t, err.Error(), "validating --fullsend-binary")
}
