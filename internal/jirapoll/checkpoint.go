package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// escapeKeySegment escapes dots in an owner/repo segment so the
// dot-delimited property key can't be forged by two different target
// repos. Without it, "a.b/c" and "a/b.c" both collapse to
// fullsend.poll.a.b.c.*, silently sharing a checkpoint namespace
// (a cross-repo event-loss bug). Dot-free segments (the common case,
// including every GitHub owner) are unchanged.
func escapeKeySegment(s string) string {
	return strings.ReplaceAll(s, ".", "%2E")
}

// writeCheckPropertyKey returns the entity property key the write-access
// check writes. Earlier versions kept a lock at the ".lock" key of the same
// namespace; the driver no longer reads or writes it (ADR 0085).
func writeCheckPropertyKey(owner, repo string) string {
	return fmt.Sprintf("fullsend.poll.%s.%s.writeCheck", escapeKeySegment(owner), escapeKeySegment(repo))
}

// lastCheckPropertyKey returns the entity property key for lastCheck.
func lastCheckPropertyKey(owner, repo string) string {
	return fmt.Sprintf("fullsend.poll.%s.%s.lastCheck", escapeKeySegment(owner), escapeKeySegment(repo))
}

// gitlabPropertyKeyPrefix returns the entity property key prefix for a
// GitLab target. It adds a "gitlab" segment and the instance (host plus any
// path prefix of a self-managed URL) ahead of the project path, so a GitLab
// project never shares checkpoint state with a GitHub repository,
// or with a project of the same path on another GitLab instance. Every
// segment has its dots escaped, so these keys always have four segments
// between "fullsend.poll." and the suffix, while GitHub keys have two.
func gitlabPropertyKeyPrefix(instance, owner, repo string) string {
	return fmt.Sprintf("fullsend.poll.gitlab.%s.%s.%s", escapeKeySegment(instance), escapeKeySegment(owner), escapeKeySegment(repo))
}

// gitlabInstanceSegment returns the host and path prefix of a GitLab
// instance URL, lowercasing the host and dropping the scheme and any
// trailing slash, for use in the coordination namespace.
func gitlabInstanceSegment(gitlabURL string) string {
	u, err := url.Parse(gitlabURL)
	if err != nil || u.Host == "" {
		return strings.TrimRight(gitlabURL, "/")
	}
	return strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
}

// writeCheckKey returns the write-check entity property key for the
// poller's target. GitHub targets keep the original
// fullsend.poll.{owner}.{repo} namespace.
func (p *Poller) writeCheckKey() string {
	owner, repo := splitOwnerRepo(p.opts.TargetRepo)
	if p.opts.TargetForge == TargetForgeGitLab {
		return gitlabPropertyKeyPrefix(gitlabInstanceSegment(p.opts.GitLabURL), owner, repo) + ".writeCheck"
	}
	return writeCheckPropertyKey(owner, repo)
}

// checkWriteAccess confirms the poller can write to an issue before it reads
// the issue's comments and history, as the lock write used to (ADR 0085,
// Decision item 1). Without it, a credential that can read but not write
// would dispatch an issue's requests and then fail to commit its
// checkpoint, so every cycle would dispatch them again. It writes the check
// time to the write-check property, which nothing reads; entity property
// writes do not move the issue's updated value.
func (p *Poller) checkWriteAccess(ctx context.Context, issueKey string) error {
	return p.client.SetEntityProperty(ctx, issueKey, p.writeCheckKey(), time.Now().UTC().Format(time.RFC3339))
}

// lastCheckKey returns the lastCheck entity property key for the poller's
// target. GitHub targets keep the original namespace.
func (p *Poller) lastCheckKey() string {
	owner, repo := splitOwnerRepo(p.opts.TargetRepo)
	if p.opts.TargetForge == TargetForgeGitLab {
		return gitlabPropertyKeyPrefix(gitlabInstanceSegment(p.opts.GitLabURL), owner, repo) + ".lastCheck"
	}
	return lastCheckPropertyKey(owner, repo)
}

// requestHolds maps an agent to the time of the request this repository
// holds for it (see readHolds). Under runKey(agent) it keeps, for a step
// this repository leads, the time its lead turn began once it dispatched
// the turn's run.
type requestHolds map[string]time.Time

// runKey is the requestHolds key of the lead turn agent's run was
// dispatched for.
func runKey(agent string) string { return agent + ":run" }

// startKey is the key that holds when a step of agent started, for a step
// that waited for the other step: one step is open per issue, because a
// lead: label names no step.
func startKey(agent string) string { return agent + ":start" }

// holdKeys are the keys a stored hold may use: the agents whose requests a
// hold can keep, the start and run of a lead step, and repo-finder's step,
// whose hold is its start.
var holdKeys = []string{agentTriage, agentCode, runKey(agentTriage), startKey(agentTriage), agentRepoFinder, runKey(agentRepoFinder)}

