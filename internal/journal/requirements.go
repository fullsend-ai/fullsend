package journal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
)

// Requirement binds a mutation to another record's currently admitted inputs
// and exact state. Both records travel in the same whole-document conditional
// write, so they share its guarantee and its limit: where that write is not
// atomic, as on GitLab, only the external writer lock excludes races.
type Requirement struct {
	ID      string
	Binding string
	// DataDigest is computed by RecordDataDigest.
	DataDigest string
}

// dataDigest matches a lower-case hex SHA-256, the form Requirement.DataDigest takes.
var dataDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type requiredBackend struct {
	Backend
	requirement Requirement
}

// RequireRecord returns an engine whose mutations require the observed parent
// admission. Reads remain available for recovery when the parent has changed.
func (e *Engine) RequireRecord(r Requirement) (*Engine, error) {
	if e == nil || e.backend == nil || !identity.MatchString(r.ID) || r.Binding == "" || !dataDigest.MatchString(r.DataDigest) {
		return nil, ErrBinding
	}
	return New(&requiredBackend{Backend: e.backend, requirement: r}, e.clock), nil
}

func (b *requiredBackend) CompareAndSwap(ctx context.Context, rev string, d Document) (string, error) {
	if err := b.validateMutation(d); err != nil {
		return "", err
	}
	return b.Backend.CompareAndSwap(ctx, rev, d)
}

func (b *requiredBackend) validateMutation(d Document) error {
	r, ok := d.Records[b.requirement.ID]
	if !ok || r.Binding != b.requirement.Binding {
		return ErrBinding
	}
	digest, err := RecordDataDigest(r.Data)
	if err != nil {
		return err
	}
	if digest != b.requirement.DataDigest {
		return ErrBinding
	}
	if parent, ok := b.Backend.(interface{ validateMutation(Document) error }); ok {
		return parent.validateMutation(d)
	}
	return nil
}

// RecordDataDigest hashes the compact, HTML-escaped encoding/json representation
// of record data, preserving object key order and number spellings. Consumers
// should use the CLI metadata envelope rather than reserialize decoded JSON.
// Malformed record data returns ErrIntegrity; a valid parent whose digest differs
// from its required inputs is rejected separately with ErrBinding.
func RecordDataDigest(data json.RawMessage) (string, error) {
	encoded, err := json.Marshal(data)
	if err != nil {
		return "", ErrIntegrity
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
