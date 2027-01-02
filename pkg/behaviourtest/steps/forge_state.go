package steps

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cucumber/godog"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/scm"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// Forge items the forge-state steps read, as named in step text.
const (
	targetIssue       = "issue"
	targetPullRequest = "pull request"
)

// targetAlternation is a regexp alternation matching either forge item,
// for use inside a step pattern's capture group.
const targetAlternation = targetIssue + "|" + targetPullRequest

// The comment-assertion step patterns, bound by registerForgeStateSteps
// and compiled by the feature-wiring test (forge_state_feature_test.go),
// so the test checks the registered patterns themselves instead of a
// verbatim copy that can drift (thread 4586481481).
const (
	stepIssueCommentCountContains           = `^the issue has (\d+) comments? containing "([^"]+)"$`
	stepIssueCommentCountMatches            = `^the issue has (\d+) comments? matching "([^"]+)"$`
	stepLastIssueCommentContains            = `^the last comment on the issue contains "([^"]+)"$`
	stepLastIssueCommentContainingContains  = `^the last comment on the issue containing "([^"]+)" contains "([^"]+)"$`
	stepLastIssueCommentMatchingContains    = `^the last comment on the issue matching "([^"]+)" contains "([^"]+)"$`
	stepIssueCommentOtherThanLastContains   = `^a comment on the issue other than the last contains "([^"]+)"$`
	stepNoTargetCommentContains             = `^no comment on the (issue|pull request) contains "([^"]+)"$`
	stepTargetVisibleCommentCountContains   = `^the (issue|pull request) has (\d+) visible comments? containing "([^"]+)"$`
	stepTargetEarlierCommentsMinimized      = `^every comment on the (issue|pull request) containing "([^"]+)" other than the last is minimized$`
	stepTargetVisibleCommentCountMatches    = `^the (issue|pull request) has (\d+) visible comments? matching "([^"]+)"$`
	stepTargetEarlierCommentsMatchMinimized = `^every comment on the (issue|pull request) matching "([^"]+)" other than the last is minimized$`
)

