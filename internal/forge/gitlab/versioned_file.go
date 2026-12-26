package gitlab

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// ReadVersionedFile returns GitLab's last_commit_id, the value the Files API
// compares on update. A branch tip is not equivalent. GitLab makes that
// comparison before, and separately from, the branch update, so the revision
// guards a write only while writers are serialized externally.
func (c *LiveClient) ReadVersionedFile(ctx context.Context, owner, repo, branch, path string) ([]byte, string, error) {
	// Resolve the branch through the branch endpoint, then read its immutable
	// commit. The Files API also accepts tag names for ref.
	tip, err := c.GetBranchRef(ctx, owner, repo, branch)
	if err != nil {
		return nil, "", err
	}
	if tip == "" {
		return nil, "", errors.New("versioned file branch tip unavailable")
	}
	apiPath := fmt.Sprintf("/projects/%s/repository/files/%s?ref=%s", projectPath(owner, repo), url.PathEscape(path), url.QueryEscape(tip))
	resp, err := c.get(ctx, apiPath)
	if err != nil {
		return nil, "", err
	}
	var f struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Revision string `json:"last_commit_id"`
		CommitID string `json:"commit_id"`
	}
	if err = decodeJSON(resp, &f); err != nil {
		return nil, "", err
	}
	if f.CommitID != tip || f.Revision == "" || f.Encoding != "base64" {
		return nil, "", errors.New("versioned file metadata unavailable")
	}
	data, err := base64.StdEncoding.DecodeString(f.Content)
	if err != nil {
		return nil, "", fmt.Errorf("decode versioned file: %w", err)
	}
	return data, f.Revision, nil
}

// WriteFileIfRevision never downgrades or retries a conditional write. It is
// not an atomic compare-and-swap: GitLab validates last_commit_id first and
// updates the branch afterwards, so a commit that lands in between can be
// overwritten with a success response. Callers must serialize writers.
func (c *LiveClient) WriteFileIfRevision(ctx context.Context, owner, repo, branch, path, revision, message string, content []byte) error {
	payload := map[string]string{"branch": branch, "content": base64.StdEncoding.EncodeToString(content), "encoding": "base64", "commit_message": message}
	method := http.MethodPost
	if revision != "" {
		method = http.MethodPut
		payload["last_commit_id"] = revision
	}
	apiPath := fmt.Sprintf("/projects/%s/repository/files/%s", projectPath(owner, repo), url.PathEscape(path))
	resp, err := c.doOnceNoRedirect(ctx, method, apiPath, payload)
	if err == nil {
		err = checkStatus(resp, http.StatusOK, http.StatusCreated)
		if err == nil {
			resp.Body.Close()
			return nil
		}
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		// Gitaly can reject the branch-reference CAS after the file revision
		// check passed. This exact failed-precondition response proves that
		// the reference update was rejected, rather than its ACK being lost.
		referenceCASRejected := apiErr.StatusCode == http.StatusBadRequest &&
			(apiErr.Message == "9:reference update: reference does not point to expected object." ||
				apiErr.Message == fmt.Sprintf("Could not update refs/heads/%s. Please refresh and try again.", branch))
		fileRejected := apiErr.StatusCode == http.StatusBadRequest && ((method == http.MethodPost && apiErr.Message == "A file with this name already exists") ||
			(method == http.MethodPut && apiErr.Message == "You are attempting to update a file that has changed since you started editing it."))
		if referenceCASRejected || fileRejected {
			return fmt.Errorf("%w: conditional file write rejected", forge.ErrConflict)
		}
	}
	return err
}

// doOnceNoRedirect prevents HTTP redirects from silently replaying a journal or
// scheduler write, even when the destination is on the same server.
func (c *LiveClient) doOnceNoRedirect(ctx context.Context, method, path string, body any) (*http.Response, error) {
	// LiveClient carries a sync.Mutex (the note-parent cache), so it must
	// not be copied by value even shallowly (go vet copylocks). Build the
	// one-shot view field by field, sharing only what a request needs.
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	single := &LiveClient{
		http:       &client,
		token:      c.token,
		baseURL:    c.baseURL,
		noteTarget: c.noteTarget,
		afterFunc:  c.afterFunc,
	}
	return single.doAttempts(ctx, method, path, body, 1)
}
