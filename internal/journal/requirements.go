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
	// DataDigest hashes json.Marshal(record.Data), matching CLI JSON output.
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
	// Match the compact, HTML-escaped RawMessage representation emitted by
	// encoding/json (including the CLI), independent of document indentation.
	data, err := json.Marshal(r.Data)
	if err != nil {
		return ErrBinding
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != b.requirement.DataDigest {
		return ErrBinding
	}
	if parent, ok := b.Backend.(interface{ validateMutation(Document) error }); ok {
		return parent.validateMutation(d)
	}
	return nil
}
