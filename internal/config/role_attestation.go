package config

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Role attestation defaults (Role attestation v1, ADR 0168).
const (
	// DefaultSigstoreAudience is the Fulcio audience of the public Sigstore
	// instance, and the default oidc_audience of an alternate one.
	DefaultSigstoreAudience = "sigstore"
	// GitHubActionsOIDCIssuer is the public OIDC issuer of the
	// github-actions run platform.
	GitHubActionsOIDCIssuer = "https://token.actions.githubusercontent.com"
	// GitHubServerURL is the web base URL that belongs to
	// GitHubActionsOIDCIssuer.
	GitHubServerURL = "https://github.com"
	// roleAttestationMintAudience is the token mint's OIDC audience. A
	// signing audience must differ from it so a signing token cannot be
	// exchanged at the mint. It duplicates mintconsts.OIDCAudience because
	// this package must not import the nested mintcore module.
	roleAttestationMintAudience = "fullsend-mint"
)

// DefaultAllowedWorkflowFiles returns the workflow basenames that may sign
// when role_attestation.allowed_workflow_files is not set.
func DefaultAllowedWorkflowFiles() []string {
	return []string{"reusable-dispatch.yml", "reusable-prioritize.yml"}
}

// RoleAttestationConfig is the role_attestation block of config.yaml
// (Role attestation v1, ADR 0168). Each field falls through to the parent
// layer when unset, so a block that sets only some fields keeps the parent
// (and finally the default) for the rest. The sigstore mapping is one
// unit: a layer that sets it replaces the parent's whole mapping. An empty
// mapping (sigstore: {}) explicitly selects the public instance, so a layer
// can reset an inherited alternate instance.
type RoleAttestationConfig struct {
	// Signing turns host-side signing on or off; nil inherits (default on).
	Signing *bool `yaml:"signing,omitempty"`
	// TrustedWorkflowRepositories lists owner/repo hosts of the signing
	// workflow besides fullsend-ai/fullsend; nil inherits, an empty list
	// trusts no extra host.
	TrustedWorkflowRepositories []string `yaml:"trusted_workflow_repositories,omitempty"`
	// AllowedWorkflowFiles is a list of workflow basenames or the scalar
	// "*"; nil inherits.
	AllowedWorkflowFiles *WorkflowFiles `yaml:"allowed_workflow_files,omitempty"`
	// Sigstore selects an alternate Sigstore instance; nil inherits (and
	// finally selects the public instance). An empty mapping selects the
	// public instance explicitly, overriding an inherited alternate one.
	Sigstore *SigstoreInstanceConfig `yaml:"sigstore,omitempty"`

	// unknownKeys records members the block does not define, so
	// validation can reject them instead of silently ignoring them.
	unknownKeys []string
}

var roleAttestationKeys = []string{"signing", "trusted_workflow_repositories", "allowed_workflow_files", "sigstore"}

// UnmarshalYAML decodes the block and records unknown members.
func (c *RoleAttestationConfig) UnmarshalYAML(n *yaml.Node) error {
	type raw RoleAttestationConfig
	var r raw
	if err := n.Decode(&r); err != nil {
		return err
	}
	*c = RoleAttestationConfig(r)
	c.unknownKeys = unknownMappingKeys(n, roleAttestationKeys, "role_attestation")
	if r.TrustedWorkflowRepositories == nil && hasMappingKey(n, "trusted_workflow_repositories") {
		// An explicit empty list trusts no extra host and must not
		// inherit the parent's list.
		c.TrustedWorkflowRepositories = []string{}
	}
	return nil
}

// MarshalYAML keeps an explicit empty trusted_workflow_repositories list.
func (c RoleAttestationConfig) MarshalYAML() (any, error) {
	type shadow struct {
		Signing                     *bool                   `yaml:"signing,omitempty"`
		TrustedWorkflowRepositories *[]string               `yaml:"trusted_workflow_repositories,omitempty"`
		AllowedWorkflowFiles        *WorkflowFiles          `yaml:"allowed_workflow_files,omitempty"`
		Sigstore                    *SigstoreInstanceConfig `yaml:"sigstore,omitempty"`
	}
	out := shadow{Signing: c.Signing, AllowedWorkflowFiles: c.AllowedWorkflowFiles, Sigstore: c.Sigstore}
	if c.TrustedWorkflowRepositories != nil {
		repos := c.TrustedWorkflowRepositories
		out.TrustedWorkflowRepositories = &repos
	}
	return out, nil
}