// isRequestKey reports whether a requestHolds key holds a request that the
// changelog replays: triage's or code's. A run, a step start and
// repo-finder's step hold times that no request was made at.
func isRequestKey(key string) bool { return key == agentTriage || key == agentCode }

// earliest returns the earliest held request, zero when none is held.
func (h requestHolds) earliest() time.Time {
	var first time.Time
	for key, t := range h {
		if isRequestKey(key) && (first.IsZero() || t.Before(first)) {
			first = t
		}
	}
	return first
}

// heldAt reports whether a request held for any agent was made at t.
func (h requestHolds) heldAt(t time.Time) bool {
	for key, at := range h {
		if isRequestKey(key) && at.Equal(t) {
			return true
		}
	}
	return false
}

// equalHolds reports whether a and b hold the same requests.
func equalHolds(a, b requestHolds) bool {
	return maps.EqualFunc(a, b, time.Time.Equal)
}

// holdsOnlyShrink reports whether next only drops holds of was: every
// hold in next was held, at the same time.
func holdsOnlyShrink(was, next requestHolds) bool {
	for key, t := range next {
		if w, ok := was[key]; !ok || !t.Equal(w) {
			return false
		}
	}
	return true
}

// holdsKey returns the entity property key of the request holds for the
// poller's target, beside its lastCheck (see readHolds).
func (p *Poller) holdsKey() string {
	return strings.TrimSuffix(p.lastCheckKey(), ".lastCheck") + ".holds"
}

// readHolds reads the issue's request holds: with SharedJira, for each
// agent whose step is open, the time of the request this repository has
// not finished with, such as a code request that waits for a target or a
// triage request that waits for a lead (ADR 0186 items 2 and 5). The poller
// reads the changelog again from just before the earliest one until it is
// done with them, while lastCheck moves on as usual, so the requests are not
// lost and nothing else is dispatched twice. Like lastCheck the property is
// writable by issue editors, so it is untrusted: an agent that cannot be
// held, a value that is not a timestamp, or one in the future holds
// nothing. A hold older than the backfill window has expired: it is
// returned in expired, not holds, and the caller clears it, so a rewound
// hold replays nothing.
func (p *Poller) readHolds(ctx context.Context, issueKey string) (holds, expired requestHolds, err error) {
	raw, err := p.client.GetEntityProperty(ctx, issueKey, p.holdsKey())
	if err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return requestHolds{}, requestHolds{}, nil
		}
		return nil, nil, fmt.Errorf("get holds property: %w", err)
	}
	holds, expired = p.parseHolds(raw)
	return holds, expired, nil
}

// parseHolds parses stored request holds as readHolds describes.
func (p *Poller) parseHolds(raw json.RawMessage) (holds, expired requestHolds) {
	holds, expired = requestHolds{}, requestHolds{}
	var stored map[string]string
	if len(raw) == 0 || json.Unmarshal(raw, &stored) != nil {
		return holds, expired
	}
	const clockSkew = 2 * time.Minute
	now := time.Now()
	for _, key := range holdKeys {
		t, err := time.Parse(time.RFC3339Nano, stored[key])
		switch {
		case err != nil, t.After(now.Add(clockSkew)):
		case t.Before(now.Add(-p.opts.FirstPollBackfillWindow)):
			expired[key] = t
		default:
			holds[key] = t
		}
	}
	return holds, expired
}

// writeHolds stores the issue's request holds; an empty set clears them.
func (p *Poller) writeHolds(ctx context.Context, issueKey string, holds requestHolds) error {
	value := map[string]string{}
	for agent, t := range holds {
		value[agent] = t.UTC().Format(time.RFC3339Nano)
	}
	return p.client.SetEntityProperty(ctx, issueKey, p.holdsKey(), value)
}

// splitOwnerRepo splits "owner/repo" into owner and repo.
func splitOwnerRepo(slug string) (string, string) {
	idx := strings.LastIndex(slug, "/")
	if idx < 0 {
		return "", slug
	}
	return slug[:idx], slug[idx+1:]
}

// readLastCheck reads the lastCheck timestamp for an issue, clamped as
// parseLastCheck describes, and logs a WARNING when it clamps.
func (p *Poller) readLastCheck(ctx context.Context, issueKey string) (time.Time, error) {
	lc, err := p.loadLastCheck(ctx, issueKey)
	if err != nil {
		return time.Time{}, err
	}
	switch lc.clamp {
	case clampFuture:
		log.Printf("WARNING: lastCheck for %s is in the future (%q); treating as unset", issueKey, lc.raw)
	case clampFloor:
		log.Printf("WARNING: lastCheck for %s (%q) predates the backfill window; clamping to %s", issueKey, lc.raw, lc.value.UTC().Format(time.RFC3339))
	case clampInvalid:
		log.Printf("WARNING: lastCheck for %s is not a timestamp; treating as unset", issueKey)
	}
	return lc.value, nil
}

