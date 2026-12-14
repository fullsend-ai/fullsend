package mintcore

import "errors"

// Reason categories for a rejected authentication. The mint answers every
// 401 with the same generic body, so callers cannot tell why a request was
// rejected; the category is logged and recorded on the server span as
// fullsend.mint.auth_failure_reason instead. Categories never carry token
// material.
const (
	// authReasonMissingBearer: no "Bearer " Authorization header.
	authReasonMissingBearer = "missing_bearer"
	// authReasonMalformedToken: the JWT could not be parsed, or a required
	// claim is missing.
	authReasonMalformedToken = "malformed_token"
	// authReasonIssuerMismatch: the iss claim is not the expected issuer.
	authReasonIssuerMismatch = "issuer_mismatch"
	// authReasonAudienceMismatch: the aud claim does not contain the mint
	// audience, or the mint has no audience configured.
	authReasonAudienceMismatch = "audience_mismatch"
	// authReasonTokenExpired: exp is in the past, beyond the clock skew.
	authReasonTokenExpired = "token_expired"
	// authReasonTokenNotYetValid: iat is in the future, beyond the clock
	// skew.
	authReasonTokenNotYetValid = "token_not_yet_valid"
	// authReasonKeyFetch: the signing key could not be obtained (OIDC
	// discovery or JWKS fetch failed, or the kid is not in the JWKS).
	authReasonKeyFetch = "key_fetch"
	// authReasonSignatureInvalid: the JWT signature does not verify.
	authReasonSignatureInvalid = "signature_invalid"
	// authReasonSTSExchange: the GCP STS token exchange failed or rejected
	// the token (for example, a WIF provider that is not visible yet).
	authReasonSTSExchange = "sts_exchange"
	// authReasonNotEnrolled: the token verified but the repository is not
	// enrolled for mint access.
	authReasonNotEnrolled = "not_enrolled"
	// authReasonWorkflowRef: the token verified but its job_workflow_ref
	// is not an allowed workflow host or file.
	authReasonWorkflowRef = "workflow_ref_denied"
	// authReasonStatusValidator: the /v1/status GitHub validator rejected
	// the request.
	authReasonStatusValidator = "status_validator_rejected"
	// authReasonUnknown: no category was attached to the error.
	authReasonUnknown = "unknown"
)

// authFailureAttr is the span attribute that carries the reason category.
const authFailureAttr = "fullsend.mint.auth_failure_reason"

// authFailure attaches a reason category to an authentication error without
// changing its message.
type authFailure struct {
	reason string
	err    error
}

func (e *authFailure) Error() string { return e.err.Error() }
func (e *authFailure) Unwrap() error { return e.err }

// withAuthReason tags err with reason. A nil err stays nil.
func withAuthReason(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &authFailure{reason: reason, err: err}
}

// authFailureReason returns the outermost reason category attached to err,
// or authReasonUnknown when none is attached.
func authFailureReason(err error) string {
	var af *authFailure
	if errors.As(err, &af) {
		return af.reason
	}
	return authReasonUnknown
}