// IsZero reports whether the block sets nothing.
func (c *RoleAttestationConfig) IsZero() bool {
	return c == nil || (c.Signing == nil && c.TrustedWorkflowRepositories == nil &&
		c.AllowedWorkflowFiles == nil && c.Sigstore == nil && len(c.unknownKeys) == 0)
}

// WorkflowFiles is role_attestation.allowed_workflow_files: either a list
// of workflow basenames or the scalar "*" (Any).
type WorkflowFiles struct {
	Any   bool
	Files []string
	// invalid describes a form that is neither a list nor "*".
	invalid string
}

// UnmarshalYAML accepts a sequence of strings or the scalar "*". Any other
// form is recorded and rejected by validation.
func (w *WorkflowFiles) UnmarshalYAML(n *yaml.Node) error {
	*w = WorkflowFiles{}
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value == "*" {
			w.Any = true
		} else {
			w.invalid = fmt.Sprintf("scalar %q", n.Value)
		}
	case yaml.SequenceNode:
		files := []string{}
		if err := n.Decode(&files); err != nil {
			return err
		}
		w.Files = files
	default:
		w.invalid = "a mapping"
	}
	return nil
}

// MarshalYAML renders "*" or the list.
func (w WorkflowFiles) MarshalYAML() (any, error) {
	if w.Any {
		return "*", nil
	}
	if w.Files == nil {
		return []string{}, nil
	}
	return w.Files, nil
}

// List returns the files in the form mintcore.ValidateWorkflowRef takes:
// ["*"] for Any, otherwise a copy of Files.
func (w WorkflowFiles) List() []string {
	if w.Any {
		return []string{"*"}
	}
	return cloneStringSlice(w.Files)
}

// SigstoreInstanceConfig is role_attestation.sigstore: an alternate
// Sigstore instance. The service endpoints and trust material come from the
// ClientTrustConfig document at ClientTrustConfig, pinned by its
// #sha256= fragment.
type SigstoreInstanceConfig struct {
	ClientTrustConfig string `yaml:"client_trust_config,omitempty"`
	OIDCIssuer        string `yaml:"oidc_issuer,omitempty"`
	OIDCAudience      string `yaml:"oidc_audience,omitempty"`
	ServerURL         string `yaml:"server_url,omitempty"`

	unknownKeys []string
}

// isPublicInstance reports whether s is the explicit public-instance
// selection: an empty mapping (sigstore: {}). A nil s is not explicit, it
// inherits.
func (s *SigstoreInstanceConfig) isPublicInstance() bool {
	return s != nil && s.ClientTrustConfig == "" && s.OIDCIssuer == "" &&
		s.OIDCAudience == "" && s.ServerURL == "" && len(s.unknownKeys) == 0
}

var sigstoreInstanceKeys = []string{"client_trust_config", "oidc_issuer", "oidc_audience", "server_url"}

// UnmarshalYAML decodes the mapping and records unknown members.
func (s *SigstoreInstanceConfig) UnmarshalYAML(n *yaml.Node) error {
	type raw SigstoreInstanceConfig
	var r raw
	if err := n.Decode(&r); err != nil {
		return err
	}
	*s = SigstoreInstanceConfig(r)
	s.unknownKeys = unknownMappingKeys(n, sigstoreInstanceKeys, "role_attestation.sigstore")
	return nil
}

// unknownMappingKeys returns path.key for each key of mapping n not in
// known.
func unknownMappingKeys(n *yaml.Node, known []string, path string) []string {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	var out []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(known, k) {
			out = append(out, path+"."+k)
		}
	}
	return out
}

// hasMappingKey reports whether mapping n has key.
func hasMappingKey(n *yaml.Node, key string) bool {
	if n.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return true
		}
	}
	return false
}

