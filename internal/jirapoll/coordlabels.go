package jirapoll

import (
	"fmt"
	"log"
	"net"
	"net/url"
	"strings"
)

// Coordination labels (ADR 0186). Repositories that share a Jira project
// coordinate through these labels when Options.SharedJira is set. Each
// carries a lowercase <host>/<path> repository identity after its prefix,
// compared without regard to case; retry: is for display only and its
// value is not interpreted.
const (
	coordCandidate   = "candidate"
	coordLead        = "lead"
	coordRetry       = "retry"
	coordTarget      = "target"
	coordForceTarget = "force-target"
)

// coordKinds lists every coordination label kind, longest prefix first so
// that no kind's prefix shadows another's.
var coordKinds = []string{coordForceTarget, coordCandidate, coordTarget, coordRetry, coordLead}

// maxJiraLabelLength is the longest label Jira accepts.
const maxJiraLabelLength = 255

// coordKindOf returns the coordination kind whose "<kind>:" prefix label
// starts with, compared without regard to case, and the rest of the label.
func coordKindOf(label string) (kind, rest string, ok bool) {
	for _, k := range coordKinds {
		n := len(k) + 1
		if len(label) >= n && strings.EqualFold(label[:n], k+":") {
			return k, label[n:], true
		}
	}
	return "", "", false
}

// isReservedLabel reports whether label is a coordination label. Any label
// with a coordination prefix is reserved, including a malformed one, so a
// label that host code would not write still never reaches trigger
// matching (ADR 0186 item 8).
func isReservedLabel(label string) bool {
	_, _, ok := coordKindOf(label)
	return ok
}

// parseCoordLabel splits a coordination label into its kind and its
// lowercased value. For every kind but retry:, the value must be a
// repository identity as validRepoID describes; retry:'s value must be
// non-empty and use only the characters validRepoID allows. A label that
// fails is reserved but carries no meaning. Valid values are ASCII, so the
// length check in bytes is also Jira's limit in characters.
func parseCoordLabel(label string) (kind, value string, ok bool) {
	kind, rest, ok := coordKindOf(label)
	if !ok || len(label) > maxJiraLabelLength {
		return "", "", false
	}
	value = strings.ToLower(rest)
	if kind == coordRetry {
		if !validSegment(value, true) {
			return "", "", false
		}
		return kind, value, true
	}
	if !validRepoID(value) {
		return "", "", false
	}
	return kind, value, true
}

// formatCoordLabel returns the coordination label of kind for repoID,
// lowercased. It fails for an unknown kind, an invalid identity, or a
// label longer than Jira accepts.
func formatCoordLabel(kind, repoID string) (string, error) {
	known := false
	for _, k := range coordKinds {
		if k == kind {
			known = true
			break
		}
	}
	if !known || kind == coordRetry {
		return "", fmt.Errorf("coordination label kind %q does not name a repository", kind)
	}
	id := strings.ToLower(repoID)
	if !validRepoID(id) {
		return "", fmt.Errorf("invalid repository identity %q for a %s: label", repoID, kind)
	}
	label := kind + ":" + id
	if len(label) > maxJiraLabelLength {
		return "", fmt.Errorf("%s: label for %q is longer than Jira's %d-character limit", kind, repoID, maxJiraLabelLength)
	}
	return label, nil
}

// validRepoID reports whether id is a lowercase <host>/<path>: at least two
// segments separated by slashes, a host of lowercase ASCII letters, digits,
// dots, hyphens and an optional port, and path segments of lowercase ASCII
// letters, digits, dots, hyphens and underscores. "." and ".." are not
// segments, so no two spellings of an identity can resolve to the same
// repository.
func validRepoID(id string) bool {
	segments := strings.Split(id, "/")
	if len(segments) < 2 {
		return false
	}
	for i, s := range segments {
		if !validSegment(s, i == 0) {
			return false
		}
	}
	return true
}

// validSegment reports whether s is a non-empty identity segment other than
// "." or "..", made of lowercase ASCII letters, digits, '.', '-', and also
// ':' when host is true (a port) or '_' when it is false.
func validSegment(s string, host bool) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
		case host && r == ':':
		case !host && r == '_':
		default:
			return false
		}
	}
	return true
}

