package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// FULLSEND_JIRA_ORIGIN describes the runner's origin lookup, not the event's
// source. A fix stays forge-sourced even when it reads a Jira issue.
const envJiraOrigin = "FULLSEND_JIRA_ORIGIN"

type fixJiraOrigin struct {
	Status    string `json:"status"`
	Source    string `json:"source,omitempty"`
	Key       string `json:"key,omitempty"`
	URL       string `json:"url,omitempty"`
	Signature string `json:"-"`
}

// fixJiraDependencies belongs to this invocation; tests do not replace
// process-wide HTTP transports or Jira discovery options. Nil fields use the
// production defaults.
type fixJiraDependencies struct {
	newClient func() (forge.Client, error)
	discover  jiraGatewayDiscoverer
}

var workItemMarkerStart = regexp.MustCompile(`(?i)<!--\s*fullsend:work-item\b`)
var workItemMarker = regexp.MustCompile(`^<!-- fullsend:work-item (\{[^\r\n]*\}) -->$`)

var htmlBlockType1Close = regexp.MustCompile(`(?i)</(?:script|pre|style|textarea)>`)

// htmlBlockClosed reports whether a CommonMark type 1-5 HTML block reached its
// terminator. Goldmark records ClosureLine only when a later line closes the
// block; a block closed by its own first line has no ClosureLine, so test that
// line's text against the same terminator Goldmark uses for the block type.
func htmlBlockClosed(node *ast.HTMLBlock, source []byte) bool {
	if node.HasClosure() {
		return true
	}
	if node.Lines().Len() != 1 {
		return false
	}
	seg := node.Lines().At(0)
	first := seg.Value(source)
	switch node.HTMLBlockType {
	case ast.HTMLBlockType1:
		return htmlBlockType1Close.Match(first)
	case ast.HTMLBlockType2:
		return bytes.Contains(first, []byte("-->"))
	case ast.HTMLBlockType3:
		return bytes.Contains(first, []byte("?>"))
	case ast.HTMLBlockType4:
		return bytes.Contains(first, []byte(">"))
	default: // type 5, the only other block type with a terminator
		return bytes.Contains(first, []byte("]]>"))
	}
}

// readFixJiraOrigin consumes the record written by agents' post-code script.
// Parse Markdown so fenced/indented code and code spans remain examples.
// The marker must be the only live record and follow the last exposed
// top-level verification heading. No source description reaches the agent.
func readFixJiraOrigin(body string) fixJiraOrigin {
	source := []byte(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n"))
	doc := goldmark.New().Parser().Parse(text.NewReader(source))
	foot := -1
	markerPos := -1
	count := 0
	rawMarker := ""
	unclosedHTML := false
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if heading, ok := n.(*ast.Heading); ok && heading.Parent() == doc && heading.Level == 3 &&
			string(heading.Text(source)) == "Post-script verification" {
			foot = heading.Lines().At(0).Stop
		}
		var raw string
		pos := -1
		switch node := n.(type) {
		case *ast.HTMLBlock:
			raw = string(node.Lines().Value(source))
			if node.HasClosure() {
				raw += string(node.ClosureLine.Value(source))
			}
			if node.HTMLBlockType == ast.HTMLBlockType2 {
				pos = node.Lines().At(0).Start
			}
			if node.HTMLBlockType != ast.HTMLBlockType2 && node.HTMLBlockType <= ast.HTMLBlockType5 && !htmlBlockClosed(node, source) {
				unclosedHTML = true
			}
		case *ast.RawHTML:
			raw = string(node.Segments.Value(source))
			pos = node.Segments.At(0).Start
		}
		if starts := workItemMarkerStart.FindAllStringIndex(raw, -1); len(starts) > 0 {
			count += len(starts)
			markerPos = pos
			rawMarker = strings.TrimSpace(raw)
		}
		return ast.WalkContinue, nil
	})
	if count == 0 {
		return fixJiraOrigin{Status: "no_origin"}
	}
	invalid := fixJiraOrigin{Status: "invalid_origin"}
	if count != 1 || foot < 0 || markerPos < foot || unclosedHTML {
		return invalid
	}
	match := workItemMarker.FindStringSubmatch(rawMarker)
	if match == nil {
		return invalid
	}
	var record map[string]string
	if err := json.Unmarshal([]byte(match[1]), &record); err != nil || len(record) != 4 ||
		record["source"] != "jira" || !jiraWorkItemKeyPattern.MatchString(record["key"]) || record["signature"] == "" {
		return invalid
	}
	// Syntax only: the issue must live at <context path>/browse/<key>. The
	// context path is checked against the trusted connection's base path in
	// fetchFixJiraOrigin, so a site served under /jira keeps working.
	u, err := url.Parse(record["url"])
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || !validFixJiraPort(u) ||
		u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.ForceQuery ||
		!strings.HasPrefix(u.Path, "/") || path.Clean(u.Path) != u.Path ||
		!strings.HasSuffix(u.Path, "/browse/"+record["key"]) {
		return invalid
	}
	return fixJiraOrigin{Status: "available", Source: "jira", Key: record["key"], URL: record["url"], Signature: record["signature"]}
}

