package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// ---------------------------------------------------------------------------
// Authentication
// ---------------------------------------------------------------------------

// GetAuthenticatedUser returns the username of the authenticated GitLab user.
func (c *LiveClient) GetAuthenticatedUser(ctx context.Context) (string, error) {
	resp, err := c.get(ctx, "/user")
	if err != nil {
		return "", fmt.Errorf("get authenticated user: %w", err)
	}
	var user struct {
		Username string `json:"username"`
	}
	if err := decodeJSON(resp, &user); err != nil {
		return "", fmt.Errorf("decode user: %w", err)
	}
	return user.Username, nil
}

// GetAuthenticatedUserIdentity returns the display name and email of the
// authenticated GitLab user for Signed-off-by trailers.
//
// When name is empty, the username is used as a fallback. When email is
// empty, a noreply address is constructed from the user's ID and username
// to avoid producing malformed Signed-off-by trailers.
func (c *LiveClient) GetAuthenticatedUserIdentity(ctx context.Context) (*forge.UserIdentity, error) {
	resp, err := c.get(ctx, "/user")
	if err != nil {
		return nil, fmt.Errorf("get user identity: %w", err)
	}
	var user struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
		Email    string `json:"email"`
	}
	if err := decodeJSON(resp, &user); err != nil {
		return nil, fmt.Errorf("decode user identity: %w", err)
	}

	name := user.Name
	if name == "" {
		name = user.Username
	}
	email := user.Email
	if email == "" {
		host := "gitlab.com"
		if u, err := url.Parse(c.baseURL); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
		email = fmt.Sprintf("%d+%s@users.noreply.%s", user.ID, user.Username, host)
	}

	return &forge.UserIdentity{Name: name, Email: email}, nil
}

// GetTokenScopes returns nil because GitLab does not expose token scopes
// via an API response header the way GitHub does.
func (c *LiveClient) GetTokenScopes(_ context.Context) ([]string, error) {
	return nil, nil
}

// IsInstallationToken returns false because GitLab has no App installation
// token concept.
func (c *LiveClient) IsInstallationToken(_ context.Context) (bool, error) {
	return false, nil
}

// ---------------------------------------------------------------------------
// Repo-level secrets (CI/CD variables with protected+masked flags)
// ---------------------------------------------------------------------------

// CreateRepoSecret creates or updates a protected, masked CI/CD variable
// (secret). If the value doesn't meet GitLab's masking requirements (min
// 8 chars, single line, restricted charset), the variable is stored unmasked,
// except for secrets in maskingRequired, which fail instead of being stored
// unmasked. If the variable already exists, it is updated in place.
func (c *LiveClient) CreateRepoSecret(ctx context.Context, owner, repo, name, value string) error {
	basePath := fmt.Sprintf("/projects/%s/variables", projectPath(owner, repo))
	body := map[string]any{
		"key":               name,
		"value":             value,
		"protected":         true,
		"masked":            true,
		"variable_type":     "env_var",
		"environment_scope": "*",
	}
	resp, err := c.post(ctx, basePath, body)
	if err == nil {
		resp.Body.Close()
		return nil
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("create repo secret %s: %w", name, err)
	}

	if isMaskingError(apiErr) {
		if maskingRequired(name) {
			return fmt.Errorf("create repo secret %s: GitLab refused to mask it and it must not be stored unmasked: %w", name, err)
		}
		body["masked"] = false
		resp, err = c.post(ctx, basePath, body)
		if err == nil {
			resp.Body.Close()
			return nil
		}
		if !errors.As(err, &apiErr) {
			return fmt.Errorf("create repo secret %s: %w", name, err)
		}
	}

	if isAlreadyExistsError(apiErr) {
		return c.updateRepoSecret(ctx, owner, repo, name, value)
	}

	return fmt.Errorf("create repo secret %s: %w", name, err)
}

func (c *LiveClient) updateRepoSecret(ctx context.Context, owner, repo, name, value string) error {
	// The update targets the wildcard-scoped variable, so an
	// environment-specific variable with the same key is left alone.
	updatePath := wildcardVariablePath(owner, repo, name)
	// variable_type is set explicitly so replacing a file-type variable
	// converts it to an env var, as jobs read the credential from the
	// environment.
	body := map[string]any{
		"value":         value,
		"protected":     true,
		"masked":        true,
		"variable_type": "env_var",
	}
	resp, err := c.put(ctx, updatePath, body)
	if err == nil {
		resp.Body.Close()
		return nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && isMaskingError(apiErr) {
		if maskingRequired(name) {
			return fmt.Errorf("update repo secret %s: GitLab refused to mask it and it must not be stored unmasked: %w", name, err)
		}
		body["masked"] = false
		resp, err = c.put(ctx, updatePath, body)
		if err != nil {
			return fmt.Errorf("update repo secret %s: %w", name, err)
		}
		resp.Body.Close()
		return nil
	}
	return fmt.Errorf("update repo secret %s: %w", name, err)
}

// maskingRequired reports whether a secret holds a bearer credential or a
// signing key that must never be stored unmasked, so a server-side masking
// rejection is an error rather than a reason to retry with masked=false.
func maskingRequired(name string) bool {
	switch name {
	case forge.SecretOpenAIAPIKey, forge.SecretTriggerToken, forge.SecretWebhookSecret, forge.SecretGitLabTriggerAccountToken,
		forge.SecretGitLabPollerToken, forge.SecretGitLabAnalystToken, forge.SecretGitLabCoderToken,
		forge.SecretJiraToken, forge.SecretJiraClientSecret, forge.SecretTraceSigningKey:
		return true
	}
	// Custom role credentials (gitlabroles.CustomSecretName).
	return strings.HasPrefix(name, "FULLSEND_GITLAB_ROLE_") && strings.HasSuffix(name, "_TOKEN")
}

// isMaskingError reports whether a 400 response rejected the variable because
// its value cannot be masked. Some GitLab instances say so explicitly ("can
// not be masked"); others return only a generic field validation error,
// {"message":{"value":["is invalid"]}}, which extractMessage renders as
// "value: [is invalid]" (e.g. a value shorter than 8 characters). That error
// is treated as a masking rejection too; if the value is invalid for another
// reason, the unmasked retry fails and its error is returned. Secrets in
// maskingRequired are never retried unmasked either way.
func isMaskingError(err *APIError) bool {
	if err.StatusCode != http.StatusBadRequest {
		return false
	}
	msg := strings.ToLower(err.Message)
	if strings.Contains(msg, "mask") {
		return true
	}
	for part := range strings.SplitSeq(msg, "; ") {
		if strings.HasPrefix(part, "value: ") && strings.Contains(part, "is invalid") {
			return true
		}
	}
	return false
}

func isAlreadyExistsError(err *APIError) bool {
	if err.StatusCode == http.StatusConflict {
		return true
	}
	return err.StatusCode == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(err.Message), "has already been taken")
}

// wildcardVariablePath returns the API path of the wildcard-scoped variable
// with the given key. GitLab rejects a bare key lookup or deletion as
// ambiguous when the same key also exists for specific environments, so
// Fullsend-managed variables and secrets are addressed with an explicit
// wildcard scope filter.
func wildcardVariablePath(owner, repo, name string) string {
	query := url.Values{"filter[environment_scope]": {"*"}}
	return fmt.Sprintf("/projects/%s/variables/%s?%s", projectPath(owner, repo), url.PathEscape(name), query.Encode())
}

// RepoSecretExists checks whether a wildcard-scoped CI/CD variable (secret)
// exists. An environment-specific variable with the same key is ignored.
func (c *LiveClient) RepoSecretExists(ctx context.Context, owner, repo, name string) (bool, error) {
	path := wildcardVariablePath(owner, repo, name)
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return false, fmt.Errorf("check secret %s: %w", name, err)
	}

	if resp.StatusCode == http.StatusOK {
		resp.Body.Close()
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return false, nil
	}
	return false, checkStatus(resp, http.StatusOK)
}

