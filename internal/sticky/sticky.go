package sticky

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/statuscomment"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// DefaultMaxSize is the default maximum comment body size in bytes.
const DefaultMaxSize = 65000

// Config controls how an agent result comment is marked and posted.
type Config struct {
	Marker  string // hidden HTML comment, e.g. "<!-- fullsend:review-agent -->"
	MaxSize int    // max comment body size (default 65000)
	DryRun  bool

	// TrustedLeadingLine, when set, matches a marker line that the trusted
	// caller places at the start of the body. Matching leading lines are
	// posted as-is and the rest of the body has its marker syntax escaped.
	// MaxTrustedLeadingLines limits how many consecutive leading lines may be
	// preserved; it defaults to one. A match anywhere else is escaped like
	// any other marker. The pattern must be anchored with ^ and $.
	TrustedLeadingLine     *regexp.Regexp
	MaxTrustedLeadingLines int

	// MinimizeSuperseded, when set, folds the earlier comments this result
	// supersedes once the new comment is created: see MinimizeSuperseded.
	// Callers set it for result markers whose newest comment replaces the
	// earlier ones, not for notices that sit beside a result.
	MinimizeSuperseded bool
}

// EffectiveMaxSize returns the size limit a comment body is capped at:
// cfg.MaxSize when set, DefaultMaxSize otherwise. It is the one place the
// fallback lives, so every door that caps a body — sticky's own create and
// update paths and the CLI's posting doors — agrees by construction.
func (c Config) EffectiveMaxSize() int {
	if c.MaxSize > 0 {
		return c.MaxSize
	}
	return DefaultMaxSize
}

// Post publishes an agent result as a new comment at the end of the
// thread and returns the HTML URL of the created comment (empty on dry
// run). It never edits an existing comment: sticky comments were removed
// (#9334), so every run appends its own comment and the thread itself is
// the history. The marker is still prepended so other steps can find this
// agent's comments; readers looking for the newest result find it at the
// bottom, where new activity is expected.
//
// Callers that need to edit the comment they just created — the review
// door adding its diff hash once the formal approval succeeds — call
// PostComment for the created comment's ID and pass it to UpdateComment.
func Post(ctx context.Context, client forge.Client, owner, repo string, number int, body string, cfg Config, printer *ui.Printer) (string, error) {
	url, _, err := PostComment(ctx, client, owner, repo, number, body, cfg, printer)
	return url, err
}

// PostComment publishes an agent result as a new comment at the end of
// the thread and returns the HTML URL and the ID of the created comment
// (empty and zero on dry run). It never edits an existing comment: sticky
// comments were removed (#9334), so every run appends its own comment and
// the thread itself is the history. The marker is still prepended so
// other steps can find this agent's comments; readers looking for the
// newest result find it at the bottom, where new activity is expected.
func PostComment(ctx context.Context, client forge.Client, owner, repo string, number int, body string, cfg Config, printer *ui.Printer) (string, int, error) {
	markedBody, err := prepareBody(body, cfg)
	if err != nil {
		return "", 0, err
	}

	printer.StepStart("Posting comment")

	if cfg.DryRun {
		printer.StepInfo("Dry run — would create new comment")
		printer.StepInfo("Body length: " + strconv.Itoa(len(markedBody)))
		return "", 0, nil
	}

	created, err := client.CreateIssueComment(ctx, owner, repo, number, markedBody)
	if err != nil {
		return "", 0, fmt.Errorf("creating comment: %w", err)
	}
	printer.StepDone("Comment created")
	if cfg.MinimizeSuperseded {
		MinimizeSuperseded(ctx, client, owner, repo, number, cfg.Marker, created, printer)
	}
	return created.HTMLURL, created.ID, nil
}

