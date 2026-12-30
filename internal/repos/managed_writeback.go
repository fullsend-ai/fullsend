package repos

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"gopkg.in/yaml.v3"
)

// ManagedTarget is the single GitHub repository and immutable upstream
// revision verified by the managed push preflight (ADRs 0184 and 0185).
type ManagedTarget struct {
	Owner, Repo, Revision string
	// ServerURL is the trusted Actions server URL. An empty value means GitHub.com.
	ServerURL string
}

// ValidateManifest checks the exact input again at the install boundary.
// Never return manifest content (including parser errors) to the workflow.
func (t ManagedTarget) ValidateManifest(data []byte) error {
	_, err := t.parse(data)
	return err
}

// ValidateApplyManifest rejects a target that the interactive install would
// skip as out of scope for protection. Check before requesting write access.
func (t ManagedTarget) ValidateApplyManifest(data []byte) error {
	m, err := t.parse(data)
	if err != nil {
		return err
	}
	cfg, ok := m.ResolveConfig(t.Owner, t.Repo)
	if !ok || len(cfg.CodeOwners) == 0 {
		return errors.New("managed apply requires code_owners for the calling repository")
	}
	return nil
}

func (t ManagedTarget) parse(data []byte) (*Manifest, error) {
	var m Manifest
	invalid := errors.New("expected one valid GitHub manifest for the reviewed repository and revision")
	if len(data) > maxManifestBytes || parseManifestBytes(data, &m) != nil || m.GitHub == nil ||
		len(m.GitHub.Repos) != 1 || m.GitLab != nil || m.Forgejo != nil || len(m.LegacyTrackingMigrations()) != 0 {
		return nil, invalid
	}
	// A second YAML document must never be silently dropped by an edit.
	if count, err := yamlDocumentCount(data); err != nil || count != 1 {
		return nil, invalid
	}
	server := firstNonEmpty(t.ServerURL, DefaultGitHubURL)
	manifestServer := firstNonEmpty(m.GitHub.URL, DefaultGitHubURL)
	if m.Validate() != nil || !strings.EqualFold(strings.TrimSuffix(manifestServer, "/"), strings.TrimSuffix(server, "/")) {
		return nil, invalid
	}
	// Resolve the exact repository and its effective overrides. A source of
	// "none" disables a preset. Managed apply has no release bundle to vendor.
	cfg, ok := m.ResolveConfig(t.Owner, t.Repo)
	if !ok || cfg.Forge != ForgeGitHub || cfg.Config != "" || cfg.Vendor || cfg.RequireInferenceAuth() != nil {
		return nil, invalid
	}
	if !strings.EqualFold(cfg.FullsendRepo, config.DefaultUpstreamRepo) || cfg.FullsendRef != t.Revision {
		return nil, invalid
	}
	return &m, nil
}

// ManifestWriteback contains only the file to propose and a reviewable
// description of the generated keys. An empty result needs no proposal.
type ManifestWriteback struct {
	Content []byte
	Summary string
}

// SaveRecovery atomically updates the private proposal for manual recovery.
// The caller retains the original installer output separately for retries.
func (w ManifestWriteback) SaveRecovery(path string) error {
	if len(w.Content) == 0 {
		return errors.New("cannot replace a recovery manifest with an empty write-back")
	}
	return replaceManifestAtomic(path, w.Content, 0o600)
}

