package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/compatmatrix"
)

const repoRoot = "../../../../.."

func TestRun_WritesPage(t *testing.T) {
	t.Parallel()

	out := filepath.Join(t.TempDir(), "page.md")
	var stdout bytes.Buffer
	require.NoError(t, run([]string{"-root", repoRoot, "-out", out}, &stdout))
	assert.Contains(t, stdout.String(), "wrote "+out)

	got, err := os.ReadFile(out)
	require.NoError(t, err)
	want, err := compatmatrix.Generate(os.DirFS(repoRoot))
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}

func TestRun_DefaultOutputUnderRoot(t *testing.T) {
	t.Parallel()

	// A root with one feature file, a Makefile and the docs directory: the page goes
	// to <root>/docs/reference/platform-compatibility.md.
	root := t.TempDir()
	features := filepath.Join(root, filepath.FromSlash(compatmatrix.FeaturesDir), "pipeline")
	require.NoError(t, os.MkdirAll(features, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(features, "a.feature"), []byte("Feature: a\n  Scenario: s\n    Given x\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "docs", "reference"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Makefile"), []byte("BEHAVIOUR_CAPABILITIES ?=\n"), 0o644))

	require.NoError(t, run([]string{"-root", root}, &bytes.Buffer{}))
	page, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(compatmatrix.DocPath)))
	require.NoError(t, err)
	assert.Contains(t, string(page), "a.feature#L2")
}

func TestRun_Errors(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	require.Error(t, run([]string{"-bogus"}, &stdout))
	require.NoError(t, run([]string{"-h"}, &stdout))
	require.ErrorContains(t, run([]string{"extra"}, &stdout), "unexpected arguments")
	require.ErrorContains(t, run([]string{"-root", t.TempDir()}, &stdout), "reading Makefile")

	missingDir := filepath.Join(t.TempDir(), "missing", "page.md")
	require.ErrorContains(t, run([]string{"-root", repoRoot, "-out", missingDir}, &stdout), "writing "+missingDir)
}
