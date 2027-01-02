package roleattest

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitorus/timestamp"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/stretchr/testify/require"
)

// testPKI is a fake Sigstore instance: a root CA with a Fulcio
// intermediate and a timestamp authority served over HTTP.
type testPKI struct {
	rootCert  *x509.Certificate
	fulcio    *x509.Certificate
	fulcioKey *ecdsa.PrivateKey
	trusted   *root.TrustedRoot
	tsaURL    string
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	rootCert, rootKey, err := ca.GenerateRootCa()
	require.NoError(t, err)
	fulcio, fulcioKey, err := ca.GenerateFulcioIntermediate(rootCert, rootKey)
	require.NoError(t, err)
	tsaInter, tsaInterKey, err := ca.GenerateTSAIntermediate(rootCert, rootKey)
	require.NoError(t, err)
	tsaLeafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tsaLeaf, err := ca.GenerateTSALeafCert(time.Now().Add(-time.Minute), tsaLeafKey, tsaInter, tsaInterKey)
	require.NoError(t, err)

	start, end := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	trusted, err := root.NewTrustedRoot(root.TrustedRootMediaType01,
		[]root.CertificateAuthority{&root.FulcioCertificateAuthority{
			Root: rootCert, Intermediates: []*x509.Certificate{fulcio},
			ValidityPeriodStart: start, ValidityPeriodEnd: end, URI: "https://fulcio.example.com",
		}},
		nil,
		[]root.TimestampingAuthority{&root.SigstoreTimestampingAuthority{
			Root: rootCert, Intermediates: []*x509.Certificate{tsaInter}, Leaf: tsaLeaf,
			ValidityPeriodStart: start, ValidityPeriodEnd: end, URI: "https://tsa.example.com",
		}},
		nil)
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req, err := timestamp.ParseRequest(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ts := timestamp.Timestamp{
			HashAlgorithm:   req.HashAlgorithm,
			HashedMessage:   req.HashedMessage,
			Time:            time.Now(),
			Policy:          asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 2},
			ExtraExtensions: req.Extensions,
		}
		resp, err := ts.CreateResponseWithOpts(tsaLeaf, tsaLeafKey, crypto.SHA256)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/timestamp-reply")
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)

	return &testPKI{rootCert: rootCert, fulcio: fulcio, fulcioKey: fulcioKey, trusted: trusted, tsaURL: srv.URL}
}

// fakeFulcio issues certificates from the test PKI. It records every
// token it receives, and returns queued errors first.
type fakeFulcio struct {
	pki *testPKI
	san string
	iss string
	// invocation, when set, replaces the Run Invocation URI the
	// certificate carries. By default it is built from the token's run
	// claims in the form Fulcio documents for GitHub Actions,
	// https://github.com/<owner>/<repo>/actions/runs/<id>/attempts/<n>.
	invocation string
	// server is the web base URL of the run platform; default
	// https://github.com.
	server string
	// noInvocation omits the extension.
	noInvocation bool

	mu     sync.Mutex
	tokens []string
	errs   []error
}

func (f *fakeFulcio) GetCertificate(_ context.Context, kp sign.Keypair, opts *sign.CertificateProviderOptions) ([]byte, error) {
	f.mu.Lock()
	f.tokens = append(f.tokens, opts.IDToken)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		f.mu.Unlock()
		return nil, err
	}
	f.mu.Unlock()

	san, err := url.Parse(f.san)
	if err != nil {
		return nil, err
	}
	issuer, err := asn1.MarshalWithParams(f.iss, "utf8")
	if err != nil {
		return nil, err
	}
	extensions := []pkix.Extension{
		{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8}, Value: issuer},
	}
	if !f.noInvocation {
		invocation := f.invocation
		if invocation == "" {
			var claims tokenClaims
			if payload, derr := base64.RawURLEncoding.DecodeString(strings.Split(opts.IDToken, ".")[1]); derr == nil {
				_ = json.Unmarshal(payload, &claims)
			}
			server := f.server
			if server == "" {
				server = "https://github.com"
			}
			invocation = server + "/" + claims.Repository + "/actions/runs/" + claims.RunID + "/attempts/" + claims.RunAttempt
		}
		value, merr := asn1.MarshalWithParams(invocation, "utf8")
		if merr != nil {
			return nil, merr
		}
		extensions = append(extensions, pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 21}, Value: value})
	}
	tmpl := &x509.Certificate{
		SerialNumber:    big.NewInt(time.Now().UnixNano()),
		NotBefore:       time.Now().Add(-time.Minute),
		NotAfter:        time.Now().Add(10 * time.Minute),
		KeyUsage:        x509.KeyUsageDigitalSignature,
		ExtKeyUsage:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		URIs:            []*url.URL{san},
		ExtraExtensions: extensions,
	}
	return x509.CreateCertificate(rand.Reader, tmpl, f.pki.fulcio, kp.GetPublicKey(), f.pki.fulcioKey)
}

func (f *fakeFulcio) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tokens)
}

// testJWT returns an unsigned JWT with claims; Fulcio, not the writer,
// verifies the signature.
func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(payload) + "." + enc([]byte("signature-bytes"))
}