// GetRepoSecretProtection reports whether a CI/CD variable exists and
// whether it is masked and protected. The variable value is decoded into
// nothing and never returned. The lookup is limited to the wildcard
// environment scope, the only one that reaches jobs declaring no
// environment; a variable that exists only for specific environments is
// reported as missing.
func (c *LiveClient) GetRepoSecretProtection(ctx context.Context, owner, repo, name string) (forge.SecretProtection, error) {
	path := wildcardVariablePath(owner, repo, name)
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return forge.SecretProtection{}, fmt.Errorf("check secret %s: %w", name, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return forge.SecretProtection{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return forge.SecretProtection{}, checkStatus(resp, http.StatusOK)
	}
	var v struct {
		Masked       bool   `json:"masked"`
		Protected    bool   `json:"protected"`
		VariableType string `json:"variable_type"`
		// Absent on very old GitLab versions, which only had the
		// wildcard scope.
		EnvironmentScope string `json:"environment_scope"`
	}
	if err := decodeJSON(resp, &v); err != nil {
		return forge.SecretProtection{}, fmt.Errorf("decode secret %s: %w", name, err)
	}
	return forge.SecretProtection{
		Exists:            true,
		Masked:            v.Masked,
		Protected:         v.Protected,
		FileType:          v.VariableType == "file",
		EnvironmentScoped: v.EnvironmentScope != "" && v.EnvironmentScope != "*",
	}, nil
}

// DeleteRepoSecret deletes a wildcard-scoped CI/CD variable (secret),
// leaving any environment-specific variable with the same key alone. It is
// idempotent: a 404 (variable already gone) is not treated as an error.
func (c *LiveClient) DeleteRepoSecret(ctx context.Context, owner, repo, name string) error {
	path := wildcardVariablePath(owner, repo, name)
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return fmt.Errorf("delete repo secret %s: %w", name, err)
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK ||
		resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil
	}
	return checkStatus(resp, http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Repo-level variables (CI/CD variables)
// ---------------------------------------------------------------------------

// CreateOrUpdateRepoVariable creates a CI/CD variable, or updates it if it
// already exists. GitLab returns either 409 Conflict or 400 Bad Request with
// "has already been taken" for duplicate keys.
func (c *LiveClient) CreateOrUpdateRepoVariable(ctx context.Context, owner, repo, name, value string) error {
	basePath := fmt.Sprintf("/projects/%s/variables", projectPath(owner, repo))
	createBody := map[string]any{
		"key":               name,
		"value":             value,
		"variable_type":     "env_var",
		"environment_scope": "*",
	}
	resp, err := c.post(ctx, basePath, createBody)
	if err == nil {
		resp.Body.Close()
		return nil
	}

	// If the variable already exists, update it. GitLab may return either
	// 409 (ErrAlreadyExists) or 400 with "has already been taken".
	alreadyExists := errors.Is(err, forge.ErrAlreadyExists)
	if !alreadyExists {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 400 &&
			strings.Contains(strings.ToLower(apiErr.Message), "has already been taken") {
			alreadyExists = true
		}
	}
	if !alreadyExists {
		return fmt.Errorf("create variable %s: %w", name, err)
	}

	updatePath := wildcardVariablePath(owner, repo, name)
	updateBody := map[string]any{
		"value":         value,
		"variable_type": "env_var",
	}
	resp, err = c.put(ctx, updatePath, updateBody)
	if err != nil {
		return fmt.Errorf("update variable %s: %w", name, err)
	}
	resp.Body.Close()
	return nil
}

// RepoVariableExists checks whether a CI/CD variable exists.
func (c *LiveClient) RepoVariableExists(ctx context.Context, owner, repo, name string) (bool, error) {
	path := wildcardVariablePath(owner, repo, name)
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return false, fmt.Errorf("check variable %s: %w", name, err)
	}

	if resp.StatusCode == http.StatusOK {
		resp.Body.Close()
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return false, nil
	}
	return false, checkStatus(resp, http.StatusOK)
}

// GetRepoVariable returns the value of a CI/CD variable's wildcard-scoped
// definition, the one jobs without an environment (Fullsend's agent jobs) see.
// A variable defined only for a named environment scope does not exist for
// this lookup, and a name defined for several scopes resolves to the wildcard
// one. Returns ("", false, nil) if no such variable exists.
func (c *LiveClient) GetRepoVariable(ctx context.Context, owner, repo, name string) (string, bool, error) {
	v, exists, err := c.GetRepoVariableInfo(ctx, owner, repo, name)
	return v.Value, exists, err
}

// GetRepoVariableInfo returns stored contents, the GitLab delivery type, and
// whether GitLab masks the value from job logs.
func (c *LiveClient) GetRepoVariableInfo(ctx context.Context, owner, repo, name string) (forge.RepoVariable, bool, error) {
	path := wildcardVariablePath(owner, repo, name)
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return forge.RepoVariable{}, false, fmt.Errorf("get variable %s: %w", name, err)
	}

	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return forge.RepoVariable{}, false, nil
	}
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return forge.RepoVariable{}, false, fmt.Errorf("get variable %s: %w", name, err)
	}

	var result struct {
		Value        string `json:"value"`
		VariableType string `json:"variable_type"`
		Masked       bool   `json:"masked"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return forge.RepoVariable{}, false, fmt.Errorf("decode variable %s: %w", name, err)
	}
	return forge.RepoVariable{Value: result.Value, FileType: result.VariableType == "file", Masked: result.Masked}, true, nil
}

// ListRepoVariables returns all CI/CD variables for a project as a
// key-to-value map. Results are paginated; the method follows pagination
// until all variables are fetched. When a key exists for several
// environment scopes, the wildcard-scoped value wins regardless of list
// order, so the value always belongs to the same variable that the
// wildcard-scoped individual secret and variable operations address. A key
// defined only for a named environment is also listed for inventory purposes,
// but individual wildcard-scoped lookups report it absent.
func (c *LiveClient) ListRepoVariables(ctx context.Context, owner, repo string) (map[string]string, error) {
	const perPage = 100
	const maxPages = 100
	result := make(map[string]string)
	wildcard := make(map[string]bool)

	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/variables?per_page=%d&page=%d", projectPath(owner, repo), perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list repo variables page %d: %w", page, err)
		}

		var vars []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
			// Absent on very old GitLab versions, which only had the
			// wildcard scope.
			EnvironmentScope string `json:"environment_scope"`
		}
		if err := decodeJSON(resp, &vars); err != nil {
			return nil, fmt.Errorf("decode repo variables page %d: %w", page, err)
		}

		for _, v := range vars {
			isWildcard := v.EnvironmentScope == "" || v.EnvironmentScope == "*"
			if wildcard[v.Key] && !isWildcard {
				continue
			}
			result[v.Key] = v.Value
			if isWildcard {
				wildcard[v.Key] = true
			}
		}

		if len(vars) < perPage {
			return result, nil
		}
	}

	return nil, fmt.Errorf("list repo variables: pagination exceeded %d pages", maxPages)
}

// AcquireProjectLease takes a project-wide lease implemented as a
// wildcard-scoped CI/CD variable. GitLab rejects a second variable with the
// same key and scope, so creation succeeds for exactly one caller across all
// installer processes. It reports false, without error, when the lease is
// already held. The variable is neither masked nor protected: it carries no
// secret, only the holder's identity.
func (c *LiveClient) AcquireProjectLease(ctx context.Context, owner, repo, name, holder string) (bool, error) {
	body := map[string]any{
		"key":               name,
		"value":             holder,
		"variable_type":     "env_var",
		"environment_scope": "*",
	}
	resp, err := c.post(ctx, fmt.Sprintf("/projects/%s/variables", projectPath(owner, repo)), body)
	if err == nil {
		resp.Body.Close()
		return true, nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && isAlreadyExistsError(apiErr) {
		return false, nil
	}
	return false, fmt.Errorf("create project lease %q: %w", name, err)
}

// ReleaseProjectLease deletes the lease variable only while it still holds
// holder, so a lease taken over by an operator or another installer is never
// removed by a stale holder.
//
// The holder check and the DELETE are separate requests: GitLab offers no
// conditional delete for CI/CD variables. If the lease is deleted and
// re-acquired by another holder between the two, the DELETE removes that
// newer holder's lease. Callers must therefore never take over a lease (for
// example by deleting it manually) while a previous holder may still release
// it.
func (c *LiveClient) ReleaseProjectLease(ctx context.Context, owner, repo, name, holder string) error {
	current, found, err := c.GetRepoVariable(ctx, owner, repo, name)
	if err != nil {
		return err
	}
	if !found || current != holder {
		return nil
	}
	// The DELETE is sent exactly once. If it removed this holder's lease but
	// the response was lost, a retry could run after another installer has
	// acquired the variable and delete that installer's lease. An ambiguous
	// failure is reported instead so the operator can inspect the variable.
	resp, err := c.doAttempts(ctx, http.MethodDelete, wildcardVariablePath(owner, repo, name), nil, 1)
	if err != nil {
		return fmt.Errorf("delete project lease %q: %w", name, err)
	}
	defer resp.Body.Close()
	if err := checkStatus(resp, http.StatusOK, http.StatusAccepted, http.StatusNoContent); err != nil && !errors.Is(err, forge.ErrNotFound) {
		return fmt.Errorf("delete project lease %q: %w", name, err)
	}
	return nil
}

// DeleteRepoVariable deletes a CI/CD variable. It is idempotent:
// a 404 (variable already gone) is not treated as an error.
func (c *LiveClient) DeleteRepoVariable(ctx context.Context, owner, repo, name string) error {
	path := wildcardVariablePath(owner, repo, name)
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return fmt.Errorf("delete repo variable %s: %w", name, err)
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK ||
		resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil
	}
	return checkStatus(resp, http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Org-level secrets — not supported (GitLab per-repo mode)
// ---------------------------------------------------------------------------

// OrgSecretExists is not supported on GitLab (per-repo mode).
func (c *LiveClient) OrgSecretExists(_ context.Context, _, _ string) (bool, error) {
	return false, forge.ErrNotSupported
}

// InheritedRepoSecretExists is not supported for GitLab CI/CD variables.
func (c *LiveClient) InheritedRepoSecretExists(_ context.Context, _, _, _ string) (bool, error) {
	return false, forge.ErrNotSupported
}

// DeleteOrgSecret is not supported on GitLab (per-repo mode).
func (c *LiveClient) DeleteOrgSecret(_ context.Context, _, _ string) error {
	return forge.ErrNotSupported
}

// ---------------------------------------------------------------------------
// Org-level variables — not supported (GitLab per-repo mode)
// ---------------------------------------------------------------------------

// CreateOrUpdateOrgVariableAll is not supported on GitLab (per-repo mode).
func (c *LiveClient) CreateOrUpdateOrgVariableAll(_ context.Context, _, _, _ string) error {
	return forge.ErrNotSupported
}

// GetOrgVariable is not supported on GitLab (per-repo mode).
func (c *LiveClient) GetOrgVariable(_ context.Context, _, _ string) (string, bool, error) {
	return "", false, forge.ErrNotSupported
}

// ListOrgVariables inspects group variables inherited by a project.
func (c *LiveClient) ListOrgVariables(ctx context.Context, org string) ([]forge.OrgVariable, error) {
	return c.listVariableNames(ctx, "/groups/"+url.PathEscape(org)+"/variables", "group", false)
}

// ListInheritedRepoVariables lists the variables a project inherits: those of
// every ancestor group of its namespace (owner may hold only the first path
// component of a nested project, the rest leading repo) and, on self-managed
// GitLab, the instance-level variables. Only NonBlank metadata is returned, never values, and a name
// defined at several levels uses the nearest group before the instance. A namespace counts as personal,
// with no group variables, only once the Namespaces API reports it as a user
// namespace. A scope that cannot be inspected (a group the caller cannot
// read, an unverifiable namespace, or the instance level without
// administrator access) does not stop the remaining scopes from being read:
// the variables collected are returned together with a
// *forge.UnverifiedScopesError naming the unknown scopes.
func (c *LiveClient) ListInheritedRepoVariables(ctx context.Context, owner, repo string) ([]forge.OrgVariable, error) {
	namespace := owner
	if slash := strings.LastIndex(repo, "/"); slash >= 0 {
		namespace += "/" + repo[:slash]
	}
	parts := strings.Split(namespace, "/")
	var result []forge.OrgVariable
	var unverified []string
	seen := map[string]int{}
	add := func(vars []forge.OrgVariable, override bool) {
		for _, v := range vars {
			if index, found := seen[v.Name]; found {
				if override {
					result[index] = v
				}
			} else {
				seen[v.Name] = len(result)
				result = append(result, v)
			}
		}
	}
	for i := range parts {
		group := strings.Join(parts[:i+1], "/")
		// Fullsend's agent jobs declare no environment, so a group variable
		// scoped to a named environment is never visible to them and does
		// not count as inherited.
		vars, err := c.listVariableNames(ctx, "/groups/"+url.PathEscape(group)+"/variables", "group", true)
		if forge.IsNotFound(err) && len(parts) == 1 && c.isUserNamespace(ctx, group) {
			continue // personal namespace, verified
		}
		if forge.IsNotFound(err) || forge.IsForbidden(err) {
			unverified = append(unverified, "group "+group)
			continue
		}
		if err != nil {
			return nil, err
		}
		add(vars, true)
	}
	// The instance endpoint needs administrator access, which most callers
	// lack; that must not hide the group variables already collected, but
	// the instance scope stays unverified.
	instance, err := c.ListInstanceVariables(ctx)
	if forge.IsForbidden(err) {
		unverified = append(unverified, "instance")
	} else if err != nil {
		return nil, err
	}
	add(instance, false)
	if len(unverified) > 0 {
		return result, &forge.UnverifiedScopesError{Scopes: unverified}
	}
	return result, nil
}

// isUserNamespace reports whether the Namespaces API positively identifies
// path as a personal (user) namespace. Any failure to tell leaves it
// unverified: a group the caller cannot see also answers 404.
func (c *LiveClient) isUserNamespace(ctx context.Context, path string) bool {
	resp, err := c.get(ctx, "/namespaces/"+url.PathEscape(path))
	if err != nil {
		return false
	}
	var ns struct {
		Kind string `json:"kind"`
	}
	if err := decodeJSON(resp, &ns); err != nil {
		return false
	}
	return ns.Kind == "user"
}

// ListInstanceVariables lists the names of instance-level CI/CD variables,
// which self-managed GitLab administrators can set and which every project
// inherits. The endpoint needs administrator access, so a caller without it
// receives forge.ErrForbidden. GitLab.com has no user-managed instance-level
// variables, so no overrides exist there and the list is empty.
func (c *LiveClient) ListInstanceVariables(ctx context.Context) ([]forge.OrgVariable, error) {
	if u, err := url.Parse(c.baseURL); err == nil && strings.EqualFold(u.Hostname(), "gitlab.com") {
		return nil, nil
	}
	return c.listVariableNames(ctx, "/admin/ci/variables", "instance", false)
}

// listVariableNames pages through a CI/CD variables endpoint and returns the
// variable names. scope names the variable level in error messages. With
// wildcardOnly, variables restricted to a named environment scope are skipped.
func (c *LiveClient) listVariableNames(ctx context.Context, path, scope string, wildcardOnly bool) ([]forge.OrgVariable, error) {
	const perPage = 100
	const maxPages = 100
	var result []forge.OrgVariable
	for page := 1; page <= maxPages; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("%s?per_page=%d&page=%d", path, perPage, page))
		if err != nil {
			return nil, fmt.Errorf("list %s variables page %d: %w", scope, page, err)
		}
		var vars []struct {
			Key              string  `json:"key"`
			Value            *string `json:"value"`
			EnvironmentScope string  `json:"environment_scope"`
			VariableType     string  `json:"variable_type"`
		}
		if err := decodeJSON(resp, &vars); err != nil {
			return nil, fmt.Errorf("decode %s variables page %d: %w", scope, page, err)
		}
		for _, v := range vars {
			if wildcardOnly && v.EnvironmentScope != "" && v.EnvironmentScope != "*" {
				continue
			}
			variable := forge.OrgVariable{Name: v.Key}
			if v.Value != nil || v.VariableType == "file" {
				nonblank := v.VariableType == "file" || strings.TrimSpace(*v.Value) != ""
				variable.NonBlank = &nonblank
			}
			result = append(result, variable)
		}
		if len(vars) < perPage {
			return result, nil
		}
	}
	return nil, fmt.Errorf("list %s variables: pagination exceeded %d pages", scope, maxPages)
}

// DeleteOrgVariable is not supported on GitLab (per-repo mode).
func (c *LiveClient) DeleteOrgVariable(_ context.Context, _, _ string) error {
	return forge.ErrNotSupported
}

// ---------------------------------------------------------------------------
// CI/Workflow operations — mapped from GitLab pipelines/jobs to forge types
// ---------------------------------------------------------------------------

// mapPipelineStatus maps a GitLab pipeline or job status to the portable
// forge (Status, Conclusion) pair used by the behaviour test framework.
//
// GitLab statuses: created, waiting_for_resource, preparing, pending,
// running, success, failed, canceled, skipped, manual, scheduled.
func mapPipelineStatus(glStatus string) (status, conclusion string) {
	switch glStatus {
	case "success":
		return "completed", "success"
	case "failed":
		return "completed", "failure"
	case "canceled":
		return "completed", "cancelled"
	case "skipped":
		return "completed", "skipped"
	default:
		// created, waiting_for_resource, preparing, pending, running,
		// manual, scheduled — all in-progress from the forge's perspective.
		return "in_progress", ""
	}
}

// pipelineToWorkflowRun converts a GitLab pipeline JSON response to a
// portable forge.WorkflowRun.
func pipelineToWorkflowRun(p glPipeline) forge.WorkflowRun {
	status, conclusion := mapPipelineStatus(p.Status)
	return forge.WorkflowRun{
		ID:             int(p.ID),
		Name:           p.Ref,
		Event:          p.Source,
		Status:         status,
		ProviderStatus: p.Status,
		Conclusion:     conclusion,
		HTMLURL:        p.WebURL,
		CreatedAt:      p.CreatedAt,
	}
}

// glPipeline is the JSON shape returned by GET /projects/:id/pipelines
// and GET /projects/:id/pipelines/:pid.
type glPipeline struct {
	ID        int64  `json:"id"`
	Status    string `json:"status"`
	Ref       string `json:"ref"`
	Source    string `json:"source"`
	WebURL    string `json:"web_url"`
	CreatedAt string `json:"created_at"`
}

// glJob is the JSON shape returned by GET /projects/:id/pipelines/:pid/jobs.
type glJob struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Artifacts []struct {
		Filename string `json:"filename"`
	} `json:"artifacts"`
}

// GetWorkflow is not supported on GitLab — GitLab CI configuration lives
// in .gitlab-ci.yml, not in individually addressable workflow objects.
func (c *LiveClient) GetWorkflow(_ context.Context, _, _, _ string) (*forge.Workflow, error) {
	return nil, forge.ErrNotSupported
}

// GetLatestWorkflowRun returns the newest pipeline for the project,
// optionally filtered by ref (workflowFile is treated as the ref name).
func (c *LiveClient) GetLatestWorkflowRun(ctx context.Context, owner, repo, workflowFile string) (*forge.WorkflowRun, error) {
	path := fmt.Sprintf("/projects/%s/pipelines?per_page=1&order_by=id&sort=desc",
		projectPath(owner, repo))
	if workflowFile != "" {
		path += "&ref=" + url.QueryEscape(workflowFile)
	}
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get latest pipeline: %w", err)
	}
	var pipelines []glPipeline
	if err := decodeJSON(resp, &pipelines); err != nil {
		return nil, fmt.Errorf("decode latest pipeline: %w", err)
	}
	if len(pipelines) == 0 {
		return nil, nil
	}
	run := pipelineToWorkflowRun(pipelines[0])
	return &run, nil
}

// GetWorkflowRun returns a single pipeline by ID, mapped to a WorkflowRun.
func (c *LiveClient) GetWorkflowRun(ctx context.Context, owner, repo string, runID int) (*forge.WorkflowRun, error) {
	path := fmt.Sprintf("/projects/%s/pipelines/%d",
		projectPath(owner, repo), runID)
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get pipeline %d: %w", runID, err)
	}
	var p glPipeline
	if err := decodeJSON(resp, &p); err != nil {
		return nil, fmt.Errorf("decode pipeline %d: %w", runID, err)
	}
	run := pipelineToWorkflowRun(p)
	return &run, nil
}

// DispatchWorkflow is not directly supported on GitLab — use CreatePipeline
// with variables instead (already implemented above).
func (c *LiveClient) DispatchWorkflow(_ context.Context, _, _, _, _ string, _ map[string]string) error {
	return forge.ErrNotSupported
}

// ListWorkflowRuns lists recent pipelines, optionally filtered by ref
// (workflowFile is treated as the ref name). Returns up to 100 pipelines.
func (c *LiveClient) ListWorkflowRuns(ctx context.Context, owner, repo, workflowFile string) ([]forge.WorkflowRun, error) {
	path := fmt.Sprintf("/projects/%s/pipelines?per_page=100&order_by=id&sort=desc",
		projectPath(owner, repo))
	if workflowFile != "" {
		path += "&ref=" + url.QueryEscape(workflowFile)
	}
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("list pipelines: %w", err)
	}
	var pipelines []glPipeline
	if err := decodeJSON(resp, &pipelines); err != nil {
		return nil, fmt.Errorf("decode pipelines: %w", err)
	}
	runs := make([]forge.WorkflowRun, len(pipelines))
	for i, p := range pipelines {
		runs[i] = pipelineToWorkflowRun(p)
	}
	return runs, nil
}

// ListWorkflowRunsSince lists pipelines for workflowFile (treated as the ref
// name, as in ListWorkflowRuns), paginating through as many 100-per-page
// requests as needed to reach pipelines created at or after since instead of
// ListWorkflowRuns's single page. Pipelines are requested newest-first, so
// once a page's pipeline was created before since (or a short page signals
// the end of the listing), earlier pages cannot contain anything newer and
// pagination stops (#7996 review — mirrors the GitHub driver's fix for
// earliest-round selection truncation). It also stops once GitLab's
// X-Next-Page response header is empty, the same signal ListWorkflowRunJobs
// already honors, so a final page containing exactly perPage pipelines does
// not trigger one more, empty, page request (#7996 review).
func (c *LiveClient) ListWorkflowRunsSince(ctx context.Context, owner, repo, workflowFile string, since time.Time) ([]forge.WorkflowRun, error) {
	const maxPages = 100
	const perPage = 100
	proj := projectPath(owner, repo)
	var all []forge.WorkflowRun
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/pipelines?per_page=%d&page=%d&order_by=id&sort=desc", proj, perPage, page)
		if workflowFile != "" {
			path += "&ref=" + url.QueryEscape(workflowFile)
		}
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list pipelines since page %d: %w", page, err)
		}
		var pipelines []glPipeline
		if err := decodeJSON(resp, &pipelines); err != nil {
			return nil, fmt.Errorf("decode pipelines since page %d: %w", page, err)
		}
		if len(pipelines) == 0 {
			return all, nil
		}
		reachedBoundary := false
		for _, p := range pipelines {
			if runTime, parseErr := time.Parse(time.RFC3339, p.CreatedAt); parseErr == nil && runTime.Before(since) {
				reachedBoundary = true
				break
			}
			all = append(all, pipelineToWorkflowRun(p))
		}
		nextPage := resp.Header.Get("X-Next-Page")
		if reachedBoundary || nextPage == "" || len(pipelines) < perPage {
			return all, nil
		}
	}
	return nil, fmt.Errorf("list pipelines since: pagination exceeded %d pages", maxPages)
}

// ListRecentWorkflowRuns lists the most recent pipelines regardless of ref.
func (c *LiveClient) ListRecentWorkflowRuns(ctx context.Context, owner, repo string, perPage int) ([]forge.WorkflowRun, error) {
	if perPage <= 0 {
		perPage = 20
	}
	if perPage > 100 {
		perPage = 100
	}
	path := fmt.Sprintf("/projects/%s/pipelines?per_page=%d&order_by=id&sort=desc",
		projectPath(owner, repo), perPage)
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("list recent pipelines: %w", err)
	}
	var pipelines []glPipeline
	if err := decodeJSON(resp, &pipelines); err != nil {
		return nil, fmt.Errorf("decode recent pipelines: %w", err)
	}
	runs := make([]forge.WorkflowRun, len(pipelines))
	for i, p := range pipelines {
		runs[i] = pipelineToWorkflowRun(p)
	}
	return runs, nil
}

// ListWorkflowRunJobs lists the jobs for a given pipeline, mapped to
// WorkflowJob.
func (c *LiveClient) ListWorkflowRunJobs(ctx context.Context, owner, repo string, runID int) ([]forge.WorkflowJob, error) {
	const maxPages = 100
	const perPage = 100
	proj := projectPath(owner, repo)
	var result []forge.WorkflowJob
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/pipelines/%d/jobs?per_page=%d&page=%d",
			proj, runID, perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			if page == 1 && forge.IsNotFound(err) {
				// GitLab has been observed to 404 the first page for
				// pipelines that have not started; the cause is unverified
				// (#9124). Report the shape only — absence still depends on
				// the run status. A later-page 404 is a partially readable
				// listing and never carries the sentinel.
				return nil, fmt.Errorf("list pipeline jobs page %d: %w: %w", page, forge.ErrJobsListingNotFoundFirstPage, err)
			}
			return nil, fmt.Errorf("list pipeline jobs page %d: %w", page, err)
		}
		var jobs []glJob
		if err := decodeJSON(resp, &jobs); err != nil {
			return nil, fmt.Errorf("decode pipeline jobs page %d: %w", page, err)
		}
		for _, j := range jobs {
			status, conclusion := mapPipelineStatus(j.Status)
			result = append(result, forge.WorkflowJob{
				ID:         int(j.ID),
				Name:       j.Name,
				Status:     status,
				Conclusion: conclusion,
			})
		}
		nextPage := resp.Header.Get("X-Next-Page")
		if nextPage == "" || len(jobs) < perPage {
			return result, nil
		}
	}
	return nil, fmt.Errorf("list pipeline jobs: pagination exceeded %d pages", maxPages)
}

// ListWorkflowRunArtifacts lists the artifacts produced by a pipeline's
// jobs. GitLab artifacts are per-job; this method enumerates all jobs
// and returns one WorkflowArtifact per job that has artifacts.
func (c *LiveClient) ListWorkflowRunArtifacts(ctx context.Context, owner, repo string, runID int) ([]forge.WorkflowArtifact, error) {
	path := fmt.Sprintf("/projects/%s/pipelines/%d/jobs?per_page=100",
		projectPath(owner, repo), runID)
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("list pipeline job artifacts: %w", err)
	}
	var jobs []glJob
	if err := decodeJSON(resp, &jobs); err != nil {
		return nil, fmt.Errorf("decode pipeline job artifacts: %w", err)
	}
	var arts []forge.WorkflowArtifact
	for _, j := range jobs {
		if len(j.Artifacts) > 0 {
			arts = append(arts, forge.WorkflowArtifact{
				ID:   int(j.ID),
				Name: j.Name,
			})
		}
	}
	return arts, nil
}

// DownloadWorkflowRunArtifact downloads the artifact archive for a
// GitLab job (the artifactID is the job ID).
func (c *LiveClient) DownloadWorkflowRunArtifact(ctx context.Context, owner, repo string, artifactID int) ([]byte, error) {
	path := fmt.Sprintf("/projects/%s/jobs/%d/artifacts",
		projectPath(owner, repo), artifactID)
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, fmt.Errorf("download job artifacts: %w", err)
	}
	defer resp.Body.Close()
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return nil, err
	}
	const maxArtifactSize = 100 << 20 // 100 MiB
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArtifactSize+1))
	if err != nil {
		return nil, fmt.Errorf("read job artifacts: %w", err)
	}
	if int64(len(data)) > maxArtifactSize {
		return nil, fmt.Errorf("artifact exceeds %d byte limit", maxArtifactSize)
	}
	return data, nil
}

// ListRepositoryArtifacts lists recent jobs that have artifacts across the
// project. Each job with artifacts is returned as a RepositoryArtifact
// with the job ID, name, creation time, and parent pipeline ID.
func (c *LiveClient) ListRepositoryArtifacts(ctx context.Context, owner, repo string, perPage int) ([]forge.RepositoryArtifact, error) {
	if perPage <= 0 {
		perPage = 20
	}
	if perPage > 100 {
		perPage = 100
	}
	path := fmt.Sprintf("/projects/%s/jobs?per_page=%d&order_by=id&sort=desc",
		projectPath(owner, repo), perPage)
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("list project jobs: %w", err)
	}
	var jobs []struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		CreatedAt string `json:"created_at"`
		Pipeline  struct {
			ID int64 `json:"id"`
		} `json:"pipeline"`
		Artifacts []struct {
			Filename string `json:"filename"`
		} `json:"artifacts"`
	}
	if err := decodeJSON(resp, &jobs); err != nil {
		return nil, fmt.Errorf("decode project jobs: %w", err)
	}
	var result []forge.RepositoryArtifact
	for _, j := range jobs {
		if len(j.Artifacts) > 0 {
			result = append(result, forge.RepositoryArtifact{
				ID:            int(j.ID),
				Name:          j.Name,
				CreatedAt:     j.CreatedAt,
				WorkflowRunID: int(j.Pipeline.ID),
			})
		}
	}
	return result, nil
}

// Trace-size caps for GetWorkflowRunLogs. Package-level vars, not function
// constants, so tests can lower them through this seam instead of moving
// ~100 MiB of trace bytes per subtest (docs/contributing/go-code.md,
// injectable variables).
var (
	maxTraceSize     int64 = 10 << 20  // 10 MiB per job
	maxAggregateSize int64 = 100 << 20 // 100 MiB total across all jobs
)

// GetWorkflowRunLogs concatenates the trace (log output) of each job in a
// pipeline that was not skipped, separated by headers; a skipped job never
// ran, so only its header is written and its trace is not fetched.
func (c *LiveClient) GetWorkflowRunLogs(ctx context.Context, owner, repo string, runID int) (string, error) {
	jobs, err := c.ListWorkflowRunJobs(ctx, owner, repo, runID)
	if err != nil {
		return "", fmt.Errorf("list jobs for logs: %w", err)
	}

	var b strings.Builder
	var totalRead int64
	for _, j := range jobs {
		// A skipped job never ran, so it has no trace to fetch: GitLab
		// answers an empty 200 for a traceless job (lib/api/ci/jobs.rb
		// serves "body trace || ''" after find_build! and the read
		// check), so the request would only be wasted — the same skip
		// the GitHub client carries before its log download.
		// Checked before the aggregate limit: the limit caps fetched
		// bytes, not the job listing, so a skipped job's header is
		// written even once the cap is reached and the snapshot stays
		// complete for the behaviour reader.
		if j.Conclusion == "skipped" {
			fmt.Fprintf(&b, "=== Job %d (%s) [skipped] ===\n", j.ID, j.Name)
			continue
		}
		if totalRead >= maxAggregateSize {
			fmt.Fprintf(&b, "=== %s (%d bytes) reached, skipping remaining jobs ===\n", forge.LogNoteAggregateTraceLimit, maxAggregateSize)
			break
		}
		tracePath := fmt.Sprintf("/projects/%s/jobs/%d/trace",
			projectPath(owner, repo), j.ID)
		resp, err := c.do(ctx, http.MethodGet, tracePath, nil)
		if err != nil {
			fmt.Fprintf(&b, "=== Job %d (%s): %s %v ===\n", j.ID, j.Name, forge.LogNoteErrorFetchingTrace, err)
			continue
		}
		if err := checkStatus(resp, http.StatusOK); err != nil {
			resp.Body.Close()
			fmt.Fprintf(&b, "=== Job %d (%s): %s %v ===\n", j.ID, j.Name, forge.LogNoteErrorFetchingTrace, err)
			continue
		}
		remaining := maxAggregateSize - totalRead
		if remaining > maxTraceSize {
			remaining = maxTraceSize
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, remaining+1))
		resp.Body.Close()
		if readErr != nil {
			fmt.Fprintf(&b, "=== Job %d (%s): %s %v ===\n", j.ID, j.Name, forge.LogNoteErrorReadingTrace, readErr)
			continue
		}
		truncated := int64(len(data)) > remaining
		if truncated {
			data = data[:remaining]
		}
		totalRead += int64(len(data))
		fmt.Fprintf(&b, "=== Job %d (%s) ===\n%s\n", j.ID, j.Name, string(data))
		if truncated {
			fmt.Fprintf(&b, "=== Job %d (%s): %s %d bytes ===\n", j.ID, j.Name, forge.LogNoteTraceTruncated, remaining)
		}
	}
	return b.String(), nil
}

// GetWorkflowRunAnnotations returns an empty slice — GitLab CI has no
// annotations concept equivalent to GitHub Actions check-run annotations.
func (c *LiveClient) GetWorkflowRunAnnotations(_ context.Context, _, _ string, _ int) ([]forge.Annotation, error) {
	return nil, nil
}

// ---------------------------------------------------------------------------
// Pipeline creation (API-triggered dispatch)
// ---------------------------------------------------------------------------

// CreatePipeline creates a new pipeline on the given ref with the given
// variables via POST /projects/:id/pipeline. Returns the pipeline ID and
// web URL. Used by the cron-poller to dispatch agent stages directly.
func (c *LiveClient) CreatePipeline(ctx context.Context, owner, repo, ref string, variables map[string]string) (*forge.Pipeline, error) {
	path := fmt.Sprintf("/projects/%s/pipeline", projectPath(owner, repo))

	type pipelineVar struct {
		Key          string `json:"key"`
		Value        string `json:"value"`
		VariableType string `json:"variable_type"`
	}

	vars := make([]pipelineVar, 0, len(variables))
	for k, v := range variables {
		vars = append(vars, pipelineVar{Key: k, Value: v, VariableType: "env_var"})
	}

	body := map[string]any{
		"ref":       ref,
		"variables": vars,
	}

	resp, err := c.post(ctx, path, body)
	if err != nil {
		return nil, fmt.Errorf("create pipeline: %w", err)
	}

	var result struct {
		ID     int64  `json:"id"`
		WebURL string `json:"web_url"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode pipeline response: %w", err)
	}

	return &forge.Pipeline{ID: result.ID, WebURL: result.WebURL}, nil
}

