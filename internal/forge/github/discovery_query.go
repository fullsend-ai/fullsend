package github

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/entitydiscovery"
)

// This file parses the entity-source GitHub query subset
// (docs/normative/entity-source-configuration/v1, GitHub query subset) into
// an expression tree, serializes combined expressions with explicit
// grouping, and checks membership of a pull request locally where the
// provider's native semantics can be reproduced exactly. Acceptance is
// decided by config.ValidateGitHubQuery so validation and planning never
// disagree.

// ghExpr is a parsed GitHub query expression: a ghTerm, ghAnd, or ghOr.
type ghExpr interface{ isGHExpr() }

// ghTerm is one qualifier term. raw is the validated token as written (its
// quoted value included), which is what serialization emits.
type ghTerm struct {
	neg   bool
	qual  string // lowercased qualifier
	value string // value as written, quotes included
	raw   string
}

type (
	ghAnd []ghExpr
	ghOr  []ghExpr
)

func (ghTerm) isGHExpr() {}
func (ghAnd) isGHExpr()  {}
func (ghOr) isGHExpr()   {}

// parseGitHubQuery validates query for kind and parses it. An empty query
// returns nil: no restriction beyond the scope and kind guards.
func parseGitHubQuery(query, kind string) (ghExpr, error) {
	if err := config.ValidateGitHubQuery(query, kind); err != nil {
		return nil, err
	}
	tokens := tokenizeGHQuery(query)
	if len(tokens) == 0 {
		return nil, nil
	}
	p := &ghParser{tokens: tokens}
	e, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.tokens) {
		return nil, fmt.Errorf("GitHub query: unexpected %q", p.tokens[p.pos])
	}
	return e, nil
}

