package roleattest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"time"

	prototrustroot "github.com/sigstore/protobuf-specs/gen/pb-go/trustroot/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/theupdateframework/go-tuf/v2/metadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/retry"
)

// ClientTrustConfigMediaType is the only ClientTrustConfig media type v1
// accepts.
const ClientTrustConfigMediaType = "application/vnd.dev.sigstore.clienttrustconfig.v0.1+json"

// maxTrustDocument bounds the size of a fetched ClientTrustConfig.
const maxTrustDocument = 4 << 20

// Trust is the Sigstore instance a writer signs with: the trust material
// that verifies bundles, the signing configuration that names the service
// endpoints, and the workflow identity provider values.
type Trust struct {
	// Public reports whether this is the public Sigstore instance, which
	// requires a public repository.
	Public bool
	// Issuer is the OIDC issuer that certificates must carry; ServerURL the
	// run platform's web base URL; Audience the Fulcio audience.
	Issuer    string
	ServerURL string
	Audience  string
	// TrustedRoot verifies bundles; SigningConfig names the Fulcio, Rekor
	// and timestamp-authority endpoints.
	TrustedRoot   root.TrustedMaterial
	SigningConfig *root.SigningConfig
}

// TrustLoader loads the Sigstore instance that inst selects (nil selects
// the public instance). Failures wrap ErrTrust; transient ones are also
// marked retry.Retryable.
type TrustLoader interface {
	Load(ctx context.Context, inst *config.SigstoreInstanceConfig) (*Trust, error)
}

// DefaultTrustLoader loads the public instance through the TUF root that
// sigstore-go embeds, and an alternate instance from its SHA-pinned
// ClientTrustConfig URL.
type DefaultTrustLoader struct {
	// Client fetches alternate ClientTrustConfig documents; nil uses an
	// SSRF-hardened client (no proxy, internal addresses blocked, no
	// redirects, 30-second timeout).
	Client *http.Client
	// TUFOptions returns the TUF client options for the public instance;
	// nil uses tuf.DefaultOptions.
	TUFOptions func() *tuf.Options
}

// Load implements TrustLoader.
func (l DefaultTrustLoader) Load(ctx context.Context, inst *config.SigstoreInstanceConfig) (*Trust, error) {
	if inst == nil {
		return l.loadPublic(ctx)
	}
	return l.loadAlternate(ctx, inst)
}

// loadPublic fetches the public trusted root and signing configuration
// through TUF. The cache under ~/.sigstore is used when it works; an
// unusable cache (for example a read-only home) falls back to no cache.
func (l DefaultTrustLoader) loadPublic(ctx context.Context) (*Trust, error) {
	client, err := tuf.New(l.tufOptions(ctx, false))
	if err != nil {
		var pathErr *fs.PathError
		if !errors.As(err, &pathErr) || ctx.Err() != nil {
			return nil, trustError(ctx, "loading the public Sigstore TUF repository", err)
		}
		if client, err = tuf.New(l.tufOptions(ctx, true)); err != nil {
			return nil, trustError(ctx, "loading the public Sigstore TUF repository", err)
		}
	}
	tr, err := root.GetTrustedRoot(client)
	if err != nil {
		return nil, trustError(ctx, "loading the public Sigstore trusted root", err)
	}
	sc, err := root.GetSigningConfig(client)
	if err != nil {
		return nil, trustError(ctx, "loading the public Sigstore signing configuration", err)
	}
	return &Trust{
		Public:        true,
		Issuer:        config.GitHubActionsOIDCIssuer,
		ServerURL:     config.GitHubServerURL,
		Audience:      config.DefaultSigstoreAudience,
		TrustedRoot:   tr,
		SigningConfig: sc,
	}, nil
}

// contextDoer binds every request to ctx, because the TUF fetcher builds
// its requests without one.
type contextDoer struct {
	ctx    context.Context
	client *http.Client
}

func (c contextDoer) Do(req *http.Request) (*http.Response, error) {
	return c.client.Do(req.WithContext(c.ctx))
}

func (l DefaultTrustLoader) tufOptions(ctx context.Context, noCache bool) *tuf.Options {
	newOpts := l.TUFOptions
	if newOpts == nil {
		newOpts = tuf.DefaultOptions
	}
	opts := newOpts()
	f, ok := opts.Fetcher.(*fetcher.DefaultFetcher)
	if !ok {
		f = fetcher.NewDefaultFetcher()
	}
	f.SetHTTPClient(contextDoer{ctx: ctx, client: &http.Client{Timeout: 30 * time.Second}})
	opts = opts.WithFetcher(f)
	if noCache {
		opts = opts.WithDisableLocalCache()
	}
	return opts
}