var (
	workflowRepoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	lowerSHA256Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// validateRoleAttestation checks one layer's role_attestation block; nil is
// valid. Errors name the field path.
func validateRoleAttestation(c *RoleAttestationConfig) error {
	if c == nil {
		return nil
	}
	if len(c.unknownKeys) > 0 {
		return fmt.Errorf("%s: unknown field", c.unknownKeys[0])
	}
	seen := make(map[string]bool, len(c.TrustedWorkflowRepositories))
	for i, repo := range c.TrustedWorkflowRepositories {
		if !workflowRepoPattern.MatchString(repo) || strings.HasPrefix(repo, ".") || strings.Contains(repo, "/.") {
			return fmt.Errorf("role_attestation.trusted_workflow_repositories[%d] %q must be owner/repo", i, repo)
		}
		lower := strings.ToLower(repo)
		if seen[lower] {
			return fmt.Errorf("role_attestation.trusted_workflow_repositories[%d]: duplicate repository %q", i, repo)
		}
		seen[lower] = true
	}
	if w := c.AllowedWorkflowFiles; w != nil {
		if w.invalid != "" {
			return fmt.Errorf("role_attestation.allowed_workflow_files must be a list of workflow file basenames or the scalar \"*\", not %s", w.invalid)
		}
		for i, f := range w.Files {
			switch {
			case f == "*":
				return fmt.Errorf("role_attestation.allowed_workflow_files[%d]: \"*\" is not valid inside a list; use the scalar allowed_workflow_files: \"*\"", i)
			case f == "" || strings.TrimSpace(f) != f || strings.ContainsAny(f, "/\\@"):
				return fmt.Errorf("role_attestation.allowed_workflow_files[%d] %q must be a workflow file basename", i, f)
			}
		}
	}
	return validateSigstoreInstance(c.Sigstore)
}

// validateSigstoreInstance checks role_attestation.sigstore; nil and the
// explicit public-instance selection (an empty mapping) are valid.
func validateSigstoreInstance(s *SigstoreInstanceConfig) error {
	if s == nil || s.isPublicInstance() {
		return nil
	}
	if len(s.unknownKeys) > 0 {
		return fmt.Errorf("%s: unknown field", s.unknownKeys[0])
	}
	if s.ClientTrustConfig == "" {
		return fmt.Errorf("role_attestation.sigstore.client_trust_config is required")
	}
	if _, _, err := ParseClientTrustConfigURL(s.ClientTrustConfig); err != nil {
		return err
	}
	if s.OIDCIssuer == "" {
		return fmt.Errorf("role_attestation.sigstore.oidc_issuer is required")
	}
	if err := requireHTTPSURL("role_attestation.sigstore.oidc_issuer", s.OIDCIssuer); err != nil {
		return err
	}
	if s.OIDCAudience != "" {
		if strings.TrimSpace(s.OIDCAudience) != s.OIDCAudience {
			return fmt.Errorf("role_attestation.sigstore.oidc_audience must not have surrounding spaces")
		}
		if s.OIDCAudience == roleAttestationMintAudience {
			return fmt.Errorf("role_attestation.sigstore.oidc_audience must not be %q, the token mint's audience", roleAttestationMintAudience)
		}
	}
	if s.ServerURL == "" {
		if s.OIDCIssuer != GitHubActionsOIDCIssuer {
			return fmt.Errorf("role_attestation.sigstore.server_url is required unless oidc_issuer is %s", GitHubActionsOIDCIssuer)
		}
		return nil
	}
	return requireHTTPSURL("role_attestation.sigstore.server_url", s.ServerURL)
}

// ParseClientTrustConfigURL splits a role_attestation.sigstore
// client_trust_config value into the HTTPS URL to fetch and the pinned
// lowercase hex SHA-256 of the document bytes. The value must use HTTPS
// and end in exactly one #sha256=<64 lowercase hex> fragment.
func ParseClientTrustConfigURL(raw string) (fetchURL, sha256Hex string, err error) {
	const field = "role_attestation.sigstore.client_trust_config"
	u, perr := url.Parse(raw)
	if perr != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", "", fmt.Errorf("%s must be an https URL", field)
	}
	hash, ok := strings.CutPrefix(u.Fragment, "sha256=")
	if !ok || !lowerSHA256Pattern.MatchString(hash) || u.RawFragment != "" && u.RawFragment != u.Fragment {
		return "", "", fmt.Errorf("%s must end in #sha256=<64 lowercase hex> pinning the document bytes", field)
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), hash, nil
}

// requireHTTPSURL checks that s is an absolute https URL with a host.
func requireHTTPSURL(field, s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return fmt.Errorf("%s must be an https URL", field)
	}
	return nil
}

// RoleAttestationPolicy is the effective role_attestation configuration
// with the defaults applied.
type RoleAttestationPolicy struct {
	// Signing reports whether writers sign; SigningSet reports whether a
	// layer set it explicitly (the unconfigured default differs from an
	// explicit true when signing cannot work).
	Signing    bool
	SigningSet bool
	// TrustedWorkflowRepositories lists the extra workflow hosts;
	// fullsend-ai/fullsend is always trusted on top of it.
	TrustedWorkflowRepositories []string
	// AllowedWorkflowFiles is in mintcore.ValidateWorkflowRef form: ["*"]
	// allows any basename.
	AllowedWorkflowFiles []string
	// Sigstore is the alternate instance, or nil for the public instance.
	// OIDCAudience and ServerURL carry their defaults.
	Sigstore *SigstoreInstanceConfig
}