// pipelineCreationLimitPrefix starts the validation error GitLab returns,
// as HTTP 400, when a project has created too many pipelines in the last
// minute (lib/gitlab/ci/pipeline/chain/limit/rate_limit.rb in GitLab). GitLab
// sends no machine-readable code for it, so the stable start of the
// sentence is matched rather than the whole sentence.
const pipelineCreationLimitPrefix = "Too many pipelines created"

// IsPipelineCreationLimit distinguishes GitLab's per-minute pipeline
// creation limit from unrelated 400s and the general API's 429. A 400 whose
// message does not start that way, such as a reworded or translated one, is
// not recognized and fails like any other validation error.
func IsPipelineCreationLimit(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(apiErr.Message, pipelineCreationLimitPrefix)
}

// CreatePipelineWithInputs creates a new pipeline on the given ref using
// GitLab CI/CD Inputs (POST /projects/:id/pipeline with an "inputs" object)
// instead of the user-defined "variables" array CreatePipeline sends. This
// request never includes a "variables" field, so it remains usable when a
// project's ci_pipeline_variables_minimum_override_role is set to
// forge.PipelineVarOverrideNoOneAllowed — GitLab's variable-override gate
// does not govern pipeline inputs. See forge.PipelineInputValue for the
// supported value shapes.
func (c *LiveClient) CreatePipelineWithInputs(ctx context.Context, owner, repo, ref string, inputs map[string]forge.PipelineInputValue) (*forge.Pipeline, error) {
	return c.createPipelineWithInputs(ctx, time.Time{}, owner, repo, ref, inputs)
}

