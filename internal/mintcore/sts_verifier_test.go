//go:build !js

package mintcore

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/mintcore/mintconsts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeUnsignedJWT(t *testing.T, claims map[string]interface{}) string {
	t.Helper()
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	headerJSON, _ := json.Marshal(header)
	claimsJSON, _ := json.Marshal(claims)
	hB64 := base64.RawURLEncoding.EncodeToString(headerJSON)
	cB64 := base64.RawURLEncoding.EncodeToString(claimsJSON)
	return hB64 + "." + cB64 + ".fakesig"
}

func validClaims() map[string]interface{} {
	now := time.Now()
	return map[string]interface{}{
		"iss":              defaultGitHubOIDCIssuer,
		"aud":              "fullsend-mint",
		"iat":              now.Unix(),
		"exp":              now.Add(10 * time.Minute).Unix(),
		"repository":       "myorg/my-repo",
		"repository_owner": "myorg",
		"job_workflow_ref": "myorg/.fullsend/.github/workflows/dispatch.yml@refs/heads/main",
	}
}

func newTestSTSServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(stsResponse{
			AccessToken: "ya29.test-access-token",
			TokenType:   "Bearer",
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestSTSVerifier(t *testing.T, stsURL string) *STSVerifier {
	t.Helper()
	v, err := NewSTSVerifier(STSVerifierConfig{
		STSURL:             stsURL,
		GCPProjectNum:      "123456",
		WIFPoolName:        "fullsend-pool",
		DefaultWIFProvider: "fullsend-provider",
	})
	require.NoError(t, err)
	return v
}

func TestSTSVerifier_ValidToken(t *testing.T) {
	sts := newTestSTSServer(t)
	v := newTestSTSVerifier(t, sts.URL)

	token := makeUnsignedJWT(t, validClaims())
	claims, err := v.Verify(t.Context(), token)
	require.NoError(t, err)
	assert.Equal(t, "myorg", claims.RepositoryOwner)
	assert.Equal(t, "myorg/my-repo", claims.Repository)
}

func TestSTSVerifier_InvalidFormat(t *testing.T) {
	sts := newTestSTSServer(t)
	v := newTestSTSVerifier(t, sts.URL)

	_, err := v.Verify(t.Context(), "not-a-jwt")
	assert.ErrorContains(t, err, "expected 3 segments")
}

func TestSTSVerifier_WrongIssuer(t *testing.T) {
	sts := newTestSTSServer(t)
	v := newTestSTSVerifier(t, sts.URL)

	c := validClaims()
	c["iss"] = "https://evil.com"
	token := makeUnsignedJWT(t, c)
	_, err := v.Verify(t.Context(), token)
	assert.ErrorContains(t, err, "unexpected issuer")
}

func TestSTSVerifier_WrongAudience(t *testing.T) {
	sts := newTestSTSServer(t)
	v := newTestSTSVerifier(t, sts.URL)

	c := validClaims()
	c["aud"] = "wrong"
	token := makeUnsignedJWT(t, c)
	_, err := v.Verify(t.Context(), token)
	assert.ErrorContains(t, err, "audience mismatch")
}

func TestSTSVerifier_ExpiredToken(t *testing.T) {
	sts := newTestSTSServer(t)
	v := newTestSTSVerifier(t, sts.URL)

	c := validClaims()
	past := time.Now().Add(-10 * time.Minute).Unix()
	c["iat"] = past - 600
	c["exp"] = past
	token := makeUnsignedJWT(t, c)
	_, err := v.Verify(t.Context(), token)
	assert.ErrorContains(t, err, "token expired")
}

// NOTE: BadOrg, BadWorkflowRef tests moved to handler level —
// authorization is now the handler's responsibility.

func TestSTSVerifier_STSFailure(t *testing.T) {
	failSTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer failSTS.Close()

	v := newTestSTSVerifier(t, failSTS.URL)
	token := makeUnsignedJWT(t, validClaims())
	_, err := v.Verify(t.Context(), token)
	assert.ErrorContains(t, err, "STS returned status 403")
	assert.Equal(t, authReasonSTSExchange, authFailureReason(err))
	// STS answered: the token was checked and rejected.
	assert.NotErrorIs(t, err, errOIDCKeysUnavailable)
}

func TestSTSVerifier_AuthFailureReasons(t *testing.T) {
	v := newTestSTSVerifier(t, newTestSTSServer(t).URL)
	for claim, tc := range map[string]struct {
		value  interface{}
		reason string
	}{
		"iss": {"https://evil.example", authReasonIssuerMismatch},
		"aud": {"other", authReasonAudienceMismatch},
		"exp": {time.Now().Add(-time.Hour).Unix(), authReasonTokenExpired},
		"iat": {time.Now().Add(time.Hour).Unix(), authReasonTokenNotYetValid},
	} {
		c := validClaims()
		c[claim] = tc.value
		_, err := v.Verify(t.Context(), makeUnsignedJWT(t, c))
		assert.Equal(t, tc.reason, authFailureReason(err), claim)
	}
}

func TestSTSVerifier_STSUnavailableIsKeysUnavailable(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			failSTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer failSTS.Close()

			v := newTestSTSVerifier(t, failSTS.URL)
			_, err := v.Verify(t.Context(), makeUnsignedJWT(t, validClaims()))
			assert.ErrorIs(t, err, errOIDCKeysUnavailable)
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		failSTS := httptest.NewServer(http.NotFoundHandler())
		failSTS.Close()

		v := newTestSTSVerifier(t, failSTS.URL)
		_, err := v.Verify(t.Context(), makeUnsignedJWT(t, validClaims()))
		assert.ErrorIs(t, err, errOIDCKeysUnavailable)
	})
}

