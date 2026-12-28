// Package journalhost binds storage to administrator-controlled host policy.
package journalhost

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/gitlabroles"
	"github.com/fullsend-ai/fullsend/internal/journal"
	"github.com/fullsend-ai/fullsend/internal/strictjson"
)

const ProfileEnv = "FULLSEND_JOURNAL_PROFILE"

// Profile is protected host installation state, never source or tracker content.
type Profile struct {
	Forge              string `json:"forge"`
	BaseURL            string `json:"base_url"`
	Owner              string `json:"owner"`
	Repo               string `json:"repo"`
	Branch             string `json:"branch"`
	Path               string `json:"path"`
	Role               string `json:"role"`
	ExperimentalGitLab bool   `json:"experimental_gitlab"`
}

func Load(getenv func(string) string) (Profile, error) {
	var p Profile
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := getenv(ProfileEnv)
	if len(raw) == 0 || len(raw) > 16384 {
		return p, errProfileRequired
	}
	if err := strictjson.Decode([]byte(raw), &p); err != nil {
		return Profile{}, errInvalidProfile
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || p.Forge != "gitlab" || p.Owner == "" || p.Repo == "" || p.Branch == "" || p.Path == "" || p.Role == "" {
		return Profile{}, errInvalidProfile
	}
	if strings.Contains(p.Repo, "/") || path.Clean(p.Path) != p.Path || strings.HasPrefix(p.Path, "/") || strings.HasPrefix(p.Path, "../") || !strings.HasSuffix(p.Path, ".json") || strings.ContainsAny(p.Path, "\\%?#\r\n") || strings.ContainsAny(p.Branch, " \\%?#\r\n~^:*") || strings.Contains(p.Branch, "..") || strings.HasPrefix(p.Branch, "/") || strings.HasSuffix(p.Branch, "/") || strings.Contains(p.Branch, "@{") {
		return Profile{}, errInvalidScope
	}
	for _, part := range strings.Split(p.Owner+"/"+p.Repo, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\%?#\r\n") {
			return Profile{}, errInvalidScope
		}
	}
	return p, nil
}
func (p Profile) Location() journal.Location {
	return journal.Location{Owner: p.Owner, Repo: p.Repo, Branch: p.Branch, Path: p.Path}
}

// Credential refuses built-in roles: journal writes do not widen Analyst or Poller.
func (p Profile) Credential(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	sel, err := gitlabroles.SelectAgent(p.Role, p.Role, getenv)
	if err != nil {
		return "", errWriterRole
	}
	if string(sel.Registration.Name) != p.Role || sel.Registration.Kind != gitlabroles.RoleKindCustom || sel.Registration.Credential.Kind != gitlabroles.CredentialOwn || !sel.Registration.Has(gitlabroles.CapWriteRepository) {
		return "", errWriterRole
	}
	token, err := sel.Token(getenv)
	if err != nil {
		return "", errWriterCredential
	}
	for _, role := range sel.Registry.Registrations() {
		if string(role.Name) == p.Role {
			continue
		}
		other := strings.TrimSpace(getenv(role.Credential.SecretName))
		if other != "" && subtle.ConstantTimeCompare([]byte(token), []byte(other)) == 1 {
			return "", errWriterIdentity
		}
	}
	return token, nil
}
func (p Profile) Authorizer(client forge.Client, getenv func(string) string, authenticatingToken string) journal.AuthorizeFunc {
	return p.authorizer(client, getenv, authenticatingToken, p.roleUserID)
}

func (p Profile) roleUserID(ctx context.Context, token string) (int, error) {
	other, err := gl.New(token, gl.WithBaseURL(p.BaseURL))
	if err != nil {
		return 0, err
	}
	return other.GetAuthenticatedUserID(ctx)
}

func (p Profile) authorizer(client forge.Client, getenv func(string) string, authenticatingToken string, lookup func(context.Context, string) (int, error)) journal.AuthorizeFunc {
	if getenv == nil {
		getenv = os.Getenv
	}
	return func(ctx context.Context, loc journal.Location, action string) error {
		if loc != p.Location() || (action != "read" && action != "write" && action != "initialize") {
			return errors.New("journal scope denied")
		}
		currentProfile, err := Load(getenv)
		if err != nil || currentProfile != p {
			return errProfileChanged
		}
		current, err := p.Credential(getenv)
		if err != nil {
			return err
		}
		if client == nil || authenticatingToken == "" || subtle.ConstantTimeCompare([]byte(current), []byte(authenticatingToken)) != 1 {
			return gitlabroles.ErrIdentityMismatch
		}
		if err := p.verifyPrivateRepository(ctx, client); err != nil {
			return err
		}
		protected, err := client.IsProtectedBranch(ctx, p.Owner, p.Repo, p.Branch)
		if err != nil {
			return errProtectionUnverified
		}
		if !protected {
			return errProtectedBranch
		}
		if err := p.verifyOtherRoleIdentities(ctx, client, getenv, lookup); err != nil {
			return err
		}
		return p.verifyWriterIsolation(ctx, client)
	}
}

