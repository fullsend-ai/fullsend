package repos

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

// ScaffoldChanges describes what a run computed for an already-installed
// repository before it commits the scaffold. BuildScaffoldPRMetadata uses
// it to say in the update PR body what the PR changes and what the run
// already applied (#10528).
type ScaffoldChanges struct {
	// Files are the scaffold files in the commit. Vendored fullsend assets
	// are left out and counted in VendoredFiles instead.
	Files []forge.TreeFile

	// VendoredFiles counts the vendored fullsend assets added to the
	// commit. They are counted, not listed.
	VendoredFiles int

	// Actions are the component actions the run computed before the
	// commit (ConvergeResult.Actions). Variables and secrets it wrote are
	// named in the body; their values never are.
	Actions []ComponentAction
}

// scaffoldActionsKey is the context key under which Converge passes the
// component actions it computed for a repository to ScaffoldCommitFunc.
type scaffoldActionsKey struct{}

// withScaffoldActions returns a context that carries actions for the
// scaffold commit callback.
func withScaffoldActions(ctx context.Context, actions []ComponentAction) context.Context {
	return context.WithValue(ctx, scaffoldActionsKey{}, actions)
}

// ScaffoldActionsFromContext returns the component actions Converge
// computed for an installed repository before it called ScaffoldCommitFunc
// with that context, or nil when the context carries none.
func ScaffoldActionsFromContext(ctx context.Context) []ComponentAction {
	actions, _ := ctx.Value(scaffoldActionsKey{}).([]ComponentAction)
	return actions
}

// fullsendConfigPath is the per-repo configuration whose changed keys the
// update body lists.
const fullsendConfigPath = ".fullsend/config.yaml"

// githubWorkflowDir holds the GitHub workflow files whose triggers and
// permissions the update body compares.
const githubWorkflowDir = ".github/workflows/"

// pinPlaceholder replaces a fullsend pin when two versions of a file are
// compared.
const pinPlaceholder = "<pin>"

// buildUpdateBody returns the PR body for a change to an existing
// installation. It is built from what the run computed, without a model:
// the version change, the files the PR adds, changes or removes (files that
// only move the fullsend pin are counted), the keys that change in
// .fullsend/config.yaml, the variables and secrets the run already wrote,
// and the release the workflows run once the PR merges.
//
// The installed content of each file is read from the default branch. A
// file whose content is unchanged is left out.
func buildUpdateBody(ctx context.Context, client forge.Client, owner, repo,
	oldVersion, newVersion string, ch ScaffoldChanges) string {

	var b strings.Builder
	b.WriteString("This PR updates the fullsend installation in this repository.")

	if oldVersion != "" && newVersion != "" && oldVersion != newVersion {
		fmt.Fprintf(&b, "\n\n## Version\n\nfullsend %s → %s ([release notes](%s)).",
			oldVersion, newVersion, releaseNotesURL(newVersion))
	}

	files := summarizeScaffoldFiles(ctx, client, owner, repo, ch.Files)
	if len(files.lines) > 0 || files.pinOnly > 0 || ch.VendoredFiles > 0 {
		b.WriteString("\n\n## Files\n")
		if len(files.lines) > 0 {
			b.WriteString("\n")
			for _, line := range files.lines {
				b.WriteString("- " + line + "\n")
			}
		}
		if files.pinOnly > 0 {
			fmt.Fprintf(&b, "\n%s.\n", countNoun(files.pinOnly,
				"file only moves the fullsend pin", "files only move the fullsend pin"))
		}
		if ch.VendoredFiles > 0 {
			fmt.Fprintf(&b, "\n%s delivered with this PR and not listed.\n",
				countNoun(ch.VendoredFiles, "vendored fullsend file is", "vendored fullsend files are"))
		}
	}

	if files.config != nil {
		b.WriteString("\n\n## Configuration\n\n")
		if len(files.config) == 0 {
			fmt.Fprintf(&b, "`%s` changes, but its keys could not be compared.\n", fullsendConfigPath)
		} else {
			fmt.Fprintf(&b, "Keys that change in `%s`:\n\n", fullsendConfigPath)
			for _, line := range files.config {
				b.WriteString("- " + line + "\n")
			}
		}
	}

	vars, secrets := writtenVariablesAndSecrets(ch.Actions)
	if len(vars) > 0 || len(secrets) > 0 {
		b.WriteString("\n\n## Already applied\n\n" +
			"This run already wrote these repository settings before it opened this PR. " +
			"They are in effect now; merging this PR does not apply them.\n\n")
		if len(vars) > 0 {
			b.WriteString("- Variables: " + codeList(vars) + "\n")
		}
		if len(secrets) > 0 {
			b.WriteString("- Secrets: " + codeList(secrets) + "\n")
		}
	}

	b.WriteString("\n\n## What the merge does\n\n")
	switch {
	case newVersion != "" && newVersion != oldVersion:
		fmt.Fprintf(&b, "Once this PR merges, the fullsend workflows in this repository run release %s.", newVersion)
	case oldVersion != "":
		fmt.Fprintf(&b, "Once this PR merges, the fullsend workflows in this repository keep running release %s, "+
			"with the changes listed above.", oldVersion)
	default:
		b.WriteString("Once this PR merges, the fullsend workflows in this repository run the files in this PR.")
	}

	return strings.TrimRight(collapseBlankLines(b.String()), "\n")
}

