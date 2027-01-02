package roleattest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/retry"
)

const testWorkflowRef = "acme/fullsend-workflows/.github/workflows/reusable-dispatch.yml@refs/heads/main"

// recordingTokens returns a fixed token and records requested audiences.
type recordingTokens struct {
	token string
	err   error

	mu        sync.Mutex
	audiences []string
}

func (r *recordingTokens) Token(_ context.Context, audience string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.audiences = append(r.audiences, audience)
	if r.err != nil {
		return "", r.err
	}
	return r.token, nil
}

// staticTrust returns a fixed Trust or error, counting loads.
type staticTrust struct {
	trust *Trust
	errs  []error
	loads atomic.Int32
}

func (s *staticTrust) Load(context.Context, *config.SigstoreInstanceConfig) (*Trust, error) {
	n := int(s.loads.Add(1))
	if n <= len(s.errs) {
		return nil, s.errs[n-1]
	}
	return s.trust, nil
}

func testClaims() map[string]any {
	return map[string]any{
		"iss":                   config.GitHubActionsOIDCIssuer,
		"aud":                   "sigstore",
		"repository":            "acme/widgets",
		"repository_id":         "274390431",
		"repository_owner":      "acme",
		"repository_visibility": "public",
		"job_workflow_ref":      testWorkflowRef,
		"run_id":                "12345678901",
		"run_attempt":           "1",
	}
}

func testContent() Content {
	return Content{
		Digest:  "abef3974f72f056f65236f836ec646103e144bbe326bf17a4e0d4e9e9f4426aa",
		Source:  Source{System: "github", Instance: "https://github.com"},
		Target:  Target{Container: "274390431", Entity: &Ref{Kind: EntityChangeProposal, ID: "2468913570"}},
		Kind:    KindCommentCreate,
		Profile: "github.issue_comment.v1",
		Role:    "review",
	}
}

func testPolicy() config.RoleAttestationPolicy {
	return config.RoleAttestationPolicy{
		Signing:                     true,
		TrustedWorkflowRepositories: []string{"acme/fullsend-workflows"},
		AllowedWorkflowFiles:        config.DefaultAllowedWorkflowFiles(),
	}
}

type signerFixture struct {
	pki    *testPKI
	fulcio *fakeFulcio
	tokens *recordingTokens
	trust  *staticTrust
	signer *Signer
}

func newSignerFixture(t *testing.T, claims map[string]any) *signerFixture {
	t.Helper()
	pki := newTestPKI(t)
	f := &signerFixture{
		pki:    pki,
		fulcio: &fakeFulcio{pki: pki, san: "https://github.com/" + testWorkflowRef, iss: config.GitHubActionsOIDCIssuer},
		tokens: &recordingTokens{token: testJWT(t, claims)},
		trust: &staticTrust{trust: &Trust{
			Public: true, Issuer: config.GitHubActionsOIDCIssuer, ServerURL: config.GitHubServerURL,
			Audience: config.DefaultSigstoreAudience, TrustedRoot: pki.trusted,
		}},
	}
	f.signer = &Signer{
		Policy: testPolicy(),
		Tokens: f.tokens,
		Trust:  f.trust,
		Retry:  retry.Policy{MaxAttempts: 3},
		services: func(tr *Trust, rec *transientRecorder) (*services, error) {
			return &services{
				certificates: f.fulcio,
				timestamps: []*sign.TimestampAuthority{sign.NewTimestampAuthority(&sign.TimestampAuthorityOptions{
					URL: pki.tsaURL, Transport: rec.wrap(http.DefaultTransport),
				})},
				trustedMaterial: tr.TrustedRoot,
			}, nil
		},
	}
	return f
}

