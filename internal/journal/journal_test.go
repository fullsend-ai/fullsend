package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T) (*Engine, *ForgeBackend, *forge.FakeClient, *time.Time) {
	t.Helper()
	fc := forge.NewFakeClient()
	fc.BranchRefs["o/r/state"] = "head"
	b, err := NewForgeBackend(fc, Location{"o", "r", "state", "journal.json"}, func(context.Context, Location, string) error { return nil })
	require.NoError(t, err)
	require.NoError(t, b.Initialize(context.Background()))
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	return New(b, func() time.Time { return now }), b, fc, &now
}
func admitted(t *testing.T, e *Engine) Lease {
	t.Helper()
	_, err := e.Admit(context.Background(), "case-1", "binding-1", json.RawMessage(`{"required":["a","b"]}`))
	require.NoError(t, err)
	l, err := e.Claim(context.Background(), "case-1", "host-1", time.Minute)
	require.NoError(t, err)
	return l
}

func TestAdmissionOwnershipAndRestart(t *testing.T) {
	ctx := context.Background()
	e, b, _, now := fixture(t)
	l := admitted(t, e)
	t.Run("idempotent admission and exclusive claim", func(t *testing.T) {
		r, err := e.Admit(ctx, "case-1", "binding-1", json.RawMessage(`{}`))
		require.NoError(t, err)
		require.Contains(t, string(r.Data), "required")
		_, err = e.Admit(ctx, "case-1", "different", json.RawMessage(`{}`))
		require.ErrorIs(t, err, ErrBinding)
		_, err = e.Claim(ctx, "case-1", "host-2", time.Minute)
		require.ErrorIs(t, err, ErrOwnership)
	})
	_, err := e.Spend(ctx, "case-1", l, "attempts-a", 2)
	require.NoError(t, err)
	*now = now.Add(2 * time.Minute)
	replacement := New(b, func() time.Time { return *now })
	l2, err := replacement.Claim(ctx, "case-1", "host-2", time.Minute)
	require.NoError(t, err)
	require.Greater(t, l2.Generation, l.Generation)
	_, err = e.Spend(ctx, "case-1", l, "attempts-a", 2)
	require.ErrorIs(t, err, ErrOwnership)
	r, err := replacement.Rebind(ctx, "case-1", l2, "binding-2", json.RawMessage(`{"required":["a","b","c"]}`))
	require.NoError(t, err)
	require.Equal(t, uint64(1), r.Counters["attempts-a"])
	_, err = replacement.Spend(ctx, "case-1", l2, "attempts-a", 2)
	require.NoError(t, err)
	_, err = replacement.Spend(ctx, "case-1", l2, "attempts-a", 2)
	require.ErrorIs(t, err, ErrBudget)
	renewed, err := replacement.Renew(ctx, "case-1", l2, time.Hour)
	require.NoError(t, err)
	require.True(t, renewed.ExpiresAt.After(l2.ExpiresAt))
	require.NoError(t, replacement.Release(ctx, "case-1", renewed))
	require.ErrorIs(t, replacement.Release(ctx, "case-1", renewed), ErrOwnership)
	l3, err := replacement.Claim(ctx, "case-1", "host-3", time.Minute)
	require.NoError(t, err)
	require.Greater(t, l3.Generation, l2.Generation)
}

// countingBackend counts conditional writes, so a test can show that a no-op
// path wrote nothing.
type countingBackend struct {
	Backend
	writes int
}

func (b *countingBackend) CompareAndSwap(ctx context.Context, rev string, d Document) (string, error) {
	b.writes++
	return b.Backend.CompareAndSwap(ctx, rev, d)
}