// tokenizeGHQuery splits an already validated query into terms,
// parentheses and operators, keeping quoted values inside their term.
func tokenizeGHQuery(query string) []string {
	var tokens []string
	var cur strings.Builder
	inQuote := false
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range query {
		switch {
		case inQuote:
			cur.WriteRune(r)
			if r == '"' {
				inQuote = false
			}
		case r == '"':
			inQuote = true
			cur.WriteRune(r)
		case r == '(' || r == ')':
			flush()
			tokens = append(tokens, string(r))
		case r == ' ' || r == '\t' || r == '\n':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return tokens
}

// ghParser parses GitHub's precedence: AND (explicit or whitespace) binds
// tighter than OR; parentheses group.
type ghParser struct {
	tokens []string
	pos    int
}

func (p *ghParser) peek() string {
	if p.pos < len(p.tokens) {
		return p.tokens[p.pos]
	}
	return ""
}

func (p *ghParser) or() (ghExpr, error) {
	first, err := p.and()
	if err != nil {
		return nil, err
	}
	alts := ghOr{first}
	for p.peek() == "OR" {
		p.pos++
		next, err := p.and()
		if err != nil {
			return nil, err
		}
		alts = append(alts, next)
	}
	if len(alts) == 1 {
		return first, nil
	}
	return alts, nil
}

func (p *ghParser) and() (ghExpr, error) {
	var parts ghAnd
	for {
		tok := p.peek()
		if tok == "" || tok == ")" || tok == "OR" {
			break
		}
		if tok == "AND" {
			p.pos++
			continue
		}
		u, err := p.unary()
		if err != nil {
			return nil, err
		}
		parts = append(parts, u)
	}
	switch len(parts) {
	case 0:
		return nil, fmt.Errorf("GitHub query: incomplete expression")
	case 1:
		return parts[0], nil
	}
	return parts, nil
}

func (p *ghParser) unary() (ghExpr, error) {
	tok := p.peek()
	p.pos++
	if tok == "(" {
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.peek() != ")" {
			return nil, fmt.Errorf("GitHub query: unbalanced parentheses")
		}
		p.pos++
		return e, nil
	}
	neg := strings.HasPrefix(tok, "-")
	q, v, _ := strings.Cut(strings.TrimPrefix(tok, "-"), ":")
	return ghTerm{neg: neg, qual: strings.ToLower(q), value: v, raw: tok}, nil
}

// serializeGH renders e with explicit grouping: every OR inside an AND and
// every multi-term AND inside an OR is parenthesized.
func serializeGH(e ghExpr) string {
	switch x := e.(type) {
	case ghTerm:
		return x.raw
	case ghAnd:
		parts := make([]string, len(x))
		for i, c := range x {
			if _, isOr := c.(ghOr); isOr {
				parts[i] = "(" + serializeGH(c) + ")"
			} else {
				parts[i] = serializeGH(c)
			}
		}
		return strings.Join(parts, " ")
	case ghOr:
		parts := make([]string, len(x))
		for i, c := range x {
			if a, isAnd := c.(ghAnd); isAnd && len(a) > 1 {
				parts[i] = "(" + serializeGH(c) + ")"
			} else {
				parts[i] = serializeGH(c)
			}
		}
		return strings.Join(parts, " OR ")
	}
	return ""
}

// ghHasOr reports whether e contains a disjunction, which legacy search
// cannot interpret.
func ghHasOr(e ghExpr) bool {
	switch x := e.(type) {
	case ghAnd:
		for _, c := range x {
			if ghHasOr(c) {
				return true
			}
		}
	case ghOr:
		return true
	}
	return false
}

// ghLegacyRepeatedUser reports whether e repeats a positive user qualifier
// (author or assignee) within one conjunction. Legacy search treats such
// repeats as alternatives, while evalGH evaluates them conjunctively, so
// the native result is not reproduced locally. Nested conjunctions are
// flattened because they serialize into the same native conjunction;
// disjunction branches are counted separately.
func ghLegacyRepeatedUser(e ghExpr) bool {
	return ghLegacyRepeatedUserIn(e, map[string]bool{})
}

func ghLegacyRepeatedUserIn(e ghExpr, seen map[string]bool) bool {
	switch x := e.(type) {
	case ghTerm:
		if !x.neg && (x.qual == "author" || x.qual == "assignee") {
			if seen[x.qual] {
				return true
			}
			seen[x.qual] = true
		}
	case ghAnd:
		for _, c := range x {
			if ghLegacyRepeatedUserIn(c, seen) {
				return true
			}
		}
	case ghOr:
		for _, c := range x {
			if ghLegacyRepeatedUserIn(c, map[string]bool{}) {
				return true
			}
		}
	}
	return false
}

// ghHasQualifier reports whether e uses qualifier q.
func ghHasQualifier(e ghExpr, q string) bool {
	switch x := e.(type) {
	case ghTerm:
		return x.qual == q
	case ghAnd:
		for _, c := range x {
			if ghHasQualifier(c, q) {
				return true
			}
		}
	case ghOr:
		for _, c := range x {
			if ghHasQualifier(c, q) {
				return true
			}
		}
	}
	return false
}

// parenDepth returns the maximum parenthesis nesting of a serialized query.
func parenDepth(s string) int {
	depth, maxDepth, inQuote := 0, 0, false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
		case inQuote:
		case r == '(':
			depth++
			maxDepth = max(maxDepth, depth)
		case r == ')':
			depth--
		}
	}
	return maxDepth
}

// --- membership ---

// ghPRFacts are the provider-view facts of one pull request from a search
// result. A nil collection pointer means the result did not include it, so
// checks that need it stay unknown.
type ghPRFacts struct {
	State        string
	Draft        *bool
	Author       string
	AuthorSet    bool // the result named an author login
	Labels       *[]string
	Assignees    *[]string
	MilestoneSet bool // the milestone field was present (possibly null)
	Milestone    *string
	CreatedAt    time.Time
	UpdatedAt    time.Time // zero when the result omitted it
	ClosedSet    bool      // the closed_at field was present (possibly null)
	ClosedAt     *time.Time
	MergedSet    bool // pull_request.merged_at was present (possibly null)
	MergedAt     *time.Time
}

// ghTri is a three-valued membership result.
type ghTri int

