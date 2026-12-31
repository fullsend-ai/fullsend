package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/jirapoll"
)

// anonymousVisibilityTimeout bounds one anonymous visibility read.
const anonymousVisibilityTimeout = 10 * time.Second

// anonymousAPIBase returns the API root an anonymous visibility read of a
// repository on host goes to; tests replace it.
var anonymousAPIBase = func(host string) string {
	if host == "github.com" {
		return "https://api.github.com"
	}
	return "https://" + host + "/api/v4"
}

// anonymousHTTPClient makes anonymous visibility reads. It follows no
// redirect, so an answer always comes from the host the identity names.
var anonymousHTTPClient = &http.Client{
	Timeout:       anonymousVisibilityTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// anonymousVisibility reads, with no credential, whether the repository
// with coordination identity id is public on its own host (ADR 0186 item
// 7): github.com/<owner>/<repo> through the GitHub API, and any other
// <host>/<path> as a GitLab project on host. Only a successful read that
// says public proves it public; anything else, including an instance whose
// URL has a path prefix, is unknown, so a repository that cannot be
// verified is treated as private.
func anonymousVisibility(ctx context.Context, id string) jirapoll.Visibility {
	host, path, ok := strings.Cut(id, "/")
	if !ok || host == "" || path == "" || !jirapoll.ValidRepositoryIdentity(id) {
		return jirapoll.VisibilityUnknown
	}
	var endpoint string
	if host == "github.com" {
		owner, repo, ok := strings.Cut(path, "/")
		if !ok || strings.Contains(repo, "/") {
			return jirapoll.VisibilityUnknown
		}
		endpoint = anonymousAPIBase(host) + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	} else {
		endpoint = anonymousAPIBase(host) + "/projects/" + url.PathEscape(path)
	}
	ctx, cancel := context.WithTimeout(ctx, anonymousVisibilityTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return jirapoll.VisibilityUnknown
	}
	req.Header.Set("Accept", "application/json")
	resp, err := anonymousHTTPClient.Do(req)
	if err != nil {
		return jirapoll.VisibilityUnknown
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return jirapoll.VisibilityUnknown
	}
	var body struct {
		Private    *bool  `json:"private"`
		Visibility string `json:"visibility"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return jirapoll.VisibilityUnknown
	}
	if strings.EqualFold(body.Visibility, "public") && (body.Private == nil || !*body.Private) {
		return jirapoll.VisibilityPublic
	}
	return jirapoll.VisibilityUnknown
}