func (c *LiveClient) createPipelineWithInputs(ctx context.Context, deadline time.Time, owner, repo, ref string, inputs map[string]forge.PipelineInputValue) (*forge.Pipeline, error) {
	path := fmt.Sprintf("/projects/%s/pipeline", projectPath(owner, repo))

	in := inputs
	if in == nil {
		in = map[string]forge.PipelineInputValue{}
	}
	body := map[string]any{
		"ref":    ref,
		"inputs": in,
	}

	resp, err := c.postBefore(ctx, deadline, path, body)
	if err != nil {
		return nil, fmt.Errorf("create pipeline with inputs: %w", err)
	}

	var result struct {
		ID     int64  `json:"id"`
		WebURL string `json:"web_url"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode pipeline response: %w", err)
	}

	return &forge.Pipeline{ID: result.ID, WebURL: result.WebURL}, nil
}

// TriggerPipelineWithJobToken creates a downstream pipeline on ref through
// the pipeline trigger API, authenticated by the running job's CI_JOB_TOKEN
// and parameterized by typed pipeline inputs (#8438). GitLab records such a
// pipeline with source "pipeline" and attributes it to the user who owns
// the calling job, so the protected-branch admission of the new pipeline is
// that user's, not the client's PAT owner's. The client's PRIVATE-TOKEN is
// deliberately not sent: the job token alone authenticates the request,
// and sending both would make the creating identity ambiguous.
//
// The job token travels in the JSON body, never in the URL, so it cannot
// appear in a logged request path. The request is sent exactly once: a
// retry after an ambiguous outcome could start a duplicate agent pipeline.
// A nonzero deadline limits when the request may start.
func (c *LiveClient) TriggerPipelineWithJobToken(ctx context.Context, deadline time.Time, owner, repo, ref, jobToken string, inputs map[string]forge.PipelineInputValue) (*forge.Pipeline, error) {
	if jobToken == "" {
		return nil, fmt.Errorf("trigger pipeline with job token: CI job token is empty")
	}
	in := inputs
	if in == nil {
		in = map[string]forge.PipelineInputValue{}
	}
	bodyData, err := json.Marshal(map[string]any{
		"token":  jobToken,
		"ref":    ref,
		"inputs": in,
	})
	if err != nil {
		return nil, fmt.Errorf("trigger pipeline with job token: marshal request body: %w", err)
	}
	path := fmt.Sprintf("/projects/%s/trigger/pipeline", projectPath(owner, repo))
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return nil, fmt.Errorf("trigger pipeline with job token: %w", context.DeadlineExceeded)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL(path), bytes.NewReader(bodyData))
	if err != nil {
		return nil, fmt.Errorf("trigger pipeline with job token: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// The body carries the job token and is replayable, so a 307/308 would
	// forward it (and the ref and signed inputs) to wherever the response
	// points, cross-origin or over cleartext. Never follow redirects on this
	// request: the redirect response is returned and rejected below.
	noRedirect := *c.http
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trigger pipeline with job token: http POST %s: %w", path, err)
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusCreated); err != nil {
		return nil, fmt.Errorf("trigger pipeline with job token: %w", err)
	}
	var result struct {
		ID     int64  `json:"id"`
		WebURL string `json:"web_url"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode triggered pipeline response: %w", err)
	}
	return &forge.Pipeline{ID: result.ID, WebURL: result.WebURL}, nil
}

