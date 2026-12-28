package mintcore

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthFailureReason(t *testing.T) {
	assert.Equal(t, authReasonUnknown, authFailureReason(nil))
	assert.Equal(t, authReasonUnknown, authFailureReason(errors.New("plain")))
	assert.Nil(t, withAuthReason(authReasonKeyFetch, nil))

	inner := withAuthReason(authReasonKeyFetch, errors.New("fetching JWKS: boom"))
	assert.Equal(t, "fetching JWKS: boom", inner.Error(), "the reason does not change the message")
	assert.Equal(t, authReasonKeyFetch, authFailureReason(fmt.Errorf("wrapped: %w", inner)))
	outer := withAuthReason(authReasonSTSExchange, inner)
	assert.Equal(t, authReasonSTSExchange, authFailureReason(outer), "the outermost reason wins")
	assert.ErrorIs(t, withAuthReason(authReasonMissingBearer, errOIDCNotAuthenticated), errOIDCNotAuthenticated)
}

// TestVerifyOIDCRequest_AuthFailureReasons checks that each rejection the
// JWKS verifier and the authorization pipeline produce carries a distinct
// reason category, and that verification failures still match
// errOIDCNotAuthenticated so /v1/status can fall through.
func TestVerifyOIDCRequest_AuthFailureReasons(t *testing.T) {
	t.Setenv("PER_REPO_WIF_REPOS", "test-org/test-repo")
	env := newTestOIDCEnv(t, &fakePEMAccessor{})
	now := time.Now()

	badSig := env.signToken(t, nil)
	badSig = badSig[:strings.LastIndex(badSig, ".")+1] + strings.Split(env.signToken(t, map[string]interface{}{"sub": "x"}), ".")[2]

	for _, tc := range []struct {
		name             string
		bearer           string
		reason           string
		notAuthenticated bool
	}{
		{"missing bearer", "", authReasonMissingBearer, true},
		{"malformed", "not-a-jwt", authReasonMalformedToken, true},
		{"issuer", env.signToken(t, map[string]interface{}{"iss": "https://evil.example"}), authReasonIssuerMismatch, true},
		{"audience", env.signToken(t, map[string]interface{}{"aud": "other"}), authReasonAudienceMismatch, true},
		{"expired", env.signToken(t, map[string]interface{}{"exp": now.Add(-time.Hour).Unix()}), authReasonTokenExpired, true},
		{"clock skew", env.signToken(t, map[string]interface{}{"iat": now.Add(time.Hour).Unix()}), authReasonTokenNotYetValid, true},
		{"missing claim", env.signToken(t, map[string]interface{}{"repository": nil}), authReasonMalformedToken, true},
		{"signature", badSig, authReasonSignatureInvalid, true},
		{"not enrolled", env.signToken(t, map[string]interface{}{"repository": "test-org/other"}), authReasonNotEnrolled, false},
		{"workflow ref", env.signToken(t, map[string]interface{}{
			"job_workflow_ref": "evil/repo/.github/workflows/x.yml@refs/heads/main",
		}), authReasonWorkflowRef, false},
		{"missing repository_owner", env.signToken(t, map[string]interface{}{"repository_owner": nil}), authReasonMalformedToken, false},
		{"missing job_workflow_ref", env.signToken(t, map[string]interface{}{"job_workflow_ref": nil}), authReasonMalformedToken, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			_, err := env.handler.verifyOIDCRequest(t.Context(), req)
			require.Error(t, err)
			assert.Equal(t, tc.reason, authFailureReason(err), err.Error())
			assert.Equal(t, tc.notAuthenticated, errors.Is(err, errOIDCNotAuthenticated), err.Error())
		})
	}

	t.Run("key fetch", func(t *testing.T) {
		keyEnv := newTestOIDCEnv(t, &fakePEMAccessor{})
		token := keyEnv.signToken(t, nil)
		keyEnv.server.Close() // discovery and JWKS fetches now fail
		req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		_, err := keyEnv.handler.verifyOIDCRequest(t.Context(), req)
		require.Error(t, err)
		assert.Equal(t, authReasonKeyFetch, authFailureReason(err), err.Error())
		assert.ErrorIs(t, err, errOIDCNotAuthenticated)
	})
}

