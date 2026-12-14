// Package oidcfetch performs one bearer-authenticated GET against a
// GitHub Actions OIDC token endpoint and classifies the failure for
// internal/retry. mintclient (which fetches a JWT for the token mint) and
// the CLI's background credential refresher (which re-fetches the token
// into the sandbox) share it so both retry the same failures. It makes a
// single attempt; callers supply the retry policy.
package oidcfetch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/retry"
)

// maxBody bounds how much of a response is read.
const maxBody = 64 * 1024

// HTTPDoer abstracts http.Client for testability.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Get sends one GET to url with the given Authorization header value and
// returns the response body of a 200 response. Failures a later attempt may
// not hit are marked retry.Retryable: a transport error or timeout, a
// failure reading a 200 body, a 5xx, and a 429. Everything else (a request
// that cannot be built, any other non-200 status) is returned plain.
//
// A non-200 error reads "OIDC endpoint returned HTTP <code>". When
// excerptLen is positive, up to that many characters of the response body
// are appended, so a caller that wants the endpoint's explanation in its
// error text gets it; otherwise the body is left out. If reading a non-200
// body fails, that read error is wrapped too, so errors.Is still sees a
// context cancellation or deadline.
func Get(ctx context.Context, client HTTPDoer, url, authorization string, excerptLen int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", authorization)

	resp, err := client.Do(req)
	if err != nil {
		return nil, retry.Retryable(fmt.Errorf("requesting OIDC token: %w", err))
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody))

	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("OIDC endpoint returned HTTP %d", resp.StatusCode)
		if excerptLen > 0 {
			msg += ": " + excerpt(body, excerptLen)
		}
		err := fmt.Errorf("%s", msg)
		if readErr != nil {
			// Keep the read failure (notably a context cancellation or
			// deadline hit while the body stalled) visible to errors.Is.
			err = fmt.Errorf("%w (reading response body: %w)", err, readErr)
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return nil, retry.Retryable(err)
		}
		return nil, err
	}
	if readErr != nil {
		return nil, retry.Retryable(fmt.Errorf("reading OIDC token response: %w", readErr))
	}
	return body, nil
}

// excerpt trims b and shortens it to at most max characters.
func excerpt(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "..."
	}
	return s
}