// lastCheckClamp says how loadLastCheck changed a stored lastCheck.
type lastCheckClamp int

const (
	clampNone    lastCheckClamp = iota
	clampFuture                 // stored beyond clock skew ahead; treated as unset
	clampFloor                  // stored before the backfill window; floored to its start
	clampInvalid                // stored value is not a timestamp; treated as unset
)

// storedLastCheck is a lastCheck as loadLastCheck read it.
type storedLastCheck struct {
	value  time.Time      // after the clamps; zero when unset
	stored time.Time      // as stored; zero when unset
	raw    string         // as stored, for quoted logging
	clamp  lastCheckClamp // how value differs from stored
}

// loadLastCheck reads an issue's lastCheck property and parses it with
// parseLastCheck, without logging.
func (p *Poller) loadLastCheck(ctx context.Context, issueKey string) (storedLastCheck, error) {
	propKey := p.lastCheckKey()

	raw, err := p.client.GetEntityProperty(ctx, issueKey, propKey)
	if err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return storedLastCheck{}, nil // first poll for this issue
		}
		return storedLastCheck{}, fmt.Errorf("get lastCheck property: %w", err)
	}
	return p.parseLastCheck(raw), nil
}

// parseLastCheck parses and clamps a stored lastCheck value without
// logging, so the activity filter can report the clamps once per cycle
// instead of once per issue. An empty value is unset, and so is one that is
// not a timestamp.
func (p *Poller) parseLastCheck(raw json.RawMessage) storedLastCheck {
	if len(raw) == 0 {
		return storedLastCheck{}
	}

	// A value that is not a timestamp is treated as unset, like a future
	// one below: the issue gets one first-poll look bounded by the backfill
	// window and the next checkpoint advance overwrites it. Returning an
	// error instead would fail the issue on every pick and never save a
	// valid value (#9766). raw stays empty so the attacker-writable value
	// is never logged.
	var ts string
	if err := json.Unmarshal(raw, &ts); err != nil {
		return storedLastCheck{clamp: clampInvalid}
	}

	// RFC3339Nano also accepts fraction-less RFC3339 strings, so this
	// single parse covers values stored before the Nano switch too.
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return storedLastCheck{clamp: clampInvalid}
	}

	// lastCheck lives in an issue entity property writable by anyone with
	// Jira's Edit-Issues permission — broader than the role this driver
	// maps to "write". Treat the stored value as untrusted and clamp it:
	//   - A future value (beyond small clock skew) is corrupt or a
	//     suppression attempt (it would filter out all real activity).
	//     Treat it as unset so the bounded first-poll backfill path runs
	//     and the next checkpoint advance overwrites the poisoned value.
	//   - A value older than the backfill window is a rewind: left as-is
	//     it bypasses the window (firstPoll is false for any non-zero
	//     value) and replays the issue's entire history — re-dispatching
	//     old label changes as the people who made them. Floor
	//     it at now-window so a rewind can replay at most one window, the
	//     same bound a genuine first poll already permits.
	lc := storedLastCheck{value: t, stored: t, raw: ts}
	now := time.Now()
	const clockSkew = 2 * time.Minute
	if t.After(now.Add(clockSkew)) {
		lc.value, lc.clamp = time.Time{}, clampFuture
		return lc
	}
	if floor := now.Add(-p.opts.FirstPollBackfillWindow); t.Before(floor) {
		lc.value, lc.clamp = floor, clampFloor
	}
	return lc
}

// commitIssue saves an issue's checkpoint after its records are written:
// its lastCheck when t is set and, when they changed, its request holds.
// Holds that gain or change a key are saved before lastCheck moves past the
// requests they hold, and holds that only shrink are saved after lastCheck
// covers the requests, so a failed write never loses a request or a
// recorded run; it can only read them again.
func (p *Poller) commitIssue(ctx context.Context, pc pendingCheckpoint) error {
	changed := !equalHolds(pc.holds, pc.holdsWas)
	early := changed && !holdsOnlyShrink(pc.holdsWas, pc.holds)
	if early {
		if err := p.writeHolds(ctx, pc.issueKey, pc.holds); err != nil {
			return fmt.Errorf("save holds: %w", err)
		}
	}
	if !pc.t.IsZero() {
		if err := p.advanceLastCheck(ctx, pc.issueKey, pc.t); err != nil {
			return err
		}
	}
	if changed && !early {
		if err := p.writeHolds(ctx, pc.issueKey, pc.holds); err != nil {
			return fmt.Errorf("save holds: %w", err)
		}
	}
	return nil
}

// advanceLastCheck updates the lastCheck timestamp for an issue.
func (p *Poller) advanceLastCheck(ctx context.Context, issueKey string, t time.Time) error {
	return p.client.SetEntityProperty(ctx, issueKey, p.lastCheckKey(), t.UTC().Format(time.RFC3339Nano))
}
