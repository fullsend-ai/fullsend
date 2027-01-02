package roleattest

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/retry"
)

// Signing failure categories. Every error Sign returns wraps one of them
// or is a transient failure that exhausted its retries. None of them
// carries token material.
var (
	// ErrSigningDisabled: role_attestation.signing is false.
	ErrSigningDisabled = errors.New("role attestation signing is disabled")
	// ErrNoOIDC: the run has no workflow OIDC token request credentials.
	ErrNoOIDC = errors.New("no workflow OIDC credentials")
	// ErrTrust: a trust failure (invalid pin, hash mismatch, unreachable or
	// invalid trust document, invalid TUF metadata).
	ErrTrust = errors.New("sigstore trust configuration unavailable")
	// ErrUnauthorizedWorkflow: the workflow identity fails the token
	// mint's authorization rules.
	ErrUnauthorizedWorkflow = errors.New("workflow is not authorized to sign role attestations")
	// ErrRepositoryNotPublic: the public Sigstore instance needs a public
	// repository and the token does not confirm one.
	ErrRepositoryNotPublic = errors.New("the public Sigstore instance requires a public repository")
	// ErrCertificateMismatch: the issued certificate does not carry the
	// run invocation the statement names.
	ErrCertificateMismatch = errors.New("the issued certificate does not match the role attestation statement")
	// ErrOversized: the encoded bundle exceeds MaxEncodedBundle.
	ErrOversized = errors.New("role attestation bundle exceeds the carrier size limit")
)

// DefaultRetryPolicy is the v1 retry schedule for transient signing
// failures: at most three attempts, about 2 and 4 seconds apart, within 60
// seconds.
var DefaultRetryPolicy = retry.Policy{
	MaxAttempts: 3,
	BaseDelay:   2 * time.Second,
	MaxDelay:    4 * time.Second,
	Window:      60 * time.Second,
}

// serviceTimeout bounds each request to a Sigstore service.
const serviceTimeout = 30 * time.Second

// Signer produces role attestations in the trusted host process.
type Signer struct {
	// Policy is the effective role_attestation configuration, resolved
	// from the target-branch configuration checkout.
	Policy config.RoleAttestationPolicy
	// Tokens fetches the workflow OIDC token.
	Tokens TokenSource
	// Trust loads the Sigstore instance.
	Trust TrustLoader
	// Retry is the transient-failure retry policy.
	Retry retry.Policy

	// services builds the Sigstore clients for one attempt; tests
	// override it.
	services func(t *Trust, rec *transientRecorder) (*services, error)
	// now is the clock used for service selection.
	now func() time.Time
}

// NewSigner returns a Signer for policy that uses the GitHub Actions OIDC
// token endpoint, the default trust loader and the v1 retry policy.
func NewSigner(policy config.RoleAttestationPolicy) *Signer {
	return &Signer{
		Policy: policy,
		Tokens: GitHubActionsTokens{},
		Trust:  DefaultTrustLoader{},
		Retry:  DefaultRetryPolicy,
	}
}

// NewSignerFromConfig resolves the role_attestation block of the
// target-branch configuration r and returns a Signer for it. An invalid
// block is a trust failure.
func NewSignerFromConfig(r config.PerRepoConfigReader) (*Signer, error) {
	policy, err := config.ResolveRoleAttestation(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrust, err)
	}
	return NewSigner(policy), nil
}

// Result is a produced role attestation.
type Result struct {
	// Statement is the signed statement.
	Statement Statement
	// Bundle is the Sigstore bundle JSON.
	Bundle []byte
}

// EncodedBundle returns the standard base64 (padded) encoding of the
// bundle JSON, the form every carrier holds.
func (r *Result) EncodedBundle() string {
	return base64.StdEncoding.EncodeToString(r.Bundle)
}