const (
	triUnknown ghTri = iota
	triTrue
	triFalse
)

func triOf(b bool) ghTri {
	if b {
		return triTrue
	}
	return triFalse
}

func (t ghTri) not() ghTri {
	switch t {
	case triTrue:
		return triFalse
	case triFalse:
		return triTrue
	}
	return triUnknown
}

func (t ghTri) membership() entitydiscovery.Membership {
	switch t {
	case triTrue:
		return entitydiscovery.MembershipMember
	case triFalse:
		return entitydiscovery.MembershipNonMember
	}
	return entitydiscovery.MembershipUnknown
}

// evalGH checks a pull request's facts against e with GitHub's native
// semantics. Any term whose native result the facts cannot prove is
// unknown, and unknown propagates through AND and OR unless another branch
// settles the result.
func evalGH(e ghExpr, f *ghPRFacts) ghTri {
	if e == nil {
		return triTrue
	}
	switch x := e.(type) {
	case ghTerm:
		return evalGHTerm(x, f)
	case ghAnd:
		out := triTrue
		for _, c := range x {
			switch evalGH(c, f) {
			case triFalse:
				return triFalse
			case triUnknown:
				out = triUnknown
			}
		}
		return out
	case ghOr:
		out := triFalse
		for _, c := range x {
			switch evalGH(c, f) {
			case triTrue:
				return triTrue
			case triUnknown:
				out = triUnknown
			}
		}
		return out
	}
	return triUnknown
}

func unquoteGH(v string) string {
	return strings.Trim(v, `"`)
}

