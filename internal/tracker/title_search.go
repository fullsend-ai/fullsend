package tracker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxTitleSearchTerms is the most title words FindIssuesByTitle sends to a
// tracker's search. Fewer words widen the candidate set; every word must
// still appear in a matching title, so none can exclude an exact match.
const maxTitleSearchTerms = 3

// minTitleSearchTermRunes is the shortest word FindIssuesByTitle sends.
// Shorter words are dropped because GitLab ignores search words under
// three characters and they barely narrow any search.
const minTitleSearchTermRunes = 3

// titleSearchStopWords are dropped from search terms. They are the stop
// words of Jira's default English text analyzer: Jira does not index them,
// so requiring one could exclude an exact title.
var titleSearchStopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "but": true, "by": true, "for": true, "if": true, "in": true,
	"into": true, "is": true, "it": true, "no": true, "not": true, "of": true,
	"on": true, "or": true, "such": true, "that": true, "the": true,
	"their": true, "then": true, "there": true, "these": true, "they": true,
	"this": true, "to": true, "was": true, "will": true, "with": true,
}

// NormalizeTitle is the form in which FindIssuesByTitle compares titles:
// every run of Unicode white space becomes one space, and leading and
// trailing white space is removed. Case is preserved.
func NormalizeTitle(title string) string {
	return strings.Join(strings.Fields(title), " ")
}

// TitleSearchTerms chooses the words FindIssuesByTitle sends to a
// tracker's search: whole white-space-separated words made only of
// letters and digits, lowercased, at least minTitleSearchTermRunes long,
// not a stop word, de-duplicated, longest first (ties in lexical order),
// at most maxTitleSearchTerms of them. A word joined to punctuation (e.g.
// "post-retro.sh" or "fix:") is skipped rather than split, because
// trackers tokenize punctuation differently and a fragment could miss the
// exact title. It returns an empty slice when no word qualifies.
func TitleSearchTerms(title string) []string {
	terms := []string{}
	for _, word := range strings.Fields(title) {
		word = strings.ToLower(word)
		if utf8.RuneCountInString(word) < minTitleSearchTermRunes || titleSearchStopWords[word] || slices.Contains(terms, word) {
			continue
		}
		if strings.ContainsFunc(word, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			continue
		}
		terms = append(terms, word)
	}
	slices.SortStableFunc(terms, func(a, b string) int {
		if la, lb := utf8.RuneCountInString(a), utf8.RuneCountInString(b); la != lb {
			return lb - la
		}
		return strings.Compare(a, b)
	})
	if len(terms) > maxTitleSearchTerms {
		terms = terms[:maxTitleSearchTerms]
	}
	return terms
}

// TitleMatchOptions bounds FindIssuesByTitle.
type TitleMatchOptions struct {
	// State is IssueStateOpen, IssueStateClosed, or IssueStateAll.
	State string
	// MaxResults bounds the candidates read. It must be positive.
	MaxResults int
}

// TitleMatches is the outcome of FindIssuesByTitle.
type TitleMatches struct {
	// Title is the normalized title that was compared (NormalizeTitle).
	Title string
	// Terms are the words sent to the tracker's search (TitleSearchTerms).
	Terms []string
	// Matches are the candidates whose normalized title equals Title, in
	// ascending issue number order. Never nil.
	Matches []Issue
	// Examined is the number of candidates the tracker returned.
	Examined int
	// Complete reports whether the tracker read every candidate. When it
	// is false, an empty Matches does not show that no such issue exists.
	Complete bool
}

// FindIssuesByTitle looks for issues in project whose title is exactly
// title, compared after NormalizeTitle on both sides and case-sensitively.
// It searches s with TitleSearchTerms(title), so provider query syntax,
// escaping, and pagination stay inside s, then compares each candidate's
// title itself. A failed search returns an error, never an empty result.
//
// Search indexes lag writes, so an issue created moments ago can be
// missing even from a complete result. Callers that create issues must
// still remember the titles they created in the same run.
func FindIssuesByTitle(ctx context.Context, s TitleSearcher, project, title string, opts TitleMatchOptions) (*TitleMatches, error) {
	normalized := NormalizeTitle(title)
	if normalized == "" {
		return nil, fmt.Errorf("title must not be empty")
	}
	switch opts.State {
	case IssueStateOpen, IssueStateClosed, IssueStateAll:
	default:
		return nil, fmt.Errorf("unsupported issue state %q: must be %s, %s, or %s", opts.State, IssueStateOpen, IssueStateClosed, IssueStateAll)
	}
	if opts.MaxResults <= 0 {
		return nil, fmt.Errorf("the candidate limit must be positive, got %d", opts.MaxResults)
	}
	terms := TitleSearchTerms(normalized)
	res, err := s.SearchIssuesByTitle(ctx, project, TitleQuery{
		Terms:      slices.Clone(terms),
		State:      opts.State,
		MaxResults: opts.MaxResults,
	})
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("the tracker returned no search result")
	}
	out := &TitleMatches{
		Title:    normalized,
		Terms:    terms,
		Matches:  []Issue{},
		Examined: len(res.Issues),
		Complete: res.Complete,
	}
	for _, issue := range res.Issues {
		if NormalizeTitle(issue.Title) != normalized {
			continue
		}
		// A tracker that reports a state outside the requested one is
		// not trusted to have filtered it.
		if opts.State != IssueStateAll && issue.State != "" && issue.State != opts.State {
			continue
		}
		// Search pagination can repeat a candidate across pages.
		if slices.ContainsFunc(out.Matches, func(m Issue) bool { return m.Number == issue.Number }) {
			continue
		}
		out.Matches = append(out.Matches, issue)
	}
	slices.SortStableFunc(out.Matches, func(a, b Issue) int { return a.Number - b.Number })
	return out, nil
}