func TestSign_ProducesVerifiableBundleWithoutToken(t *testing.T) {
	f := newSignerFixture(t, testClaims())
	res, err := f.signer.Sign(context.Background(), testContent())
	require.NoError(t, err)

	// The token went to Fulcio with the Sigstore audience, and nowhere
	// else.
	assert.Equal(t, []string{"sigstore"}, f.tokens.audiences)
	assert.Equal(t, []string{f.tokens.token}, f.fulcio.tokens)
	for _, part := range strings.Split(f.tokens.token, ".") {
		assert.NotContains(t, string(res.Bundle), part)
		assert.NotContains(t, res.EncodedBundle(), part)
	}

	var b bundle.Bundle
	require.NoError(t, b.UnmarshalJSON(res.Bundle))
	assert.Equal(t, BundleMediaType, b.GetMediaType())
	env := b.GetDsseEnvelope()
	require.NotNil(t, env)
	assert.Equal(t, DSSEPayloadType, env.GetPayloadType())
	require.Len(t, env.GetSignatures(), 1)
	payload, err := res.Statement.CanonicalJSON()
	require.NoError(t, err)
	assert.Equal(t, payload, env.GetPayload())

	// The bundle verifies against the trusted root with the workflow
	// identity in the certificate.
	v, err := verify.NewVerifier(f.pki.trusted, verify.WithSignedTimestamps(1))
	require.NoError(t, err)
	id, err := verify.NewShortCertificateIdentity(config.GitHubActionsOIDCIssuer, "", "https://github.com/"+testWorkflowRef, "")
	require.NoError(t, err)
	_, err = v.Verify(&b, verify.NewPolicy(verify.WithoutArtifactUnsafe(), verify.WithCertificateIdentity(id)))
	require.NoError(t, err)

	p := res.Statement.Predicate
	assert.Equal(t, "review", p.Role)
	assert.Equal(t, RunPlatformGitHub, p.Run.Platform)
	assert.Equal(t, "https://github.com/acme/widgets/actions/runs/12345678901/attempts/1", p.Run.Invocation)
	assert.Equal(t, "274390431", p.Target.Container)
	assert.Len(t, p.AttestationID, 32)
}

func TestSign_SigningDisabled(t *testing.T) {
	f := newSignerFixture(t, testClaims())
	f.signer.Policy.Signing = false
	_, err := f.signer.Sign(context.Background(), testContent())
	require.ErrorIs(t, err, ErrSigningDisabled)
	assert.Zero(t, f.trust.loads.Load())
}

// The writer applies the mint's workflow rules: each rejected workflow
// reference is also rejected by mintcore.ValidateWorkflowRef with the same
// configuration, and nothing is sent to Fulcio.
func TestSign_WorkflowAuthorizationMatchesMint(t *testing.T) {
	tests := []struct {
		name    string
		ref     string
		files   []string
		wantErr bool
	}{
		{"trusted host and default file", testWorkflowRef, nil, false},
		{"upstream always trusted", "fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@refs/heads/main", nil, false},
		{"host compared case-insensitively", "ACME/Fullsend-Workflows/.github/workflows/Reusable-Dispatch.yml@v1", nil, false},
		{"untrusted host", "evil/repo/.github/workflows/reusable-dispatch.yml@refs/heads/main", nil, true},
		{"file not allowed", "acme/fullsend-workflows/.github/workflows/other.yml@refs/heads/main", nil, true},
		{"wildcard allows any basename", "acme/fullsend-workflows/.github/workflows/other.yml@refs/heads/main", []string{"*"}, false},
		{"wildcard keeps the location rule", "acme/fullsend-workflows/scripts/other.yml@refs/heads/main", []string{"*"}, true},
		{"wildcard keeps the host rule", "evil/repo/.github/workflows/other.yml@refs/heads/main", []string{"*"}, true},
		{"missing ref", "", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims := testClaims()
			claims["job_workflow_ref"] = tt.ref
			f := newSignerFixture(t, claims)
			if tt.files != nil {
				f.signer.Policy.AllowedWorkflowFiles = tt.files
			}
			_, err := f.signer.Sign(context.Background(), testContent())
			mintErr := mintcore.ValidateWorkflowRef(tt.ref, map[string]bool{"acme/fullsend-workflows": true}, f.signer.Policy.AllowedWorkflowFiles)
			assert.Equal(t, mintErr != nil, tt.wantErr, "mint outcome")
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrUnauthorizedWorkflow)
			assert.Zero(t, f.fulcio.calls())
		})
	}
}

func TestSign_RejectsBadIdentityClaims(t *testing.T) {
	tests := map[string]func(map[string]any){
		"missing owner":         func(c map[string]any) { delete(c, "repository_owner") },
		"missing repository_id": func(c map[string]any) { delete(c, "repository_id") },
		"other issuer":          func(c map[string]any) { c["iss"] = "https://issuer.example.com" },
		"missing run_id":        func(c map[string]any) { delete(c, "run_id") },
		"bad run_attempt":       func(c map[string]any) { c["run_attempt"] = "01" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			claims := testClaims()
			mutate(claims)
			f := newSignerFixture(t, claims)
			_, err := f.signer.Sign(context.Background(), testContent())
			require.ErrorIs(t, err, ErrUnauthorizedWorkflow)
			assert.False(t, retry.IsRetryable(err))
			assert.Zero(t, f.fulcio.calls())
		})
	}
}

