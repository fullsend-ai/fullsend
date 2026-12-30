package cli

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
)

const envJiraOriginHMACKey = "FULLSEND_JIRA_ORIGIN_HMAC_KEY"

// fixJiraOriginSignaturePayload binds the Jira claim to the exact forge PR/MR
// and repository. Keep this format in sync with agents/scripts/post-code.sh.
func fixJiraOriginSignaturePayload(platform, repo string, number int, origin fixJiraOrigin) []byte {
	return []byte(strings.Join([]string{
		"fullsend:jira-origin:v1",
		platform,
		repo,
		strconv.Itoa(number),
		origin.Source,
		origin.Key,
		origin.URL,
	}, "\n"))
}

func validFixJiraOriginSignature(signature, key, platform, repo string, number int, origin fixJiraOrigin) bool {
	if len(key) < 32 || signature == "" || number <= 0 {
		return false
	}
	want, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || len(want) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(fixJiraOriginSignaturePayload(platform, repo, number, origin))
	return hmac.Equal(want, mac.Sum(nil))
}