// MinimizeSuperseded folds, as OUTDATED, the comments on the thread that
// the newly created comment newest supersedes: comments posted before it
// whose body starts with marker and whose author is exactly newest's
// author — the identity that just posted. newest itself stays visible, and
// so does any comment from another author or one posted after newest.
// When newest's author is unknown nothing is minimized: matching on the
// marker alone would fold a comment anyone could write. Nothing is
// minimized either when newest's ID is unknown (0).
//
// It is best effort and returns nothing: the new comment is already
// posted, so a listing or minimize failure is logged and the earlier
// comments stay visible. Forges that cannot minimize (GitLab, Forgejo)
// leave every earlier comment as it is.
func MinimizeSuperseded(ctx context.Context, client forge.Client, owner, repo string, number int, marker string, newest *forge.IssueComment, printer *ui.Printer) {
	if newest == nil || newest.Author == "" || strings.TrimSpace(marker) == "" {
		printer.StepInfo("Posting identity unknown; earlier comments left visible")
		return
	}
	// Without newest's ID there is no way to tell older comments from newer.
	if newest.ID == 0 {
		printer.StepInfo("New comment ID unknown; earlier comments left visible")
		return
	}
	comments, err := client.ListIssueComments(ctx, owner, repo, number)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Could not list comments to fold superseded results: %v", err))
		return
	}
	var stale []forge.IssueComment
	for _, c := range comments {
		// Comment IDs increase, so a higher ID was posted later (by a
		// concurrent run) and is not superseded. Comparing IDs holds even
		// when a lagging listing lacks newest.
		if c.ID >= newest.ID {
			continue
		}
		if c.Author == newest.Author && c.NodeID != "" && strings.HasPrefix(c.Body, marker) {
			stale = append(stale, c)
		}
	}
	if len(stale) == 0 {
		return
	}

	printer.StepStart(fmt.Sprintf("Minimizing %d superseded comment(s)", len(stale)))
	for _, c := range stale {
		if err := client.MinimizeComment(ctx, c.NodeID, "OUTDATED"); err != nil {
			if forge.IsNotSupported(err) {
				printer.StepInfo("Minimize not supported on this forge; earlier comments left visible")
				return
			}
			printer.StepWarn(fmt.Sprintf("Could not minimize comment %d: %v", c.ID, err))
		}
	}
	printer.StepDone("Superseded comments minimized")
}

// UpdateComment replaces the body of a comment created in this same run
// (commentID from PostComment), never an earlier run's comment — that
// find-and-edit is the stickiness #9334 removed. The body is assembled
// exactly as on create: the runner's marker stays on the first line,
// marker syntax in the rest is escaped (trusted leading lines
// excepted), the size cap applies, and trusted leading lines the cap
// would cut refuse the update instead of posting it partial.
func UpdateComment(ctx context.Context, client forge.Client, owner, repo string, commentID int, body string, cfg Config, printer *ui.Printer) error {
	if commentID == 0 {
		return fmt.Errorf("comment ID is required")
	}
	markedBody, err := prepareBody(body, cfg)
	if err != nil {
		return err
	}

	if cfg.DryRun {
		printer.StepInfo("Dry run — would update comment " + strconv.Itoa(commentID))
		return nil
	}

	if err := client.UpdateIssueComment(ctx, owner, repo, commentID, markedBody); err != nil {
		return fmt.Errorf("updating comment: %w", err)
	}
	printer.StepDone("Comment updated")
	return nil
}

// prepareBody assembles the comment body the same way for create and
// update: the runner's marker on the first line, the agent body with its
// marker syntax escaped (a trusted leading line excepted), the whole
// capped at the size limit.
func prepareBody(body string, cfg Config) (string, error) {
	if strings.TrimSpace(body) == "" {
		return "", fmt.Errorf("comment body is empty")
	}
	if strings.TrimSpace(cfg.Marker) == "" {
		return "", fmt.Errorf("marker is empty")
	}

	// Escape marker syntax in the agent-written body before the runner's
	// own marker is prepended, so the runner's marker is the only live one
	// (apart from a validated trusted leading line, see neutralizeBody).
	markedBody := cfg.Marker + "\n" + neutralizeBody(body, cfg)
	// The create path has no history trimming (the update path that used
	// to cap the assembled body is gone), so cap the body before
	// creating: an oversized single result would otherwise fail the post.
	markedBody = TruncateBody(markedBody, cfg.EffectiveMaxSize())

	// Trusted leading lines carry the projection payload the next run's
	// prior-review fetch reads back, so the size cap must never cut any
	// of them (nor the runner marker before them): TruncateBody cuts at
	// a byte offset with no line awareness, and a projection line posted
	// partial would break that fetch. The guard covers every trusted
	// line the caller's limit keeps — not only the first; the review
	// door keeps three (diff hash, head, then the findings projection) —
	// reading the same split neutralizeBody kept, so what is kept
	// unescaped is exactly what is refused cut. Refuse to post instead.
	if prefix, _, trusted := splitTrusted(body, cfg); trusted > 0 &&
		!strings.HasPrefix(markedBody, cfg.Marker+"\n"+prefix) {
		return "", fmt.Errorf("comment body exceeds the %d-byte size cap without room for the trusted leading line(s) intact; refusing to post a partial marker line", cfg.EffectiveMaxSize())
	}
	return markedBody, nil
}