// ---------------------------------------------------------------------------
// Pipeline schedules (GitLab-native)
// ---------------------------------------------------------------------------

// CreatePipelineSchedule creates a pipeline schedule and attaches variables.
// Returns the schedule ID.
func (c *LiveClient) CreatePipelineSchedule(ctx context.Context, owner, repo, ref, description, cron string, variables map[string]string) (int64, error) {
	return c.CreatePipelineScheduleWithActive(ctx, owner, repo, ref, description, cron, variables, true)
}

// CreatePipelineScheduleWithActive creates a pipeline schedule and attaches
// variables. GitLab creates a schedule active unless the request says
// otherwise, so an inactive schedule sends active=false in the create
// request itself: a separate disable afterwards leaves a window in which the
// schedule is active and can fire. The attribute is omitted for an active
// schedule, keeping that request unchanged.
func (c *LiveClient) CreatePipelineScheduleWithActive(ctx context.Context, owner, repo, ref, description, cron string, variables map[string]string, active bool) (int64, error) {
	path := fmt.Sprintf("/projects/%s/pipeline_schedules", projectPath(owner, repo))
	body := map[string]any{
		"ref":           ref,
		"description":   description,
		"cron":          cron,
		"cron_timezone": "UTC",
	}
	if !active {
		body["active"] = false
	}
	resp, err := c.post(ctx, path, body)
	if err != nil {
		return 0, fmt.Errorf("create pipeline schedule: %w", err)
	}

	var schedule struct {
		ID int64 `json:"id"`
	}
	if err := decodeJSON(resp, &schedule); err != nil {
		return 0, fmt.Errorf("decode pipeline schedule: %w", err)
	}

	for key, value := range variables {
		varPath := fmt.Sprintf("/projects/%s/pipeline_schedules/%d/variables",
			projectPath(owner, repo), schedule.ID)
		varBody := map[string]string{
			"key":   key,
			"value": value,
		}
		varResp, err := c.post(ctx, varPath, varBody)
		if err != nil {
			_ = c.DeletePipelineSchedule(ctx, owner, repo, schedule.ID)
			return 0, fmt.Errorf("create pipeline schedule variable %s: %w", key, err)
		}
		varResp.Body.Close()
	}

	return schedule.ID, nil
}

