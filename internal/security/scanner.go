// Package security provides input sanitization and output scanning for
// fullsend's agent entrypoints. These scanners run at the boundaries:
//
//   - Input boundary: before untrusted text (issue bodies, PR descriptions,
//     code comments, context files) reaches agent processing
//   - Output boundary: before agent-generated text (PR comments, issue
//     comments) is posted via the forge API
//
// The scanners are adapted from Hermes Agent's production security controls,
// ported to Go for integration into fullsend's CLI entrypoints.
//
// See: experiments/hermes-security-patterns/ for the Python prototypes
// and evaluation results.
package security

// Finding represents a single security issue detected by a scanner.
type Finding struct {
	Scanner  string // "secret_redactor", "ssrf_validator", "context_injection", "unicode_normalizer"
	Name     string // pattern name or category
	Severity string // "critical", "high", "medium"
	Detail   string // human-readable description
	Position int    // byte offset in original text, -1 if N/A
}

// ScanResult holds the outcome of a security scan.
type ScanResult struct {
	Safe      bool
	Findings  []Finding
	Sanitized string // cleaned/redacted version of input (empty if unchanged)
}

// Scanner is the interface for all security scanners.
type Scanner interface {
	// Name returns the scanner identifier.
	Name() string

	// Scan checks text for security issues. Returns a ScanResult with
	// findings and optionally a sanitized version of the input.
	Scan(text string) ScanResult
}

// Pipeline chains multiple scanners in sequence. Each scanner's sanitized
// output feeds into the next scanner's input.
type Pipeline struct {
	scanners []Scanner
}

// NewPipeline creates a scanner pipeline from the given scanners.
// Scanners run in order; place normalizers first, detectors after.
func NewPipeline(scanners ...Scanner) *Pipeline {
	return &Pipeline{scanners: scanners}
}

// Scan runs all scanners in sequence. Returns the aggregate result.
// The pipeline is fail-open for sanitization (each scanner transforms
// the text) but fail-closed for safety (any scanner marking unsafe
// makes the whole result unsafe).
func (p *Pipeline) Scan(text string) ScanResult {
	return p.scan(text, false)
}

func (p *Pipeline) scanJSONLeaf(text string) ScanResult {
	return p.scan(text, true)
}

func (p *Pipeline) scan(text string, jsonLeaf bool) ScanResult {
	aggregate := ScanResult{Safe: true, Sanitized: text}
	current := text

	for _, s := range p.scanners {
		scan := s.Scan
		if leafScanner, ok := s.(interface{ scanJSONLeaf(string) ScanResult }); jsonLeaf && ok {
			scan = leafScanner.scanJSONLeaf
		}
		result := scan(current)

		aggregate.Findings = append(aggregate.Findings, result.Findings...)
		if !result.Safe {
			aggregate.Safe = false
		}
		if result.Sanitized != "" {
			current = result.Sanitized
			aggregate.Sanitized = current
		}
	}

	if aggregate.Sanitized == text {
		aggregate.Sanitized = "" // no changes
	}

	return aggregate
}

// wholeValueScanner masks only the secrets whose match is the entire value.
// Pipeline.scanWholeValueSecrets uses it to rescan bytes an earlier pass has
// already redacted without mistaking a redaction placeholder for a secret.
type wholeValueScanner interface {
	scanWholeValueSecrets(text string) ScanResult
}

// runtimeSecretMasker masks the registered runtime values and nothing else.
// Pipeline.maskRuntimeSecrets uses it for callers that must mask exact values
// against bytes of their own choosing, before they edit those bytes for a
// scan: the prose-mention guard in the JSON backstop replaces a mentioned
// marker, and a runtime value crossing that marker would otherwise be
// invisible to every scan that follows (review finding on #10082).
type runtimeSecretMasker interface {
	maskRuntimeSecrets(text string) (string, []Finding)
}

// maskRuntimeSecrets replaces the registered runtime values in the pipeline's
// redactor, longest first, so a value that is a substring of another never
// breaks the longer match. It runs no pattern and normalizes nothing.
func (p *Pipeline) maskRuntimeSecrets(text string) (string, []Finding) {
	var (
		current  = text
		findings []Finding
	)
	for _, s := range p.scanners {
		m, ok := s.(runtimeSecretMasker)
		if !ok {
			continue
		}
		masked, found := m.maskRuntimeSecrets(current)
		if len(found) > 0 {
			current = masked
			findings = append(findings, found...)
		}
	}
	return current, findings
}

// scanWholeValueSecrets runs only the whole-value masking of the pipeline's
// scanners: registered runtime values and private-key blocks. Normalizers and
// value patterns are skipped, because the leaf scan has already applied them to
// the decoded document, and re-running them over serialized bytes can only
// damage the redactions they produced (#5705).
func (p *Pipeline) scanWholeValueSecrets(text string) ScanResult {
	aggregate := ScanResult{Safe: true, Sanitized: text}
	current := text
	for _, s := range p.scanners {
		w, ok := s.(wholeValueScanner)
		if !ok {
			continue
		}
		result := w.scanWholeValueSecrets(current)
		aggregate.Findings = append(aggregate.Findings, result.Findings...)
		if !result.Safe {
			aggregate.Safe = false
		}
		if result.Sanitized != "" {
			current = result.Sanitized
			aggregate.Sanitized = current
		}
	}
	if aggregate.Sanitized == text {
		aggregate.Sanitized = "" // no changes
	}
	return aggregate
}

// InputPipeline returns the standard input scanning pipeline for
// untrusted text entering the agent. Order matters:
//  1. UnicodeNormalizer — strip invisible chars, normalize fullwidth
//  2. ContextInjectionScanner — detect prompt injection patterns
func InputPipeline() *Pipeline {
	return NewPipeline(
		NewUnicodeNormalizer(),
		NewContextInjectionScanner(),
	)
}

// OutputPipeline returns the standard output scanning pipeline for
// agent-generated text before posting to the forge.
//  1. UnicodeNormalizer — strip invisible chars, normalize fullwidth
//  2. SecretRedactor — redact API keys, tokens, credentials
func OutputPipeline() *Pipeline {
	return NewPipeline(
		NewUnicodeNormalizer(),
		NewSecretRedactor(),
	)
}

// HasCriticalFindings reports whether any finding has critical severity.
func HasCriticalFindings(findings []Finding) bool {
	for _, f := range findings {
		if f.Severity == "critical" {
			return true
		}
	}
	return false
}