// repoIdentity returns the poller's own repository identity for
// coordination labels: github.com/<owner>/<repo> for GitHub, or the GitLab
// instance host (without a default port) and path prefix followed by the
// project path, all lowercase. Every repository's poller must derive the
// same identity for one repository, so it fails rather than return an
// identity that validRepoID rejects, such as one from an empty or
// scheme-less GitLab URL.
func repoIdentity(opts Options) (string, error) {
	repo := strings.Trim(opts.TargetRepo, "/")
	var id string
	if opts.TargetForge == TargetForgeGitLab {
		scheme := ""
		if u, err := url.Parse(opts.GitLabURL); err == nil {
			scheme = u.Scheme
		}
		id = strings.ToLower(withoutDefaultPort(gitlabInstanceSegment(opts.GitLabURL), scheme) + "/" + repo)
	} else {
		id = strings.ToLower("github.com/" + repo)
	}
	if !validRepoID(id) {
		return "", fmt.Errorf("repository %q on %q gives no valid coordination identity (got %q)", opts.TargetRepo, opts.GitLabURL, id)
	}
	return id, nil
}

// needsHumanLabel returns fs:<agent>:needs-human, the label that marks a
// step of agent stopped for a person (ADR 0186 item 3).
func needsHumanLabel(agent string) string { return "fs:" + agent + ":needs-human" }

// parseNeedsHumanLabel returns the agent of an fs:<agent>:needs-human label,
// compared without regard to case.
func parseNeedsHumanLabel(label string) (string, bool) {
	l := strings.ToLower(label)
	agent, ok := strings.CutPrefix(l, "fs:")
	if !ok {
		return "", false
	}
	agent, ok = strings.CutSuffix(agent, ":needs-human")
	if !ok || !validSegment(agent, false) {
		return "", false
	}
	return agent, true
}

// withoutDefaultPort drops the default port of scheme, 443 for https or 80
// for http, from the host at the start of segment, a host and optional path
// prefix, so https://host and https://host:443 name the same instance. Any
// other port stays: https://host:80 is another endpoint.
func withoutDefaultPort(segment, scheme string) string {
	host, path, _ := strings.Cut(segment, "/")
	defaults := map[string]string{"https": "443", "http": "80"}
	if h, port, err := net.SplitHostPort(host); err == nil && port == defaults[strings.ToLower(scheme)] {
		host = h
	}
	if path == "" {
		return host
	}
	return host + "/" + path
}

// dropReservedLabelEvents removes label_changed events for coordination
// labels, so they reach neither refusal, trigger matching nor the
// no-match warning (ADR 0186 item 8). It keeps every other event.
// A label with a coordination prefix that is not a valid coordination
// label, such as target:prod, is dropped too; its addition logs a WARNING,
// because a trigger that matched it before SharedJira no longer fires.
// The warning withholds the label's value unless this repository may name
// other repositories (see showLabel).
func (p *Poller) dropReservedLabelEvents(events []JiraEvent) []JiraEvent {
	var kept []JiraEvent
	for _, e := range events {
		if e.Type == "label_changed" && isReservedLabel(e.ChangedLabel) {
			if _, _, ok := parseCoordLabel(e.ChangedLabel); !ok && e.LabelAction == "added" {
				log.Printf("WARNING: %s: label %q starts with a coordination prefix reserved by shared_jira (ADR 0186) but is not a coordination label; it starts no agent", e.IssueKey, p.showLabel(e.ChangedLabel))
			}
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// warnMixedMode logs a WARNING, once per issue, when this poller runs
// without shared_jira and a coordination label was added: another
// repository polls the project with shared_jira on, or a person expects it
// to, and every repository sharing a project must turn it on (ADR 0186,
// "Migration"). Dispatch is unchanged: without the setting such a label is
// an ordinary label. Only the label's kind is logged, since its value may
// name a private repository.
func (p *Poller) warnMixedMode(events []JiraEvent) {
	for _, e := range events {
		if e.Type != "label_changed" || e.LabelAction != "added" {
			continue
		}
		if kind, _, ok := parseCoordLabel(e.ChangedLabel); ok {
			log.Printf("WARNING: %s: a %s: label was added, so a repository polls project %s with shared_jira (ADR 0186); turn shared_jira on in every repository that shares the project, or this repository still triages every issue and treats the label as an ordinary one", e.IssueKey, kind, issueProjectKey(e.IssueKey))
			return
		}
	}
}

// withoutReservedLabels returns labels without coordination labels. It
// returns labels itself when none are reserved, and a new slice otherwise,
// so the caller's slice is never changed.
func withoutReservedLabels(labels []string) []string {
	n := 0
	for _, l := range labels {
		if isReservedLabel(l) {
			n++
		}
	}
	if n == 0 {
		return labels
	}
	kept := make([]string, 0, len(labels)-n)
	for _, l := range labels {
		if !isReservedLabel(l) {
			kept = append(kept, l)
		}
	}
	return kept
}
