package roleattest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/go-openapi/runtime"
	httptransport "github.com/go-openapi/runtime/client"
	"github.com/go-openapi/strfmt"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	rekortilespb "github.com/sigstore/rekor-tiles/v2/pkg/generated/protobuf"
	rekorclient "github.com/sigstore/rekor/pkg/generated/client"
	"github.com/sigstore/rekor/pkg/util"
	"github.com/sigstore/sigstore-go/pkg/sign"
	sigstoreutil "github.com/sigstore/sigstore-go/pkg/util"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/fullsend-ai/fullsend/internal/repos"
)

// maxRekorV2Response bounds a Rekor v2 response body.
const maxRekorV2Response = 10 << 20

// newServiceTransport returns the transport for one Sigstore service
// endpoint taken from the signing configuration (go-code.md "Secure HTTP
// clients"): no environment proxy, and every connection resolved and
// checked against internal and reserved addresses (repos.SafeDialContext
// dials a validated IP while the request keeps its host name, so SNI and
// certificate checks still apply). The transport serves only HTTPS
// requests to the endpoint's own host, so a redirect to another host or
// to plain HTTP fails. A private Sigstore instance on an internal address
// is not reachable by design; the Role attestation v1 spec ("Alternate
// Sigstore instance") and docs/reference/config-reference.md document the
// public-address requirement.
func newServiceTransport(endpoint string) (http.RoundTripper, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("%w: Sigstore service endpoint %q must use HTTPS", ErrTrust, endpoint)
	}
	return &pinnedTransport{
		host: u.Host,
		next: &http.Transport{
			Proxy:               nil,
			DialContext:         repos.SafeDialContext(&net.Dialer{Timeout: 10 * time.Second}, false),
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   true,
		},
	}, nil
}

// pinnedTransport sends only HTTPS requests for one host.
type pinnedTransport struct {
	host string
	next http.RoundTripper
}

func (t *pinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Host, t.host) {
		return nil, fmt.Errorf("request to %s://%s refused: only HTTPS requests to %s are allowed", req.URL.Scheme, req.URL.Host, t.host)
	}
	return t.next.RoundTrip(req)
}

// newServiceHTTPClient returns a client over rt that follows no redirects
// and gives up after serviceTimeout.
func newServiceHTTPClient(rt http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: rt,
		Timeout:   serviceTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// userAgentTransport sets the User-Agent header the sigstore-go and Rekor
// clients set on their own requests.
type userAgentTransport struct{ next http.RoundTripper }

func (t userAgentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("User-Agent", sigstoreutil.ConstructUserAgent())
	return t.next.RoundTrip(req)
}

// newRekorV1Client builds the Rekor v1 API client over rt. It mirrors
// the Rekor library's own client, which accepts no transport.
func newRekorV1Client(rawURL string, rt http.RoundTripper) (sign.RekorClient, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Path == "" {
		u.Path = rekorclient.DefaultBasePath
	}
	transport := httptransport.NewWithClient(u.Host, u.Path, []string{u.Scheme}, newServiceHTTPClient(userAgentTransport{rt}))
	transport.Consumers["application/json"] = runtime.JSONConsumer()
	transport.Consumers["application/x-pem-file"] = runtime.TextConsumer()
	transport.Producers["application/json"] = runtime.JSONProducer()

	return rekorclient.New(transport, rekorFormats()).Entries, nil
}

// rekorFormats returns the format registry of the Rekor v1 clients. It is
// built once per process and kept private: the Rekor library registers
// signedCheckpoint in the process-global strfmt.Default on every client it
// builds, which this package avoids so concurrent signers never write the
// shared registry.
var rekorFormats = sync.OnceValue(func() strfmt.Registry {
	registry := strfmt.NewFormats()
	registry.Add("signedCheckpoint", &util.SignedNote{}, util.SignedCheckpointValidator)
	return registry
})

// rekorV2Client writes entries to a Rekor v2 log over a caller-supplied
// transport. The Rekor v2 library client accepts none.
type rekorV2Client struct {
	baseURL *url.URL
	client  *http.Client
}

func newRekorV2Client(rawURL string, rt http.RoundTripper) (sign.RekorV2Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	return &rekorV2Client{baseURL: u, client: newServiceHTTPClient(userAgentTransport{rt})}, nil
}

// Add uploads a hashedrekord entry and returns the log's entry for it.
func (c *rekorV2Client) Add(ctx context.Context, entry any) (*protorekor.TransparencyLogEntry, error) {
	e, ok := entry.(*rekortilespb.HashedRekordRequestV002)
	if !ok {
		return nil, fmt.Errorf("unsupported entry type: %T", entry)
	}
	payload, err := protojson.Marshal(&rekortilespb.CreateEntryRequest{
		Spec: &rekortilespb.CreateEntryRequest_HashedRekordRequestV002{HashedRekordRequestV002: e},
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}
	endpoint := *c.baseURL
	endpoint.Path = path.Join(endpoint.Path, "/api/v2/log/entries")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("getting response: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRekorV2Response))
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("unexpected response: %d %s", resp.StatusCode, body)
	}
	var tle protorekor.TransparencyLogEntry
	if err := protojson.Unmarshal(body, &tle); err != nil {
		return nil, fmt.Errorf("unmarshaling response body: %w", err)
	}
	return &tle, nil
}