// GetPipelineSchedule reads schedule details, including pipeline variables.
func (c *LiveClient) GetPipelineSchedule(ctx context.Context, owner, repo string, scheduleID int64) (*forge.PipelineSchedule, error) {
	path := fmt.Sprintf("/projects/%s/pipeline_schedules/%d", projectPath(owner, repo), scheduleID)
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get pipeline schedule: %w", err)
	}
	var result struct {
		ID    int64 `json:"id"`
		Owner *struct {
			ID int64 `json:"id"`
		} `json:"owner"`
		Description  string `json:"description"`
		Ref          string `json:"ref"`
		Cron         string `json:"cron"`
		CronTimezone string `json:"cron_timezone"`
		Active       bool   `json:"active"`
		Variables    []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"variables"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode pipeline schedule: %w", err)
	}
	if result.Variables == nil {
		return nil, fmt.Errorf("pipeline schedule response omitted variable details; cannot verify schedule variables")
	}
	schedule := &forge.PipelineSchedule{ID: result.ID, Description: result.Description, Ref: result.Ref, Cron: result.Cron, CronTimezone: result.CronTimezone, Active: result.Active, Variables: make(map[string]string)}
	if result.Owner != nil {
		if result.Owner.ID <= 0 {
			return nil, fmt.Errorf("pipeline schedule response has invalid owner ID")
		}
		schedule.OwnerID = result.Owner.ID
	}
	for _, variable := range result.Variables {
		schedule.Variables[variable.Key] = variable.Value
	}
	return schedule, nil
}

// DeletePipelineSchedule deletes a pipeline schedule.
func (c *LiveClient) DeletePipelineSchedule(ctx context.Context, owner, repo string, scheduleID int64) error {
	path := fmt.Sprintf("/projects/%s/pipeline_schedules/%d", projectPath(owner, repo), scheduleID)
	return c.delete_(ctx, path)
}

// UpdatePipelineSchedule sets whether a pipeline schedule is active.
func (c *LiveClient) UpdatePipelineSchedule(ctx context.Context, owner, repo string, scheduleID int64, active bool) error {
	path := fmt.Sprintf("/projects/%s/pipeline_schedules/%d", projectPath(owner, repo), scheduleID)
	body := map[string]any{"active": active}
	resp, err := c.put(ctx, path, body)
	if err != nil {
		return fmt.Errorf("update pipeline schedule: %w", err)
	}
	resp.Body.Close()
	return nil
}

// ListPipelineSchedules returns all pipeline schedules for the project.
func (c *LiveClient) ListPipelineSchedules(ctx context.Context, owner, repo string) ([]forge.PipelineSchedule, error) {
	proj := projectPath(owner, repo)
	var result []forge.PipelineSchedule

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/pipeline_schedules?per_page=100&page=%d", proj, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list pipeline schedules page %d: %w", page, err)
		}

		var schedules []struct {
			ID    int64 `json:"id"`
			Owner *struct {
				ID int64 `json:"id"`
			} `json:"owner"`
			Description  string `json:"description"`
			Ref          string `json:"ref"`
			Cron         string `json:"cron"`
			CronTimezone string `json:"cron_timezone"`
			Active       bool   `json:"active"`
		}
		if err := decodeJSON(resp, &schedules); err != nil {
			return nil, fmt.Errorf("decode pipeline schedules page %d: %w", page, err)
		}

		for _, s := range schedules {
			if s.ID <= 0 || (s.Owner != nil && s.Owner.ID <= 0) {
				return nil, fmt.Errorf("list pipeline schedules page %d: invalid schedule or owner ID", page)
			}
			var ownerID int64
			if s.Owner != nil {
				ownerID = s.Owner.ID
			}
			result = append(result, forge.PipelineSchedule{
				ID:           s.ID,
				OwnerID:      ownerID,
				Description:  s.Description,
				Ref:          s.Ref,
				Cron:         s.Cron,
				CronTimezone: s.CronTimezone,
				Active:       s.Active,
			})
		}

		if len(schedules) < 100 {
			break
		}
	}

	return result, nil
}

// ---------------------------------------------------------------------------
// Resource groups
// ---------------------------------------------------------------------------

// ResourceGroup represents a GitLab project resource group.
type ResourceGroup struct {
	Key         string `json:"key"`
	ProcessMode string `json:"process_mode"`
}

// ListResourceGroups returns all resource groups for the project.
// Results are paginated; the method follows pagination until all groups
// are fetched.
func (c *LiveClient) ListResourceGroups(ctx context.Context, owner, repo string) ([]ResourceGroup, error) {
	const perPage = 100
	const maxPages = 100
	proj := projectPath(owner, repo)
	var result []ResourceGroup

	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/resource_groups?per_page=%d&page=%d", proj, perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list resource groups page %d: %w", page, err)
		}

		var groups []ResourceGroup
		if err := decodeJSON(resp, &groups); err != nil {
			return nil, fmt.Errorf("decode resource groups page %d: %w", page, err)
		}

		result = append(result, groups...)

		if len(groups) < perPage {
			return result, nil
		}
	}

	return nil, fmt.Errorf("list resource groups: pagination exceeded %d pages", maxPages)
}

// UpdateResourceGroupProcessMode sets the process_mode for a resource group.
// Valid modes are "unordered", "oldest_first", and "newest_first".
func (c *LiveClient) UpdateResourceGroupProcessMode(ctx context.Context, owner, repo, key, processMode string) error {
	path := fmt.Sprintf("/projects/%s/resource_groups/%s",
		projectPath(owner, repo), url.PathEscape(key))
	body := map[string]any{
		"process_mode": processMode,
	}
	resp, err := c.put(ctx, path, body)
	if err != nil {
		return fmt.Errorf("update resource group %s process_mode: %w", key, err)
	}
	resp.Body.Close()
	return nil
}

// ---------------------------------------------------------------------------
// CI variables (branch-restricted)
// ---------------------------------------------------------------------------

// UpdateCIVariable upserts a CI/CD variable (update if exists, create if not).
// It targets the wildcard-scoped definition, the one GetRepoVariable reads, so
// a same-named variable defined only for a named environment is left alone and
// a created variable is always visible to wildcard reads.
func (c *LiveClient) UpdateCIVariable(ctx context.Context, owner, repo, name, value string, protected bool) error {
	path := wildcardVariablePath(owner, repo, name)
	body := map[string]any{
		"value":     value,
		"protected": protected,
	}
	resp, err := c.put(ctx, path, body)
	if err == nil {
		resp.Body.Close()
		return nil
	}

	// Variable does not exist yet — create it.
	if errors.Is(err, forge.ErrNotFound) {
		createPath := fmt.Sprintf("/projects/%s/variables", projectPath(owner, repo))
		createBody := map[string]any{
			"key":               name,
			"value":             value,
			"protected":         protected,
			"masked":            false,
			"variable_type":     "env_var",
			"environment_scope": "*",
		}
		resp, err = c.post(ctx, createPath, createBody)
		if err != nil {
			return fmt.Errorf("create CI variable %s: %w", name, err)
		}
		resp.Body.Close()
		return nil
	}

	return fmt.Errorf("update CI variable %s: %w", name, err)
}

// CreateProtectedCIVariable creates a branch-restricted, unmasked CI/CD variable.
// Values are visible in pipeline logs; use CreateRepoSecret for credentials.
func (c *LiveClient) CreateProtectedCIVariable(ctx context.Context, owner, repo, name, value string) error {
	path := fmt.Sprintf("/projects/%s/variables", projectPath(owner, repo))
	body := map[string]any{
		"key":           name,
		"value":         value,
		"protected":     true,
		"masked":        false,
		"variable_type": "env_var",
	}
	resp, err := c.post(ctx, path, body)
	if err != nil {
		return fmt.Errorf("create protected CI variable %s: %w", name, err)
	}
	resp.Body.Close()
	return nil
}

// ---------------------------------------------------------------------------
// Branch protection
// ---------------------------------------------------------------------------

// ListBranchRulesets is not supported on GitLab, which has protected
// branches and approval rules rather than rulesets.
func (c *LiveClient) ListBranchRulesets(_ context.Context, _, _, _ string) ([]forge.BranchRuleset, error) {
	return nil, forge.ErrNotSupported
}

// EligibleCodeOwners is not supported on GitLab: privileged apply is
// decided for GitHub only (ADR 0101), so the GitLab client never needs
// to verify code owner eligibility.
func (c *LiveClient) EligibleCodeOwners(_ context.Context, _, _ string, _ []string) ([]string, error) {
	return nil, forge.ErrNotSupported
}

// IsProtectedBranch checks whether the given branch has protection rules.
// GitLab returns 200 if the branch is protected, 404 if not.
func (c *LiveClient) IsProtectedBranch(ctx context.Context, owner, repo, branch string) (bool, error) {
	rule, err := c.GetProtectedBranch(ctx, owner, repo, branch)
	if err != nil {
		return false, err
	}
	return rule != nil, nil
}

// gitlabProtectedAccess is one grant as GitLab reports it. The principal ID
// fields are raw so a field reported as null can be told from an absent one:
// GitLab withholds the ID of a principal the caller cannot see.
type gitlabProtectedAccess struct {
	ID                     int             `json:"id"`
	AccessLevel            int             `json:"access_level"`
	AccessLevelDescription string          `json:"access_level_description"`
	UserID                 json.RawMessage `json:"user_id"`
	GroupID                json.RawMessage `json:"group_id"`
	DeployKeyID            json.RawMessage `json:"deploy_key_id"`
	MemberRoleID           int             `json:"member_role_id"`
}