// registerForgeStateSteps binds Then steps that assert what agent
// post-scripts leave on the forge: labels, issue and pull request state,
// comments, the pull request body and agent-created issues. Each step is
// one forge read, with transient errors retried by cleanupRetry. None
// polls: assert after the harness run has completed, by which point its
// post-script has already written to the forge.
//
// Pull requests are read through the issue endpoints (GetIssue,
// ListComments), on which GitHub serves pull requests as issues; the
// existing pull request label and close steps write through the same
// endpoints.
func registerForgeStateSteps(sc *godog.ScenarioContext) {
	sc.Step(`^the issue has exactly one of the labels "([^"]+)" or "([^"]+)"$`, func(ctx context.Context, first, second string) (context.Context, error) {
		return ctx, thenIssueHasExactlyOneLabel(world.FromContext(ctx), first, second)
	})
	sc.Step(`^the (`+targetAlternation+`) does not have label "([^"]+)"$`, func(ctx context.Context, target, label string) (context.Context, error) {
		return ctx, thenTargetLabel(world.FromContext(ctx), target, label, false)
	})
	sc.Step(`^the pull request has label "([^"]+)"$`, func(ctx context.Context, label string) (context.Context, error) {
		return ctx, thenTargetLabel(world.FromContext(ctx), targetPullRequest, label, true)
	})
	sc.Step(`^the issue has been closed as "(completed|not_planned|duplicate)"$`, func(ctx context.Context, reason string) (context.Context, error) {
		return ctx, thenIssueClosedAs(world.FromContext(ctx), reason)
	})
	sc.Step(`^the pull request has been closed$`, func(ctx context.Context) (context.Context, error) {
		return ctx, thenPullRequestClosed(world.FromContext(ctx))
	})
	sc.Step(`^a comment on the (`+targetAlternation+`) contains "([^"]+)"$`, func(ctx context.Context, target, text string) (context.Context, error) {
		return ctx, thenTargetCommentContains(world.FromContext(ctx), target, text)
	})
	sc.Step(stepNoTargetCommentContains, func(ctx context.Context, target, text string) (context.Context, error) {
		return ctx, thenNoTargetCommentContains(world.FromContext(ctx), target, text)
	})
	sc.Step(stepIssueCommentCountContains, func(ctx context.Context, count, text string) (context.Context, error) {
		n, err := strconv.Atoi(count)
		if err != nil {
			return ctx, fmt.Errorf("parsing comment count %q: %w", count, err)
		}
		return ctx, thenIssueCommentCountContains(world.FromContext(ctx), n, text)
	})
	sc.Step(stepIssueCommentCountMatches, func(ctx context.Context, count, pattern string) (context.Context, error) {
		n, err := strconv.Atoi(count)
		if err != nil {
			return ctx, fmt.Errorf("parsing comment count %q: %w", count, err)
		}
		return ctx, thenIssueCommentCountMatches(world.FromContext(ctx), n, pattern)
	})
	sc.Step(stepLastIssueCommentMatchingContains, func(ctx context.Context, pattern, text string) (context.Context, error) {
		return ctx, thenLastIssueCommentMatchingContains(world.FromContext(ctx), pattern, text)
	})
	sc.Step(stepLastIssueCommentContains, func(ctx context.Context, text string) (context.Context, error) {
		return ctx, thenLastIssueCommentContains(world.FromContext(ctx), text)
	})
	sc.Step(stepLastIssueCommentContainingContains, func(ctx context.Context, marker, text string) (context.Context, error) {
		return ctx, thenLastIssueCommentContainingContains(world.FromContext(ctx), marker, text)
	})
	sc.Step(stepIssueCommentOtherThanLastContains, func(ctx context.Context, text string) (context.Context, error) {
		return ctx, thenIssueCommentOtherThanLastContains(world.FromContext(ctx), text)
	})
	sc.Step(stepTargetVisibleCommentCountContains, func(ctx context.Context, target, count, text string) (context.Context, error) {
		n, err := strconv.Atoi(count)
		if err != nil {
			return ctx, fmt.Errorf("parsing comment count %q: %w", count, err)
		}
		return ctx, thenTargetVisibleCommentCountContains(world.FromContext(ctx), target, n, text)
	})
	sc.Step(stepTargetEarlierCommentsMinimized, func(ctx context.Context, target, text string) (context.Context, error) {
		return ctx, thenTargetEarlierCommentsMinimized(world.FromContext(ctx), target, text)
	})
	sc.Step(stepTargetVisibleCommentCountMatches, func(ctx context.Context, target, count, pattern string) (context.Context, error) {
		n, err := strconv.Atoi(count)
		if err != nil {
			return ctx, fmt.Errorf("parsing comment count %q: %w", count, err)
		}
		return ctx, thenTargetVisibleCommentCountMatches(world.FromContext(ctx), target, n, pattern)
	})
	sc.Step(stepTargetEarlierCommentsMatchMinimized, func(ctx context.Context, target, pattern string) (context.Context, error) {
		return ctx, thenTargetEarlierCommentsMatchMinimized(world.FromContext(ctx), target, pattern)
	})
	sc.Step(`^the pull request body contains "([^"]+)"$`, func(ctx context.Context, text string) (context.Context, error) {
		return ctx, thenPullRequestBodyContains(world.FromContext(ctx), text)
	})
	sc.Step(`^an issue with label "([^"]+)" and title containing "([^"]+)" exists$`, func(ctx context.Context, label, title string) (context.Context, error) {
		return ctx, thenIssueWithLabelAndTitleExists(world.FromContext(ctx), label, title)
	})
}

// targetNumber returns the number of the scenario's issue or pull
// request, failing when the scenario has not created it.
func targetNumber(w *world.World, target string) (int, error) {
	switch target {
	case targetIssue:
		if w.IssueNumber == 0 {
			return 0, fmt.Errorf("no issue created")
		}
		return w.IssueNumber, nil
	case targetPullRequest:
		if w.PRNumber == 0 {
			return 0, fmt.Errorf("no pull request opened")
		}
		return w.PRNumber, nil
	default:
		return 0, fmt.Errorf("unknown forge item %q", target)
	}
}

