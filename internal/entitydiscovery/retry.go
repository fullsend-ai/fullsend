package entitydiscovery

import (
	"sort"
	"time"
)

// Default retry settings.
const (
	DefaultRetryMaxAttempts = 5
	DefaultRetryBaseDelay   = time.Minute
	DefaultRetryMaxDelay    = 30 * time.Minute
)

// RetryItem is one unresolved candidate or incomplete partition held in
// memory for retry.
type RetryItem struct {
	// Key identifies the item; deferring the same key again counts another
	// attempt.
	Key   string
	Scope Scope
	// Candidate is set for an unresolved candidate.
	Candidate *Candidate
	// Partition and PlanIdentity are set for an incomplete partition. A
	// partition retry applies only to the plan it came from.
	Partition    string
	PlanIdentity string
	// Attempts counts the failed attempts so far.
	Attempts int
	// FirstSeen is when the item was first deferred; Due returns the oldest
	// items first.
	FirstSeen time.Time
	// NextAt is when the item is next due.
	NextAt time.Time
}

// RetryQueue is the in-memory retry state of one poll process (entity
// discovery v1, In-memory retry). It is lost on restart by design: a later
// process starts a fresh pass, and no stored state marks any range complete.
// It is not safe for concurrent use.
type RetryQueue struct {
	// MaxAttempts bounds the attempts per item; zero uses
	// DefaultRetryMaxAttempts.
	MaxAttempts int
	// BaseDelay and MaxDelay bound the exponential backoff; zero uses the
	// defaults.
	BaseDelay time.Duration
	MaxDelay  time.Duration

	items     map[string]*RetryItem
	exhausted map[string]RetryItem
}

// NewRetryQueue returns an empty retry queue with default settings.
func NewRetryQueue() *RetryQueue {
	return &RetryQueue{}
}

func (q *RetryQueue) init() {
	if q.items == nil {
		q.items = map[string]*RetryItem{}
	}
	if q.exhausted == nil {
		q.exhausted = map[string]RetryItem{}
	}
}

func (q *RetryQueue) maxAttempts() int {
	if q.MaxAttempts > 0 {
		return q.MaxAttempts
	}
	return DefaultRetryMaxAttempts
}

// backoff returns the delay after attempts failed attempts.
func (q *RetryQueue) backoff(attempts int) time.Duration {
	base, maxDelay := q.BaseDelay, q.MaxDelay
	if base <= 0 {
		base = DefaultRetryBaseDelay
	}
	if maxDelay <= 0 {
		maxDelay = DefaultRetryMaxDelay
	}
	d := base
	for i := 1; i < attempts && d < maxDelay; i++ {
		d *= 2
	}
	return min(d, maxDelay)
}

// Defer records one failed attempt for it and schedules the next one with
// bounded exponential backoff. An item that reaches MaxAttempts stops being
// retried in this process and is reported by Exhausted; it is never turned
// into a non-match or a complete partition.
func (q *RetryQueue) Defer(it RetryItem, now time.Time) {
	q.init()
	if _, done := q.exhausted[it.Key]; done {
		return
	}
	cur, ok := q.items[it.Key]
	if !ok {
		cp := it
		cp.Attempts = 0
		cp.FirstSeen = now
		cur = &cp
		q.items[it.Key] = cur
	} else if it.Candidate != nil {
		// Keep the most recent facts for the next routing attempt.
		cur.Candidate = it.Candidate
	}
	cur.Attempts++
	if cur.Attempts >= q.maxAttempts() {
		q.exhausted[it.Key] = *cur
		delete(q.items, it.Key)
		return
	}
	cur.NextAt = now.Add(q.backoff(cur.Attempts))
}

// Refresh replaces the retained candidate facts of the pending or exhausted
// item with key by cand, and reports whether such an item existed. It does
// not count an attempt, reschedule the item, or resolve it. An item that is
// unknown, or is not a candidate item, is left alone.
func (q *RetryQueue) Refresh(key string, cand Candidate) bool {
	q.init()
	cp := cand
	refreshed := false
	if cur, ok := q.items[key]; ok && cur.Candidate != nil {
		cur.Candidate = &cp
		refreshed = true
	}
	if cur, ok := q.exhausted[key]; ok && cur.Candidate != nil {
		cur.Candidate = &cp
		q.exhausted[key] = cur
		refreshed = true
	}
	return refreshed
}

// Held reports whether another handoff attempt of the item with key must
// wait: it exhausted its retries in this process, or it is pending and not
// yet due at now. An unknown item, or a pending item that is due, is not
// held.
func (q *RetryQueue) Held(key string, now time.Time) bool {
	q.init()
	if _, done := q.exhausted[key]; done {
		return true
	}
	cur, ok := q.items[key]
	return ok && now.Before(cur.NextAt)
}

// Reschedule schedules the next attempt of the pending item with key at the
// backoff after its current attempts, without counting an attempt. An
// unknown item is left alone.
func (q *RetryQueue) Reschedule(key string, now time.Time) {
	q.init()
	if cur, ok := q.items[key]; ok {
		cur.NextAt = now.Add(q.backoff(cur.Attempts))
	}
}

// Resolve removes the item with key: its handoff or coverage is decided.
func (q *RetryQueue) Resolve(key string) {
	q.init()
	delete(q.items, key)
	delete(q.exhausted, key)
}

// Drop removes every pending item for which match returns true.
func (q *RetryQueue) Drop(match func(*RetryItem) bool) {
	q.init()
	for k, it := range q.items {
		if match(it) {
			delete(q.items, k)
		}
	}
}

// Due returns up to limit pending items that match and are due at now,
// oldest first (by FirstSeen, then key). limit <= 0 returns every due item.
// The returned items are copies.
func (q *RetryQueue) Due(now time.Time, limit int, match func(*RetryItem) bool) []RetryItem {
	q.init()
	var out []RetryItem
	for _, it := range q.items {
		if now.Before(it.NextAt) || (match != nil && !match(it)) {
			continue
		}
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].FirstSeen.Equal(out[j].FirstSeen) {
			return out[i].FirstSeen.Before(out[j].FirstSeen)
		}
		return out[i].Key < out[j].Key
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Pending returns the number of items still scheduled for retry.
func (q *RetryQueue) Pending() int {
	q.init()
	return len(q.items)
}

// Exhausted returns the items that exhausted their retries in this
// process, sorted by key. They remain unresolved.
func (q *RetryQueue) Exhausted() []RetryItem {
	q.init()
	out := make([]RetryItem, 0, len(q.exhausted))
	for _, it := range q.exhausted {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
