package cli

import (
	"context"
	"errors"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// gitProtocolRefResolver is implemented by forge clients that can resolve a
// ref through git's smart-HTTP protocol (gh.LiveClient). The protocol
// handling lives in the forge package; it is kept as a local interface
// rather than added to forge.Client, like rawFileContentReader.
type gitProtocolRefResolver interface {
	BaseURL() string
	PrefersGitProtocolRefLookup() bool
	ResolveRefViaGitProtocol(ctx context.Context, hostURL, owner, repo, gitRef string) (string, error)
}

// defaultGitHubAPIBaseURL is the API base URL of github.com, the one
// gh.New targets by default.
const defaultGitHubAPIBaseURL = "https://api.github.com"

// agentsRepoGitHostURL returns the web URL ("https://<host>") of the GitHub
// host forgeClient targets, the host that serves git's smart-HTTP protocol
// for the agents repo: github.com for a client on api.github.com, the
// GITHUB_SERVER_URL instance for a client on that instance's API (as
// agentsRepoHostURLPrefix). It returns "" when forgeClient cannot resolve
// refs through the git protocol or targets an API that maps to neither.
func agentsRepoGitHostURL(forgeClient forge.Client) string {
	client, ok := forgeClient.(gitProtocolRefResolver)
	if !ok {
		return ""
	}
	if server := githubServerBaseURLFn(); server != "" && githubAPIURLForServer(server, client.BaseURL()) != "" {
		return server
	}
	if client.BaseURL() == defaultGitHubAPIBaseURL {
		return "https://github.com"
	}
	return ""
}

// resolveAgentsRefViaGitProtocol resolves gitRef ("tags/<tag>" or
// "heads/<branch>") of the agents repo to a commit SHA through git's
// smart-HTTP protocol, which has no unauthenticated request quota shared
// per egress IP address (#10214).
func resolveAgentsRefViaGitProtocol(ctx context.Context, forgeClient forge.Client, gitRef string) (string, error) {
	client, ok := forgeClient.(gitProtocolRefResolver)
	host := agentsRepoGitHostURL(forgeClient)
	if !ok || host == "" {
		return "", errors.New("git protocol lookup is not available for this forge client")
	}
	return client.ResolveRefViaGitProtocol(ctx, host, defaultAgentsRepoOwner, defaultAgentsRepoName, gitRef)
}