// releaseNotesURL returns the release notes page of a fullsend release.
func releaseNotesURL(tag string) string {
	return "https://github.com/" + config.DefaultUpstreamRepo + "/releases/tag/" + tag
}

// scaffoldFileSummary is the per-file part of the update body.
type scaffoldFileSummary struct {
	// lines lists the added, changed and removed files, one line each,
	// sorted by path.
	lines []string
	// pinOnly counts the changed files that only move the fullsend pin.
	pinOnly int
	// config lists the changed keys of .fullsend/config.yaml. It is nil
	// when the file does not change and empty (non-nil) when it changes
	// but its keys could not be compared.
	config []string
}

// summarizeScaffoldFiles compares each delivered file with the content on
// the default branch.
func summarizeScaffoldFiles(ctx context.Context, client forge.Client, owner, repo string,
	files []forge.TreeFile) scaffoldFileSummary {

	sorted := slices.Clone(uniqueScaffoldFiles(files))
	slices.SortStableFunc(sorted, func(a, b forge.TreeFile) int { return strings.Compare(a.Path, b.Path) })

	var s scaffoldFileSummary
	for _, f := range sorted {
		if f.Delete {
			line := inlineCode(f.Path) + ": removed"
			if isGitHubWorkflow(f.Path) {
				if prev, err := client.GetFileContent(ctx, owner, repo, f.Path); err == nil {
					if detail := workflowChanges(prev, nil); detail != "" {
						line += "; " + detail
					}
				}
			}
			s.lines = append(s.lines, line)
			continue
		}
		next, err := f.Bytes()
		if err != nil {
			s.lines = append(s.lines, inlineCode(f.Path)+": added or changed")
			continue
		}
		prev, err := client.GetFileContent(ctx, owner, repo, f.Path)
		switch {
		case errors.Is(err, forge.ErrNotFound):
			line := inlineCode(f.Path) + ": added"
			if isGitHubWorkflow(f.Path) {
				if detail := workflowChanges(nil, next); detail != "" {
					line += "; " + detail
				}
			}
			s.lines = append(s.lines, line)
			if f.Path == fullsendConfigPath {
				s.config = configKeyChanges(nil, next)
			}
			continue
		case err != nil:
			s.lines = append(s.lines, inlineCode(f.Path)+": added or changed")
			continue
		}
		if string(prev) == string(next) {
			continue
		}
		if f.Path != fullsendConfigPath && onlyPinMoves(f.Path, prev, next) {
			s.pinOnly++
			continue
		}
		line := inlineCode(f.Path) + ": changed"
		if isGitHubWorkflow(f.Path) {
			if detail := workflowChanges(prev, next); detail != "" {
				line += "; " + detail
			}
		}
		s.lines = append(s.lines, line)
		if f.Path == fullsendConfigPath {
			s.config = configKeyChanges(prev, next)
		}
	}
	return s
}

// onlyPinMoves reports whether prev and next differ only in the commit
// SHAs and release tags of a fullsend pin.
func onlyPinMoves(path string, prev, next []byte) bool {
	return normalizePins(path, prev) == normalizePins(path, next)
}