func TestSign_PublicInstanceRequiresPublicRepository(t *testing.T) {
	for _, vis := range []string{"private", "internal", ""} {
		t.Run("visibility "+vis, func(t *testing.T) {
			claims := testClaims()
			claims["repository_visibility"] = vis
			f := newSignerFixture(t, claims)
			_, err := f.signer.Sign(context.Background(), testContent())
			require.ErrorIs(t, err, ErrRepositoryNotPublic)
			assert.Zero(t, f.fulcio.calls(), "the token must not reach the public Fulcio")
		})
	}

	t.Run("alternate instance signs a private repository", func(t *testing.T) {
		claims := testClaims()
		claims["repository_visibility"] = "private"
		claims["iss"] = "https://ghes.example.com/_services/token"
		f := newSignerFixture(t, claims)
		f.trust.trust.Public = false
		f.trust.trust.Issuer = "https://ghes.example.com/_services/token"
		f.trust.trust.ServerURL = "https://ghes.example.com"
		f.trust.trust.Audience = "ghes-sigstore"
		f.fulcio.server = "https://ghes.example.com"
		res, err := f.signer.Sign(context.Background(), testContent())
		require.NoError(t, err)
		assert.Equal(t, []string{"ghes-sigstore"}, f.tokens.audiences)
		assert.Equal(t, "https://ghes.example.com/acme/widgets/actions/runs/12345678901/attempts/1", res.Statement.Predicate.Run.Invocation)
	})
}

func TestSign_InvalidContentIsNotRetried(t *testing.T) {
	f := newSignerFixture(t, testClaims())
	c := testContent()
	c.Role = "Not A Role"
	_, err := f.signer.Sign(context.Background(), c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "role")
	assert.Len(t, f.tokens.audiences, 1)
}

func TestSign_RetriesTransientFulcioFailure(t *testing.T) {
	f := newSignerFixture(t, testClaims())
	f.fulcio.errs = []error{&url.Error{Op: "Post", URL: "https://fulcio.example.com", Err: errors.New("connection reset")}}
	_, err := f.signer.Sign(context.Background(), testContent())
	require.NoError(t, err)
	assert.Equal(t, 2, f.fulcio.calls())
	assert.Equal(t, int32(1), f.trust.loads.Load(), "trust is loaded once")
}

func TestSign_TransientRetriesAreBounded(t *testing.T) {
	f := newSignerFixture(t, testClaims())
	transient := &url.Error{Op: "Post", URL: "https://fulcio.example.com", Err: errors.New("timeout")}
	f.fulcio.errs = []error{transient, transient, transient, transient}
	_, err := f.signer.Sign(context.Background(), testContent())
	require.Error(t, err)
	assert.Equal(t, 3, f.fulcio.calls())
}

func TestSign_NonTransientFulcioFailureIsNotRetried(t *testing.T) {
	f := newSignerFixture(t, testClaims())
	f.fulcio.errs = []error{errors.New("Fulcio returned 400: bad token " + f.tokens.token)}
	_, err := f.signer.Sign(context.Background(), testContent())
	require.Error(t, err)
	assert.Equal(t, 1, f.fulcio.calls())
	assert.NotContains(t, err.Error(), f.tokens.token)
	assert.Contains(t, err.Error(), "[REDACTED]")
}

func TestSign_TrustFailures(t *testing.T) {
	t.Run("not retried", func(t *testing.T) {
		f := newSignerFixture(t, testClaims())
		f.trust.errs = []error{ErrTrust}
		_, err := f.signer.Sign(context.Background(), testContent())
		require.ErrorIs(t, err, ErrTrust)
		assert.Equal(t, int32(1), f.trust.loads.Load())
		assert.Empty(t, f.tokens.audiences)
	})
	t.Run("transient retried", func(t *testing.T) {
		f := newSignerFixture(t, testClaims())
		f.trust.errs = []error{retry.Retryable(ErrTrust)}
		_, err := f.signer.Sign(context.Background(), testContent())
		require.NoError(t, err)
		assert.Equal(t, int32(2), f.trust.loads.Load())
	})
}