// gitlabRoleDescriptions are GitLab's human_access_levels labels, keyed by
// access level. A role-based grant reports exactly this label. A grant to a
// principal GitLab can show reports that principal's ID. A principal the
// caller cannot see is reported with a null ID and the generic label "Group"
// or "Deploy key" (gitlab-org/gitlab@95677df3), never its own name, so a
// role label cannot come from a hidden principal. User IDs are never hidden.
// Protected branches don't allow level 50 (Owner).
var gitlabRoleDescriptions = map[int]string{
	0:  "No one",
	30: "Developers + Maintainers",
	40: "Maintainers",
	60: "Instance admins",
}

// rawID returns the ID in a raw principal field, or 0 when the field is
// absent, null or unreadable.
func rawID(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	var id int
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || json.Unmarshal(trimmed, &id) != nil {
		return 0
	}
	return id
}

// unresolvedPrincipal reports whether a grant that names no readable
// principal ID nevertheless was made to a principal: its description is not
// exactly GitLab's role label for that access level, compared
// case-sensitively. A missing or empty description is unresolved too, because
// GitLab always sends one.
func (l gitlabProtectedAccess) unresolvedPrincipal() bool {
	role, ok := gitlabRoleDescriptions[l.AccessLevel]
	return !ok || l.AccessLevelDescription != role
}

func convertProtectedAccess(levels []gitlabProtectedAccess) []forge.ProtectedBranchAccess {
	out := make([]forge.ProtectedBranchAccess, 0, len(levels))
	for _, l := range levels {
		a := forge.ProtectedBranchAccess{ID: l.ID, AccessLevel: l.AccessLevel, MemberRoleID: l.MemberRoleID}
		for _, f := range []struct {
			raw json.RawMessage
			dst *int
		}{{l.UserID, &a.UserID}, {l.GroupID, &a.GroupID}, {l.DeployKeyID, &a.DeployKeyID}} {
			*f.dst = rawID(f.raw)
		}
		if a.UserID == 0 && a.GroupID == 0 && a.DeployKeyID == 0 && a.MemberRoleID == 0 {
			a.UnresolvedPrincipal = l.unresolvedPrincipal()
		}
		out = append(out, a)
	}
	return out
}

func userHasProtectedBranchAccess(rule *forge.ProtectedBranchRule, userID int) bool {
	if rule == nil || userID <= 0 {
		return false
	}
	for _, levels := range [][]forge.ProtectedBranchAccess{rule.MergeAccessLevels, rule.PushAccessLevels} {
		for _, l := range levels {
			if l.UserID == userID {
				return true
			}
		}
	}
	return false
}

type gitlabProtectedBranchRaw struct {
	Name string `json:"name"`
	// Push and merge lists are pointers so an omitted or null list (nil) is
	// told apart from an explicitly empty one.
	PushAccessLevels      *[]gitlabProtectedAccess `json:"push_access_levels"`
	MergeAccessLevels     *[]gitlabProtectedAccess `json:"merge_access_levels"`
	UnprotectAccessLevels []gitlabProtectedAccess  `json:"unprotect_access_levels"`
}

func (raw gitlabProtectedBranchRaw) toRule() *forge.ProtectedBranchRule {
	rule := &forge.ProtectedBranchRule{
		Name:                     raw.Name,
		PushAccessLevelsMissing:  raw.PushAccessLevels == nil,
		MergeAccessLevelsMissing: raw.MergeAccessLevels == nil,
		UnprotectAccessLevels:    convertProtectedAccess(raw.UnprotectAccessLevels),
	}
	if raw.PushAccessLevels != nil {
		rule.PushAccessLevels = convertProtectedAccess(*raw.PushAccessLevels)
	} else {
		rule.PushAccessLevels = convertProtectedAccess(nil)
	}
	if raw.MergeAccessLevels != nil {
		rule.MergeAccessLevels = convertProtectedAccess(*raw.MergeAccessLevels)
	} else {
		rule.MergeAccessLevels = convertProtectedAccess(nil)
	}
	return rule
}

// GetProtectedBranch returns push/merge access levels for a protected
// branch. A nil rule means the branch is not protected.
//
// GitLab protects branches either by an exact-name rule or by one or more
// wildcard rules (e.g. "*", "main*") that match many branches at once, and
// CreatePipeline access is the most-permissive union across every rule
// matching the branch — not just the first one found. So this always
// checks both: the exact-name rule (if any) and every protected-branch
// rule whose wildcard pattern matches, then merges their access levels
// into a single synthetic rule. Merging keeps downstream checks
// (PollerCanCreatePipeline) correct when, for example, a Maintainer-only
// exact rule for the default branch coexists with a Developer-allowed
// wildcard rule, or multiple overlapping wildcards match the same branch.
func (c *LiveClient) GetProtectedBranch(ctx context.Context, owner, repo, branch string) (*forge.ProtectedBranchRule, error) {
	exact, err := c.getProtectedBranchExact(ctx, owner, repo, branch)
	if err != nil {
		return nil, err
	}
	wildcards, err := c.listMatchingWildcardProtectedBranches(ctx, owner, repo, branch)
	if err != nil {
		return nil, err
	}
	return mergeProtectedBranchRules(branch, exact, wildcards), nil
}

// mergeProtectedBranchRules combines an exact-name rule (if any) with every
// matching wildcard rule into a single rule representing the union of
// access GitLab actually grants on branch. Returns nil when nothing
// matched (branch is unprotected).
func mergeProtectedBranchRules(branch string, exact *forge.ProtectedBranchRule, wildcards []*forge.ProtectedBranchRule) *forge.ProtectedBranchRule {
	if exact == nil && len(wildcards) == 0 {
		return nil
	}
	merged := &forge.ProtectedBranchRule{Name: branch}
	if exact == nil {
		// No exact-name rule exists — the branch is only protected via
		// wildcard rule(s). Keep Name distinct from branch (the matched
		// wildcard's own pattern) so callers such as
		// GrantProtectedBranchMergeUser can tell there is no exact-name
		// rule that is safe to PATCH.
		merged.Name = wildcards[0].Name
	}
	if exact != nil {
		merged.PushAccessLevelsMissing = merged.PushAccessLevelsMissing || exact.PushAccessLevelsMissing
		merged.MergeAccessLevelsMissing = merged.MergeAccessLevelsMissing || exact.MergeAccessLevelsMissing
		merged.PushAccessLevels = append(merged.PushAccessLevels, exact.PushAccessLevels...)
		merged.MergeAccessLevels = append(merged.MergeAccessLevels, exact.MergeAccessLevels...)
		merged.UnprotectAccessLevels = append(merged.UnprotectAccessLevels, exact.UnprotectAccessLevels...)
	}
	for _, w := range wildcards {
		merged.PushAccessLevelsMissing = merged.PushAccessLevelsMissing || w.PushAccessLevelsMissing
		merged.MergeAccessLevelsMissing = merged.MergeAccessLevelsMissing || w.MergeAccessLevelsMissing
		merged.PushAccessLevels = append(merged.PushAccessLevels, w.PushAccessLevels...)
		merged.MergeAccessLevels = append(merged.MergeAccessLevels, w.MergeAccessLevels...)
		merged.UnprotectAccessLevels = append(merged.UnprotectAccessLevels, w.UnprotectAccessLevels...)
	}
	return merged
}

func (c *LiveClient) getProtectedBranchExact(ctx context.Context, owner, repo, branch string) (*forge.ProtectedBranchRule, error) {
	path := fmt.Sprintf("/projects/%s/protected_branches/%s",
		projectPath(owner, repo), url.PathEscape(branch))
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, fmt.Errorf("get protected branch: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get protected branch: %w", checkStatus(resp, http.StatusOK))
	}
	var raw gitlabProtectedBranchRaw
	if err := decodeJSON(resp, &raw); err != nil {
		return nil, fmt.Errorf("decode protected branch: %w", err)
	}
	return raw.toRule(), nil
}

// ListProtectedBranches returns every protected-branch rule on the project,
// including wildcard patterns.
func (c *LiveClient) ListProtectedBranches(ctx context.Context, owner, repo string) ([]forge.ProtectedBranchRule, error) {
	const perPage = 100
	const maxPages = 100
	proj := projectPath(owner, repo)
	var rules []forge.ProtectedBranchRule
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/protected_branches?per_page=%d&page=%d", proj, perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list protected branches page %d: %w", page, err)
		}
		var raws []gitlabProtectedBranchRaw
		if err := decodeJSON(resp, &raws); err != nil {
			return nil, fmt.Errorf("decode protected branches page %d: %w", page, err)
		}
		for _, raw := range raws {
			rules = append(rules, *raw.toRule())
		}
		if len(raws) < perPage {
			return rules, nil
		}
	}
	return nil, fmt.Errorf("list protected branches: pagination exceeded %d pages", maxPages)
}

// ListProtectedTags returns the name or wildcard pattern of every
// protected-tag rule on the project.
func (c *LiveClient) ListProtectedTags(ctx context.Context, owner, repo string) ([]string, error) {
	const perPage = 100
	const maxPages = 100
	proj := projectPath(owner, repo)
	var names []string
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/protected_tags?per_page=%d&page=%d", proj, perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list protected tags page %d: %w", page, err)
		}
		var raws []struct {
			Name string `json:"name"`
		}
		if err := decodeJSON(resp, &raws); err != nil {
			return nil, fmt.Errorf("decode protected tags page %d: %w", page, err)
		}
		for _, raw := range raws {
			names = append(names, raw.Name)
		}
		if len(raws) < perPage {
			return names, nil
		}
	}
	return nil, fmt.Errorf("list protected tags: pagination exceeded %d pages", maxPages)
}