// captureLog redirects the standard logger for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

// TestHandler_AuthFailureReasonRecorded checks that every 401 path keeps
// the generic body, logs its reason category and records it on the server
// span, without logging or exporting the caller's token.
func TestHandler_AuthFailureReasonRecorded(t *testing.T) {
	collector := newTestCollector(t, http.StatusOK, 0)
	tracer := mustNewTracer(t, collector.server.URL, 0)
	keyFetchErr := withAuthReason(authReasonKeyFetch, errors.New("getting signing key: fetching JWKS: connection refused"))

	for _, tc := range []struct {
		name, method, path, bearer string
		verifierErr                error
		spanName, reason, body     string
	}{
		{"token missing bearer", http.MethodPost, "/v1/token", "", nil,
			"POST /v1/token", authReasonMissingBearer, "missing or invalid Authorization header"},
		{"token key fetch", http.MethodPost, "/v1/token", testCallerJWT(), keyFetchErr,
			"POST /v1/token", authReasonKeyFetch, "authentication failed"},
		{"token untagged verifier error", http.MethodPost, "/v1/token", testCallerJWT(), errors.New("bad"),
			"POST /v1/token", authReasonMalformedToken, "authentication failed"},
		{"status missing bearer", http.MethodGet, "/v1/status", "", nil,
			"GET /v1/status", authReasonMissingBearer, "authentication failed"},
		{"status key fetch", http.MethodGet, "/v1/status", testCallerJWT(), keyFetchErr,
			"GET /v1/status", authReasonKeyFetch, "authentication failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			h := newTracedFullFlowHandler(t, tracer)
			if tc.verifierErr != nil {
				h.oidcVerifier = &fakeOIDCVerifier{err: tc.verifierErr}
			}
			before := len(collector.spans())
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"role":"coder","repos":["test-repo"]}`))
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			h.ServeHTTP(rec, req)

			require.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.body)
			assert.NotContains(t, rec.Body.String(), tc.reason, "the response body stays generic")
			assert.Contains(t, logs.String(), "reason="+tc.reason)
			root := spanByName(collector.spans()[before:], tc.spanName)
			require.NotNil(t, root)
			got, _ := attr(root, authFailureAttr)
			assert.Equal(t, tc.reason, got)
			if tc.bearer != "" {
				assert.NotContains(t, logs.String(), tc.bearer, "the token is not logged")
			}
		})
	}
}

func TestStatusAuth_AuthFailureReasons(t *testing.T) {
	t.Setenv("PER_REPO_WIF_REPOS", "test-org/test-repo")
	env := newTestOIDCEnv(t, &fakePEMAccessor{})

	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+env.signToken(t, map[string]interface{}{"repository": "test-org/other"}))
	_, err := env.handler.authenticateStatus(t.Context(), req)
	assert.EqualError(t, err, "authentication failed")
	assert.Equal(t, authReasonNotEnrolled, authFailureReason(err))

	req = httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+env.signToken(t, map[string]interface{}{"aud": "other"}))
	_, err = env.handler.authenticateStatus(t.Context(), req)
	assert.EqualError(t, err, "authentication failed")
	assert.Equal(t, authReasonAudienceMismatch, authFailureReason(err))
}

func TestBotRole_AuthFailureReasonLogged(t *testing.T) {
	env := newBotRoleEnv(t, botRoleGitHub{}, "review")
	logs := captureLog(t)
	assertBotRoleError(t, postBotRole(t, env, "", botRoleBody), http.StatusUnauthorized, "authentication failed")
	assert.Contains(t, logs.String(), "bot-role authentication failed: reason="+authReasonMissingBearer)
}