// validFixJiraPort rejects empty explicit ports and ports outside the TCP range.
func validFixJiraPort(u *url.URL) bool {
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Port() == "" {
		return true
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535
}

// fixJiraPort compares HTTPS origins by effective port, including explicit 443.
func fixJiraPort(u *url.URL) string {
	if u.Port() == "" {
		return "443"
	}
	return strings.TrimLeft(u.Port(), "0") // callers validate the port first
}

func fetchFixJiraOrigin(ctx context.Context, client forge.Client, repo string, number int, conn jiraConn, printer *ui.Printer) fixJiraOrigin {
	return fetchFixJiraOriginForPlatform(ctx, client, repos.ForgeGitHub, repo, number, conn, printer)
}

func fetchFixJiraOriginForPlatform(ctx context.Context, client forge.Client, platform, repo string, number int, conn jiraConn, printer *ui.Printer) fixJiraOrigin {
	unavailable := fixJiraOrigin{Status: "unavailable"}
	parts := strings.SplitN(repo, "/", 2)
	if client == nil || len(parts) != 2 || parts[0] == "" || parts[1] == "" || number <= 0 {
		return unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pr, err := client.GetPullRequestInfo(ctx, parts[0], parts[1], number)
	if err != nil {
		if !errors.Is(err, forge.ErrNotFound) {
			warnFixJiraFailure(printer, "forge lookup", err)
		}
		return unavailable
	}
	if pr == nil {
		warnFixJiraFailure(printer, "forge lookup", errors.New("empty response"))
		return unavailable
	}
	if pr.IsFork || !strings.EqualFold(pr.HeadRepo, repo) || !strings.EqualFold(pr.BaseRepo, repo) {
		return fixJiraOrigin{Status: "fork"}
	}
	origin := readFixJiraOrigin(pr.Body)
	if origin.Status != "available" {
		return origin
	}
	if !validFixJiraOriginSignature(origin.Signature, os.Getenv(envJiraOriginHMACKey), platform, repo, number, origin) {
		return fixJiraOrigin{Status: "invalid_origin"}
	}
	configured, err := conn.get()
	if err != nil {
		return unavailable
	}
	base, err := url.Parse(strings.TrimRight(configured.BaseURL, "/"))
	if err != nil {
		return unavailable
	}
	issue, err := url.Parse(origin.URL)
	if err != nil {
		return unavailable
	}
	if !strings.EqualFold(base.Hostname(), issue.Hostname()) || base.Scheme != issue.Scheme ||
		!validFixJiraPort(base) || fixJiraPort(base) != fixJiraPort(issue) || issue.Path != base.Path+"/browse/"+origin.Key {
		return fixJiraOrigin{Status: "tenant_mismatch"}
	}
	return origin
}

// warnFixJiraFailure reports unexpected failures after the caller has checked
// operation-specific expected outcomes. Only fixed categories are printed:
// upstream errors may contain credentials, private endpoints, or response bodies.
func warnFixJiraFailure(printer *ui.Printer, operation string, err error) {
	if printer == nil {
		return
	}
	category := "unexpected failure"
	switch {
	case errors.Is(err, context.Canceled):
		category = "request canceled"
	case errors.Is(err, context.DeadlineExceeded):
		category = "request timed out"
	case forge.IsTransient(err):
		category = "transient failure"
	}
	printer.StepWarn("Fix Jira " + operation + ": " + category + "; Jira access is disabled")
}

// runProviderPlan keeps the effective definitions used by the Jira gate and
// provider creation identical. In particular, removing a local Jira provider
// must never activate a URL definition it shadowed.
type runProviderPlan struct {
	local, all []harness.ProviderDef
	resolved   []resolve.ResolvedProvider
	shadowed   []string
}

// isFixAgent reports whether a run is the built-in fix agent or a harness
// derived from it. Composition retains the base definition when a child changes
// its name and prompt. The coder role is shared with code runs and is not used.
func isFixAgent(agent string, h *harness.Harness) bool {
	if agent == "fix" {
		return true
	}
	for _, ref := range h.AgentDefinitions() {
		if i := strings.IndexAny(ref, "#?"); i >= 0 {
			ref = ref[:i]
		}
		if strings.EqualFold(path.Base(ref), "fix.md") {
			return true
		}
	}
	return false
}

// gateFixJiraProvider runs only for the fix agent and harnesses derived from
// it, before provider creation or env expansion. Resolve aliases/local
// definitions too, so removing the bare name cannot leave a second copy
// attached. On a forge without origin support it fails closed: the Jira
// providers are removed rather than left ungated.
func gateFixJiraProvider(ctx context.Context, agent, platform, providersDir string, number int, offline bool, h *harness.Harness,
	resolved *resolve.ResolveResult, conn jiraConn, getenv func(string) string,
	newClient func() (forge.Client, error), printer *ui.Printer) (*fixJiraOrigin, runProviderPlan, error) {
	// Local runs may leave --forge unset; the forge client defaults to GitHub.
	if platform == "" {
		platform = repos.ForgeGitHub
	}
	if !isFixAgent(agent, h) {
		return nil, runProviderPlan{}, nil
	}
	originSupported := platform == repos.ForgeGitHub || platform == repos.ForgeGitLab
	declared := make(map[string]struct{}, len(h.Providers))
	for _, name := range h.Providers {
		declared[name] = struct{}{}
	}
	var local []harness.ProviderDef
	if len(declared) > 0 {
		var err error
		local, err = harness.LoadProviderDefs(providersDir, declared)
		if err != nil {
			return nil, runProviderPlan{}, fmt.Errorf("loading fix provider definitions: %w", err)
		}
	}
	resolved.Providers = dedupResolvedProviders(resolved.Providers)
	defs := appendEmbeddedProviderDefs(local, resolved.Providers, h.Providers, ui.New(io.Discard))
	all, selectedResolved, shadowed := mergeProviderDefs(defs, resolved.Providers)
	var names []string
	for _, provider := range all {
		if strings.EqualFold(provider.Type, jiraProviderType) {
			names = append(names, provider.Name)
		}
	}
	// Drop shadowed URL definitions before filtering so no fallback is revived.
	resolved.Providers = selectedResolved
	origin := fixJiraOrigin{Status: "not_configured"}
	if len(names) > 0 {
		origin.Status = "unavailable"
		repo := getenv("REPO_FULL_NAME")
		if !offline && originSupported && validFixRepo(platform, repo) {
			client, err := newClient()
			if err != nil {
				warnFixJiraFailure(printer, "client initialization", err)
			} else {
				if number <= 0 {
					number, _ = strconv.Atoi(getenv("PR_NUMBER"))
				}
				if number <= 0 && platform == repos.ForgeGitLab {
					number, _ = strconv.Atoi(getenv("MR_NUMBER"))
				}
				origin = fetchFixJiraOriginForPlatform(ctx, client, platform, repo, number, conn, printer)
			}
		}
	}
	if origin.Status != "available" {
		h.Providers = slices.DeleteFunc(h.Providers, func(name string) bool { return slices.Contains(names, name) })
		resolved.Providers = slices.DeleteFunc(resolved.Providers, func(p resolve.ResolvedProvider) bool {
			return slices.Contains(names, p.Def.Name)
		})
		all = slices.DeleteFunc(all, func(p harness.ProviderDef) bool { return slices.Contains(names, p.Name) })
		local = slices.DeleteFunc(local, func(p harness.ProviderDef) bool { return slices.Contains(names, p.Name) })
	}
	return &origin, runProviderPlan{local: local, all: all, resolved: resolved.Providers, shadowed: shadowed}, nil
}

func (origin *fixJiraOrigin) envLine() string {
	data, _ := json.Marshal(origin)
	return "export " + envJiraOrigin + "=" + shellQuote(string(data))
}
