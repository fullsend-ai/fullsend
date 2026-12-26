package roleattest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	prototrustroot "github.com/sigstore/protobuf-specs/gen/pb-go/trustroot/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/theupdateframework/go-tuf/v2/metadata"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/retry"
)

func testSigningConfig(t *testing.T, fulcioURL, rekorURL, tsaURL string) *root.SigningConfig {
	t.Helper()
	start := time.Now().Add(-time.Hour)
	svc := func(u string) []root.Service {
		if u == "" {
			return nil
		}
		return []root.Service{{URL: u, MajorAPIVersion: 1, ValidityPeriodStart: start}}
	}
	sc, err := root.NewSigningConfig(root.SigningConfigMediaType02,
		svc(fulcioURL), nil,
		svc(rekorURL), root.ServiceConfiguration{Selector: prototrustroot.ServiceSelector_ANY},
		svc(tsaURL), root.ServiceConfiguration{Selector: prototrustroot.ServiceSelector_ANY})
	require.NoError(t, err)
	return sc
}

// clientTrustConfig returns a ClientTrustConfig document; empty members
// are left out.
func clientTrustConfig(t *testing.T, mediaType string, tr *root.TrustedRoot, sc *root.SigningConfig) []byte {
	t.Helper()
	doc := map[string]any{"mediaType": mediaType}
	if tr != nil {
		raw, err := tr.MarshalJSON()
		require.NoError(t, err)
		doc["trustedRoot"] = json.RawMessage(raw)
	}
	if sc != nil {
		raw, err := sc.MarshalJSON()
		require.NoError(t, err)
		doc["signingConfig"] = json.RawMessage(raw)
	}
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return out
}

func pinned(base string, data []byte) string {
	sum := sha256.Sum256(data)
	return base + "#sha256=" + hex.EncodeToString(sum[:])
}

func TestDefaultTrustLoader_Alternate(t *testing.T) {
	pki := newTestPKI(t)
	doc := clientTrustConfig(t, ClientTrustConfigMediaType, pki.trusted,
		testSigningConfig(t, "https://fulcio.example.com", "https://rekor.example.com", "https://tsa.example.com/api/v1/timestamp"))

	status := http.StatusOK
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write(doc)
		}
	}))
	defer srv.Close()
	loader := DefaultTrustLoader{Client: srv.Client()}
	inst := &config.SigstoreInstanceConfig{
		ClientTrustConfig: pinned(srv.URL+"/client_trust_config.json", doc),
		OIDCIssuer:        "https://ghes.example.com/_services/token",
		OIDCAudience:      "sigstore",
		ServerURL:         "https://ghes.example.com",
	}

	tr, err := loader.Load(context.Background(), inst)
	require.NoError(t, err)
	assert.False(t, tr.Public)
	assert.Equal(t, inst.OIDCIssuer, tr.Issuer)
	assert.Equal(t, inst.ServerURL, tr.ServerURL)
	assert.Equal(t, "sigstore", tr.Audience)
	require.NotNil(t, tr.SigningConfig)
	assert.Len(t, tr.TrustedRoot.FulcioCertificateAuthorities(), 1)

	// The loaded signing configuration selects HTTPS services.
	svc, err := (&Signer{}).defaultServices(tr, &transientRecorder{})
	require.NoError(t, err)
	assert.Len(t, svc.logs, 1)
	assert.Len(t, svc.timestamps, 1)

	t.Run("hash mismatch", func(t *testing.T) {
		bad := *inst
		bad.ClientTrustConfig = pinned(srv.URL+"/client_trust_config.json", []byte("other"))
		_, err := loader.Load(context.Background(), &bad)
		require.ErrorIs(t, err, ErrTrust)
		assert.False(t, retry.IsRetryable(err))
	})
	t.Run("missing pin", func(t *testing.T) {
		bad := *inst
		bad.ClientTrustConfig = srv.URL + "/client_trust_config.json"
		_, err := loader.Load(context.Background(), &bad)
		require.ErrorIs(t, err, ErrTrust)
	})
	t.Run("not https", func(t *testing.T) {
		bad := *inst
		bad.ClientTrustConfig = pinned("http://config.example.com/ctc.json", doc)
		_, err := loader.Load(context.Background(), &bad)
		require.ErrorIs(t, err, ErrTrust)
	})
	t.Run("unresolved instance", func(t *testing.T) {
		bad := *inst
		bad.OIDCAudience = ""
		_, err := loader.Load(context.Background(), &bad)
		require.ErrorIs(t, err, ErrTrust)
	})
	t.Run("server error is transient", func(t *testing.T) {
		status = http.StatusServiceUnavailable
		defer func() { status = http.StatusOK }()
		_, err := loader.Load(context.Background(), inst)
		require.ErrorIs(t, err, ErrTrust)
		assert.True(t, retry.IsRetryable(err))
	})
	t.Run("not found is not transient", func(t *testing.T) {
		status = http.StatusNotFound
		defer func() { status = http.StatusOK }()
		_, err := loader.Load(context.Background(), inst)
		require.ErrorIs(t, err, ErrTrust)
		assert.False(t, retry.IsRetryable(err))
	})
	t.Run("unreachable is transient", func(t *testing.T) {
		dead := httptest.NewTLSServer(http.NotFoundHandler())
		addr := dead.URL
		dead.Close()
		bad := *inst
		bad.ClientTrustConfig = pinned(addr+"/ctc.json", doc)
		_, err := loader.Load(context.Background(), &bad)
		require.ErrorIs(t, err, ErrTrust)
		assert.True(t, retry.IsRetryable(err))
	})
}

