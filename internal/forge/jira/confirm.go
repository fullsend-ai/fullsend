package jira

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"
)

// errOutcomeUnknown marks a non-idempotent request (a POST other than a
// search) that failed with a transport error after it may have been sent:
// a response timeout, a connection reset or an unexpected EOF. Jira may
// have applied it, so do does not repeat it. The write methods check
// whether it took effect instead (see confirmWrite).
var errOutcomeUnknown = errors.New("the request may have been applied")

// errWriteApplied is added to errOutcomeUnknown when Jira answered a
// non-idempotent request with a 2xx status and only reading the response
// body failed. Jira applied the write, so it must never be sent again:
// confirmWrite looks for the write, but if it is not found it reports an
// error instead of repeating it.
var errWriteApplied = errors.New("the write was applied")

// writeIDPropertyKey is the entity property that carries a write's
// idempotency key: a comment property on each comment and an issue
// property on each issue this client creates. A check after an
// unconfirmed write looks for it, and a duplicate left by a repeat can be
// found and removed by it.
const writeIDPropertyKey = "fullsend.write-id"

// defaultWriteCheckDelays are the waits before each check of an
// unconfirmed write, counted from the previous check (the first from the
// failure). A request that timed out may still be running on Jira's side,
// and its result may take a moment to show in reads, so the first check
// waits briefly and later checks wait longer: checks run about 2s, 6s and
// 14s after the failure. That stays short next to the requestTimeout the
// failed request already took, and catches a write Jira finishes shortly
// after the client gave up. After a failure before any response, a write
// that becomes visible later still is repeated, leaving a duplicate that
// carries the same write ID. That is preferred over losing the write: a
// duplicate can be found by its key and removed, a lost write (for example
// an agent's result comment) cannot be recovered. After a 2xx response
// whose body could not be read the write is known to be applied, so it is
// never repeated.
var defaultWriteCheckDelays = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

// writeChecks returns the waits before each check of an unconfirmed write.
func (c *LiveClient) writeChecks() []time.Duration {
	if c.writeCheckDelays != nil {
		return c.writeCheckDelays
	}
	return defaultWriteCheckDelays
}

// newWriteID returns a random idempotency key for one write.
func newWriteID() string {
	return rand.Text()
}

// writeIDProperty is the JSON value of a writeIDPropertyKey property.
// It is a JSON object, not a bare JSON string: Jira treats a property
// sent in a create request as a JSON object, and a bare string value
// made it reject the whole comment create with HTTP 400 ("The JSON data
// provided for the property is not a valid JSON"), see #10519.
type writeIDProperty struct {
	ID string `json:"id"`
}

// writeIDValue returns the JSON property value for writeID.
func writeIDValue(writeID string) json.RawMessage {
	// A struct with one string field always marshals.
	v, _ := json.Marshal(writeIDProperty{ID: writeID})
	return v
}

// hasWriteID reports whether value is the JSON property value of writeID.
func hasWriteID(value json.RawMessage, writeID string) bool {
	var got writeIDProperty
	return json.Unmarshal(value, &got) == nil && got.ID != "" && got.ID == writeID
}

// confirmWrite runs write, a non-idempotent request identified in logs by
// what and writeID. When write fails with errOutcomeUnknown, confirmWrite
// waits and calls find, at each delay in writeChecks, to see whether the
// write took effect:
//
//   - find reports the write: its result is returned and write is not
//     repeated.
//   - the last check succeeds without finding it, and write failed before
//     any response: write is repeated once, with the same write ID, and
//     the repeat's result is returned.
//   - the last check succeeds without finding it, but Jira answered with a
//     2xx status and only reading the response failed (errWriteApplied):
//     the write was applied, so it is not repeated. An error says it was
//     applied but its result could not be read.
//   - the last check fails, or ctx ends: the write's original error is
//     returned, since a repeat could duplicate a write that was applied.
//
// Any other error from write, including a 4xx response or a connect error
// do already retried, is returned unchanged. A nil find skips the checks.
func confirmWrite[T any](ctx context.Context, c *LiveClient, what, writeID string,
	write func() (T, error), find func(context.Context) (T, bool, error),
) (T, error) {
	result, err := write()
	if err == nil || !errors.Is(err, errOutcomeUnknown) || find == nil {
		return result, err
	}
	delays := c.writeChecks()
	log.Printf("jira: %s: outcome unknown for write %s: %v; checking whether it was applied", what, writeID, err)
	var checkErr error
	for i, delay := range delays {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return result, fmt.Errorf("%w (stopped checking whether it was applied: %w)", err, ctx.Err())
		}
		found, ok, ferr := find(ctx)
		if ferr != nil {
			checkErr = ferr
			log.Printf("jira: %s: check %d/%d for write %s failed: %v", what, i+1, len(delays), writeID, ferr)
			continue
		}
		checkErr = nil
		if ok {
			log.Printf("jira: %s: write %s found on check %d/%d; not repeating it", what, writeID, i+1, len(delays))
			return found, nil
		}
	}
	if checkErr != nil {
		return result, fmt.Errorf("%w (could not check whether it was applied: %w)", err, checkErr)
	}
	if errors.Is(err, errWriteApplied) {
		log.Printf("jira: %s: write %s not found after %d checks, but Jira applied it; not repeating it", what, writeID, len(delays))
		return result, fmt.Errorf("the write was applied but its result could not be read (not found by %d checks, so it was not repeated): %w", len(delays), err)
	}
	log.Printf("jira: %s: write %s not found after %d checks; repeating it once (if the original lands late, both carry write ID %s)",
		what, writeID, len(delays), writeID)
	result, err = write()
	if err != nil {
		return result, fmt.Errorf("repeat of unconfirmed write: %w", err)
	}
	return result, nil
}