// Reconcile replays install's generated values on the latest default branch.
// The installer may have reformatted the whole file. Never publish that
// rewrite, overwrite a concurrent value or copy unrelated fields into a PR.
func (t ManagedTarget) Reconcile(reviewed, generated, latest []byte) (ManifestWriteback, error) {
	var none ManifestWriteback
	before, err := t.parse(reviewed)
	if err != nil {
		return none, err
	}
	after, err := t.parse(generated)
	if err != nil {
		return none, err
	}
	current, err := t.parse(latest)
	if err != nil {
		return none, err
	}

	// A repository-level pin takes precedence in ResolveConfig. It must
	// not hide a different platform default introduced by install.
	if ref := after.GitHub.FullsendRef; ref != before.GitHub.FullsendRef && ref != t.Revision {
		return none, errors.New("generated fullsend_ref does not match the reviewed revision")
	}
	// parse has checked the same GitHub identity in all three snapshots.
	// Use the latest spelling for the selector and the review summary.
	entry := fmt.Sprintf("github.repos[%q].config.", current.GitHub.Repos[0].Name)
	values := func(m *Manifest) (map[string]any, error) {
		fields, err := plainYAMLMap(m.GitHub.Repos[0].Config)
		if err != nil {
			return nil, errors.New("cannot read generated install values")
		}
		return map[string]any{
			"github.fullsend_ref":   m.GitHub.FullsendRef,
			entry + "tracker":       fields["tracker"],
			entry + "trace_context": fields["trace_context"],
		}, nil
	}
	start, err := values(before)
	if err != nil {
		return none, err
	}
	end, err := values(after)
	if err != nil {
		return none, err
	}
	head, err := values(current)
	if err != nil {
		return none, err
	}

	// Compare canonical manifests after removing the three fields above.
	// A new install-time edit must be explicitly supported before we can
	// safely show it to reviewers. Keep the local file on any mismatch.
	for _, m := range []*Manifest{before, after} {
		m.GitHub.FullsendRef = ""
		e := &m.GitHub.Repos[0]
		e.Config = e.Config.WithIssueTracking(nil).WithTraceContext(nil)
	}
	left, errBefore := before.Marshal()
	right, errAfter := after.Marshal()
	if errBefore != nil || errAfter != nil || !bytes.Equal(left, right) {
		return none, errors.New("install changed an unexpected manifest field")
	}

	var summary strings.Builder
	out := latest
	for _, key := range []string{"github.fullsend_ref", entry + "tracker", entry + "trace_context"} {
		old, next := start[key], end[key]
		if reflect.DeepEqual(old, next) || reflect.DeepEqual(head[key], next) {
			continue
		}
		if !reflect.DeepEqual(head[key], old) {
			return none, fmt.Errorf("concurrent edit to %s", key)
		}
		// A tracker added to a parent layer while install ran must not be
		// shadowed by a generated per-repo default.
		if key == entry+"tracker" {
			cfg, _ := current.ResolveConfig(t.Owner, t.Repo)
			if !installDefaultsPossible(cfg) {
				return none, errors.New("tracker policy changed during install")
			}
		}
		if next == nil || next == "" {
			return none, errors.New("install unexpectedly removed a generated value")
		}
		out, err = setGeneratedValue(out, key, next)
		if err != nil {
			return none, fmt.Errorf("cannot reconcile %s", key)
		}
		fmt.Fprintf(&summary, "- `%s` from %s to %s\n", key, reviewValue(old), reviewValue(next))
	}
	if summary.Len() == 0 {
		return none, nil
	}
	if _, err := t.parse(out); err != nil {
		return none, err
	}
	return ManifestWriteback{Content: out, Summary: summary.String()}, nil
}

func reviewValue(v any) string {
	if v == nil || v == "" {
		return "_absent_"
	}
	// Values come from plainYAMLMap. JSON escapes multiline text and HTML.
	raw, _ := json.Marshal(v)
	return "`" + strings.ReplaceAll(string(raw), "`", "\\u0060") + "`"
}

// setGeneratedValue uses the same path selector and byte-preserving editor as repos set.
func setGeneratedValue(data []byte, key string, value any) ([]byte, error) {
	segs, err := parseManifestPath(key)
	if err != nil {
		return nil, err
	}
	path, err := resolveManifestPath(key, segs, false)
	if err != nil {
		return nil, err
	}
	ed, err := newManifestEditor(data)
	if err != nil {
		return nil, err
	}
	var node yaml.Node
	if err := node.Encode(value); err != nil {
		return nil, err
	}
	plan, err := ed.plan(key, path.steps, &node)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, errors.New("expected a generated manifest edit")
	}
	return ed.apply(plan)
}