func TestParseClientTrustConfig_Invalid(t *testing.T) {
	pki := newTestPKI(t)
	sc := testSigningConfig(t, "https://fulcio.example.com", "https://rekor.example.com", "")
	tests := map[string][]byte{
		"not JSON":           []byte("not json"),
		"unknown member":     []byte(`{"mediaType":"` + ClientTrustConfigMediaType + `","extra":1}`),
		"wrong media type":   clientTrustConfig(t, "application/json", pki.trusted, sc),
		"no trusted root":    clientTrustConfig(t, ClientTrustConfigMediaType, nil, sc),
		"no signing config":  clientTrustConfig(t, ClientTrustConfigMediaType, pki.trusted, nil),
		"bad trusted root":   []byte(`{"mediaType":"` + ClientTrustConfigMediaType + `","trustedRoot":{"mediaType":"x"},"signingConfig":{}}`),
		"bad signing config": []byte(`{"mediaType":"` + ClientTrustConfigMediaType + `","trustedRoot":` + string(mustJSON(t, pki.trusted)) + `,"signingConfig":{"mediaType":"x"}}`),
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := ParseClientTrustConfig(data)
			require.ErrorIs(t, err, ErrTrust)
		})
	}
}

func mustJSON(t *testing.T, tr *root.TrustedRoot) []byte {
	t.Helper()
	raw, err := tr.MarshalJSON()
	require.NoError(t, err)
	return raw
}

func TestDefaultServices_Rejects(t *testing.T) {
	tests := map[string]*root.SigningConfig{
		"plain HTTP Fulcio":   testSigningConfig(t, "http://fulcio.example.com", "https://rekor.example.com", ""),
		"plain HTTP TSA":      testSigningConfig(t, "https://fulcio.example.com", "https://rekor.example.com", "http://tsa.example.com"),
		"no transparency log": testSigningConfig(t, "https://fulcio.example.com", "", ""),
		"no Fulcio":           testSigningConfig(t, "", "https://rekor.example.com", ""),
	}
	for name, sc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := (&Signer{now: time.Now}).defaultServices(&Trust{SigningConfig: sc}, &transientRecorder{})
			require.ErrorIs(t, err, ErrTrust)
		})
	}
	_, err := (&Signer{}).defaultServices(&Trust{}, &transientRecorder{})
	require.ErrorIs(t, err, ErrTrust, "no signing configuration")

	svc, err := (&Signer{}).defaultServices(&Trust{SigningConfig: testSigningConfig(t, "https://fulcio.example.com", "https://rekor.example.com", "")}, &transientRecorder{})
	require.NoError(t, err)
	assert.IsType(t, &sign.Fulcio{}, svc.certificates)
	assert.Empty(t, svc.timestamps)
}