// readTarget fetches the scenario's issue or pull request.
func readTarget(w *world.World, target string) (*forge.Issue, error) {
	number, err := targetNumber(w, target)
	if err != nil {
		return nil, err
	}
	var item *forge.Issue
	err = cleanupRetry(w.Logf, fmt.Sprintf("read %s #%d", target, number), func() error {
		var getErr error
		item, getErr = w.SCM.GetIssue(context.Background(), w.RepoOwner, w.RepoName, number)
		return getErr
	})
	if err != nil {
		return nil, fmt.Errorf("reading %s #%d: %w", target, number, err)
	}
	return item, nil
}

// listTargetComments lists the comments on the scenario's issue or pull
// request. It is the lookup shared by every comment assertion step.
func listTargetComments(w *world.World, target string) ([]forge.IssueComment, int, error) {
	number, err := targetNumber(w, target)
	if err != nil {
		return nil, 0, err
	}
	var comments []forge.IssueComment
	err = cleanupRetry(w.Logf, fmt.Sprintf("list comments on %s #%d", target, number), func() error {
		var listErr error
		comments, listErr = w.SCM.ListComments(context.Background(), w.RepoOwner, w.RepoName, number)
		return listErr
	})
	if err != nil {
		return nil, number, fmt.Errorf("listing comments on %s #%d: %w", target, number, err)
	}
	return comments, number, nil
}

// thenTargetLabel asserts that the scenario's issue or pull request has
// (want) or does not have (!want) the label. It is the label lookup
// shared by every label assertion step.
func thenTargetLabel(w *world.World, target, label string, want bool) error {
	item, err := readTarget(w, target)
	if err != nil {
		return err
	}
	has := slices.Contains(item.Labels, label)
	if want && !has {
		return fmt.Errorf("%s #%d labels %v do not include %q", target, item.Number, item.Labels, label)
	}
	if !want && has {
		return fmt.Errorf("%s #%d labels %v include %q", target, item.Number, item.Labels, label)
	}
	return nil
}

// During the writer rollout either spelling can request work. Check both
// against one snapshot so a double write cannot pass as a single handoff.
func thenIssueHasExactlyOneLabel(w *world.World, first, second string) error {
	issue, err := readTarget(w, targetIssue)
	if err != nil {
		return err
	}
	if slices.Contains(issue.Labels, first) == slices.Contains(issue.Labels, second) {
		return fmt.Errorf("issue #%d labels %v: want exactly one of %q or %q", issue.Number, issue.Labels, first, second)
	}
	return nil
}

// thenIssueClosedAs asserts that the scenario's issue is closed with
// the given state reason. Only GitHub reports a state reason.
func thenIssueClosedAs(w *world.World, reason string) error {
	issue, err := readTarget(w, targetIssue)
	if err != nil {
		return err
	}
	if issue.State != "closed" {
		return fmt.Errorf("issue #%d is %q, want closed as %q", issue.Number, issue.State, reason)
	}
	if issue.StateReason != reason {
		return fmt.Errorf("issue #%d closed as %q, want %q", issue.Number, issue.StateReason, reason)
	}
	return nil
}

// thenPullRequestClosed asserts that the scenario's pull request is
// closed (merged or not).
func thenPullRequestClosed(w *world.World) error {
	pr, err := readTarget(w, targetPullRequest)
	if err != nil {
		return err
	}
	if pr.State != "closed" {
		return fmt.Errorf("pull request #%d is %q, want closed", pr.Number, pr.State)
	}
	return nil
}

// thenTargetCommentContains asserts that some comment on the scenario's
// issue or pull request contains text, such as a sticky comment marker.
func thenTargetCommentContains(w *world.World, target, text string) error {
	comments, number, err := listTargetComments(w, target)
	if err != nil {
		return err
	}
	for _, c := range comments {
		if strings.Contains(c.Body, text) {
			return nil
		}
	}
	return fmt.Errorf("no comment on %s #%d contains %q (%d comments checked)", target, number, text, len(comments))
}

// thenNoTargetCommentContains asserts that no comment on the scenario's
// issue or pull request contains text — the inverse of
// thenTargetCommentContains, pinning an absence (no folded "Previous run"
// sections beside the appended result).
func thenNoTargetCommentContains(w *world.World, target, text string) error {
	comments, number, err := listTargetComments(w, target)
	if err != nil {
		return err
	}
	for _, c := range comments {
		if strings.Contains(c.Body, text) {
			return fmt.Errorf("a comment on %s #%d contains %q:\n%s", target, number, text, c.Body)
		}
	}
	return nil
}