// Sign attests content c: it loads the trust configuration, obtains a
// workflow OIDC token for the configured Fulcio audience, authorizes the
// workflow with the token mint's rules, builds the statement with the run
// invocation from the token, and signs it with a new ephemeral key through
// Fulcio, the transparency log and any timestamp authority. Transient
// failures are retried under s.Retry; every other failure returns at once.
func (s *Signer) Sign(ctx context.Context, c Content) (*Result, error) {
	if !s.Policy.Signing {
		return nil, ErrSigningDisabled
	}
	policy := s.Retry
	if policy.Window > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, policy.Window)
		defer cancel()
	}
	var (
		trust  *Trust
		st     *Statement
		result *Result
	)
	_, err := retry.Do(ctx, policy, func() error {
		if trust == nil {
			t, err := s.Trust.Load(ctx, s.Policy.Sigstore)
			if err != nil {
				return err
			}
			trust = t
		}
		token, err := s.Tokens.Token(ctx, trust.Audience)
		if err != nil {
			return err
		}
		// Every token is authorized, not just the first: a retry's
		// refreshed token must still pass the issuer, workflow and
		// visibility checks before it can reach Fulcio.
		invocation, err := s.authorizedInvocation(trust, token)
		if err != nil {
			return err
		}
		if st == nil {
			built, err := NewStatement(c, invocation)
			if err != nil {
				return err
			}
			st = &built
		} else if st.Predicate.Run.Invocation != invocation {
			return fmt.Errorf("%w: the refreshed token's run invocation %q differs from the statement's %q", ErrUnauthorizedWorkflow, invocation, st.Predicate.Run.Invocation)
		}
		r, err := s.signOnce(ctx, trust, *st, token)
		if err != nil {
			return err
		}
		result = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// authorizedInvocation authorizes the token's workflow and returns the run
// invocation its claims form.
func (s *Signer) authorizedInvocation(t *Trust, token string) (string, error) {
	claims, err := parseTokenClaims(token)
	if err != nil {
		return "", err
	}
	if err := s.authorize(claims, t); err != nil {
		return "", err
	}
	return runInvocation(t.ServerURL, claims)
}

// authorize applies the token mint's workflow rules to the token claims:
// a non-empty repository owner (AuthorizeToken, with the signing
// repository as its own enrollment), and a workflow hosted by
// fullsend-ai/fullsend or a trusted workflow repository with an allowed
// basename (ValidateWorkflowRef). The issuer must be the configured one,
// and the public instance requires a public repository.
func (s *Signer) authorize(c tokenClaims, t *Trust) error {
	if c.Issuer != t.Issuer {
		return fmt.Errorf("%w: token issuer %q is not the configured issuer %q", ErrUnauthorizedWorkflow, c.Issuer, t.Issuer)
	}
	if c.Repository == "" || c.RepositoryID == "" {
		return fmt.Errorf("%w: token has no repository or repository_id claim", ErrUnauthorizedWorkflow)
	}
	mc := &mintcore.Claims{Repository: c.Repository, RepositoryOwner: c.RepositoryOwner, JobWorkflowRef: c.JobWorkflowRef}
	if err := mintcore.AuthorizeToken(mc, map[string]bool{strings.ToLower(c.Repository): true}); err != nil {
		return fmt.Errorf("%w: %w", ErrUnauthorizedWorkflow, err)
	}
	hosts := make(map[string]bool, len(s.Policy.TrustedWorkflowRepositories))
	for _, repo := range s.Policy.TrustedWorkflowRepositories {
		hosts[strings.ToLower(repo)] = true
	}
	if err := mintcore.ValidateWorkflowRef(c.JobWorkflowRef, hosts, s.Policy.AllowedWorkflowFiles); err != nil {
		return fmt.Errorf("%w: %w", ErrUnauthorizedWorkflow, err)
	}
	if t.Public && c.RepositoryVisibility != "public" {
		return fmt.Errorf("%w: the token does not confirm a public repository; configure role_attestation.sigstore with an alternate instance", ErrRepositoryNotPublic)
	}
	return nil
}

// runInvocation forms the github-actions run invocation URI
// <server>/<owner>/<repo>/actions/runs/<run_id>/attempts/<run_attempt>,
// which Fulcio puts in the certificate from the same claims.
func runInvocation(server string, c tokenClaims) (string, error) {
	if !validDecimalID(c.RunID) || !validDecimalID(c.RunAttempt) {
		return "", fmt.Errorf("%w: token has no valid run_id or run_attempt claim", ErrUnauthorizedWorkflow)
	}
	return strings.TrimRight(server, "/") + "/" + c.Repository + "/actions/runs/" + c.RunID + "/attempts/" + c.RunAttempt, nil
}

// services are the Sigstore clients for one signing attempt.
type services struct {
	certificates    sign.CertificateProvider
	logs            []sign.Transparency
	timestamps      []*sign.TimestampAuthority
	trustedMaterial root.TrustedMaterial
}

// signOnce makes one signing attempt with a new ephemeral key.
func (s *Signer) signOnce(ctx context.Context, t *Trust, st Statement, token string) (*Result, error) {
	payload, err := st.CanonicalJSON()
	if err != nil {
		return nil, err
	}
	rec := &transientRecorder{}
	build := s.services
	if build == nil {
		build = s.defaultServices
	}
	svc, err := build(t, rec)
	if err != nil {
		return nil, err
	}
	keypair, err := sign.NewEphemeralKeypair(nil)
	if err != nil {
		return nil, fmt.Errorf("generating ephemeral key: %w", err)
	}
	pb, err := sign.Bundle(&sign.DSSEData{Data: payload, PayloadType: DSSEPayloadType}, keypair, sign.BundleOptions{
		CertificateProvider:        svc.certificates,
		CertificateProviderOptions: &sign.CertificateProviderOptions{IDToken: token},
		TransparencyLogs:           svc.logs,
		TimestampAuthorities:       svc.timestamps,
		Context:                    ctx,
		TrustedRoot:                svc.trustedMaterial,
	})
	if err != nil {
		return nil, classifySigningError(ctx, err, rec, token)
	}
	if err := checkRunInvocation(&bundle.Bundle{Bundle: pb}, st.Predicate.Run.Invocation); err != nil {
		return nil, err
	}
	data, err := (&bundle.Bundle{Bundle: pb}).MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("encoding bundle: %w", err)
	}
	if base64.StdEncoding.EncodedLen(len(data)) > MaxEncodedBundle {
		return nil, ErrOversized
	}
	return &Result{Statement: st, Bundle: data}, nil
}

// checkRunInvocation requires the issued certificate's Run Invocation URI
// extension (1.3.6.1.4.1.57264.1.21) to equal the statement's
// predicate.run.invocation, so a Fulcio that formats it differently fails
// at signing time rather than producing a bundle a verifier rejects.
func checkRunInvocation(b *bundle.Bundle, invocation string) error {
	content, err := b.VerificationContent()
	if err != nil {
		return fmt.Errorf("%w: reading the issued certificate: %w", ErrCertificateMismatch, err)
	}
	cert := content.Certificate()
	if cert == nil {
		return fmt.Errorf("%w: the bundle has no certificate", ErrCertificateMismatch)
	}
	ext, err := certificate.ParseExtensions(cert.Extensions)
	if err != nil {
		return fmt.Errorf("%w: parsing the certificate extensions: %w", ErrCertificateMismatch, err)
	}
	if ext.RunInvocationURI != invocation {
		return fmt.Errorf("%w: the certificate's Run Invocation URI %q differs from the statement's %q", ErrCertificateMismatch, ext.RunInvocationURI, invocation)
	}
	return nil
}

// defaultServices selects the Fulcio, Rekor and timestamp-authority
// services from the signing configuration. Every endpoint must use HTTPS,
// and at least one transparency log is required.
func (s *Signer) defaultServices(t *Trust, rec *transientRecorder) (*services, error) {
	sc := t.SigningConfig
	if sc == nil {
		return nil, fmt.Errorf("%w: no signing configuration", ErrTrust)
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	fulcio, err := root.SelectService(sc.FulcioCertificateAuthorityURLs(), sign.FulcioAPIVersions, now)
	if err != nil {
		return nil, fmt.Errorf("%w: selecting a Fulcio service: %w", ErrTrust, err)
	}
	logs, err := root.SelectServices(sc.RekorLogURLs(), sc.RekorLogURLsConfig(), sign.RekorAPIVersions, now)
	if err != nil {
		return nil, fmt.Errorf("%w: selecting a transparency log: %w", ErrTrust, err)
	}
	if len(logs) == 0 {
		return nil, fmt.Errorf("%w: the signing configuration names no usable transparency log", ErrTrust)
	}
	var tsas []root.Service
	if len(sc.TimestampAuthorityURLs()) > 0 {
		if tsas, err = root.SelectServices(sc.TimestampAuthorityURLs(), sc.TimestampAuthorityURLsConfig(), sign.TimestampAuthorityAPIVersions, now); err != nil {
			return nil, fmt.Errorf("%w: selecting a timestamp authority: %w", ErrTrust, err)
		}
	}
	// Every endpoint must use HTTPS and gets its own hardened transport,
	// because the endpoints come from the trust document, which pins its
	// contents but not which hosts it names.
	transports := make(map[string]http.RoundTripper)
	for _, svc := range append(append([]root.Service{fulcio}, logs...), tsas...) {
		rt, err := newServiceTransport(svc.URL)
		if err != nil {
			return nil, err
		}
		transports[svc.URL] = rec.wrap(rt)
	}
	out := &services{
		certificates: sign.NewFulcio(&sign.FulcioOptions{
			BaseURL: fulcio.URL, Timeout: serviceTimeout, Transport: transports[fulcio.URL],
		}),
		trustedMaterial: t.TrustedRoot,
	}
	for _, l := range logs {
		opts := &sign.RekorOptions{BaseURL: l.URL, Timeout: serviceTimeout, Version: l.MajorAPIVersion}
		if l.MajorAPIVersion == 2 {
			opts.ClientV2, err = newRekorV2Client(l.URL, transports[l.URL])
		} else {
			opts.Client, err = newRekorV1Client(l.URL, transports[l.URL])
		}
		if err != nil {
			return nil, fmt.Errorf("%w: creating a transparency log client: %w", ErrTrust, err)
		}
		out.logs = append(out.logs, sign.NewRekor(opts))
	}
	for _, ts := range tsas {
		out.timestamps = append(out.timestamps, sign.NewTimestampAuthority(&sign.TimestampAuthorityOptions{
			URL: ts.URL, Timeout: serviceTimeout, Transport: transports[ts.URL],
		}))
	}
	return out, nil
}

// transientRecorder notes whether a Sigstore service answered with a
// network error, HTTP 429 or a 5xx during one attempt. sigstore-go reports
// those statuses only as text, so the transport records them.
type transientRecorder struct{ hit atomic.Bool }

func (r *transientRecorder) wrap(next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(req)
		if err != nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			r.hit.Store(true)
		}
		return resp, err
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// statusError is the shape of go-openapi client errors (the Rekor v1
// client).
type statusError interface {
	IsServerError() bool
	IsCode(code int) bool
}

// classifySigningError marks transient sigstore-go failures retryable and
// removes the token from the error text should a service echo it. ctx is
// the attempt's operation context: once it is done the caller has chosen to
// stop waiting, so nothing is retried. A service client's own timeout
// matches context.DeadlineExceeded too, but with a live ctx it is transient.
func classifySigningError(ctx context.Context, err error, rec *transientRecorder, token string) error {
	msg := err.Error()
	if token != "" && strings.Contains(msg, token) {
		msg = strings.ReplaceAll(msg, token, "[REDACTED]")
	}
	wrapped := fmt.Errorf("signing role attestation: %s", msg)
	var netErr net.Error
	var se statusError
	switch {
	case ctx.Err() != nil, errors.Is(err, context.Canceled):
		// The caller's context ended (or was canceled): its choice to stop
		// waiting, not a transient failure.
		return wrapped
	case rec.hit.Load(),
		errors.As(err, &netErr),
		errors.As(err, &se) && (se.IsServerError() || se.IsCode(http.StatusTooManyRequests)):
		return retry.Retryable(wrapped)
	}
	return wrapped
}