func TestSTSVerifier_STSEmptyToken(t *testing.T) {
	emptySTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(stsResponse{})
	}))
	defer emptySTS.Close()

	v := newTestSTSVerifier(t, emptySTS.URL)
	token := makeUnsignedJWT(t, validClaims())
	_, err := v.Verify(t.Context(), token)
	assert.ErrorContains(t, err, "STS returned empty access token")
}

// NOTE: PerRepoBypassesOrgCheck, NonPerRepoStillRequiresOrg tests moved to
// handler level — authorization is now the handler's responsibility.

func TestNewSTSVerifier_AudienceIsConst(t *testing.T) {
	v, err := NewSTSVerifier(STSVerifierConfig{
		GCPProjectNum:      "123456",
		WIFPoolName:        "pool",
		DefaultWIFProvider: "provider",
	})
	require.NoError(t, err)
	assert.Equal(t, mintconsts.OIDCAudience, v.oidcAudience)
}

func TestSTSVerifier_ResolveWIFProvider(t *testing.T) {
	v, err := NewSTSVerifier(STSVerifierConfig{
		DefaultWIFProvider: "default-provider",
		PerRepoWIFRepos: map[string]bool{
			"myorg/special-repo": true,
			"enrolled/.fullsend": true,
		},
	})
	require.NoError(t, err)

	// .fullsend gets no special treatment: unlisted uses the default
	// provider, listed uses its per-repo provider like any other repo.
	assert.Equal(t, "default-provider", v.resolveWIFProvider("myorg/.fullsend"))
	assert.Equal(t, BuildRepoProviderID("enrolled", ".fullsend"), v.resolveWIFProvider("enrolled/.fullsend"))
	assert.Equal(t, "default-provider", v.resolveWIFProvider("myorg/regular-repo"))
	assert.Equal(t, "gh-myorg-special-repo", v.resolveWIFProvider("myorg/special-repo"))
}

func TestSTSVerifier_STSRequestFormat(t *testing.T) {
	var capturedAud string
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		capturedAud = r.FormValue("audience")
		json.NewEncoder(w).Encode(stsResponse{AccessToken: "tok"})
	}))
	defer sts.Close()

	v := newTestSTSVerifier(t, sts.URL)
	token := makeUnsignedJWT(t, validClaims())
	_, err := v.Verify(t.Context(), token)
	require.NoError(t, err)

	expected := fmt.Sprintf("//iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
		"123456", "fullsend-pool", "fullsend-provider")
	assert.Equal(t, expected, capturedAud)
}