// Open never falls back to an ambient GITLAB_TOKEN or local-only backend.
func Open(getenv func(string) string) (*journal.Engine, *journal.ForgeBackend, error) {
	p, err := Load(getenv)
	if err != nil {
		return nil, nil, err
	}
	if !p.ExperimentalGitLab {
		return nil, nil, errExperimentalOptIn
	}
	token, err := p.Credential(getenv)
	if err != nil {
		return nil, nil, err
	}
	client, err := gl.New(token, gl.WithBaseURL(p.BaseURL))
	if err != nil {
		return nil, nil, errors.New("journal connection unavailable")
	}
	backend, err := journal.NewForgeBackend(client, p.Location(), p.Authorizer(client, getenv, token))
	if err != nil {
		return nil, nil, errors.New("journal profile rejected")
	}
	return journal.New(backend, nil), backend, nil
}

// verifyPrivateRepository refuses internal and public control repositories:
// GitLab can show their journal commits to people outside the project. Private
// alone cannot tell, because the GitLab adapter sets it for internal projects.
// A visibility that cannot be read, or that the forge did not report, is
// unverified and stops the journal as well.
func (p Profile) verifyPrivateRepository(ctx context.Context, client forge.Client) error {
	repo, err := client.GetRepo(ctx, p.Owner, p.Repo)
	if err != nil || repo == nil || repo.Visibility == "" {
		return errVisibilityUnverified
	}
	if repo.Visibility != "private" {
		return errPrivateRepository
	}
	return nil
}

// verifyWriterIsolation checks every matching rule: GitLab combines overlapping
// protections permissively, so an exact rule cannot neutralize a broad wildcard.
// It sees only the rules in place at this access. Whoever may add a protection
// rule to the project (on GitLab: Maintainers and Owners, direct or indirect,
// custom roles with admin_protected_branch, and instance administrators) can
// add a permissive rule and remove it again between accesses, so they are
// inside the journal's trust boundary. docs/cli/journal.md says so; nothing
// here detects it.
func (p Profile) verifyWriterIsolation(ctx context.Context, client forge.Client) error {
	identity, ok := client.(interface {
		GetAuthenticatedUserID(context.Context) (int, error)
	})
	if !ok {
		return errWriterGrants
	}
	writer, err := identity.GetAuthenticatedUserID(ctx)
	if err != nil || writer <= 0 {
		return errWriterGrants
	}
	rules, err := client.ListProtectedBranches(ctx, p.Owner, p.Repo)
	if err != nil {
		return errWriterGrants
	}
	matched, canPush := false, false
	for _, rule := range rules {
		// GitLab protected-branch patterns support '*' across path separators.
		pattern := "^" + strings.ReplaceAll(regexp.QuoteMeta(rule.Name), `\*`, ".*") + "$"
		if !regexp.MustCompile(pattern).MatchString(p.Branch) {
			continue
		}
		matched = true
		// Missing grant metadata cannot establish isolation.
		if len(rule.PushAccessLevels) == 0 || len(rule.MergeAccessLevels) == 0 || len(rule.UnprotectAccessLevels) == 0 {
			return errWriterGrants
		}
		for _, grants := range [][]forge.ProtectedBranchAccess{rule.PushAccessLevels, rule.MergeAccessLevels} {
			for _, grant := range grants {
				if grant.GroupID != 0 || grant.DeployKeyID != 0 || grant.MemberRoleID != 0 || grant.UserID < 0 || grant.AccessLevel < 0 {
					return errWriterGrants
				}
				if grant.UserID == writer {
					continue
				}
				if grant.UserID != 0 || grant.AccessLevel != 0 {
					return errWriterGrants
				}
			}
		}
		for _, grant := range rule.UnprotectAccessLevels {
			if grant.UserID != writer || grant.GroupID != 0 || grant.DeployKeyID != 0 || grant.MemberRoleID != 0 || grant.AccessLevel < 0 {
				return errWriterGrants
			}
		}
		for _, grant := range rule.PushAccessLevels {
			if grant.UserID == writer {
				canPush = true
			}
		}
	}
	if !matched || !canPush {
		return errWriterGrants
	}
	return nil
}

// Available role tokens must identify different GitLab users, even after rotation.
// Missing role secrets are expected on a writer-only protected host.
func (p Profile) verifyOtherRoleIdentities(ctx context.Context, client forge.Client, getenv func(string) string, lookup func(context.Context, string) (int, error)) error {
	reg, err := gitlabroles.LoadRegistry(getenv)
	if err != nil {
		return errWriterIdentity
	}
	identity, ok := client.(interface {
		GetAuthenticatedUserID(context.Context) (int, error)
	})
	if !ok {
		return errWriterIdentity
	}
	writer, err := identity.GetAuthenticatedUserID(ctx)
	if err != nil || writer <= 0 {
		return errWriterIdentity
	}
	for _, role := range reg.Registrations() {
		if string(role.Name) == p.Role {
			continue
		}
		token := strings.TrimSpace(getenv(role.Credential.SecretName))
		if token == "" {
			continue
		}
		user, err := lookup(ctx, token)
		if err != nil || user <= 0 || user == writer {
			return errWriterIdentity
		}
	}
	return nil
}