// neutralizeBody escapes fullsend marker syntax in body. The trusted
// leading lines splitTrusted keeps (see TrustedLeadingLine) are posted
// as-is and only the text after them is escaped. Escaping starts after
// the last trusted line, so it cannot join with it.
func neutralizeBody(body string, cfg Config) string {
	prefix, rest, trusted := splitTrusted(body, cfg)
	switch {
	case trusted == 0:
		return statuscomment.NeutralizeMarkers(body)
	case rest == "":
		return prefix
	default:
		return prefix + "\n" + statuscomment.NeutralizeMarkers(rest)
	}
}

// splitTrusted splits body into its trusted leading lines and the rest,
// with one set of rules for every reader: consecutive leading lines that
// whole-line match cfg.TrustedLeadingLine, at most
// cfg.MaxTrustedLeadingLines of them (default one). neutralizeBody keeps
// the prefix unescaped and the size-cap guard in prepareBody refuses any
// truncation that would cut it, so the two can never disagree about what
// is trusted.
func splitTrusted(body string, cfg Config) (prefix, rest string, trusted int) {
	if cfg.TrustedLeadingLine == nil {
		return "", body, 0
	}
	limit := cfg.MaxTrustedLeadingLines
	if limit <= 0 {
		limit = 1
	}
	lines := strings.Split(body, "\n")
	for trusted < len(lines) && trusted < limit && cfg.TrustedLeadingLine.MatchString(lines[trusted]) {
		trusted++
	}
	if trusted == 0 {
		return "", body, 0
	}
	prefix = strings.Join(lines[:trusted], "\n")
	if trusted == len(lines) {
		return prefix, "", trusted
	}
	return prefix, strings.Join(lines[trusted:], "\n"), trusted
}

// FindMarkedComment returns the first comment whose body contains the given
// marker string and whose author is exactly botUser, or nil if none is
// found. An empty botUser matches nothing: matching on the marker alone
// would let anyone's comment be treated as the bot's own.
func FindMarkedComment(comments []forge.IssueComment, marker, botUser string) *forge.IssueComment {
	if botUser == "" {
		return nil
	}
	for i := range comments {
		if comments[i].Author != botUser {
			continue
		}
		if strings.Contains(comments[i].Body, marker) {
			return &comments[i]
		}
	}
	return nil
}

// TruncateBody trims body to fit within maxSize, keeping the content at
// the top and cutting the end. The truncation point is aligned to a valid
// UTF-8 boundary.
func TruncateBody(body string, maxSize int) string {
	if len(body) <= maxSize {
		return body
	}

	// No thematic break ("---") before the note: the Jira door round-trips
	// the body through MarkdownToADF/ADFToMarkdown, and that renders a
	// thematic break with a following blank line — one byte longer than
	// the markdown that was posted. Without the break the round trip is
	// byte-stable, so a body truncated to the size cap stays within it
	// as the stored comment's markdown rendering too.
	truncationMsg := "\n\n*Comment truncated due to comment size limits.*"
	budget := maxSize - len(truncationMsg)
	if budget < 0 {
		budget = 0
	}

	// Walk backward to a valid UTF-8 boundary.
	for budget > 0 && !utf8.RuneStart(body[budget]) {
		budget--
	}

	return body[:budget] + truncationMsg
}