// thenIssueCommentCountContains asserts that exactly count comments on
// the scenario's issue contain text. Sticky comments were removed
// (#9334): a re-run must append its result as a new comment, so the
// number of comments carrying the agent's marker is what separates
// append-on-every-run from a regression to edit-in-place, which keeps
// the count at one.
func thenIssueCommentCountContains(w *world.World, count int, text string) error {
	return thenIssueCommentCount(w, count, containsMatcher(text))
}

// thenIssueCommentCountMatches asserts that exactly count comments on
// the scenario's issue match the anchored pattern, so a step can pin a
// marker family exactly — "<!-- fullsend:triage-agent(:[a-zA-Z0-9_-]+)? -->"
// accepts the plain and run-scoped forms and refuses a stem-extending
// marker — the same anchoring the visible-comment and minimized
// variants apply (#9335).
func thenIssueCommentCountMatches(w *world.World, count int, pattern string) error {
	m, err := patternMatcher(pattern)
	if err != nil {
		return err
	}
	return thenIssueCommentCount(w, count, m)
}

func thenIssueCommentCount(w *world.World, count int, m commentMatcher) error {
	comments, number, err := listTargetComments(w, targetIssue)
	if err != nil {
		return err
	}
	matched := 0
	for _, c := range comments {
		if m.match(c) {
			matched++
		}
	}
	if matched != count {
		return fmt.Errorf("issue #%d has %d comments %s, want %d (%d comments checked)", number, matched, m.criterion, count, len(comments))
	}
	return nil
}

// thenLastIssueCommentContains asserts that the last comment on the
// scenario's issue contains text: the newest result sits at the end of
// the thread, where readers look for new activity.
func thenLastIssueCommentContains(w *world.World, text string) error {
	comments, number, err := listTargetComments(w, targetIssue)
	if err != nil {
		return err
	}
	if len(comments) == 0 {
		return fmt.Errorf("issue #%d has no comments", number)
	}
	last := comments[len(comments)-1]
	if !strings.Contains(last.Body, text) {
		return fmt.Errorf("the last comment on issue #%d does not contain %q:\n%s", number, text, last.Body)
	}
	return nil
}

// thenLastIssueCommentContainingContains asserts that the last comment
// on the scenario's issue carrying marker (an agent's result marker)
// also contains text: the newest of an agent's results is the one
// readers look for, whatever other comments — a status completion, a
// command — were posted behind it. Unlike thenLastIssueCommentContains
// it does not depend on which comment the run left last of any kind.
func thenLastIssueCommentContainingContains(w *world.World, marker, text string) error {
	comments, number, err := listTargetComments(w, targetIssue)
	if err != nil {
		return err
	}
	last := -1
	for i, c := range comments {
		if strings.Contains(c.Body, marker) {
			last = i
		}
	}
	if last < 0 {
		return fmt.Errorf("no comment on issue #%d contains %q (%d comments checked)", number, marker, len(comments))
	}
	if !strings.Contains(comments[last].Body, text) {
		return fmt.Errorf("the last comment on issue #%d containing %q does not contain %q:\n%s", number, marker, text, comments[last].Body)
	}
	return nil
}

// thenLastIssueCommentMatchingContains is the anchored-pattern form of
// thenLastIssueCommentContainingContains: the last comment on the
// scenario's issue matching the anchored marker family also contains
// text, so a stem-extending marker can never satisfy the step
// (#9335), the same anchoring the visible-comment and minimized
// variants apply.
func thenLastIssueCommentMatchingContains(w *world.World, pattern, text string) error {
	m, err := patternMatcher(pattern)
	if err != nil {
		return err
	}
	comments, number, err := listTargetComments(w, targetIssue)
	if err != nil {
		return err
	}
	last := -1
	for i, c := range comments {
		if m.match(c) {
			last = i
		}
	}
	if last < 0 {
		return fmt.Errorf("no comment on issue #%d %s (%d comments checked)", number, m.criterion, len(comments))
	}
	if !strings.Contains(comments[last].Body, text) {
		return fmt.Errorf("the last comment on issue #%d %s does not contain %q:\n%s", number, m.criterion, text, comments[last].Body)
	}
	return nil
}