// normalizePins replaces the fullsend pins in content with a placeholder.
// Only recognized pin locations are touched: the @ref of a fullsend
// reusable-workflow uses: line, with its trailing version comment, and,
// in the GitLab pipeline wrapper, the ref: lines. A SHA or version
// anywhere else (an on.push.tags filter, a third-party action pin) is
// left as written, so changing it is a real change.
func normalizePins(path string, content []byte) string {
	out := ghShimRefPattern.ReplaceAllString(string(content), "${1}"+pinPlaceholder)
	if path == fullsendPipelineInclude {
		out = glShimRefPattern.ReplaceAllString(out, "${1}"+pinPlaceholder)
	}
	return out
}

func isGitHubWorkflow(path string) bool {
	return strings.HasPrefix(path, githubWorkflowDir) &&
		(strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".yaml"))
}

// workflowChanges describes the changes to a workflow's on: triggers and
// its permissions: (top-level and per job). A nil prev or next stands for
// an empty workflow, so an added or removed file reports everything it
// adds or removes. It returns "" when neither changes or either version
// does not parse.
func workflowChanges(prev, next []byte) string {
	var oldDoc, newDoc map[string]any
	if yaml.Unmarshal(prev, &oldDoc) != nil || yaml.Unmarshal(next, &newDoc) != nil {
		return ""
	}

	var parts []string
	oldTriggers, newTriggers := workflowTriggers(oldDoc), workflowTriggers(newDoc)
	added, removed := setDiff(sortedMapKeys(oldTriggers), sortedMapKeys(newTriggers))
	var changed []string
	for _, name := range sortedMapKeys(newTriggers) {
		if prevCfg, ok := oldTriggers[name]; ok && !reflect.DeepEqual(prevCfg, newTriggers[name]) {
			changed = append(changed, name)
		}
	}
	if desc := describeDiff(added, removed, changed); desc != "" {
		parts = append(parts, "triggers: "+desc)
	}

	added, removed = setDiff(workflowPermissions(oldDoc), workflowPermissions(newDoc))
	if desc := describeDiff(added, removed, nil); desc != "" {
		parts = append(parts, "permissions: "+desc)
	}
	return strings.Join(parts, "; ")
}

// workflowTriggers returns the events of a workflow's on: key, each with
// its configuration (nil when the event is named without one).
func workflowTriggers(doc map[string]any) map[string]any {
	out := map[string]any{}
	switch on := doc["on"].(type) {
	case string:
		out[on] = nil
	case []any:
		for _, e := range on {
			if name, ok := e.(string); ok {
				out[name] = nil
			}
		}
	case map[string]any:
		maps.Copy(out, on)
	}
	return out
}

// workflowPermissions returns a workflow's permission grants, top-level and
// per job, each as a display string such as "id-token: write" or
// "contents: read (job dispatch)".
func workflowPermissions(doc map[string]any) []string {
	out := permissionEntries(doc["permissions"], "")
	if jobs, ok := doc["jobs"].(map[string]any); ok {
		for _, id := range sortedMapKeys(jobs) {
			job, ok := jobs[id].(map[string]any)
			if !ok {
				continue
			}
			out = append(out, permissionEntries(job["permissions"], id)...)
		}
	}
	return out
}

func permissionEntries(v any, job string) []string {
	suffix := ""
	if job != "" {
		suffix = " (job " + job + ")"
	}
	switch p := v.(type) {
	case string:
		return []string{p + suffix}
	case map[string]any:
		// Omitting permissions inherits defaults. An explicit empty map
		// instead disables every permission at this level.
		if len(p) == 0 {
			return []string{"none" + suffix}
		}
		var out []string
		for _, scope := range sortedMapKeys(p) {
			out = append(out, fmt.Sprintf("%s: %v%s", scope, p[scope], suffix))
		}
		return out
	}
	return nil
}

// configKeyChanges lists the keys that differ between two versions of
// .fullsend/config.yaml, as dotted paths with "added", "removed" or
// "changed". An agents-style list whose entries all carry a name is
// compared entry by entry, as path[name]. Values are never included. The
// result is empty (non-nil) when either version does not parse.
func configKeyChanges(prev, next []byte) []string {
	var oldDoc, newDoc any
	if len(prev) > 0 && yaml.Unmarshal(prev, &oldDoc) != nil {
		return []string{}
	}
	if yaml.Unmarshal(next, &newDoc) != nil {
		return []string{}
	}
	if oldDoc == nil {
		oldDoc = map[string]any{}
	}
	out := []string{}
	diffConfigValue("", oldDoc, newDoc, &out)
	return out
}

