package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/journal"
	"github.com/fullsend-ai/fullsend/internal/journalhost"
	"github.com/stretchr/testify/require"
)

func journalCommandFixture(t *testing.T) (*journal.Engine, *journal.ForgeBackend, journalHostOpener) {
	t.Helper()
	fc := forge.NewFakeClient()
	fc.BranchRefs["o/r/journal"] = "head"
	backend, err := journal.NewForgeBackend(fc, journal.Location{Owner: "o", Repo: "r", Branch: "journal", Path: "state.json"}, func(context.Context, journal.Location, string) error { return nil })
	require.NoError(t, err)
	engine := journal.New(backend, nil)
	opener := func(func(string) string) (*journal.Engine, *journal.ForgeBackend, error) { return engine, backend, nil }
	return engine, backend, opener
}
func runJournal(t *testing.T, opener journalHostOpener, input string, args ...string) (string, error) {
	t.Helper()
	cmd := newJournalCmdWithHost(opener)
	// Match the production root command when testing machine-readable output.
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return output.String(), err
}
func TestJournalCLIDurableLifecycle(t *testing.T) {
	engine, _, opener := journalCommandFixture(t)
	output, err := runJournal(t, opener, "", "initialize")
	require.NoError(t, err)
	require.Contains(t, output, `"initialized":true`)
	_, err = runJournal(t, opener, `{"targets":["main","release"]}`, "admit", "--id", "case", "--binding", "source-sha")
	require.NoError(t, err)
	output, err = runJournal(t, opener, "", "claim", "--id", "case", "--owner", "host")
	require.NoError(t, err)
	var lease journal.Lease
	require.NoError(t, json.Unmarshal([]byte(output), &lease))
	require.Equal(t, "host", lease.Owner)
	flags := []string{"--id", "case", "--owner", lease.Owner, "--generation", fmt.Sprint(lease.Generation)}
	call := func(input, action string, extra ...string) (string, error) {
		args := append([]string{action}, flags...)
		return runJournal(t, opener, input, append(args, extra...)...)
	}
	_, err = call("", "intent", "--effect-id", "dispatch-1", "--kind", "dispatch", "--binding", "request-sha")
	require.NoError(t, err)
	_, err = call("", "effect", "--effect-id", "dispatch-1", "--status", "in_flight")
	require.NoError(t, err)
	_, err = call("", "effect", "--effect-id", "dispatch-1", "--status", "ambiguous")
	require.NoError(t, err)
	_, err = call(`{"run":"run-1"}`, "effect", "--effect-id", "dispatch-1", "--status", "confirmed")
	require.NoError(t, err)
	_, err = call("", "spend", "--counter", "attempts", "--limit", "1")
	require.NoError(t, err)
	_, err = call("", "spend", "--counter", "attempts", "--limit", "1")
	require.ErrorIs(t, err, journal.ErrBudget)
	_, err = call(`{"targets":["main","release"],"checked":true}`, "update")
	require.NoError(t, err)
	_, err = call(`{"targets":["main","release"],"checked":true}`, "rebind", "--binding", "source-sha-2")
	require.NoError(t, err)
	_, err = call("", "renew", "--ttl", "10m")
	require.NoError(t, err)
	output, err = runJournal(t, opener, "", "read", "--id", "case")
	require.NoError(t, err)
	require.Contains(t, output, `"confirmed"`)
	require.Contains(t, output, `"checked":true`)
	_, err = call("", "release")
	require.NoError(t, err)
	record, err := engine.Read(context.Background(), "case")
	require.NoError(t, err)
	require.Empty(t, record.Lease.Owner)
	require.Equal(t, uint64(1), record.Counters["attempts"])
	require.Equal(t, "source-sha-2", record.Binding)
	require.Equal(t, "confirmed", record.Effects["dispatch-1"].Status)
}
func TestJournalCLIRenewWithoutTTLKeepsLongerLease(t *testing.T) {
	_, backend, opener := journalCommandFixture(t)
	require.NoError(t, backend.Initialize(context.Background()))
	_, err := runJournal(t, opener, `{}`, "admit", "--id", "case", "--binding", "sha")
	require.NoError(t, err)
	output, err := runJournal(t, opener, "", "claim", "--id", "case", "--owner", "host", "--ttl", "1h")
	require.NoError(t, err)
	var claimed journal.Lease
	require.NoError(t, json.Unmarshal([]byte(output), &claimed))
	flags := []string{"--id", "case", "--owner", claimed.Owner, "--generation", fmt.Sprint(claimed.Generation)}

	// --ttl falls back to 5m here, which must not cut the claimed hour short.
	output, err = runJournal(t, opener, "", append([]string{"renew"}, flags...)...)
	require.NoError(t, err)
	var kept journal.Lease
	require.NoError(t, json.Unmarshal([]byte(output), &kept))
	require.True(t, kept.ExpiresAt.Equal(claimed.ExpiresAt), "renew without --ttl moved the expiry from %s to %s", claimed.ExpiresAt, kept.ExpiresAt)

	output, err = runJournal(t, opener, "", append([]string{"renew", "--ttl", "2h"}, flags...)...)
	require.NoError(t, err)
	var extended journal.Lease
	require.NoError(t, json.Unmarshal([]byte(output), &extended))
	require.True(t, extended.ExpiresAt.After(claimed.ExpiresAt))
}
func TestJournalCLIRejectsMalformedAndUnownedOperations(t *testing.T) {
	_, backend, opener := journalCommandFixture(t)
	require.NoError(t, backend.Initialize(context.Background()))
	for _, args := range [][]string{{"unknown"}, {"read"}, {"rebind", "--id", "case", "--binding", "sha-2"}, {"admit", "--id", "case", "--binding", "sha"}, {"effect", "--id", "case", "--status", "confirmed"}} {
		_, err := runJournal(t, opener, "bad json", args...)
		require.Error(t, err)
	}
	_, err := runJournal(t, opener, `{}`, "admit", "--id", "case", "--binding", "sha")
	require.NoError(t, err)
	_, err = runJournal(t, opener, "", "spend", "--id", "case", "--owner", "wrong", "--generation", "1", "--counter", "attempts", "--limit", "1")
	require.ErrorIs(t, err, journal.ErrOwnership)
	_, err = runJournal(t, opener, "{", "admit", "--id", "case", "--binding", "sha")
	require.EqualError(t, err, "bounded JSON input required")
	opener = func(func(string) string) (*journal.Engine, *journal.ForgeBackend, error) {
		return nil, nil, errors.New("transport leaked token-secret")
	}
	_, err = runJournal(t, opener, "", "read", "--id", "case")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "token-secret")
}

