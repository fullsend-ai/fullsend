package jirapoll

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// Limits on the dispatch records one issue contributes to a cycle (ADR 0085,
// Decision items 3 and 4).
const (
	// maxRecordsPerIssue is GitHub's 256-job matrix limit less a small
	// margin, the largest per-cycle limit a config may set. It applies on
	// both targets, so that there is one rule.
	maxRecordsPerIssue = config.MaxJiraPollMaxDispatchesPerCycle
	// maxMatrixOutputBytes is three quarters of GitHub's 1 MB limit on a
	// job's outputs, measured as matrixOutputSize measures it. It applies
	// only where the records go out in the dispatch file (matrixSized).
	maxMatrixOutputBytes = 768 * 1024
)

// matrixSized reports whether the cycle's records go out together in the
// dispatch file, which the GitHub workflow turns into one job output, so
// they must fit maxMatrixOutputBytes. With a dispatcher (GitLab, or GitHub
// with a dispatch workflow) each record goes out on its own and only the
// dispatcher's limit applies: a record over it fails its dispatch.
func (p *Poller) matrixSized() bool {
	return p.opts.Dispatcher == nil && p.opts.TargetForge != TargetForgeGitLab
}

// matrixEnvelopeSize is the size of a matrix output that holds no records.
const matrixEnvelopeSize = 2 * len(`{"include":[]}`)

// recordOutputSize returns the size GitHub counts for one record inside the
// poll job's matrix output. The managed workflow builds that output with
// jq -c '{include: .}', so the record is measured as compact JSON.
//
// GitHub counts two bytes for each byte of an output's UTF-8 text. Its
// documentation says only that the size is "approximated based on UTF-16
// encoding"; the rule here was measured on github.com in November 2026,
// where a job is rejected for outputs over 1,048,576 bytes: outputs of
// 262,000 "é", 174,000 "語" and 131,000 "😀" are accepted and outputs a
// thousand characters longer are rejected, as is one of 524,270 "a".
//
// The count is never below what GitHub sees. Go writes <, > and & (and
// U+2028, U+2029) as six-character escapes where jq writes the character
// itself, so text that holds them is counted high. jq writes U+007F as a
// six-character escape where Go writes the character, so each one counts
// for the five bytes Go did not write. A record that cannot be encoded
// counts as empty here; writing the dispatch file reports it.
func recordOutputSize(record DispatchRecord) int {
	data, err := json.Marshal(record)
	if err != nil {
		return 0
	}
	return 2 * (len(data) + 5*bytes.Count(data, []byte{0x7f}))
}

// matrixOutputSize returns the size GitHub counts for the poll job's matrix
// output when it holds records.
func matrixOutputSize(records []DispatchRecord) int {
	return addedOutputSize(matrixEnvelopeSize, 0, records)
}

// addedOutputSize returns the size of a matrix output that measures size and
// holds held records, after records are added to it.
func addedOutputSize(size, held int, records []DispatchRecord) int {
	for _, record := range records {
		if held > 0 {
			size += 2 // the comma between two records
		}
		size += recordOutputSize(record)
		held++
	}
	return size
}

// issueRecord is a dispatch record with the time, kind (JiraEvent.Type) and,
// for a label change, label action of the event that produced it.
type issueRecord struct {
	record      DispatchRecord
	at          time.Time
	eventType   string
	labelAction string
}

// capIssueRecords applies the per-issue limits to the records one issue
// produced this cycle: at most maxRecordsPerIssue records and, when they go
// out in the dispatch file (matrixSized), maxMatrixOutputBytes of matrix
// output. Ranking the records
// by the time of the event that produced them, it keeps the oldest up to the
// first one that does not fit and drops the rest with a WARNING that names
// the issue, so a newer record never goes out while an older one is dropped.
// The records it keeps stay in the order given. The drop is deliberate, like
// the event cap in processIssue: one issue does not honestly produce that
// many records in a cycle, so the limits bound the runs that a rewound
// lastCheck or a bulk change can start. The caller still advances the
// checkpoint.
func (p *Poller) capIssueRecords(issueKey string, records []issueRecord) []DispatchRecord {
	if len(records) == 0 {
		return nil
	}
	sized := p.matrixSized()

	// Rank the records oldest first without moving them. Events are not
	// produced in time order: comments come before changelog entries, and
	// an edited comment carries the time of its edit.
	oldestFirst := make([]int, len(records))
	for i := range oldestFirst {
		oldestFirst[i] = i
	}
	slices.SortStableFunc(oldestFirst, func(a, b int) int { return records[a].at.Compare(records[b].at) })

	keep := make([]bool, len(records))
	kept, size := 0, matrixEnvelopeSize
	for _, i := range oldestFirst {
		if kept == maxRecordsPerIssue {
			break
		}
		if sized {
			if kept > 0 {
				size += 2 // the comma between two records
			}
			if size += recordOutputSize(records[i].record); size > maxMatrixOutputBytes {
				break
			}
		}
		keep[i] = true
		kept++
	}

	if kept < len(records) {
		limits := fmt.Sprintf("%d records", maxRecordsPerIssue)
		if sized {
			limits += fmt.Sprintf(" and %d KB of GitHub job output", maxMatrixOutputBytes/1024)
		}
		log.Printf("WARNING: %s produced %d dispatch records this cycle; one issue contributes at most %s, so the oldest %d are kept and %d dropped (possible lastCheck rewind or bulk change)",
			issueKey, len(records), limits, kept, len(records)-kept)
	}

	out := make([]DispatchRecord, 0, kept)
	for i, r := range records {
		if keep[i] {
			out = append(out, r.record)
		}
	}
	return out
}