func TestSign_OIDCFailures(t *testing.T) {
	t.Run("no OIDC environment", func(t *testing.T) {
		f := newSignerFixture(t, testClaims())
		f.signer.Tokens = GitHubActionsTokens{Getenv: func(string) string { return "" }}
		_, err := f.signer.Sign(context.Background(), testContent())
		require.ErrorIs(t, err, ErrNoOIDC)
		assert.Zero(t, f.fulcio.calls())
	})
	t.Run("endpoint outage retried three times", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		f := newSignerFixture(t, testClaims())
		f.signer.Tokens = GitHubActionsTokens{Getenv: testEnv(srv.URL), Client: srv.Client()}
		_, err := f.signer.Sign(context.Background(), testContent())
		require.Error(t, err)
		assert.Equal(t, int32(3), hits.Load())
		assert.Zero(t, f.fulcio.calls())
	})
	t.Run("not a JWT", func(t *testing.T) {
		f := newSignerFixture(t, testClaims())
		f.tokens.token = "opaque-token"
		_, err := f.signer.Sign(context.Background(), testContent())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "opaque-token")
	})
}

func testEnv(requestURL string) func(string) string {
	return func(k string) string {
		switch k {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return requestURL + "/token?api-version=2.0"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "request-credential"
		}
		return ""
	}
}

func TestGitHubActionsTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "bearer request-credential", r.Header.Get("Authorization"))
		assert.Equal(t, "sigstore", r.URL.Query().Get("audience"))
		assert.Equal(t, "2.0", r.URL.Query().Get("api-version"))
		_, _ = w.Write([]byte(`{"value":"the-token"}`))
	}))
	defer srv.Close()

	tok, err := GitHubActionsTokens{Getenv: testEnv(srv.URL), Client: srv.Client()}.Token(context.Background(), "sigstore")
	require.NoError(t, err)
	assert.Equal(t, "the-token", tok)

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer empty.Close()
	_, err = GitHubActionsTokens{Getenv: testEnv(empty.URL), Client: empty.Client()}.Token(context.Background(), "sigstore")
	require.Error(t, err)
}

func TestNewSignerFromConfig(t *testing.T) {
	cfg, err := config.ParsePerRepoConfig([]byte("version: \"1\"\nrole_attestation:\n  trusted_workflow_repositories: [acme/wf]\n"))
	require.NoError(t, err)
	s, err := NewSignerFromConfig(cfg)
	require.NoError(t, err)
	assert.True(t, s.Policy.Signing)
	assert.Equal(t, []string{"acme/wf"}, s.Policy.TrustedWorkflowRepositories)
	assert.Equal(t, DefaultRetryPolicy, s.Retry)

	bad, err := config.ParsePerRepoConfig([]byte("version: \"1\"\nrole_attestation:\n  sigstore:\n    oidc_issuer: https://x\n"))
	require.NoError(t, err)
	_, err = NewSignerFromConfig(bad)
	require.ErrorIs(t, err, ErrTrust)
}

type fakeStatusErr struct{ code int }

func (e fakeStatusErr) Error() string        { return "status" }
func (e fakeStatusErr) IsServerError() bool  { return e.code >= 500 }
func (e fakeStatusErr) IsCode(code int) bool { return e.code == code }

func TestClassifySigningError(t *testing.T) {
	ctx := context.Background()
	rec := &transientRecorder{}
	assert.False(t, retry.IsRetryable(classifySigningError(ctx, errors.New("plain"), rec, "")))
	assert.True(t, retry.IsRetryable(classifySigningError(ctx, fakeStatusErr{503}, rec, "")))
	assert.True(t, retry.IsRetryable(classifySigningError(ctx, fakeStatusErr{429}, rec, "")))
	assert.False(t, retry.IsRetryable(classifySigningError(ctx, fakeStatusErr{400}, rec, "")))
	assert.False(t, retry.IsRetryable(classifySigningError(ctx, context.Canceled, rec, "")))

	// A service client's own timeout matches context.DeadlineExceeded; with a
	// live caller context it is transient.
	assert.True(t, retry.IsRetryable(classifySigningError(ctx, context.DeadlineExceeded, rec, "")))
	assert.True(t, retry.IsRetryable(classifySigningError(ctx, fmt.Errorf("Fulcio: %w", context.DeadlineExceeded), &transientRecorder{}, "")))
	hit := &transientRecorder{}
	hit.hit.Store(true)
	assert.True(t, retry.IsRetryable(classifySigningError(ctx, context.DeadlineExceeded, hit, "")))

	// Once the caller's context is done, nothing is retried, even when a
	// service had already failed during the attempt.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	assert.False(t, retry.IsRetryable(classifySigningError(canceled, context.Canceled, hit, "")))
	expired, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()
	assert.False(t, retry.IsRetryable(classifySigningError(expired, context.DeadlineExceeded, rec, "")))
	assert.False(t, retry.IsRetryable(classifySigningError(expired, fmt.Errorf("Fulcio: %w", context.DeadlineExceeded), hit, "")))

	// A 5xx seen by the recording transport makes a text-only error
	// retryable.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	resp, err := (&http.Client{Transport: rec.wrap(http.DefaultTransport)}).Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.True(t, retry.IsRetryable(classifySigningError(ctx, errors.New("Fulcio returned 502"), rec, "")))
}