// thenIssueCommentOtherThanLastContains asserts that a comment before
// the last on the scenario's issue contains text: an earlier result
// stays where it was posted instead of being folded into the newest
// comment.
func thenIssueCommentOtherThanLastContains(w *world.World, text string) error {
	comments, number, err := listTargetComments(w, targetIssue)
	if err != nil {
		return err
	}
	if len(comments) < 2 {
		return fmt.Errorf("issue #%d has %d comments, need at least 2", number, len(comments))
	}
	for _, c := range comments[:len(comments)-1] {
		if strings.Contains(c.Body, text) {
			return nil
		}
	}
	return fmt.Errorf("no comment before the last on issue #%d contains %q (%d comments checked)", number, text, len(comments)-1)
}

// commentMatcher decides whether a comment satisfies a step's criterion
// and names that criterion the way the step's error messages quote it:
// "containing \"…\"" for the literal steps, "matching \"…\"" for the
// anchored pattern steps.
type commentMatcher struct {
	match     func(forge.IssueComment) bool
	criterion string
}

// containsMatcher matches comment bodies containing text, the loose
// containment the literal steps assert with.
func containsMatcher(text string) commentMatcher {
	return commentMatcher{
		match:     func(c forge.IssueComment) bool { return strings.Contains(c.Body, text) },
		criterion: fmt.Sprintf("containing %q", text),
	}
}

// patternMatcher matches comment bodies against a compiled regular
// expression, so a step can anchor to a marker family exactly —
// "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->" accepts the plain
// and run-scoped forms and refuses a stem-extending marker — the same
// anchoring the unit layers pin (#9335).
func patternMatcher(pattern string) (commentMatcher, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return commentMatcher{}, fmt.Errorf("parsing comment match pattern %q: %w", pattern, err)
	}
	return commentMatcher{
		match:     func(c forge.IssueComment) bool { return re.MatchString(c.Body) },
		criterion: fmt.Sprintf("matching %q", pattern),
	}, nil
}

// matchingCommentsMinimized lists the comments on the scenario's issue or
// pull request that satisfy m, oldest first, with whether each one is
// minimized. It needs an SCM driver that implements
// scm.CommentMinimizedReader.
func matchingCommentsMinimized(w *world.World, target string, m commentMatcher) ([]forge.IssueComment, []bool, int, error) {
	reader, ok := w.SCM.(scm.CommentMinimizedReader)
	if !ok {
		return nil, nil, 0, fmt.Errorf("the SCM driver cannot read whether a comment is minimized")
	}
	comments, number, err := listTargetComments(w, target)
	if err != nil {
		return nil, nil, number, err
	}
	var states map[string]bool
	err = cleanupRetry(w.Logf, fmt.Sprintf("read minimized comment states on %s #%d", target, number), func() error {
		var readErr error
		states, readErr = reader.ListCommentMinimizedStates(context.Background(), w.RepoOwner, w.RepoName, number)
		return readErr
	})
	if err != nil {
		return nil, nil, number, fmt.Errorf("reading minimized comment states on %s #%d: %w", target, number, err)
	}
	var matched []forge.IssueComment
	var minimized []bool
	for _, c := range comments {
		if !m.match(c) {
			continue
		}
		folded, ok := states[c.NodeID]
		if !ok {
			return nil, nil, number, fmt.Errorf("no minimized state read for comment %d (node %q) on %s #%d", c.ID, c.NodeID, target, number)
		}
		matched = append(matched, c)
		minimized = append(minimized, folded)
	}
	return matched, minimized, number, nil
}

// thenTargetVisibleCommentCountContains asserts that exactly count
// comments on the scenario's issue or pull request contain text and are
// not minimized. A re-run folds the earlier results it supersedes
// (#9957), so one result per marker stays expanded however many runs
// appended a comment.
func thenTargetVisibleCommentCountContains(w *world.World, target string, count int, text string) error {
	return thenTargetVisibleCommentCount(w, target, count, containsMatcher(text))
}

// thenTargetVisibleCommentCountMatches asserts that exactly count
// comments on the scenario's issue or pull request match the anchored
// pattern and are not minimized.
func thenTargetVisibleCommentCountMatches(w *world.World, target string, count int, pattern string) error {
	m, err := patternMatcher(pattern)
	if err != nil {
		return err
	}
	return thenTargetVisibleCommentCount(w, target, count, m)
}

