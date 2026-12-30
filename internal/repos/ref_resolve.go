package repos

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// RefResolver resolves symbolic fullsend_ref values (tags, branches) to
// commit SHAs on the reusable workflow repository it is bound to:
// fullsend-ai/fullsend for NewRefResolver, or a configured
// github.fullsend_repo for ForRepo. Results are cached so repeated calls
// for the same ref avoid redundant API calls.
type RefResolver struct {
	client forge.Client
	owner  string
	repo   string
	// anonymous marks a resolver whose client carries no credentials
	// (NewAnonymousRefResolver).
	anonymous bool
	mu        sync.Mutex
	cache     map[string]string
	// templates caches the workflow repository files fetchScaffold reads,
	// so every repository on the same pinned ref shares one read per path
	// per run instead of repeating them (#10512). Keyed by (repository, ref,
	// path): GitLab templates always come from the canonical repository,
	// whichever repository the resolver is bound to.
	templates map[templateKey]*templateEntry
	// others holds the resolvers ForRepo derived from this one, keyed by
	// lower-cased owner/repo, so repositories sharing a source share a
	// cache. Only set on a resolver created by NewRefResolver.
	others map[string]*RefResolver
}

// NewRefResolver creates a resolver bound to fullsend-ai/fullsend that
// uses the given GitHub client. The client must target GitHub's API since
// reusable workflow repositories are always GitHub repositories.
func NewRefResolver(client forge.Client) *RefResolver {
	return &RefResolver{
		client: client,
		owner:  shimOwner,
		repo:   shimRepo,
		cache:  make(map[string]string),
		others: make(map[string]*RefResolver),
	}
}

// templateKey identifies a file read from a workflow repository at a ref.
type templateKey struct {
	repo, ref, path string
}

// templateEntry is one cached template read. Its mutex makes concurrent
// requests for the same file wait for a single read.
type templateEntry struct {
	mu       sync.Mutex
	done     bool
	content  []byte
	notFound error
}

// NewAnonymousRefResolver creates a resolver bound to fullsend-ai/fullsend
// that uses client, a GitHub client without credentials, to read public
// workflow repositories. Its requests fail at once on a rate limit instead
// of waiting for the unauthenticated quota to reset, so the caller can
// report the limit (#10512).
func NewAnonymousRefResolver(client forge.Client) *RefResolver {
	r := NewRefResolver(client)
	r.anonymous = true
	return r
}

// ForRepo returns a resolver bound to the owner/repo slug that shares r's
// client: r itself when slug is empty or names r's repository, otherwise a
// resolver cached on r. A nil r returns nil.
func (r *RefResolver) ForRepo(slug string) *RefResolver {
	if r == nil || slug == "" {
		return r
	}
	owner, repo := upstreamOwnerRepo(slug)
	if strings.EqualFold(owner, r.owner) && strings.EqualFold(repo, r.repo) {
		return r
	}
	key := strings.ToLower(owner + "/" + repo)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.others == nil {
		r.others = make(map[string]*RefResolver)
	}
	if other, ok := r.others[key]; ok {
		return other
	}
	other := &RefResolver{client: r.client, owner: owner, repo: repo, anonymous: r.anonymous, cache: make(map[string]string)}
	r.others[key] = other
	return other
}

// workflowRepo returns the slug the resolver is bound to, or "" (the
// canonical repository) for a nil resolver.
func (r *RefResolver) workflowRepo() string {
	if r == nil {
		return ""
	}
	return r.Repo()
}

// Repo returns the owner/repo slug the resolver is bound to.
func (r *RefResolver) Repo() string {
	return r.owner + "/" + r.repo
}

// requestContext returns the context for an upstream request: an anonymous
// resolver's requests do not wait out a rate limit.
func (r *RefResolver) requestContext(ctx context.Context) context.Context {
	if r.anonymous {
		return forge.WithoutRateLimitWait(ctx)
	}
	return ctx
}

// Resolve resolves ref to a commit SHA on the bound repository. If ref
// is already a SHA it is returned unchanged. Tags are tried first, then
// branches. If resolution fails, ref is returned as-is (graceful
// degradation to string comparison).
func (r *RefResolver) Resolve(ctx context.Context, ref string) string {
	if ref == "" || isSHARef(ref) {
		return ref
	}

	r.mu.Lock()
	if sha, ok := r.cache[ref]; ok {
		r.mu.Unlock()
		return sha
	}
	r.mu.Unlock()

	reqCtx := r.requestContext(ctx)
	sha, err := r.client.GetRef(reqCtx, r.owner, r.repo, "tags/"+ref)
	if err != nil {
		sha, err = r.client.GetRef(reqCtx, r.owner, r.repo, "heads/"+ref)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.cache[ref] = ref
		return ref
	}
	r.cache[ref] = sha
	return sha
}

// IsAncestor reports whether potentialAncestor is an ancestor of (or
// identical to) descendant in the bound repository.
// Both arguments must be commit SHAs. Returns false with a nil error
// when the relationship cannot be determined (e.g., diverged commits).
func (r *RefResolver) IsAncestor(ctx context.Context, potentialAncestor, descendant string) (bool, error) {
	if potentialAncestor == descendant {
		return true, nil
	}
	status, err := r.client.CompareCommits(r.requestContext(ctx), r.owner, r.repo, potentialAncestor, descendant)
	if err != nil {
		return false, fmt.Errorf("ancestor check %s...%s: %w", potentialAncestor, descendant, err)
	}
	// "ahead" means descendant is ahead of potentialAncestor, so
	// potentialAncestor is indeed an ancestor.
	return status == "ahead", nil
}

// getFileAtRef reads path at ref from the bound repository, through the
// template cache so repositories on the same ref share the read.
func (r *RefResolver) getFileAtRef(ctx context.Context, path, ref string) ([]byte, error) {
	return r.GetFileContentAtRef(r.requestContext(ctx), r.owner, r.repo, path, ref)
}

// templateReader reads a file from a workflow repository at a ref.
type templateReader interface {
	GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error)
}

// GetFileContentAtRef reads path at ref from owner/repo through the
// resolver's template cache. Successful reads and not-found results are
// cached for the life of the resolver; other errors (rate limits, transient
// failures) are not, so a later call retries.
func (r *RefResolver) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	key := templateKey{repo: strings.ToLower(owner + "/" + repo), ref: ref, path: path}
	r.mu.Lock()
	if r.templates == nil {
		r.templates = make(map[templateKey]*templateEntry)
	}
	e, ok := r.templates[key]
	if !ok {
		e = &templateEntry{}
		r.templates[key] = e
	}
	r.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.done {
		return e.content, e.notFound
	}
	content, err := r.client.GetFileContentAtRef(r.requestContext(ctx), owner, repo, path, ref)
	switch {
	case err == nil:
		e.done, e.content = true, content
	case forge.IsNotFound(err):
		e.done, e.notFound = true, err
	}
	return content, err
}