// loadAlternate fetches the pinned ClientTrustConfig document, checks its
// hash, and reads the trusted root and the signing configuration from it.
func (l DefaultTrustLoader) loadAlternate(ctx context.Context, inst *config.SigstoreInstanceConfig) (*Trust, error) {
	fetchURL, wantHash, err := config.ParseClientTrustConfigURL(inst.ClientTrustConfig)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrust, err)
	}
	if inst.OIDCIssuer == "" || inst.OIDCAudience == "" || inst.ServerURL == "" {
		return nil, fmt.Errorf("%w: role_attestation.sigstore is incomplete; resolve it with config.ResolveRoleAttestation", ErrTrust)
	}
	data, err := l.fetch(ctx, fetchURL)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != wantHash {
		return nil, fmt.Errorf("%w: role_attestation.sigstore.client_trust_config does not match its #sha256= pin", ErrTrust)
	}
	tr, sc, err := ParseClientTrustConfig(data)
	if err != nil {
		return nil, err
	}
	return &Trust{
		Issuer:        inst.OIDCIssuer,
		ServerURL:     inst.ServerURL,
		Audience:      inst.OIDCAudience,
		TrustedRoot:   tr,
		SigningConfig: sc,
	}, nil
}

// newTrustHTTPClient returns the client for a config-derived
// ClientTrustConfig URL (go-code.md "Secure HTTP clients"): no environment
// proxy, every connection resolved and checked against internal and
// reserved addresses (repos.SafeDialContext dials a validated IP while the
// request keeps its host name, so SNI and certificate checks still apply),
// a timeout, and no redirects, so a redirect can neither reach another
// host nor downgrade to HTTP. loadAlternate refuses a non-HTTPS URL before
// the request.
func newTrustHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy:       nil,
			DialContext: repos.SafeDialContext(&net.Dialer{Timeout: 10 * time.Second}, false),
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// fetch GETs an HTTPS document. Network errors, 429 and 5xx are retryable;
// every failure wraps ErrTrust.
func (l DefaultTrustLoader) fetch(ctx context.Context, fetchURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: building the client_trust_config request: %w", ErrTrust, err)
	}
	client := l.Client
	if client == nil {
		client = newTrustHTTPClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, retry.Retryable(fmt.Errorf("%w: fetching client_trust_config: %w", ErrTrust, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("%w: fetching client_trust_config returned HTTP %d", ErrTrust, resp.StatusCode)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return nil, retry.Retryable(err)
		}
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTrustDocument+1))
	if err != nil {
		return nil, retry.Retryable(fmt.Errorf("%w: reading client_trust_config: %w", ErrTrust, err))
	}
	if len(data) > maxTrustDocument {
		return nil, fmt.Errorf("%w: client_trust_config exceeds %d bytes", ErrTrust, maxTrustDocument)
	}
	return data, nil
}

// ParseClientTrustConfig reads a Sigstore ClientTrustConfig document. A
// writer needs both members: a document without a TrustedRoot or a
// SigningConfig is invalid. Errors wrap ErrTrust.
func ParseClientTrustConfig(data []byte) (*root.TrustedRoot, *root.SigningConfig, error) {
	var ctc prototrustroot.ClientTrustConfig
	if err := protojson.Unmarshal(data, &ctc); err != nil {
		return nil, nil, fmt.Errorf("%w: client_trust_config is not a valid ClientTrustConfig document: %w", ErrTrust, err)
	}
	if ctc.GetMediaType() != ClientTrustConfigMediaType {
		return nil, nil, fmt.Errorf("%w: client_trust_config media type must be %s", ErrTrust, ClientTrustConfigMediaType)
	}
	if ctc.GetTrustedRoot() == nil {
		return nil, nil, fmt.Errorf("%w: client_trust_config has no trustedRoot", ErrTrust)
	}
	if ctc.GetSigningConfig() == nil {
		return nil, nil, fmt.Errorf("%w: client_trust_config has no signingConfig", ErrTrust)
	}
	tr, err := root.NewTrustedRootFromProtobuf(ctc.GetTrustedRoot())
	if err != nil {
		return nil, nil, fmt.Errorf("%w: client_trust_config trustedRoot: %w", ErrTrust, err)
	}
	sc, err := root.NewSigningConfigFromProtobuf(ctc.GetSigningConfig())
	if err != nil {
		return nil, nil, fmt.Errorf("%w: client_trust_config signingConfig: %w", ErrTrust, err)
	}
	return tr, sc, nil
}

// trustError wraps a TUF failure in ErrTrust, marking network errors and
// HTTP 429 or 5xx responses retryable. Once ctx is done the caller has
// chosen to stop waiting, so nothing is retried; a client's own timeout
// matches context.DeadlineExceeded too, but with a live ctx it is transient.
func trustError(ctx context.Context, what string, err error) error {
	wrapped := fmt.Errorf("%w: %s: %w", ErrTrust, what, err)
	var httpErr *metadata.ErrDownloadHTTP
	var netErr net.Error
	switch {
	case ctx.Err() != nil, errors.Is(err, context.Canceled):
		// The caller's context ended (or was canceled): its choice to stop
		// waiting, not a transient failure.
		return wrapped
	case errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode >= 500):
		return retry.Retryable(wrapped)
	case errors.As(err, &netErr):
		return retry.Retryable(wrapped)
	}
	return wrapped
}
