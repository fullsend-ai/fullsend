package security

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registerTestRuntimeSecrets makes the process-wide runtime secret registry
// hold exactly values for the test and empties it afterwards. It fails if the
// registry is not empty at the start, which catches a leaked registration.
func registerTestRuntimeSecrets(t *testing.T, values ...string) {
	t.Helper()
	require.Empty(t, runtimeSecretSnapshot(), "the runtime secret registry must be empty at the start of a test; an earlier test leaked a registration")
	resetRuntimeSecrets()
	t.Cleanup(resetRuntimeSecrets)
	for _, value := range values {
		require.True(t, RegisterRuntimeSecret(value))
	}
}

func TestSecretRedactor_RuntimeSecrets(t *testing.T) {
	const token = "opaque-token-value-with-no-known-prefix-$1"
	registerTestRuntimeSecrets(t, token)

	assert.True(t, RegisterRuntimeSecret(token), "idempotent")
	assert.False(t, RegisterRuntimeSecret("short"), "below the minimum length: refused")
	assert.Len(t, runtimeSecretSnapshot(), 1)

	r := NewSecretRedactor()
	res := r.Scan("Authorization: Bearer " + token + " and again " + token + " short short")
	assert.False(t, res.Safe)
	assert.NotContains(t, res.Sanitized, token)
	assert.Contains(t, res.Sanitized, "short short", "values under the minimum length are never masked")
	assert.Equal(t, "Authorization: Bearer *** and again *** short short", res.Sanitized, "masked whole, no prefix")
	if assert.Len(t, res.Findings, 1, "one finding per unique secret, not per occurrence") {
		assert.Equal(t, "runtime_secret", res.Findings[0].Name)
		assert.Equal(t, "critical", res.Findings[0].Severity)
		assert.NotContains(t, res.Findings[0].Detail, token)
	}

	clean := r.Scan("nothing to see")
	assert.True(t, clean.Safe)
	assert.Empty(t, clean.Sanitized)
}

// A shorter value that is a substring of a longer one, registered first,
// must not leave part of the longer value visible.
func TestSecretRedactor_RuntimeSecretsLongestFirst(t *testing.T) {
	registerTestRuntimeSecrets(t, "opaqueAA", "opaqueAABBBBBBBB")

	res := NewSecretRedactor().Scan("token opaqueAABBBBBBBB and opaqueAA")
	assert.Equal(t, "token *** and ***", res.Sanitized)
}

// TestSecretRedactorPrivateRuntimeSecrets checks that isolated pipelines can
// use fixture values without registering them for other callers.
func TestSecretRedactorPrivateRuntimeSecrets(t *testing.T) {
	values := []string{"sampleAA", "sampleAABBBBBBBB", "tiny"}
	redactor := NewSecretRedactorWithRuntimeSecrets(values...)
	values[1] = "otherExample"
	const fixture = "sampleAABBBBBBBB tiny otherExample"
	if got := redactor.Scan(fixture).Sanitized; got != "*** tiny otherExample" {
		t.Fatalf("private literal set: got %q", got)
	}
	if got := NewSecretRedactor().Scan(fixture); len(got.Findings) != 0 {
		t.Fatalf("private values affected the default redactor: %+v", got.Findings)
	}
}
