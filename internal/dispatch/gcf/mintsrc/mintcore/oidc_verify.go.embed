package mintcore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// errOIDCNotAuthenticated is returned by verifyOIDCRequest when the
// request cannot be authenticated via OIDC — either the Bearer header
// is missing or token verification failed. Distinct from "valid OIDC
// token that fails authorization", which is a hard policy denial.
var errOIDCNotAuthenticated = errors.New("OIDC: not authenticated")

// verifyOIDCRequest extracts the Bearer token, verifies it via OIDC,
// and runs the full authorization pipeline (AuthorizeToken,
// ValidateWorkflowRef). Used by both the /v1/token path and the
// /v1/status auth pipeline.
//
// Returns errOIDCNotAuthenticated (via errors.Is) when the Bearer
// header is missing or OIDC verification fails — callers that support
// fallback auth can check this. Any other error means the token was
// valid but denied by policy (hard 401, no fallback). Every error
// carries a reason category for authFailureReason.
func (h *Handler) verifyOIDCRequest(ctx context.Context, r *http.Request) (*Claims, error) {
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return nil, withAuthReason(authReasonMissingBearer, errOIDCNotAuthenticated)
	}
	oidcToken := strings.TrimPrefix(authHeader, "Bearer ")

	claims, err := h.oidcVerifier.Verify(ctx, oidcToken)
	if err != nil {
		reason := authFailureReason(err)
		if reason == authReasonUnknown {
			reason = authReasonMalformedToken
		}
		return nil, withAuthReason(reason, fmt.Errorf("%w: %v", errOIDCNotAuthenticated, err))
	}
	if claims == nil {
		return nil, withAuthReason(authReasonMalformedToken, errOIDCNotAuthenticated)
	}

	if err := AuthorizeToken(claims, h.perRepoWIFRepos); err != nil {
		return nil, withAuthReason(authReasonOr(err, authReasonNotEnrolled), fmt.Errorf("token authorization failed: %w", err))
	}

	if err := ValidateWorkflowRef(claims.JobWorkflowRef, h.workflowHostRepos, h.allowedWorkflowFiles); err != nil {
		return nil, withAuthReason(authReasonOr(err, authReasonWorkflowRef), fmt.Errorf("workflow ref validation failed: %w", err))
	}
	return claims, nil
}

// authReasonOr returns the reason category already attached to err (a
// missing claim is tagged malformed_token where it is detected), or
// fallback when none is attached.
func authReasonOr(err error, fallback string) string {
	if reason := authFailureReason(err); reason != authReasonUnknown {
		return reason
	}
	return fallback
}