// splitGHList splits a comma list outside quotes and unquotes each element.
func splitGHList(v string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, r := range v {
		switch {
		case r == '"':
			inQuote = !inQuote
		case r == ',' && !inQuote:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	return append(out, cur.String())
}

// evalGHTerm checks one term.
func evalGHTerm(t ghTerm, f *ghPRFacts) ghTri {
	var r ghTri
	value := unquoteGH(t.value)
	lower := strings.ToLower(value)
	switch t.qual {
	case "is", "state", "type":
		r = evalGHState(lower, f)
	case "label":
		if f.Labels == nil {
			return triUnknown
		}
		// Label names are unique case-insensitively, so a case-insensitive
		// comparison is GitHub's native match. A comma list is a set of
		// alternatives.
		r = triFalse
		for _, want := range splitGHList(t.value) {
			for _, have := range *f.Labels {
				if strings.EqualFold(want, have) {
					r = triTrue
				}
			}
		}
	case "author":
		if !f.AuthorSet {
			return triUnknown
		}
		r = evalGHLogin(value, []string{f.Author})
	case "assignee":
		if f.Assignees == nil {
			return triUnknown
		}
		r = evalGHLogin(value, *f.Assignees)
	case "milestone":
		if !f.MilestoneSet {
			return triUnknown
		}
		switch {
		case f.Milestone == nil:
			r = triFalse
		case *f.Milestone == value:
			r = triTrue
		case strings.EqualFold(*f.Milestone, value):
			// GitHub's case handling for milestone titles is not
			// documented; do not guess.
			return triUnknown
		default:
			r = triFalse
		}
	case "no":
		switch lower {
		case "label":
			if f.Labels == nil {
				return triUnknown
			}
			r = triOf(len(*f.Labels) == 0)
		case "assignee":
			if f.Assignees == nil {
				return triUnknown
			}
			r = triOf(len(*f.Assignees) == 0)
		case "milestone":
			if !f.MilestoneSet {
				return triUnknown
			}
			r = triOf(f.Milestone == nil)
		default:
			return triUnknown
		}
	case "draft":
		if f.Draft == nil {
			return triUnknown
		}
		r = triOf(*f.Draft == (lower == "true"))
	case "created", "updated", "closed", "merged":
		var at *time.Time
		switch t.qual {
		case "created":
			if f.CreatedAt.IsZero() {
				return triUnknown
			}
			at = &f.CreatedAt
		case "updated":
			if f.UpdatedAt.IsZero() {
				return triUnknown
			}
			at = &f.UpdatedAt
		case "closed":
			if !f.ClosedSet {
				return triUnknown
			}
			at = f.ClosedAt
		case "merged":
			if !f.MergedSet {
				return triUnknown
			}
			at = f.MergedAt
		}
		if at == nil || at.IsZero() {
			// No such date: the positive qualifier cannot match. The
			// native result of excluding a missing date is not
			// documented, so a negated term stays unknown.
			if t.neg {
				return triUnknown
			}
			return triFalse
		}
		r = evalGHDate(value, *at)
	default:
		// base:, head: and anything else need facts a search result does
		// not carry (branch names) or semantics not reproduced locally.
		return triUnknown
	}
	if t.neg {
		return r.not()
	}
	return r
}

// evalGHState checks is:, state:, and type: values on a pull request.
func evalGHState(v string, f *ghPRFacts) ghTri {
	switch v {
	case "pr":
		return triTrue
	case "issue":
		return triFalse
	case "open", "closed":
		if f.State == "" {
			return triUnknown
		}
		return triOf(strings.EqualFold(f.State, v))
	case "merged", "unmerged":
		if !f.MergedSet {
			return triUnknown
		}
		merged := f.MergedAt != nil
		if v == "merged" {
			return triOf(merged)
		}
		return triOf(!merged)
	}
	return triUnknown
}

// evalGHLogin compares a user qualifier value with logins. Logins compare
// case-insensitively. App identities (app/<name>) map to bot logins whose
// spelling is not reproduced locally, so they stay unknown.
func evalGHLogin(value string, logins []string) ghTri {
	if strings.Contains(value, "/") {
		return triUnknown
	}
	for _, l := range logins {
		if strings.EqualFold(l, value) {
			return triTrue
		}
	}
	return triFalse
}

// ghTZAmbiguity is the widest UTC offset. A date-only or zone-less
// boundary is checked as UTC, and any timestamp this close to it stays
// unknown, because the provider's interpretation of the zone is not
// reproduced locally.
const ghTZAmbiguity = 14 * time.Hour

var ghCompareRe = regexp.MustCompile(`^(>=|<=|>|<)?(.+)$`)

// ghBound is one parsed date value: an instant, whether it was date-only
// (spanning a day), and whether its zone is ambiguous.
type ghBound struct {
	at        time.Time
	dateOnly  bool
	ambiguous bool
}

func parseGHDate(s string) (ghBound, bool) {
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return ghBound{at: t, dateOnly: true, ambiguous: true}, true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return ghBound{at: t}, true
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return ghBound{at: t, ambiguous: true}, true
		}
	}
	return ghBound{}, false
}

// ghCmp checks at >= b (lower bound) or at < b (upper bound), staying
// unknown inside the zone-ambiguity window of an ambiguous bound.
func ghCmp(at time.Time, b time.Time, ambiguous, lower bool) ghTri {
	if ambiguous {
		d := at.Sub(b)
		if d < ghTZAmbiguity && d > -ghTZAmbiguity {
			return triUnknown
		}
	}
	if lower {
		return triOf(!at.Before(b))
	}
	return triOf(at.Before(b))
}

func andTri(a, b ghTri) ghTri {
	if a == triFalse || b == triFalse {
		return triFalse
	}
	if a == triTrue && b == triTrue {
		return triTrue
	}
	return triUnknown
}

