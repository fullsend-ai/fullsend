package roleattest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/oidcfetch"
)

// TokenSource obtains a workflow OIDC token for an audience in the trusted
// host process. It makes one attempt: Signer supplies the retry policy and
// marks retryable failures with retry.Retryable.
type TokenSource interface {
	Token(ctx context.Context, audience string) (string, error)
}

// GitHubActionsTokens fetches GitHub Actions workflow OIDC tokens through
// ACTIONS_ID_TOKEN_REQUEST_URL and ACTIONS_ID_TOKEN_REQUEST_TOKEN. The
// request credential and the token stay in this process.
type GitHubActionsTokens struct {
	// Getenv reads the environment; nil uses os.Getenv.
	Getenv func(string) string
	// Client sends the request; nil uses a client with a 30-second
	// timeout.
	Client oidcfetch.HTTPDoer
}

// Token fetches one token for audience. A missing request URL or token is
// ErrNoOIDC, which is not retried.
func (g GitHubActionsTokens) Token(ctx context.Context, audience string) (string, error) {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	requestURL := getenv("ACTIONS_ID_TOKEN_REQUEST_URL")
	requestToken := getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if requestURL == "" || requestToken == "" {
		return "", fmt.Errorf("%w: ACTIONS_ID_TOKEN_REQUEST_URL and ACTIONS_ID_TOKEN_REQUEST_TOKEN must be set (the workflow needs permissions: id-token: write)", ErrNoOIDC)
	}
	u, err := url.Parse(requestURL)
	if err != nil {
		return "", fmt.Errorf("%w: invalid ACTIONS_ID_TOKEN_REQUEST_URL", ErrNoOIDC)
	}
	q := u.Query()
	q.Set("audience", audience)
	u.RawQuery = q.Encode()

	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	// A non-200 body is left out of the error (excerpt 0): the endpoint's
	// response never reaches a log.
	body, err := oidcfetch.Get(ctx, client, u.String(), "bearer "+requestToken, 0)
	if err != nil {
		return "", err
	}
	var resp struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Value == "" {
		return "", errors.New("OIDC endpoint returned no token")
	}
	return resp.Value, nil
}

// tokenClaims holds the GitHub Actions OIDC claims the writer reads before
// it sends the token to Fulcio. The token is not verified here: Fulcio
// verifies it, and the certificate it issues carries the verified values.
// The writer reads the claims only to refuse to sign early and to form the
// run invocation URI, which must equal the certificate's.
type tokenClaims struct {
	Issuer               string `json:"iss"`
	Repository           string `json:"repository"`
	RepositoryID         string `json:"repository_id"`
	RepositoryOwner      string `json:"repository_owner"`
	RepositoryVisibility string `json:"repository_visibility"`
	JobWorkflowRef       string `json:"job_workflow_ref"`
	RunID                string `json:"run_id"`
	RunAttempt           string `json:"run_attempt"`
}

// parseTokenClaims decodes the payload of a JWT without verifying it. The
// error never contains the token.
func parseTokenClaims(token string) (tokenClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return tokenClaims{}, errors.New("OIDC token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return tokenClaims{}, errors.New("OIDC token payload is not base64url")
	}
	var c tokenClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return tokenClaims{}, errors.New("OIDC token payload is not a JSON object of string claims")
	}
	return c, nil
}