// ResolveRoleAttestation returns the effective role_attestation policy of
// r: the layered block (ConfigRoleAttestation) with the v1 defaults for
// every field no layer sets. It validates the layered block, so a caller
// on the run path (which does not call Validate) fails closed on an
// invalid configuration. A nil reader resolves to the defaults.
func ResolveRoleAttestation(r PerRepoConfigReader) (RoleAttestationPolicy, error) {
	var block RoleAttestationConfig
	if r != nil {
		block = r.ConfigRoleAttestation()
	}
	if err := validateRoleAttestation(&block); err != nil {
		return RoleAttestationPolicy{}, err
	}
	p := RoleAttestationPolicy{
		Signing:                     true,
		TrustedWorkflowRepositories: cloneStringSlice(block.TrustedWorkflowRepositories),
		AllowedWorkflowFiles:        DefaultAllowedWorkflowFiles(),
	}
	if block.Signing != nil {
		p.Signing = *block.Signing
		p.SigningSet = true
	}
	if p.TrustedWorkflowRepositories == nil {
		p.TrustedWorkflowRepositories = []string{}
	}
	if block.AllowedWorkflowFiles != nil {
		p.AllowedWorkflowFiles = block.AllowedWorkflowFiles.List()
	}
	if s := block.Sigstore; s != nil && !s.isPublicInstance() {
		inst := cloneSigstoreInstance(s)
		if inst.OIDCAudience == "" {
			inst.OIDCAudience = DefaultSigstoreAudience
		}
		if inst.ServerURL == "" {
			inst.ServerURL = GitHubServerURL
		}
		p.Sigstore = inst
	}
	return p, nil
}

// ConfigRoleAttestation returns the layered role_attestation block: each
// field from the nearest layer that sets it, with the sigstore mapping
// taken whole from one layer.
func (c *perRepoConfig) ConfigRoleAttestation() RoleAttestationConfig {
	var parent RoleAttestationConfig
	if c.parent != nil {
		parent = c.parent.ConfigRoleAttestation()
	}
	return layerRoleAttestation(parent, c.RoleAttestationBlock)
}

// layerRoleAttestation returns a deep copy of parent with every field that
// child sets taken from child. Unknown members of both are kept, so an
// invalid layer keeps the effective block invalid.
func layerRoleAttestation(parent RoleAttestationConfig, child *RoleAttestationConfig) RoleAttestationConfig {
	out := *cloneRoleAttestation(&parent)
	if child == nil {
		return out
	}
	if child.Signing != nil {
		v := *child.Signing
		out.Signing = &v
	}
	if child.TrustedWorkflowRepositories != nil {
		out.TrustedWorkflowRepositories = cloneStringSlice(child.TrustedWorkflowRepositories)
	}
	if child.AllowedWorkflowFiles != nil {
		out.AllowedWorkflowFiles = cloneWorkflowFiles(child.AllowedWorkflowFiles)
	}
	if child.Sigstore != nil {
		out.Sigstore = cloneSigstoreInstance(child.Sigstore)
	}
	out.unknownKeys = append(out.unknownKeys, child.unknownKeys...)
	return out
}

// mergeRoleAttestation merges a managed child layer's block over the
// parent's, field by field, as the read-time layering does.
func mergeRoleAttestation(parent, child *RoleAttestationConfig) *RoleAttestationConfig {
	if child == nil {
		return cloneRoleAttestation(parent)
	}
	var base RoleAttestationConfig
	if parent != nil {
		base = *parent
	}
	out := layerRoleAttestation(base, child)
	return &out
}

// cloneRoleAttestation returns a deep copy of c, or nil when c is nil.
func cloneRoleAttestation(c *RoleAttestationConfig) *RoleAttestationConfig {
	if c == nil {
		return nil
	}
	out := *c
	if c.Signing != nil {
		v := *c.Signing
		out.Signing = &v
	}
	out.TrustedWorkflowRepositories = cloneStringSlice(c.TrustedWorkflowRepositories)
	out.AllowedWorkflowFiles = cloneWorkflowFiles(c.AllowedWorkflowFiles)
	out.Sigstore = cloneSigstoreInstance(c.Sigstore)
	out.unknownKeys = cloneStringSlice(c.unknownKeys)
	return &out
}

func cloneWorkflowFiles(w *WorkflowFiles) *WorkflowFiles {
	if w == nil {
		return nil
	}
	out := *w
	out.Files = cloneStringSlice(w.Files)
	return &out
}

func cloneSigstoreInstance(s *SigstoreInstanceConfig) *SigstoreInstanceConfig {
	if s == nil {
		return nil
	}
	out := *s
	out.unknownKeys = cloneStringSlice(s.unknownKeys)
	return &out
}