// evalGHDate checks a date qualifier value (comparison, exact date, or
// inclusive range) against at.
func evalGHDate(value string, at time.Time) ghTri {
	if lo, hi, ok := strings.Cut(value, ".."); ok {
		out := triTrue
		if lo != "*" {
			b, okLo := parseGHDate(lo)
			if !okLo {
				return triUnknown
			}
			out = andTri(out, ghCmp(at, b.at, b.ambiguous, true))
		}
		if hi != "*" {
			b, okHi := parseGHDate(hi)
			if !okHi {
				return triUnknown
			}
			end := b.at.Add(time.Second)
			if b.dateOnly {
				end = b.at.AddDate(0, 0, 1)
			}
			out = andTri(out, ghCmp(at, end, b.ambiguous, false))
		}
		return out
	}
	m := ghCompareRe.FindStringSubmatch(value)
	if m == nil {
		return triUnknown
	}
	b, ok := parseGHDate(m[2])
	if !ok {
		return triUnknown
	}
	// end is the first instant after the value: the next day for a date,
	// otherwise the next second (GitHub timestamps have second precision).
	end := b.at.Add(time.Second)
	if b.dateOnly {
		end = b.at.AddDate(0, 0, 1)
	}
	switch m[1] {
	case ">":
		return ghCmp(at, end, b.ambiguous, true)
	case ">=":
		return ghCmp(at, b.at, b.ambiguous, true)
	case "<":
		return ghCmp(at, b.at, b.ambiguous, false)
	case "<=":
		return ghCmp(at, end, b.ambiguous, false)
	}
	if !b.dateOnly {
		// An exact timestamp's native matching is not reproduced.
		return triUnknown
	}
	return andTri(ghCmp(at, b.at, b.ambiguous, true), ghCmp(at, end, b.ambiguous, false))
}

// --- search result decoding ---

// ghSearchItem is one REST issue search result.
type ghSearchItem struct {
	NodeID        string           `json:"node_id"`
	Number        int              `json:"number"`
	HTMLURL       string           `json:"html_url"`
	RepositoryURL string           `json:"repository_url"`
	State         string           `json:"state"`
	Draft         *bool            `json:"draft"`
	User          *ghSearchLogin   `json:"user"`
	Labels        *[]ghSearchName  `json:"labels"`
	Assignees     *[]ghSearchLogin `json:"assignees"`
	Milestone     json.RawMessage  `json:"milestone"`
	CreatedAt     time.Time        `json:"created_at"`
	UpdatedAt     time.Time        `json:"updated_at"`
	ClosedAt      json.RawMessage  `json:"closed_at"`
	PullRequest   json.RawMessage  `json:"pull_request"`
}

type ghSearchLogin struct {
	Login string `json:"login"`
}

type ghSearchName struct {
	Name string `json:"name"`
}

// facts converts a search item into membership facts.
func (it ghSearchItem) facts() *ghPRFacts {
	f := &ghPRFacts{State: it.State, Draft: it.Draft, CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt}
	if it.User != nil && it.User.Login != "" {
		f.Author, f.AuthorSet = it.User.Login, true
	}
	if len(it.ClosedAt) > 0 {
		var at *time.Time
		if json.Unmarshal(it.ClosedAt, &at) == nil {
			f.ClosedSet = true
			f.ClosedAt = at
		}
	}
	if it.Labels != nil {
		names := make([]string, 0, len(*it.Labels))
		for _, l := range *it.Labels {
			names = append(names, l.Name)
		}
		f.Labels = &names
	}
	if it.Assignees != nil {
		logins := make([]string, 0, len(*it.Assignees))
		for _, a := range *it.Assignees {
			logins = append(logins, a.Login)
		}
		f.Assignees = &logins
	}
	if len(it.Milestone) > 0 {
		var m *struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(it.Milestone, &m) == nil {
			f.MilestoneSet = true
			if m != nil {
				title := m.Title
				f.Milestone = &title
			}
		}
	}
	if len(it.PullRequest) > 0 {
		var pr map[string]json.RawMessage
		if json.Unmarshal(it.PullRequest, &pr) == nil && pr != nil {
			if raw, ok := pr["merged_at"]; ok {
				var at *time.Time
				if json.Unmarshal(raw, &at) == nil {
					f.MergedSet = true
					f.MergedAt = at
				}
			}
		}
	}
	return f
}

// isPullRequest reports whether the search item is a pull request.
func (it ghSearchItem) isPullRequest() bool {
	return len(it.PullRequest) > 0 && string(it.PullRequest) != "null"
}