// listMatchingWildcardProtectedBranches lists the project's protected-branch
// rules and returns every one whose name is a wildcard pattern matching
// branch — not just the first — since GitLab unions access across all
// matching rules rather than picking one. Used both when no
// protected_branches record is literally named after branch (e.g. a repo
// protected only via a "*" or "main*" rule) and alongside an exact-name
// rule, since a permissive wildcard can coexist with a stricter exact rule.
func (c *LiveClient) listMatchingWildcardProtectedBranches(ctx context.Context, owner, repo, branch string) ([]*forge.ProtectedBranchRule, error) {
	const perPage = 100
	const maxPages = 100
	proj := projectPath(owner, repo)
	var matches []*forge.ProtectedBranchRule
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/protected_branches?per_page=%d&page=%d", proj, perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list protected branches page %d: %w", page, err)
		}
		var raws []gitlabProtectedBranchRaw
		if err := decodeJSON(resp, &raws); err != nil {
			return nil, fmt.Errorf("decode protected branches page %d: %w", page, err)
		}
		for _, raw := range raws {
			if raw.Name == branch {
				// Already covered by the exact-name lookup; if it 404'd,
				// a stale/mismatched listing shouldn't override that.
				continue
			}
			if gitlabWildcardMatchesBranch(raw.Name, branch) {
				matches = append(matches, raw.toRule())
			}
		}
		if len(raws) < perPage {
			return matches, nil
		}
	}
	return nil, fmt.Errorf("list protected branches: pagination exceeded %d pages", maxPages)
}

// gitlabWildcardMatchesBranch reports whether branch matches a GitLab
// wildcard protected-branch pattern. GitLab's wildcard syntax treats "*"
// as matching any run of characters (including "/"); patterns without a
// "*" are exact-name rules and are handled by the exact-name lookup, not
// here.
func gitlabWildcardMatchesBranch(pattern, branch string) bool {
	if !strings.Contains(pattern, "*") {
		return false
	}
	quoted := regexp.QuoteMeta(pattern)
	quoted = strings.ReplaceAll(quoted, `\*`, `.*`)
	re, err := regexp.Compile("^" + quoted + "$")
	if err != nil {
		return false
	}
	return re.MatchString(branch)
}

// GrantProtectedBranchMergeUser adds userID to allowed_to_merge on the
// branch's exact-name protected-branch rule. No-op if the user already
// has merge or push access. Fails closed, without PATCHing anything, when
// the branch is only protected via a wildcard rule (e.g. "*", "main*") and
// has no exact-name rule of its own: a wildcard rule's access-level
// settings apply to every branch it matches, so PATCHing it to add the
// poller would grant merge access far beyond the single default branch
// this call is scoped to.
func (c *LiveClient) GrantProtectedBranchMergeUser(ctx context.Context, owner, repo, branch string, userID int) error {
	if userID <= 0 {
		return fmt.Errorf("grant protected branch merge: invalid user ID %d", userID)
	}
	rule, err := c.GetProtectedBranch(ctx, owner, repo, branch)
	if err != nil {
		return fmt.Errorf("grant protected branch merge: %w", err)
	}
	if rule == nil {
		return fmt.Errorf("grant protected branch merge: %s is not protected", branch)
	}
	if userHasProtectedBranchAccess(rule, userID) {
		return nil
	}
	if rule.Name != branch {
		return fmt.Errorf("grant protected branch merge: %s is only protected via wildcard rule %q, which also covers other branches; add an exact-name protection rule for %s that includes the poller in allowed_to_merge, or grant Developer-level merge access on %s directly", branch, rule.Name, branch, branch)
	}
	path := fmt.Sprintf("/projects/%s/protected_branches/%s",
		projectPath(owner, repo), url.PathEscape(branch))
	body := map[string]any{
		"allowed_to_merge": []map[string]any{{"user_id": userID}},
	}
	resp, err := c.patch(ctx, path, body)
	if err != nil {
		return fmt.Errorf("grant protected branch merge: %w", err)
	}
	resp.Body.Close()
	return nil
}

// RevokeProtectedBranchMergeUserEntry removes one user merge-access entry,
// identified by its entry ID, from the branch's exact-name protected-branch
// rule. The entry is looked up first: it is removed only when it is a user
// grant for userID on the exact-name rule, so a stale or mismatched ID can never
// remove an administrator's entry or a wildcard rule's access. A missing rule or
// entry is already the desired state and succeeds without a request.
func (c *LiveClient) RevokeProtectedBranchMergeUserEntry(ctx context.Context, owner, repo, branch string, entryID, userID int) error {
	if entryID <= 0 || userID <= 0 {
		return fmt.Errorf("revoke protected branch merge: invalid entry ID %d or user ID %d", entryID, userID)
	}
	exact, err := c.getProtectedBranchExact(ctx, owner, repo, branch)
	if err != nil {
		return fmt.Errorf("revoke protected branch merge: %w", err)
	}
	if exact == nil {
		return nil
	}
	found := false
	for _, l := range exact.MergeAccessLevels {
		if l.ID != entryID {
			continue
		}
		if l.UserID != userID {
			return fmt.Errorf("revoke protected branch merge: entry %d is not a grant for user %d", entryID, userID)
		}
		found = true
	}
	if !found {
		return nil
	}
	path := fmt.Sprintf("/projects/%s/protected_branches/%s",
		projectPath(owner, repo), url.PathEscape(branch))
	body := map[string]any{
		"allowed_to_merge": []map[string]any{{"id": entryID, "_destroy": true}},
	}
	resp, err := c.patch(ctx, path, body)
	if err != nil {
		return fmt.Errorf("revoke protected branch merge: %w", err)
	}
	resp.Body.Close()
	return nil
}

// ---------------------------------------------------------------------------
// Instance metadata
// ---------------------------------------------------------------------------

// IsEnterprise checks the /metadata endpoint to determine if the GitLab
// instance is running Enterprise Edition. Self-hosted EE instances always
// have this set to true. Returns false on error or CE instances.
func (c *LiveClient) IsEnterprise(ctx context.Context) bool {
	resp, err := c.get(ctx, "/metadata")
	if err != nil {
		return false
	}
	var meta struct {
		Enterprise bool `json:"enterprise"`
	}
	if err := decodeJSON(resp, &meta); err != nil {
		return false
	}
	return meta.Enterprise
}

// ---------------------------------------------------------------------------
// Organization plan
// ---------------------------------------------------------------------------

// GetOrgPlan returns the billing plan name for a GitLab namespace.
// Uses the Namespaces API where the plan field is documented, rather
// than the Groups API where it is undocumented and may be absent.
// Self-hosted instances typically return "default"; gitlab.com returns
// the SaaS tier name ("free", "premium", "ultimate", etc.).
func (c *LiveClient) GetOrgPlan(ctx context.Context, org string) (string, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/namespaces/%s", url.PathEscape(org)))
	if err != nil {
		return "", fmt.Errorf("get namespace plan: %w", err)
	}
	var ns struct {
		Plan string `json:"plan"`
	}
	if err := decodeJSON(resp, &ns); err != nil {
		return "", fmt.Errorf("decode namespace plan: %w", err)
	}
	if ns.Plan == "" {
		return "free", nil
	}
	return ns.Plan, nil
}

// ---------------------------------------------------------------------------
// Project Access Tokens
// ---------------------------------------------------------------------------

// ProjectAccessToken represents a GitLab project access token.
type ProjectAccessToken struct {
	Scopes    []string `json:"scopes,omitempty"`
	ID        int      `json:"id"`
	Name      string   `json:"name"`
	Active    bool     `json:"active"`
	Token     string   `json:"token"`
	ExpiresAt string   `json:"expires_at,omitempty"`
	Revoked   bool     `json:"revoked,omitempty"`
	UserID    int      `json:"user_id,omitempty"`
}

// CreateProjectAccessToken creates a project access token with the given name,
// scopes, and access level. Returns the token (only available at creation time)
// and the token ID. accessLevel 30 = Developer, 40 = Maintainer.
func (c *LiveClient) CreateProjectAccessToken(ctx context.Context, owner, repo, name string, scopes []string, accessLevel int, expiresAt string) (*ProjectAccessToken, error) {
	basePath := fmt.Sprintf("/projects/%s/access_tokens", projectPath(owner, repo))
	body := map[string]any{
		"name":         name,
		"scopes":       scopes,
		"access_level": accessLevel,
		"expires_at":   expiresAt,
	}
	resp, err := c.post(ctx, basePath, body)
	if err != nil {
		return nil, fmt.Errorf("create project access token: %w", err)
	}
	var token ProjectAccessToken
	if err := decodeJSON(resp, &token); err != nil {
		return nil, fmt.Errorf("decode project access token: %w", err)
	}
	return &token, nil
}

// ListProjectAccessTokens lists all project access tokens.
// Capability errors on the first page retain their forge classification.
// After any successful page, not-found, forbidden, or not-supported failures
// are returned without that classification: an incomplete inventory must not
// be mistaken for an unavailable capability or an empty cleanup inventory.
func (c *LiveClient) ListProjectAccessTokens(ctx context.Context, owner, repo string) ([]ProjectAccessToken, error) {
	const perPage = 100
	const maxPages = 100
	proj := projectPath(owner, repo)
	var result []ProjectAccessToken
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/projects/%s/access_tokens?per_page=%d&page=%d", proj, perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			if page > 1 && (forge.IsNotFound(err) || forge.IsForbidden(err) || forge.IsNotSupported(err)) {
				// Earlier pages already found tokens, so the listing is
				// incomplete rather than unavailable. Drop the capability
				// classification so no caller reads it as "nothing to revoke".
				return nil, fmt.Errorf("list project access tokens page %d failed after %d tokens were discovered on earlier pages; the listing is incomplete: %v", page, len(result), err)
			}
			return nil, fmt.Errorf("list project access tokens page %d: %w", page, err)
		}
		var tokens []ProjectAccessToken
		if err := decodeJSON(resp, &tokens); err != nil {
			return nil, fmt.Errorf("decode project access tokens page %d: %w", page, err)
		}
		result = append(result, tokens...)
		if len(tokens) < perPage {
			return result, nil
		}
	}
	return nil, fmt.Errorf("list project access tokens: pagination exceeded %d pages", maxPages)
}

// RevokeProjectAccessToken revokes (deletes) a project access token by ID.
func (c *LiveClient) RevokeProjectAccessToken(ctx context.Context, owner, repo string, tokenID int) error {
	path := fmt.Sprintf("/projects/%s/access_tokens/%d", projectPath(owner, repo), tokenID)
	return c.delete_(ctx, path)
}