// sequenceTokens returns tokens in order, repeating the last one.
type sequenceTokens struct {
	tokens []string
	calls  int
}

func (s *sequenceTokens) Token(context.Context, string) (string, error) {
	i := min(s.calls, len(s.tokens)-1)
	s.calls++
	return s.tokens[i], nil
}

func TestSign_RetryAuthorizesRefreshedToken(t *testing.T) {
	transient := &url.Error{Op: "Post", URL: "https://fulcio.example.com", Err: errors.New("connection reset")}

	t.Run("refreshed token that is no longer public never reaches Fulcio", func(t *testing.T) {
		f := newSignerFixture(t, testClaims())
		private := testClaims()
		private["repository_visibility"] = "private"
		f.signer.Tokens = &sequenceTokens{tokens: []string{testJWT(t, testClaims()), testJWT(t, private)}}
		f.fulcio.errs = []error{transient}
		_, err := f.signer.Sign(context.Background(), testContent())
		require.ErrorIs(t, err, ErrRepositoryNotPublic)
		assert.Equal(t, 1, f.fulcio.calls(), "only the first, public token reaches Fulcio")
	})

	t.Run("refreshed token from another run is rejected", func(t *testing.T) {
		f := newSignerFixture(t, testClaims())
		other := testClaims()
		other["run_id"] = "99999999999"
		f.signer.Tokens = &sequenceTokens{tokens: []string{testJWT(t, testClaims()), testJWT(t, other)}}
		f.fulcio.errs = []error{transient}
		_, err := f.signer.Sign(context.Background(), testContent())
		require.ErrorIs(t, err, ErrUnauthorizedWorkflow)
		assert.Equal(t, 1, f.fulcio.calls())
	})

	t.Run("refreshed token for the same run signs", func(t *testing.T) {
		f := newSignerFixture(t, testClaims())
		f.signer.Tokens = &sequenceTokens{tokens: []string{testJWT(t, testClaims()), testJWT(t, testClaims())}}
		f.fulcio.errs = []error{transient}
		_, err := f.signer.Sign(context.Background(), testContent())
		require.NoError(t, err)
		assert.Equal(t, 2, f.fulcio.calls())
	})
}

// The certificate's Run Invocation URI (1.3.6.1.4.1.57264.1.21) must equal
// the statement's predicate.run.invocation; a mismatch or a missing
// extension fails closed at signing time and is not retried.
func TestSign_RunInvocationMustMatchCertificate(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fakeFulcio)
		match bool
	}{
		{name: "matches", setup: func(*fakeFulcio) {}, match: true},
		{name: "different run", setup: func(f *fakeFulcio) {
			f.invocation = "https://github.com/acme/widgets/actions/runs/99/attempts/1"
		}},
		{name: "different format", setup: func(f *fakeFulcio) {
			f.invocation = "https://github.com/acme/widgets/actions/runs/12345678901"
		}},
		{name: "extension missing", setup: func(f *fakeFulcio) { f.noInvocation = true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSignerFixture(t, testClaims())
			tt.setup(f.fulcio)
			res, err := f.signer.Sign(context.Background(), testContent())
			if tt.match {
				require.NoError(t, err)
				assert.NotEmpty(t, res.Bundle)
				return
			}
			require.ErrorIs(t, err, ErrCertificateMismatch)
			assert.False(t, retry.IsRetryable(err))
			assert.Equal(t, 1, f.fulcio.calls())
		})
	}
}