// An unreachable public TUF repository is a trust failure that is retried.
func TestDefaultTrustLoader_PublicUnreachable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	addr := dead.URL
	dead.Close()
	cache := t.TempDir()
	loader := DefaultTrustLoader{TUFOptions: func() *tuf.Options {
		return tuf.DefaultOptions().WithRepositoryBaseURL(addr).WithCachePath(cache)
	}}
	_, err := loader.Load(context.Background(), nil)
	require.ErrorIs(t, err, ErrTrust)
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}

func TestTrustError(t *testing.T) {
	ctx := context.Background()
	assert.True(t, retry.IsRetryable(trustError(ctx, "x", &metadata.ErrDownloadHTTP{StatusCode: 503})))
	assert.True(t, retry.IsRetryable(trustError(ctx, "x", &metadata.ErrDownloadHTTP{StatusCode: 429})))
	assert.False(t, retry.IsRetryable(trustError(ctx, "x", &metadata.ErrDownloadHTTP{StatusCode: 404})))
	assert.True(t, retry.IsRetryable(trustError(ctx, "x", timeoutErr{})))

	// A client-level timeout matches context.DeadlineExceeded, but while the
	// caller's context is live it is transient.
	assert.True(t, retry.IsRetryable(trustError(ctx, "x", context.DeadlineExceeded)))
	assert.True(t, retry.IsRetryable(trustError(ctx, "x", &url.Error{Op: "Get", URL: "https://x", Err: context.DeadlineExceeded})))

	// Once the caller's context is done, nothing is retried.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	assert.False(t, retry.IsRetryable(trustError(canceled, "x", context.Canceled)))
	assert.False(t, retry.IsRetryable(trustError(canceled, "x", timeoutErr{})))
	expired, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()
	assert.False(t, retry.IsRetryable(trustError(expired, "x", context.DeadlineExceeded)))
	assert.False(t, retry.IsRetryable(trustError(expired, "x", &url.Error{Op: "Get", URL: "https://x", Err: context.DeadlineExceeded})))
	// A bare cancellation is never transient, even with a live context.
	assert.False(t, retry.IsRetryable(trustError(ctx, "x", context.Canceled)))

	err := trustError(ctx, "x", errors.New("expired metadata"))
	assert.False(t, retry.IsRetryable(err))
	assert.ErrorIs(t, err, ErrTrust)
}

func TestNewTrustHTTPClient_Hardened(t *testing.T) {
	var redirected, target atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			redirected.Add(1)
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/target":
			target.Add(1)
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer srv.Close()

	client := newTrustHTTPClient()
	tr, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, tr.Proxy, "environment proxies must be ignored")

	t.Run("loopback address is refused", func(t *testing.T) {
		_, err := DefaultTrustLoader{}.fetch(context.Background(), srv.URL+"/target")
		require.ErrorIs(t, err, ErrTrust)
		assert.Contains(t, err.Error(), "blocked")
		assert.Zero(t, target.Load(), "the request must not reach an internal address")
	})

	t.Run("redirects are not followed", func(t *testing.T) {
		// Reuse the hardened client's policy but trust the test server's
		// certificate and loopback address.
		hardened := newTrustHTTPClient()
		hardened.Transport = srv.Client().Transport
		_, err := DefaultTrustLoader{Client: hardened}.fetch(context.Background(), srv.URL+"/redirect")
		require.ErrorIs(t, err, ErrTrust)
		assert.Contains(t, err.Error(), "HTTP 302")
		assert.False(t, retry.IsRetryable(err))
		assert.Equal(t, int32(1), redirected.Load())
		assert.Zero(t, target.Load(), "the redirect target must not be fetched")
	})
}