// roleAttestationRelaxations reports each role_attestation setting the
// candidate loosens without declaring it locally (ADR 0122): signing turned
// off, workflow files or trusted workflow repositories widened, or the
// pinned sigstore mapping replaced or removed. A field counts as declared
// only when the candidate overlay itself sets it (for sigstore, an
// explicit sigstore: {} declares the return to the public instance), so a preset or base
// replacement cannot weaken the block fleet-wide.
func roleAttestationRelaxations(current PerRepoConfigReader, candidate PerRepoConfigWriter, local *perRepoConfig) []SafetyRelaxation {
	cur := current.ConfigRoleAttestation()
	cand := candidate.ConfigRoleAttestation()
	var localRA RoleAttestationConfig
	if local != nil && local.RoleAttestationBlock != nil {
		localRA = *local.RoleAttestationBlock
	}
	var out []SafetyRelaxation

	curSigning := cur.Signing == nil || *cur.Signing
	candSigning := cand.Signing == nil || *cand.Signing
	if curSigning && !candSigning && localRA.Signing == nil {
		out = append(out, SafetyRelaxation{Key: "role_attestation.signing", Current: "true", Candidate: "false"})
	}

	curFiles, candFiles := effectiveWorkflowFiles(cur), effectiveWorkflowFiles(cand)
	if workflowFilesWidened(curFiles, candFiles) && localRA.AllowedWorkflowFiles == nil {
		out = append(out, SafetyRelaxation{
			Key:       "role_attestation.allowed_workflow_files",
			Current:   formatWorkflowFiles(curFiles),
			Candidate: formatWorkflowFiles(candFiles),
		})
	}

	if reposWidened(cur.TrustedWorkflowRepositories, cand.TrustedWorkflowRepositories) && localRA.TrustedWorkflowRepositories == nil {
		out = append(out, SafetyRelaxation{
			Key:       "role_attestation.trusted_workflow_repositories",
			Current:   formatStringList(cur.TrustedWorkflowRepositories),
			Candidate: formatStringList(cand.TrustedWorkflowRepositories),
		})
	}

	if !equalSigstoreInstance(cur.Sigstore, cand.Sigstore) && localRA.Sigstore == nil {
		out = append(out, SafetyRelaxation{
			Key:       "role_attestation.sigstore",
			Current:   formatSigstoreInstance(cur.Sigstore),
			Candidate: formatSigstoreInstance(cand.Sigstore),
		})
	}
	return out
}

// effectiveWorkflowFiles returns the block's allowed_workflow_files with
// the default applied.
func effectiveWorkflowFiles(c RoleAttestationConfig) WorkflowFiles {
	if c.AllowedWorkflowFiles == nil {
		return WorkflowFiles{Files: DefaultAllowedWorkflowFiles()}
	}
	return *c.AllowedWorkflowFiles
}

// workflowFilesWidened reports whether candidate admits a basename current
// does not.
func workflowFilesWidened(current, candidate WorkflowFiles) bool {
	if current.Any {
		return false
	}
	if candidate.Any {
		return true
	}
	for _, f := range candidate.Files {
		if !slices.Contains(current.Files, f) {
			return true
		}
	}
	return false
}

func formatWorkflowFiles(w WorkflowFiles) string {
	if w.Any {
		return "*"
	}
	return formatStringList(w.Files)
}

// reposWidened reports whether candidate trusts a workflow repository
// (compared case-insensitively) current does not.
func reposWidened(current, candidate []string) bool {
	have := make(map[string]struct{}, len(current))
	for _, r := range current {
		have[strings.ToLower(r)] = struct{}{}
	}
	for _, r := range candidate {
		if _, ok := have[strings.ToLower(r)]; !ok {
			return true
		}
	}
	return false
}

// equalSigstoreInstance reports whether a and b select the same instance
// (nil and an empty mapping both select the public instance).
func equalSigstoreInstance(a, b *SigstoreInstanceConfig) bool {
	if a.isPublicInstance() {
		a = nil
	}
	if b.isPublicInstance() {
		b = nil
	}
	if a == nil || b == nil {
		return a == b
	}
	return a.ClientTrustConfig == b.ClientTrustConfig && a.OIDCIssuer == b.OIDCIssuer &&
		a.OIDCAudience == b.OIDCAudience && a.ServerURL == b.ServerURL
}

func formatSigstoreInstance(s *SigstoreInstanceConfig) string {
	if s == nil || s.isPublicInstance() {
		return "public instance"
	}
	return s.ClientTrustConfig
}
