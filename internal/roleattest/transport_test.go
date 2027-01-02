package roleattest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	prototrustroot "github.com/sigstore/protobuf-specs/gen/pb-go/trustroot/v1"
	rekortilespb "github.com/sigstore/rekor-tiles/v2/pkg/generated/protobuf"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestNewServiceTransport_Hardened(t *testing.T) {
	var reached atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
	}))
	defer srv.Close()

	rt, err := newServiceTransport(srv.URL)
	require.NoError(t, err)
	pinned, ok := rt.(*pinnedTransport)
	require.True(t, ok)
	tr, ok := pinned.next.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, tr.Proxy, "environment proxies must be ignored")

	t.Run("loopback address is refused", func(t *testing.T) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		_, err = rt.RoundTrip(req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "blocked")
		assert.Zero(t, reached.Load(), "the request must not reach an internal address")
	})

	t.Run("non-HTTPS endpoint is refused", func(t *testing.T) {
		_, err := newServiceTransport("http://fulcio.example.com")
		require.ErrorIs(t, err, ErrTrust)
		_, err = newServiceTransport("https://")
		require.ErrorIs(t, err, ErrTrust)
	})
}

func TestPinnedTransport_RefusesOtherHostsAndHTTP(t *testing.T) {
	var reached atomic.Int32
	next := roundTripFunc(func(*http.Request) (*http.Response, error) {
		reached.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	rt := &pinnedTransport{host: "rekor.example.com", next: next}

	for _, target := range []string{"https://rekor.example.com/x", "https://REKOR.example.com/x"} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
	}
	require.Equal(t, int32(2), reached.Load())

	for _, target := range []string{"https://internal.example.com/x", "http://rekor.example.com/x", "https://rekor.example.com:8443/x"} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		require.NoError(t, err)
		_, err = rt.RoundTrip(req)
		require.Error(t, err, target)
	}
	assert.Equal(t, int32(2), reached.Load(), "refused requests must not reach the network")
}

func TestServiceHTTPClient_DoesNotFollowRedirects(t *testing.T) {
	var target atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			target.Add(1)
			return
		}
		http.Redirect(w, r, "/target", http.StatusFound)
	}))
	defer srv.Close()

	resp, err := newServiceHTTPClient(srv.Client().Transport).Get(srv.URL + "/redirect")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Zero(t, target.Load())
}

func TestRekorV2Client_Add(t *testing.T) {
	want := &protorekor.TransparencyLogEntry{LogIndex: 7}
	var gotPath, gotAgent string
	status := http.StatusCreated
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAgent = r.URL.Path, r.Header.Get("User-Agent")
		body, err := protojson.Marshal(want)
		require.NoError(t, err)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	c, err := newRekorV2Client(srv.URL, srv.Client().Transport)
	require.NoError(t, err)
	tle, err := c.Add(context.Background(), &rekortilespb.HashedRekordRequestV002{Digest: []byte("d")})
	require.NoError(t, err)
	assert.Equal(t, int64(7), tle.GetLogIndex())
	assert.Equal(t, "/api/v2/log/entries", gotPath)
	assert.Contains(t, gotAgent, "sigstore-go")

	_, err = c.Add(context.Background(), "not an entry")
	require.Error(t, err)

	status = http.StatusServiceUnavailable
	_, err = c.Add(context.Background(), &rekortilespb.HashedRekordRequestV002{Digest: []byte("d")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "503")
}

func TestNewRekorV1Client(t *testing.T) {
	c, err := newRekorV1Client("https://rekor.example.com", http.DefaultTransport)
	require.NoError(t, err)
	assert.NotNil(t, c)
}

// defaultServices gives every Sigstore service a hardened transport: each
// real client built from a signing configuration naming a loopback HTTPS
// server must refuse to dial it. A client wired with http.DefaultTransport
// or without the hardened transport would reach the server.
func TestDefaultServices_UsesHardenedTransports(t *testing.T) {
	var reached atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	keypair, err := sign.NewEphemeralKeypair(nil)
	require.NoError(t, err)
	keyPEM, err := keypair.GetPublicKeyPem()
	require.NoError(t, err)
	pb, err := sign.Bundle(&sign.DSSEData{Data: []byte("{}"), PayloadType: DSSEPayloadType}, keypair, sign.BundleOptions{})
	require.NoError(t, err)

	for _, version := range []uint32{1, 2} {
		t.Run(fmt.Sprintf("rekor v%d", version), func(t *testing.T) {
			start := time.Now().Add(-time.Hour)
			svc := func(v uint32) []root.Service {
				return []root.Service{{URL: srv.URL, MajorAPIVersion: v, ValidityPeriodStart: start}}
			}
			sc, err := root.NewSigningConfig(root.SigningConfigMediaType02,
				svc(1), nil,
				svc(version), root.ServiceConfiguration{Selector: prototrustroot.ServiceSelector_ANY},
				svc(1), root.ServiceConfiguration{Selector: prototrustroot.ServiceSelector_ANY})
			require.NoError(t, err)
			services, err := (&Signer{}).defaultServices(&Trust{SigningConfig: sc}, &transientRecorder{})
			require.NoError(t, err)
			require.Len(t, services.logs, 1)
			require.Len(t, services.timestamps, 1)

			ctx := context.Background()
			_, err = services.certificates.GetCertificate(ctx, keypair, &sign.CertificateProviderOptions{IDToken: testJWT(t, map[string]any{"sub": "repo:acme/widgets", "iss": "https://issuer.example.com"})})
			// The test server's certificate is not trusted, so an unhardened
			// client would also fail: the error must name the blocked
			// address to show the dial itself was refused.
			require.ErrorContains(t, err, "are blocked", "Fulcio")
			err = services.logs[0].GetTransparencyLogEntry(ctx, []byte(keyPEM), pb)
			require.ErrorContains(t, err, "are blocked", "Rekor")
			_, err = services.timestamps[0].GetTimestamp(ctx, []byte("signature"))
			require.ErrorContains(t, err, "are blocked", "timestamp authority")
			assert.Zero(t, reached.Load(), "no service client may reach an internal address")
		})
	}
}
