package security

import (
	"strings"
	"unicode/utf8"
)

// EntityTextFilterVersion identifies the content-safety pipeline that
// [FilterEntityText] applies. A normalized-entity document records it as its
// host-only `view.filter_version`. Any change to the pipeline's steps, their
// order, or the detectors' patterns and output requires a new version.
const EntityTextFilterVersion = "fullsend-entity-text/v2"

// Byte bounds for filtered entity text, applied after the complete source has
// been filtered.
const (
	// MaxEntityTitleBytes bounds a filtered entity title, a source-derived
	// display string.
	MaxEntityTitleBytes = 1024
	// MaxEntityTextBytes bounds the filtered text of a body, comment, or
	// review record.
	MaxEntityTextBytes = 65536
	// maxEntitySourceBytes is the pre-decode acquisition cap. A larger
	// source is not decoded or filtered.
	maxEntitySourceBytes = 1 << 20
)

// TextStatus classifies the outcome of [FilterEntityText].
type TextStatus int

// Filter outcomes. Only TextAccepted carries text.
const (
	// TextAccepted: the complete source passed the pipeline and the filtered
	// value fits its bound.
	TextAccepted TextStatus = iota + 1
	// TextRejected: the source cannot be represented safely (it is not
	// valid UTF-8, or the prompt-injection scan rejected it).
	TextRejected
	// TextOversized: the source exceeds the acquisition cap, or the filtered
	// value exceeds its bound. No prefix is returned.
	TextOversized
)

// FilteredText is the result of [FilterEntityText].
type FilteredText struct {
	Status TextStatus
	// Text is the complete filtered value when Status is TextAccepted, and
	// empty otherwise. An empty accepted value is valid.
	Text string
	// Modified reports that Unicode normalization or redaction changed the
	// normalized source.
	Modified bool
	// Reason explains a rejection or an oversized source for host
	// diagnostics. It never contains source text.
	Reason string
}

// FilterEntityText applies the versioned content-safety pipeline
// ([EntityTextFilterVersion]) to the complete source of one entity text field
// (normalized-entity v1 "Filtered text", entity-context-snapshot v1
// "Canonical bytes"):
//
//  1. reject a source over the acquisition cap without decoding it, reject
//     invalid UTF-8, normalize CRLF and CR line endings to LF, and apply the
//     Unicode safety normalizer;
//  2. redact secrets from the complete normalized source;
//  3. scan the complete redacted source for prompt injection, rejecting any
//     match;
//  4. reject a filtered value longer than bound bytes.
//
// The value is never truncated, so CEL never sees a filtered prefix bound as
// a complete string. Command tokens must be derived from the returned text.
func FilterEntityText(source string, bound int) FilteredText {
	if len(source) > maxEntitySourceBytes {
		return FilteredText{Status: TextOversized, Reason: "source exceeds the acquisition cap"}
	}
	if !utf8.ValidString(source) {
		return FilteredText{Status: TextRejected, Reason: "source is not valid UTF-8"}
	}
	normalized := strings.ReplaceAll(source, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	// The normalizer always returns its output, which is empty when it
	// stripped every character; the redactor returns an empty string when
	// it changed nothing (a redaction always leaves a mask).
	current := NewUnicodeNormalizer().Scan(normalized).Sanitized
	if r := NewSecretRedactor().Scan(current); r.Sanitized != "" {
		current = r.Sanitized
	}
	if r := NewContextInjectionScanner().Scan(current); !r.Safe {
		names := make([]string, 0, len(r.Findings))
		for _, f := range r.Findings {
			names = append(names, f.Name)
		}
		return FilteredText{Status: TextRejected, Reason: "prompt injection: " + strings.Join(names, ", ")}
	}
	if len(current) > bound {
		return FilteredText{Status: TextOversized, Reason: "filtered text exceeds its bound"}
	}
	return FilteredText{Status: TextAccepted, Text: current, Modified: current != normalized}
}
