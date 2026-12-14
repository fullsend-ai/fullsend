package install

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// flakyReadClient answers the next notFound GetRepo calls with not-found,
// as GitHub can for a just-created repo, and counts every GetRepo.
type flakyReadClient struct {
	*orgClient

	mu       sync.Mutex
	notFound int
	reads    int
}

func (c *flakyReadClient) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	c.mu.Lock()
	c.reads++
	miss := c.notFound > 0
	if miss {
		c.notFound--
	}
	c.mu.Unlock()
	if miss {
		return nil, fmt.Errorf("%w: %s/%s", forge.ErrNotFound, owner, repo)
	}
	return c.orgClient.GetRepo(ctx, owner, repo)
}

// failNextReads makes the next n GetRepo calls not-found and resets the
// read count.
func (c *flakyReadClient) failNextReads(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notFound, c.reads = n, 0
}

func (c *flakyReadClient) readCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

type stillOwnsFixture struct {
	a      *slotAllocator
	pool   *fakePool
	client *flakyReadClient
	logs   *logRecorder
	clock  *testClock
	slot   Slot
}

// newStillOwnsFixture claims the single slot of a one-slot pool through a
// flakyReadClient on a settable clock.
func newStillOwnsFixture(t *testing.T) *stillOwnsFixture {
	t.Helper()
	speedUpResetRetries(t)
	layout := StagePoolLayout(1)
	p := newFakePool(layout)
	client := &flakyReadClient{orgClient: p.clients["halfsend"]}
	logs := &logRecorder{t: t}
	a, err := newSlotAllocator(layout, func(context.Context, string) (forge.Client, error) { return client, nil }, logs.logf)
	require.NoError(t, err)
	a.gc = nil
	clock := newTestClock(time.Date(2026, 12, 14, 16, 46, 53, 0, time.UTC))
	a.now = clock.Now
	s, _, err := a.Claim(context.Background())
	require.NoError(t, err)
	return &stillOwnsFixture{a: a, pool: p, client: client, logs: logs, clock: clock, slot: s}
}

func (f *stillOwnsFixture) ownerCheck() OwnerCheck {
	return func(ctx context.Context) (bool, error) { return f.a.StillOwns(ctx, f.slot) }
}

func TestStillOwns_RecentLeaseRetriesReadAfterCreateNotFound(t *testing.T) {
	f := newStillOwnsFixture(t)
	ctx := context.Background()

	f.client.failNextReads(1)
	owns, err := f.a.StillOwns(ctx, f.slot)
	require.NoError(t, err)
	assert.True(t, owns, "a not-found followed by the lease's repo is still this lease's")
	assert.Equal(t, 2, f.client.readCount())
	assert.True(t, f.logs.contains(f.slot.String()+" found on attempt 2/"+fmt.Sprint(resetMaxAttempts)))

	f.client.failNextReads(1)
	require.NoError(t, requireOwnership(ctx, f.ownerCheck(), f.slot.String(), "the pre-install hook"))
}

func TestStillOwns_RecentLeaseNotFoundOnEveryAttemptIsLost(t *testing.T) {
	f := newStillOwnsFixture(t)
	ctx := context.Background()
	require.NoError(t, f.pool.fc.DeleteRepo(ctx, f.slot.Org, f.slot.Repo))

	f.client.failNextReads(0)
	owns, err := f.a.StillOwns(ctx, f.slot)
	require.NoError(t, err)
	assert.False(t, owns)
	assert.Equal(t, resetMaxAttempts, f.client.readCount(), "every attempt is used before the lease is reported lost")
	assert.True(t, f.logs.contains(fmt.Sprintf("%s is no longer this lease's: not found after %d attempt(s)", f.slot, resetMaxAttempts)))

	err = requireOwnership(ctx, f.ownerCheck(), f.slot.String(), "the pre-install hook")
	require.ErrorIs(t, err, errLeaseLost)
}

func TestStillOwns_IDMismatchIsLostWithoutRetry(t *testing.T) {
	f := newStillOwnsFixture(t)
	ctx := context.Background()
	require.NoError(t, f.pool.fc.DeleteRepo(ctx, f.slot.Org, f.slot.Repo))
	_, err := f.pool.fc.CreateRepo(ctx, f.slot.Org, f.slot.Repo, newLeaseDescription(), false)
	require.NoError(t, err)

	f.client.failNextReads(0)
	owns, err := f.a.StillOwns(ctx, f.slot)
	require.NoError(t, err)
	assert.False(t, owns)
	assert.Equal(t, 1, f.client.readCount(), "a different repository is not retried")
	assert.True(t, f.logs.contains(f.slot.String()+" is no longer this lease's: repository ID"))
}

func TestStillOwns_NonceMismatchIsLostWithoutRetry(t *testing.T) {
	f := newStillOwnsFixture(t)
	ctx := context.Background()
	// Without a recorded ID the description nonce identifies the repo.
	f.a.mu.Lock()
	l := f.a.held[f.slot]
	l.repoID = 0
	l.description = SlotRepoDescription + leaseDescriptionSep + "not-this-one"
	f.a.held[f.slot] = l
	f.a.mu.Unlock()

	f.client.failNextReads(0)
	owns, err := f.a.StillOwns(ctx, f.slot)
	require.NoError(t, err)
	assert.False(t, owns)
	assert.Equal(t, 1, f.client.readCount())
	assert.True(t, f.logs.contains(f.slot.String()+" is no longer this lease's: description nonce mismatch"))
}

func TestStillOwns_OldLeaseNotFoundIsNotRetried(t *testing.T) {
	f := newStillOwnsFixture(t)
	f.clock.Set(f.clock.Now().Add(leaseNotFoundRetryWindow + time.Second))

	f.client.failNextReads(1)
	owns, err := f.a.StillOwns(context.Background(), f.slot)
	require.NoError(t, err)
	assert.False(t, owns)
	assert.Equal(t, 1, f.client.readCount(), "a not-found outside the window is final")
	assert.True(t, f.logs.contains(f.slot.String()+" is no longer this lease's: not found after 1 attempt(s)"))
}

func TestStillOwns_LookupErrorIsReturned(t *testing.T) {
	f := newStillOwnsFixture(t)
	f.pool.fc.Errors["GetRepo"] = errors.New("api down")

	f.client.failNextReads(0)
	owns, err := f.a.StillOwns(context.Background(), f.slot)
	require.ErrorContains(t, err, "api down")
	assert.False(t, owns)
	assert.Equal(t, 1, f.client.readCount())
}

func TestStillOwns_CancelledDuringRetryReturnsContextError(t *testing.T) {
	f := newStillOwnsFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	f.client.failNextReads(resetMaxAttempts)
	owns, err := f.a.StillOwns(ctx, f.slot)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, owns)
	assert.Equal(t, 1, f.client.readCount())
}

func TestStillOwns_UnheldSlotLogsReason(t *testing.T) {
	f := newStillOwnsFixture(t)
	other := Slot{Org: f.slot.Org, Repo: "test-repo-99"}

	owns, err := f.a.StillOwns(context.Background(), other)
	require.NoError(t, err)
	assert.False(t, owns)
	assert.True(t, f.logs.contains(other.String()+" is not this lease's: not held by this allocator"))
}

func TestLeaseMismatch(t *testing.T) {
	l := lease{repoID: 7, description: "mine"}
	assert.Equal(t, "no repository returned", l.mismatch(nil))
	assert.Equal(t, "repository ID 8 != lease 7", l.mismatch(&forge.Repository{ID: 8}))
	assert.Equal(t, "description nonce mismatch", l.mismatch(&forge.Repository{Description: "theirs"}))
}