func TestRenewNeverShortensLease(t *testing.T) {
	ctx := context.Background()
	// claimed returns a fresh journal with a one-hour lease on case-1, so each
	// case below stands on its own.
	claimed := func(t *testing.T) (*Engine, *countingBackend, Lease, *time.Time) {
		t.Helper()
		_, b, _, now := fixture(t)
		counted := &countingBackend{Backend: b}
		e := New(counted, func() time.Time { return *now })
		_, err := e.Admit(ctx, "case-1", "binding-1", json.RawMessage(`{}`))
		require.NoError(t, err)
		lease, err := e.Claim(ctx, "case-1", "host-1", time.Hour)
		require.NoError(t, err)
		return e, counted, lease, now
	}

	t.Run("a shorter renewal keeps the longer lease and writes nothing", func(t *testing.T) {
		e, counted, lease, _ := claimed(t)
		before := counted.writes
		// Like the CLI, pass only owner and generation: the expiry returned
		// must be the stored one, not the caller's.
		kept, err := e.Renew(ctx, "case-1", Lease{Owner: lease.Owner, Generation: lease.Generation}, 5*time.Minute)
		require.NoError(t, err)
		require.Equal(t, lease.Owner, kept.Owner)
		require.Equal(t, lease.Generation, kept.Generation)
		require.True(t, kept.ExpiresAt.Equal(lease.ExpiresAt), "expiry moved from %s to %s", lease.ExpiresAt, kept.ExpiresAt)
		require.Equal(t, before, counted.writes)
		stored, err := e.Read(ctx, "case-1")
		require.NoError(t, err)
		require.True(t, stored.Lease.ExpiresAt.Equal(lease.ExpiresAt))
	})
	t.Run("a renewal that ends at the current expiry writes nothing", func(t *testing.T) {
		e, counted, lease, _ := claimed(t)
		before := counted.writes
		kept, err := e.Renew(ctx, "case-1", lease, time.Hour)
		require.NoError(t, err)
		require.True(t, kept.ExpiresAt.Equal(lease.ExpiresAt))
		require.Equal(t, before, counted.writes)
	})
	t.Run("a longer renewal extends the lease", func(t *testing.T) {
		e, counted, lease, now := claimed(t)
		before := counted.writes
		extended, err := e.Renew(ctx, "case-1", lease, 2*time.Hour)
		require.NoError(t, err)
		require.True(t, extended.ExpiresAt.Equal(now.Add(2*time.Hour)))
		require.Equal(t, before+1, counted.writes)
		stored, err := e.Read(ctx, "case-1")
		require.NoError(t, err)
		require.True(t, stored.Lease.ExpiresAt.Equal(extended.ExpiresAt))
	})
	t.Run("a short renewal extends a lease that is about to end", func(t *testing.T) {
		e, _, lease, now := claimed(t)
		*now = now.Add(58 * time.Minute)
		extended, err := e.Renew(ctx, "case-1", lease, 5*time.Minute)
		require.NoError(t, err)
		require.True(t, extended.ExpiresAt.Equal(now.Add(5*time.Minute)))
	})
	t.Run("a shorter renewal gives another owner or an old generation nothing", func(t *testing.T) {
		e, counted, lease, _ := claimed(t)
		before := counted.writes
		for _, other := range []Lease{
			{Owner: "host-2", Generation: lease.Generation},
			{Owner: lease.Owner, Generation: lease.Generation - 1},
			{Generation: lease.Generation},
		} {
			got, err := e.Renew(ctx, "case-1", other, 5*time.Minute)
			require.ErrorIs(t, err, ErrOwnership)
			require.Equal(t, Lease{}, got)
		}
		require.Equal(t, before, counted.writes)
	})
	t.Run("an expired lease cannot be renewed", func(t *testing.T) {
		e, _, lease, now := claimed(t)
		*now = now.Add(time.Hour)
		_, err := e.Renew(ctx, "case-1", lease, 2*time.Hour)
		require.ErrorIs(t, err, ErrOwnership)
	})
}
func TestEffectRecoveryAndImmutableReceipts(t *testing.T) {
	ctx := context.Background()
	e, b, _, _ := fixture(t)
	l := admitted(t, e)
	effect := Effect{ID: "create-a", Kind: "jira-create", Binding: "request-sha"}
	_, err := e.Intent(ctx, "case-1", l, effect)
	require.NoError(t, err)
	_, err = e.Intent(ctx, "case-1", l, effect)
	require.NoError(t, err)
	_, err = e.Intent(ctx, "case-1", l, Effect{ID: effect.ID, Kind: effect.Kind, Binding: "other"})
	require.ErrorIs(t, err, ErrBinding)
	_, err = e.Effect(ctx, "case-1", l, effect.ID, EffectInFlight, nil)
	require.NoError(t, err)
	_, err = e.Effect(ctx, "case-1", l, effect.ID, EffectInFlight, nil)
	require.ErrorIs(t, err, ErrTransition)
	// New host process reads the durable pre-write checkpoint even without cleanup.
	restarted := New(b, nil)
	r, err := restarted.Read(ctx, "case-1")
	require.NoError(t, err)
	require.Equal(t, EffectInFlight, r.Effects[effect.ID].Status)
	_, err = e.Effect(ctx, "case-1", l, effect.ID, EffectAmbiguous, nil)
	require.NoError(t, err)
	_, err = e.Effect(ctx, "case-1", l, effect.ID, EffectIntended, nil)
	require.ErrorIs(t, err, ErrTransition)
	_, err = e.Effect(ctx, "case-1", l, effect.ID, EffectConfirmed, json.RawMessage(`{"issue":"TEST-1"}`))
	require.NoError(t, err)
	_, err = e.Effect(ctx, "case-1", l, effect.ID, EffectConfirmed, json.RawMessage(`{"issue":"TEST-2"}`))
	require.ErrorIs(t, err, ErrTransition)
	_, err = e.Rebind(ctx, "case-1", l, "binding-2", json.RawMessage(`{}`))
	require.NoError(t, err)
	r, err = e.Read(ctx, "case-1")
	require.NoError(t, err)
	require.Equal(t, EffectConfirmed, r.Effects[effect.ID].Status)
}
func TestVerifiedReuseMayConfirmWithoutPost(t *testing.T) {
	ctx := context.Background()
	e, _, _, _ := fixture(t)
	l := admitted(t, e)
	_, err := e.Intent(ctx, "case-1", l, Effect{ID: "reuse", Kind: "tracker", Binding: "sha"})
	require.NoError(t, err)
	_, err = e.Effect(ctx, "case-1", l, "reuse", EffectConfirmed, json.RawMessage(`{"issue":"TEST-1"}`))
	require.NoError(t, err)
}
func TestIllegalTransactions(t *testing.T) {
	ctx := context.Background()
	e, _, _, now := fixture(t)
	l := admitted(t, e)
	_, err := e.Spend(ctx, "case-1", l, "attempts", 1)
	require.NoError(t, err)
	tests := []func(*Record) error{
		func(r *Record) error { r.ID = "other"; return nil }, func(r *Record) error { r.Binding = "other"; return nil }, func(r *Record) error { r.Generation++; return nil }, func(r *Record) error { r.Lease.Owner = "other"; return nil }, func(r *Record) error { r.Counters["attempts"] = 0; return nil }, func(r *Record) error {
			r.Effects["x"] = Effect{ID: "x", Kind: "create", Binding: "sha", Status: EffectConfirmed, Receipt: json.RawMessage(`{}`)}
			return nil
		}, func(r *Record) error { r.Data = json.RawMessage(`bad`); return nil },
	}
	for _, change := range tests {
		_, err = e.Update(ctx, "case-1", l, change)
		require.Error(t, err)
	}
	_, err = e.Update(ctx, "case-1", l, nil)
	require.ErrorIs(t, err, ErrTransition)
	_, err = e.Update(ctx, "case-1", l, func(*Record) error { return ErrBudget })
	require.ErrorIs(t, err, ErrBudget)
	_, err = e.Update(ctx, "case-1", l, func(*Record) error { *now = now.Add(time.Hour); return nil })
	require.ErrorIs(t, err, ErrOwnership)
}
func TestCASOnlyOneConcurrentTransitionWins(t *testing.T) {
	ctx := context.Background()
	e, _, _, _ := fixture(t)
	l := admitted(t, e)
	var arrived atomic.Int32
	ready := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, err := e.Update(ctx, "case-1", l, func(r *Record) error {
				if arrived.Add(1) == 2 {
					close(ready)
				}
				<-ready
				r.Counters["attempts"]++
				return nil
			})
			results <- err
		})
	}
	wg.Wait()
	close(results)
	successes, conflicts := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 1, conflicts)
	r, err := e.Read(ctx, "case-1")
	require.NoError(t, err)
	require.Equal(t, uint64(1), r.Counters["attempts"])
}
func TestStrictDocumentIntegrity(t *testing.T) {
	original, err := Encode(Empty())
	require.NoError(t, err)
	_, err = Decode(original)
	require.NoError(t, err)
	for _, raw := range [][]byte{[]byte(`{}`), []byte(`null`), []byte(`{"schema_version":1,"schema_version":1,"records":{},"checksum":"x"}`), append(append([]byte{}, original...), []byte(` {}`)...), []byte(strings.Replace(string(original), `"schema_version": 1`, `"schema_version": 2`, 1)), []byte(strings.Replace(string(original), `"records": {}`, `"unknown":{},"records": {}`, 1)), []byte(strings.Repeat("x", MaxDocumentBytes+1))} {
		_, err = Decode(raw)
		require.ErrorIs(t, err, ErrIntegrity)
	}
	_, err = Encode(Document{SchemaVersion: 1})
	require.ErrorIs(t, err, ErrIntegrity)
	d := Empty()
	d.Records["a"] = Record{ID: "a", Binding: "x", Data: json.RawMessage(`{}`), Counters: map[string]uint64{}, Effects: map[string]Effect{"e": {ID: "e", Kind: "k", Binding: "x", Status: EffectConfirmed}}}
	_, err = Encode(d)
	require.ErrorIs(t, err, ErrIntegrity)
}
func TestInvalidArgumentsAndMissingRecords(t *testing.T) {
	ctx := context.Background()
	e, _, _, _ := fixture(t)
	t.Run("read missing record", func(t *testing.T) {
		_, err := e.Read(ctx, "missing")
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("invalid admission", func(t *testing.T) {
		for _, id := range []string{"", "../x"} {
			_, err := e.Admit(ctx, id, "b", json.RawMessage(`{}`))
			require.Error(t, err)
		}
		_, err := e.Admit(ctx, "case", "", json.RawMessage(`{}`))
		require.Error(t, err)
	})
	t.Run("claim missing record", func(t *testing.T) {
		_, err := e.Claim(ctx, "missing", "host", time.Minute)
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("invalid TTL", func(t *testing.T) {
		for _, ttl := range []time.Duration{0, 25 * time.Hour} {
			_, err := e.Claim(ctx, "missing", "host", ttl)
			require.ErrorIs(t, err, ErrOwnership)
			_, err = e.Renew(ctx, "missing", Lease{}, ttl)
			require.ErrorIs(t, err, ErrOwnership)
		}
	})
	t.Run("missing record mutations", func(t *testing.T) {
		_, err := e.Update(ctx, "missing", Lease{}, func(*Record) error { return nil })
		require.ErrorIs(t, err, ErrNotFound)
		_, err = e.Rebind(ctx, "missing", Lease{}, "new", json.RawMessage(`{}`))
		require.ErrorIs(t, err, ErrNotFound)
		_, err = e.Rebind(ctx, "missing", Lease{}, "", nil)
		require.ErrorIs(t, err, ErrBinding)
		require.ErrorIs(t, e.Release(ctx, "missing", Lease{}), ErrNotFound)
		_, err = e.Renew(ctx, "missing", Lease{}, time.Minute)
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("missing backend", func(t *testing.T) {
		_, err := New(nil, nil).Read(ctx, "missing")
		require.ErrorIs(t, err, ErrIntegrity)
	})
}

func TestDuplicatePayloadKeysRejectedBeforeWriting(t *testing.T) {
	ctx := context.Background()
	engine, _, _, _ := fixture(t)
	_, err := engine.Admit(ctx, "bad", "binding", json.RawMessage(`{"owner":"a","owner":"b"}`))
	require.ErrorIs(t, err, ErrIntegrity)
	_, err = engine.Admit(ctx, "good", "binding", json.RawMessage(`{"nested":{"a":1}}`))
	require.NoError(t, err)
	_, err = engine.Read(ctx, "good")
	require.NoError(t, err)
}

func TestConfirmedEffectRequiresReceiptBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		receipt json.RawMessage
	}{
		{name: "missing"},
		{name: "null", receipt: json.RawMessage("null")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e, backend, _, _ := fixture(t)
			lease := admitted(t, e)
			_, err := e.Intent(ctx, "case-1", lease, Effect{ID: "publish", Kind: "pr", Binding: "approved", Status: EffectIntended})
			require.NoError(t, err)

			attempted := false
			guarded := New(&hookCAS{Backend: backend, hook: func() { attempted = true }}, e.clock)
			_, err = guarded.Effect(ctx, "case-1", lease, "publish", EffectConfirmed, tc.receipt)
			if !errors.Is(err, ErrIntegrity) || attempted {
				t.Fatalf("invalid receipt returned %v, write attempted: %t", err, attempted)
			}
		})
	}
}

func TestClaimRejectsGenerationOverflow(t *testing.T) {
	ctx := context.Background()
	e, backend, _, _ := fixture(t)
	d, rev, err := backend.Load(ctx)
	require.NoError(t, err)
	d.Records["max"] = Record{
		ID: "max", Binding: "binding", Generation: ^uint64(0),
		Data: json.RawMessage(`{}`), Counters: map[string]uint64{}, Effects: map[string]Effect{},
	}
	_, err = backend.CompareAndSwap(ctx, rev, d)
	require.NoError(t, err)
	_, err = e.Claim(ctx, "max", "worker", time.Minute)
	require.ErrorIs(t, err, ErrOwnership)
}

func TestJournalDocumentCardinality(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		add   func(Document, Record, string)
	}{
		{"records", 1000, func(d Document, r Record, id string) { r.ID = id; d.Records[id] = r }},
		{"counters", 256, func(_ Document, r Record, id string) { r.Counters[id] = 1 }},
		{"effects", 1000, func(_ Document, r Record, id string) {
			r.Effects[id] = Effect{ID: id, Kind: "publish", Binding: "approved", Status: EffectIntended}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Empty()
			r := Record{ID: "base", Binding: "binding", Data: json.RawMessage(`{}`), Counters: map[string]uint64{}, Effects: map[string]Effect{}}
			d.Records[r.ID] = r
			count := tc.limit
			if tc.name == "records" {
				count--
			}
			for i := range count {
				tc.add(d, r, fmt.Sprint(i))
			}
			require.NoError(t, validateDocument(d))
			tc.add(d, r, "extra")
			require.ErrorIs(t, validateDocument(d), ErrIntegrity)
		})
	}
}

func TestEffectRejectsUnknownIDAndPrematureReceipt(t *testing.T) {
	ctx := context.Background()
	e, _, _, _ := fixture(t)
	lease := admitted(t, e)
	t.Run("unknown effect", func(t *testing.T) {
		_, err := e.Effect(ctx, "case-1", lease, "missing", EffectInFlight, nil)
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("receipt before confirmation", func(t *testing.T) {
		_, err := e.Intent(ctx, "case-1", lease, Effect{ID: "publish", Kind: "pr", Binding: "approved"})
		require.NoError(t, err)
		_, err = e.Effect(ctx, "case-1", lease, "publish", EffectInFlight, json.RawMessage(`{}`))
		require.ErrorIs(t, err, ErrIntegrity)
	})
}

func TestCloneReturnsIntegrityError(t *testing.T) {
	if _, err := clone(json.RawMessage("invalid")); !errors.Is(err, ErrIntegrity) {
		t.Errorf("clone invalid JSON returned %v, want ErrIntegrity", err)
	}
	if _, err := clone(rejectCloneDecode{}); !errors.Is(err, ErrIntegrity) {
		t.Errorf("clone with decode failure returned %v, want ErrIntegrity", err)
	}
}

type rejectCloneDecode struct{}

func (*rejectCloneDecode) UnmarshalJSON([]byte) error {
	return errors.New("decode rejected")
}