type journalBrokenReader struct{}

func (journalBrokenReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func TestJournalJSONBoundsAndSanitizedErrors(t *testing.T) {
	for _, r := range []io.Reader{strings.NewReader("{"), strings.NewReader(strings.Repeat("x", journal.MaxDocumentBytes+1)), journalBrokenReader{}} {
		_, err := readJournalJSON(r)
		require.Error(t, err)
	}
	valid, err := readJournalJSON(strings.NewReader(`{"a":1}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"a":1}`, string(valid))
	for _, sentinel := range []error{journal.ErrConflict, journal.ErrIntegrity, journal.ErrOwnership, journal.ErrBinding, journal.ErrNotFound, journal.ErrTransition, journal.ErrBudget, context.Canceled, context.DeadlineExceeded} {
		require.ErrorIs(t, sanitizeJournalError(fmt.Errorf("token-secret: %w", sentinel)), sentinel)
	}
	require.NotContains(t, sanitizeJournalError(errors.New("token-secret")).Error(), "token-secret")
}

func TestJournalCLIParentPredicatesRejectStaleEffect(t *testing.T) {
	e, b, opener := journalCommandFixture(t)
	ctx := context.Background()
	require.NoError(t, b.Initialize(ctx))
	_, err := e.Admit(ctx, "parent", "manifest", json.RawMessage(`{ "state": "admitted", "html": "<&>" }`))
	require.NoError(t, err)
	output, err := runJournal(t, opener, "", "read", "--id", "parent")
	require.NoError(t, err)
	var parent journal.Record
	require.NoError(t, json.Unmarshal([]byte(output), &parent))
	sum := sha256.Sum256(parent.Data)
	flags := []string{"--require-record", "parent", "--require-binding", "manifest", "--require-data-digest", hex.EncodeToString(sum[:])}
	_, err = runJournal(t, opener, `{}`, append([]string{"admit", "--id", "child", "--binding", "plan"}, flags...)...)
	require.NoError(t, err)
	lease, err := e.Claim(ctx, "child", "worker", time.Minute)
	require.NoError(t, err)
	args := append([]string{"intent", "--id", "child", "--owner", "worker", "--generation", fmt.Sprint(lease.Generation), "--effect-id", "publish", "--kind", "pr", "--binding", "approved"}, flags...)
	_, err = runJournal(t, opener, "", args...)
	require.NoError(t, err)
	parentLease, err := e.Claim(ctx, "parent", "controller", time.Minute)
	require.NoError(t, err)
	_, err = e.Update(ctx, "parent", parentLease, func(r *journal.Record) error { r.Data = json.RawMessage(`{"state":"revoked"}`); return nil })
	require.NoError(t, err)
	_, err = runJournal(t, opener, "", append([]string{"effect", "--id", "child", "--owner", "worker", "--generation", fmt.Sprint(lease.Generation), "--effect-id", "publish", "--status", "in_flight"}, flags...)...)
	require.ErrorIs(t, err, journal.ErrBinding)
	child, err := e.Read(ctx, "child")
	require.NoError(t, err)
	require.Equal(t, "intended", child.Effects["publish"].Status)
	// Read remains available, while malformed/partial/self requirements fail closed.
	_, err = runJournal(t, opener, "", append([]string{"read", "--id", "child"}, flags...)...)
	require.NoError(t, err)
	for _, a := range [][]string{{"initialize", "--require-record", "parent"}, {"read", "--id", "parent", "--require-record", "parent"}, {"read", "--id", "child", "--require-binding", "manifest"}} {
		_, err = runJournal(t, opener, "", a...)
		require.ErrorIs(t, err, journal.ErrBinding)
	}
}

func TestJournalCLISafeOperatorGuidance(t *testing.T) {
	opener := func(func(string) string) (*journal.Engine, *journal.ForgeBackend, error) {
		_, err := journalhost.Load(func(string) string { return "" })
		return nil, nil, fmt.Errorf("sensitive context: %w", err)
	}
	_, err := runJournal(t, opener, "", "initialize")
	require.EqualError(t, err, "protected journal profile required")

	opener = func(func(string) string) (*journal.Engine, *journal.ForgeBackend, error) {
		return nil, nil, errors.New("protected journal profile required: sensitive context")
	}
	_, err = runJournal(t, opener, "", "initialize")
	require.EqualError(t, err, "journal operation failed; inspect control repository and connection permissions")
}

func TestJournalCLIMissingStorageGuidance(t *testing.T) {
	_, _, opener := journalCommandFixture(t)
	_, err := runJournal(t, opener, "", "read", "--id", "case")
	require.EqualError(t, err, "journal not initialized; inspect control storage before initializing or recovering missing state")
	fc := forge.NewFakeClient()
	backend, err := journal.NewForgeBackend(fc, journal.Location{Owner: "o", Repo: "r", Branch: "journal", Path: "state.json"}, func(context.Context, journal.Location, string) error { return nil })
	require.NoError(t, err)
	opener = func(func(string) string) (*journal.Engine, *journal.ForgeBackend, error) {
		return journal.New(backend, nil), backend, nil
	}
	_, err = runJournal(t, opener, "", "initialize")
	require.EqualError(t, err, "journal control branch missing; provision the protected branch before initialization")
}

func TestJournalCLIReadMetadata(t *testing.T) {
	e, b, opener := journalCommandFixture(t)
	ctx := context.Background()
	require.NoError(t, b.Initialize(ctx))
	for i, data := range []string{`{ "z":1e+03,"a":-0,"html":"<&>","escaped":"\u003c" }`, `[1.00,1E-2,null]`} {
		id := fmt.Sprintf("parent-%d", i)
		_, err := e.Admit(ctx, id, "manifest", json.RawMessage(data))
		require.NoError(t, err)
		ordinary, err := runJournal(t, opener, "", "read", "--id", id)
		require.NoError(t, err)
		output, err := runJournal(t, opener, "", "read", "--id", id, "--with-metadata")
		require.NoError(t, err)
		var envelope struct {
			Record     json.RawMessage `json:"record"`
			DataDigest string          `json:"data_digest"`
		}
		require.NoError(t, json.Unmarshal([]byte(output), &envelope))
		require.JSONEq(t, ordinary, string(envelope.Record))
		var record journal.Record
		require.NoError(t, json.Unmarshal(envelope.Record, &record))
		// These are CLI output bytes, not original storage bytes: the
		// encoder has already applied the same compact/HTML-escaped form.
		canonical, err := json.Marshal(record.Data)
		require.NoError(t, err)
		require.Equal(t, canonical, []byte(record.Data))
		sum := sha256.Sum256(record.Data)
		require.Equal(t, hex.EncodeToString(sum[:]), envelope.DataDigest)
		_, err = runJournal(t, opener, `{}`, "admit", "--id", fmt.Sprintf("child-%d", i), "--binding", "plan", "--require-record", id, "--require-binding", "manifest", "--require-data-digest", envelope.DataDigest)
		require.NoError(t, err)
	}
	for _, action := range []string{"initialize", "admit", "claim", "renew", "release", "update", "rebind", "intent", "effect", "spend"} {
		_, err := runJournal(t, opener, "", action, "--id", "parent-0", "--with-metadata")
		require.EqualError(t, err, "--with-metadata requires read", action)
	}
}

// Completion is generated from Cobra's registered flags, without opening the
// protected journal host or requiring credentials.
func TestJournalMetadataCompletion(t *testing.T) {
	root := newRootCmd()
	registered, _, err := root.Find([]string{"journal"})
	require.NoError(t, err)
	flag := registered.Flags().Lookup("with-metadata")
	require.NotNil(t, flag)
	require.False(t, flag.Hidden)
	require.Equal(t, "bool", flag.Value.Type())
	require.Equal(t, "false", flag.DefValue)

	root.RemoveCommand(registered)
	root.AddCommand(newJournalCmdWithHost(func(func(string) string) (*journal.Engine, *journal.ForgeBackend, error) {
		t.Fatal("completion opened protected journal host")
		return nil, nil, nil
	}))
	var output, diagnostics bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&diagnostics)
	root.SetArgs([]string{"__complete", "journal", "read", "--with-"})
	require.NoError(t, root.Execute())
	require.Contains(t, output.String(), "--with-metadata")

	var bash bytes.Buffer
	require.NoError(t, root.GenBashCompletion(&bash))
	require.Contains(t, bash.String(), "--with-metadata")
}

type corruptJournalReadBackend struct {
	writes int
}

func (b *corruptJournalReadBackend) Load(context.Context) (journal.Document, string, error) {
	return journal.Document{SchemaVersion: 1, Records: map[string]journal.Record{
		"parent": {ID: "parent", Binding: "inputs", Data: json.RawMessage(`{`),
			Counters: map[string]uint64{}, Effects: map[string]journal.Effect{}},
	}}, "revision", nil
}

func (b *corruptJournalReadBackend) CompareAndSwap(context.Context, string, journal.Document) (string, error) {
	b.writes++
	return "", errors.New("unexpected write")
}

func TestJournalReadRejectsCorruptDataBeforeMetadata(t *testing.T) {
	for _, metadata := range []bool{false, true} {
		t.Run(fmt.Sprintf("metadata=%t", metadata), func(t *testing.T) {
			backend := &corruptJournalReadBackend{}
			opener := func(func(string) string) (*journal.Engine, *journal.ForgeBackend, error) {
				return journal.New(backend, nil), nil, nil
			}
			args := []string{"read", "--id", "parent"}
			if metadata {
				args = append(args, "--with-metadata")
			}
			output, err := runJournal(t, opener, "", args...)
			require.ErrorIs(t, err, journal.ErrIntegrity)
			require.Empty(t, output)
			require.Zero(t, backend.writes)
		})
	}
}
