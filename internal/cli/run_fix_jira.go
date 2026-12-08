package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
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
	"github.com/fullsend-ai/fullsend/internal/resolve"
)

// FULLSEND_JIRA_ORIGIN describes the runner's origin lookup, not the event's
// source. A fix stays forge-sourced even when it reads a Jira issue.
const envJiraOrigin = "FULLSEND_JIRA_ORIGIN"

type fixJiraOrigin struct {
	Status string `json:"status"`
	Source string `json:"source,omitempty"`
	Key    string `json:"key,omitempty"`
	URL    string `json:"url,omitempty"`
}

var workItemMarkerStart = regexp.MustCompile(`(?i)<!--\s*fullsend:work-item\b`)
var workItemMarker = regexp.MustCompile(`^<!-- fullsend:work-item (\{[^\r\n]*\}) -->$`)
var originJiraKey = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[1-9][0-9]*$`)
var originJiraHost = regexp.MustCompile(`^[a-zA-Z0-9-]+\.atlassian\.net$`)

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
			if node.HTMLBlockType != ast.HTMLBlockType2 && node.HTMLBlockType <= ast.HTMLBlockType5 && !node.HasClosure() {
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
	if err := json.Unmarshal([]byte(match[1]), &record); err != nil || len(record) != 3 ||
		record["source"] != "jira" || !originJiraKey.MatchString(record["key"]) {
		return invalid
	}
	u, err := url.Parse(record["url"])
	if err != nil || u.Scheme != "https" || u.User != nil || !originJiraHost.MatchString(u.Host) ||
		u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.Path != "/browse/"+record["key"] {
		return invalid
	}
	return fixJiraOrigin{Status: "available", Source: "jira", Key: record["key"], URL: record["url"]}
}

func fetchFixJiraOrigin(ctx context.Context, client forge.Client, repo string, number int, conn jiraConn) fixJiraOrigin {
	unavailable := fixJiraOrigin{Status: "unavailable"}
	parts := strings.SplitN(repo, "/", 2)
	if client == nil || len(parts) != 2 || parts[0] == "" || parts[1] == "" || number <= 0 {
		return unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pr, err := client.GetPullRequestInfo(ctx, parts[0], parts[1], number)
	if err != nil || pr == nil {
		return unavailable
	}
	if pr.IsFork || !strings.EqualFold(pr.HeadRepo, repo) || !strings.EqualFold(pr.BaseRepo, repo) {
		return fixJiraOrigin{Status: "fork"}
	}
	origin := readFixJiraOrigin(pr.Body)
	if origin.Status != "available" {
		return origin
	}
	configured, err := conn.get()
	if err != nil {
		return unavailable
	}
	if strings.TrimRight(configured.BaseURL, "/") != strings.Split(origin.URL, "/browse/")[0] {
		return fixJiraOrigin{Status: "tenant_mismatch"}
	}
	return origin
}

// gateFixJiraProvider runs only for the built-in fix entry point, before
// provider creation or env expansion. Resolve aliases/local definitions too,
// so removing the bare name cannot leave a second copy attached.
func gateFixJiraProvider(ctx context.Context, agent, platform, providersDir string, number int, offline bool, h *harness.Harness,
	resolved *resolve.ResolveResult, conn jiraConn, getenv func(string) string,
	newClient func() (forge.Client, error)) (*fixJiraOrigin, error) {
	// Local runs may leave --forge unset; the forge client defaults to GitHub.
	if platform == "" {
		platform = "github"
	}
	if agent != "fix" || (platform != "github" && platform != "gitlab") {
		return nil, nil
	}
	declared := make(map[string]struct{}, len(h.Providers))
	for _, name := range h.Providers {
		declared[name] = struct{}{}
	}
	var local []harness.ProviderDef
	if len(declared) > 0 {
		var err error
		local, err = harness.LoadProviderDefs(providersDir, declared)
		if err != nil {
			return nil, fmt.Errorf("loading fix provider definitions: %w", err)
		}
	}
	selected := slices.Contains(h.Providers, "jira")
	names := []string{"jira"}
	for _, provider := range local {
		if strings.EqualFold(provider.Type, jiraProviderType) {
			selected = true
			names = append(names, provider.Name)
		}
	}
	for _, provider := range resolved.Providers {
		if strings.EqualFold(provider.Def.Type, jiraProviderType) {
			selected = true
			names = append(names, provider.Def.Name)
		}
	}
	origin := fixJiraOrigin{Status: "not_configured"}
	if selected {
		origin.Status = "unavailable"
		if !offline {
			client, err := newClient()
			if err == nil {
				if number <= 0 {
					number, _ = strconv.Atoi(getenv("PR_NUMBER"))
				}
				if number <= 0 && platform == "gitlab" {
					number, _ = strconv.Atoi(getenv("MR_NUMBER"))
				}
				origin = fetchFixJiraOrigin(ctx, client, getenv("REPO_FULL_NAME"), number, conn)
			}
		}
	}
	if origin.Status != "available" {
		h.Providers = slices.DeleteFunc(h.Providers, func(name string) bool { return slices.Contains(names, name) })
		resolved.Providers = slices.DeleteFunc(resolved.Providers, func(p resolve.ResolvedProvider) bool {
			return strings.EqualFold(p.Def.Type, jiraProviderType)
		})
	}
	return &origin, nil
}

func (origin *fixJiraOrigin) envLine() string {
	data, _ := json.Marshal(origin)
	return "export " + envJiraOrigin + "=" + shellQuote(string(data))
}