func thenTargetVisibleCommentCount(w *world.World, target string, count int, m commentMatcher) error {
	matched, minimized, number, err := matchingCommentsMinimized(w, target, m)
	if err != nil {
		return err
	}
	visible := 0
	for _, folded := range minimized {
		if !folded {
			visible++
		}
	}
	if visible != count {
		return fmt.Errorf("%s #%d has %d visible comments %s, want %d (%d matching comments checked)", target, number, visible, m.criterion, count, len(matched))
	}
	return nil
}

// thenTargetEarlierCommentsMinimized asserts that the scenario's issue or
// pull request has at least two comments containing text, that every one
// of them but the newest is minimized, and that the newest is not: the
// earlier results show as outdated and the current one stays readable.
func thenTargetEarlierCommentsMinimized(w *world.World, target, text string) error {
	return thenTargetEarlierComments(w, target, containsMatcher(text))
}

// thenTargetEarlierCommentsMatchMinimized asserts the same fold shape
// over the comments matching the anchored pattern.
func thenTargetEarlierCommentsMatchMinimized(w *world.World, target, pattern string) error {
	m, err := patternMatcher(pattern)
	if err != nil {
		return err
	}
	return thenTargetEarlierComments(w, target, m)
}

func thenTargetEarlierComments(w *world.World, target string, m commentMatcher) error {
	matched, minimized, number, err := matchingCommentsMinimized(w, target, m)
	if err != nil {
		return err
	}
	if len(matched) < 2 {
		return fmt.Errorf("%s #%d has %d comments %s, need at least 2", target, number, len(matched), m.criterion)
	}
	last := len(matched) - 1
	for i := range last {
		if !minimized[i] {
			return fmt.Errorf("comment %d on %s #%d %s is not minimized:\n%s", matched[i].ID, target, number, m.criterion, matched[i].Body)
		}
	}
	if minimized[last] {
		return fmt.Errorf("the newest comment on %s #%d %s is minimized:\n%s", target, number, m.criterion, matched[last].Body)
	}
	return nil
}

// thenPullRequestBodyContains asserts that the scenario's pull request
// body contains text. The <issue> placeholder expands to the scenario's
// issue number, so "Closes #<issue>" checks the closing reference.
func thenPullRequestBodyContains(w *world.World, text string) error {
	text, err := expandIssuePlaceholder(w, text)
	if err != nil {
		return err
	}
	pr, err := readTarget(w, targetPullRequest)
	if err != nil {
		return err
	}
	if !strings.Contains(pr.Body, text) {
		return fmt.Errorf("pull request #%d body does not contain %q:\n%s", pr.Number, text, pr.Body)
	}
	return nil
}

// thenIssueWithLabelAndTitleExists asserts that an open issue other than
// the scenario's own carries the label and has a title containing title,
// such as an issue an agent's post-script filed. The <issue> placeholder
// expands, so a title naming the scenario's issue cannot match a leftover
// from an earlier run. The matched issue is closed at cleanup.
func thenIssueWithLabelAndTitleExists(w *world.World, label, title string) error {
	if err := ensureScenarioRepo(w); err != nil {
		return err
	}
	title, err := expandIssuePlaceholder(w, title)
	if err != nil {
		return err
	}
	var issues []forge.Issue
	err = cleanupRetry(w.Logf, fmt.Sprintf("list open issues labeled %q", label), func() error {
		var listErr error
		issues, listErr = w.SCM.ListOpenIssues(context.Background(), w.RepoOwner, w.RepoName, label)
		return listErr
	})
	if err != nil {
		return fmt.Errorf("listing open issues labeled %q: %w", label, err)
	}
	var titles []string
	for _, issue := range issues {
		if issue.Number == w.IssueNumber {
			continue
		}
		if strings.Contains(issue.Title, title) {
			w.CreatedIssueNumbers = append(w.CreatedIssueNumbers, issue.Number)
			return nil
		}
		titles = append(titles, fmt.Sprintf("#%d %q", issue.Number, issue.Title))
	}
	if len(titles) == 0 {
		titles = []string{"none"}
	}
	return fmt.Errorf("no open issue labeled %q has a title containing %q (labeled: %s)", label, title, strings.Join(titles, ", "))
}
