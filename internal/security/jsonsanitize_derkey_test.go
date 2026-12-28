package security

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// derKeyBodies returns unwrapped base64 bodies of freshly generated keys, so
// the unterminated-key check is tested against every DER form it must see,
// not one sample prefix.
func derKeyBodies(t *testing.T) map[string]string {
	t.Helper()
	ec, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)
	sec1, err := x509.MarshalECPrivateKey(ec)
	require.NoError(t, err)
	ecPKCS8, err := x509.MarshalPKCS8PrivateKey(ec)
	require.NoError(t, err)
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	rsaPKCS8, err := x509.MarshalPKCS8PrivateKey(rk)
	require.NoError(t, err)
	return map[string]string{
		"P-521 SEC1":   base64.StdEncoding.EncodeToString(sec1),
		"P-521 PKCS#8": base64.StdEncoding.EncodeToString(ecPKCS8),
		"RSA PKCS#1":   base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(rk)),
		"RSA PKCS#8":   base64.StdEncoding.EncodeToString(rsaPKCS8),
	}
}

// TestSanitizeJSONLines_UnwrappedDERKeyBodiesFailClosed pins that an unwrapped
// key body of any DER form, in the record after an unpaired BEGIN, fails
// closed, with or without a later decoy block, and that a body split across
// records keeps every chunk covered once the first is recognized.
func TestSanitizeJSONLines_UnwrappedDERKeyBodiesFailClosed(t *testing.T) {
	decoy := `{"b":"` + pemBegin + `\nfoo\n` + pemEnd + `"}`
	for name, key := range derKeyBodies(t) {
		cases := map[string][]string{
			"next record, no END":  {`{"header":"` + pemBegin + `"}`, `{"payload":"` + key + `"}`, `{"keep":1}`},
			"next record, decoy":   {`{"header":"-` + pemBegin[1:] + `"}`, `{"payload":"` + key + `"}`, decoy, `{"keep":1}`},
			"split across records": {`{"header":"` + pemBegin + `"}`, `{"p":"` + key[:len(key)/2] + `"}`, `{"p":"` + key[len(key)/2:] + `"}`, `{"keep":1}`},
		}
		for shape, records := range cases {
			t.Run(name+"/"+shape, func(t *testing.T) {
				out, _, err := SanitizeJSONLines([]byte(strings.Join(records, "\n")), OutputPipeline())
				require.NoError(t, err)
				// No 40-character run of the body survives anywhere.
				for i := 0; i+40 <= len(key); i += 40 {
					assert.NotContains(t, string(out), key[i:i+40])
				}
				lines := strings.Split(string(out), "\n")
				assert.Equal(t, `{"keep":1}`, lines[len(lines)-1])
			})
		}
	}
}

// TestLooksLikeDERKey pins the header check: every generated key body passes,
// and long base64 that is not a key (a signature-like run, a DER header whose
// declared length is shorter than the line) does not.
func TestLooksLikeDERKey(t *testing.T) {
	for name, key := range derKeyBodies(t) {
		assert.True(t, looksLikeDERKey([]byte(key)), name)
	}
	assert.True(t, looksLikeDERKey([]byte("b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZWQyNTUxOQ")))
	assert.False(t, looksLikeDERKey([]byte(strings.Repeat("QWJj", 75))))
	// 0x30 0x10: a 16-byte SEQUENCE cannot fill a 300-character line.
	assert.False(t, looksLikeDERKey([]byte("MBA"+strings.Repeat("A", 297))))
}