func diffConfigValue(path string, prev, next any, out *[]string) {
	if prevMap, ok := prev.(map[string]any); ok {
		if nextMap, ok := next.(map[string]any); ok {
			for _, k := range unionKeys(prevMap, nextMap) {
				child := joinConfigPath(path, k)
				pv, inPrev := prevMap[k]
				nv, inNext := nextMap[k]
				switch {
				case !inPrev:
					*out = append(*out, inlineCode(child)+" (added)")
				case !inNext:
					*out = append(*out, inlineCode(child)+" (removed)")
				default:
					diffConfigValue(child, pv, nv, out)
				}
			}
			return
		}
	}
	if prevNamed, ok := namedEntries(prev); ok {
		if nextNamed, ok := namedEntries(next); ok {
			for _, name := range unionKeys(prevNamed, nextNamed) {
				child := path + "[" + name + "]"
				pv, inPrev := prevNamed[name]
				nv, inNext := nextNamed[name]
				switch {
				case !inPrev:
					*out = append(*out, inlineCode(child)+" (added)")
				case !inNext:
					*out = append(*out, inlineCode(child)+" (removed)")
				default:
					diffConfigValue(child, pv, nv, out)
				}
			}
			return
		}
	}
	if !reflect.DeepEqual(prev, next) && path != "" {
		*out = append(*out, inlineCode(path)+" (changed)")
	}
}

// namedEntries returns a list whose entries are all maps with a unique
// string name, keyed by that name.
func namedEntries(v any) (map[string]any, bool) {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil, false
	}
	out := make(map[string]any, len(list))
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, false
		}
		name, ok := m["name"].(string)
		if !ok || name == "" {
			return nil, false
		}
		if _, dup := out[name]; dup {
			return nil, false
		}
		out[name] = m
	}
	return out, true
}

func joinConfigPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// writtenVariablesAndSecrets returns, sorted and without duplicates, the
// names of the repository variables and secrets that actions report as
// added or updated.
func writtenVariablesAndSecrets(actions []ComponentAction) (vars, secrets []string) {
	seenVars, seenSecrets := map[string]bool{}, map[string]bool{}
	for _, a := range actions {
		if a.Action != "add" && a.Action != "update" {
			continue
		}
		switch {
		case strings.HasPrefix(a.Component, "var:"):
			seenVars[strings.TrimPrefix(a.Component, "var:")] = true
		case strings.HasPrefix(a.Component, "secret:"):
			seenSecrets[strings.TrimPrefix(a.Component, "secret:")] = true
		}
	}
	return sortedMapKeys(seenVars), sortedMapKeys(seenSecrets)
}

// describeDiff renders added, removed and changed names as
// "added `a`, `b`; removed `c`; changed `d`", or "" when all are empty.
func describeDiff(added, removed, changed []string) string {
	var parts []string
	if len(added) > 0 {
		parts = append(parts, "added "+codeList(added))
	}
	if len(removed) > 0 {
		parts = append(parts, "removed "+codeList(removed))
	}
	if len(changed) > 0 {
		parts = append(parts, "changed "+codeList(changed))
	}
	return strings.Join(parts, ", ")
}

// setDiff returns, sorted, the entries only in next (added) and only in
// prev (removed).
func setDiff(prev, next []string) (added, removed []string) {
	inPrev, inNext := map[string]bool{}, map[string]bool{}
	for _, p := range prev {
		inPrev[p] = true
	}
	for _, n := range next {
		inNext[n] = true
	}
	for _, n := range sortedMapKeys(inNext) {
		if !inPrev[n] {
			added = append(added, n)
		}
	}
	for _, p := range sortedMapKeys(inPrev) {
		if !inNext[p] {
			removed = append(removed, p)
		}
	}
	return added, removed
}

func codeList(items []string) string {
	quoted := make([]string, len(items))
	for i, it := range items {
		quoted[i] = inlineCode(it)
	}
	return strings.Join(quoted, ", ")
}

// inlineCode renders s as a Markdown inline code span that cannot be
// closed early. Names in the body come from repository content, so line
// breaks and other control characters become spaces and the delimiter is
// longer than any run of backticks in s.
func inlineCode(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}

func countNoun(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// sortedMapKeys returns the keys of m, sorted.
func sortedMapKeys[V any](m map[string]V) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}

// collapseBlankLines replaces runs of more than one blank line with one.
func collapseBlankLines(s string) string {
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return s
}
