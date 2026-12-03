package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git's SHA-1 object format: object IDs are SHA-1 by definition
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// This file verifies a sandbox shallow deepen. A returned .git/shallow cutoff
// the host did not capture is accepted only when the host proves it is an
// ancestor of a trusted cutoff the sandbox moved, walking commit objects whose
// bytes hash to their object IDs. Git's own ancestry commands do not re-hash
// objects, so a planted loose object with a forged parent line could otherwise
// make an unrelated commit look like an ancestor.

// Limits on the deepen verification. They are variables so tests can lower
// them.
var (
	// maxShallowEntries caps the entries in a returned shallow file.
	maxShallowEntries = 65536
	// maxShallowWalkCommits caps the commit objects the walk reads.
	maxShallowWalkCommits = 200000
	// maxShallowCommitBytes caps the size of one commit object.
	maxShallowCommitBytes = int64(1 << 20)
	// shallowWalkTimeout bounds one git dir's walk.
	shallowWalkTimeout = 60 * time.Second
)

// shallowContentError marks a deterministic content failure in a returned
// shallow boundary. The caller turns it into ErrRepositoryRejected; every
// other error (a timeout, a Git process failure) stays untagged.
type shallowContentError struct{ err error }

func (e *shallowContentError) Error() string { return e.err.Error() }
func (e *shallowContentError) Unwrap() error { return e.err }

func shallowContentErrorf(format string, args ...any) error {
	return &shallowContentError{err: fmt.Errorf(format, args...)}
}

// shallowBoundaryRejection wraps a content failure for one shallow file.
func shallowBoundaryRejection(path string, reason error) error {
	return rejectRepository(fmt.Errorf("unsupported sandbox shallow boundary change in %s: %w; a sandbox fetch --depth or --deepen may only move trusted cutoffs to older, hash-verified ancestors", path, reason))
}

// objectIDHexLen returns the hex length of an object ID in a trusted object
// format, or 0 for an unknown format.
func objectIDHexLen(objectFormat string) int {
	switch objectFormat {
	case "sha1":
		return 40
	case "sha256":
		return 64
	}
	return 0
}

// validObjectID reports whether s is lowercase hex of exactly hexLen
// characters.
func validObjectID(s string, hexLen int) bool {
	if len(s) != hexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseShallowEntries strictly parses a returned shallow file: one object ID
// per newline-terminated line, with no blank lines, whitespace, or other
// content. Entry text is not echoed into errors.
func parseShallowEntries(data []byte, hexLen int) ([]string, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != '\n' {
		return nil, shallowContentErrorf("returned shallow file does not end with a newline")
	}
	lines := strings.Split(string(data[:len(data)-1]), "\n")
	if len(lines) > maxShallowEntries {
		return nil, shallowContentErrorf("returned shallow file has more than %d entries", maxShallowEntries)
	}
	for i, line := range lines {
		if !validObjectID(line, hexLen) {
			return nil, shallowContentErrorf("returned shallow entry %d is not a %d-character lowercase hex object ID", i+1, hexLen)
		}
	}
	return lines, nil
}

// commitObjectID returns the object ID of a commit with this body in the
// trusted object format.
func commitObjectID(objectFormat string, body []byte) string {
	header := "commit " + strconv.Itoa(len(body)) + "\x00"
	if objectFormat == "sha256" {
		h := sha256.New()
		h.Write([]byte(header))
		h.Write(body)
		return hex.EncodeToString(h.Sum(nil))
	}
	// nosemgrep: go.lang.security.audit.crypto.use-of-sha1
	h := sha1.New() //nolint:gosec // Git's SHA-1 object format: object IDs are SHA-1 by definition
	h.Write([]byte(header))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// commitParents parses the parent IDs of a commit body the way Git does: a
// tree header line, then contiguous parent header lines. A parent header
// anywhere else in the header block fails closed instead of being ignored.
func commitParents(oid string, body []byte, hexLen int) ([]string, error) {
	header, _, _ := bytes.Cut(body, []byte("\n\n"))
	lines := strings.Split(string(header), "\n")
	tree, ok := strings.CutPrefix(lines[0], "tree ")
	if !ok || !validObjectID(tree, hexLen) {
		return nil, shallowContentErrorf("commit %s has a malformed tree header", oid)
	}
	var parents []string
	i := 1
	for ; i < len(lines); i++ {
		parent, ok := strings.CutPrefix(lines[i], "parent ")
		if !ok {
			break
		}
		if !validObjectID(parent, hexLen) {
			return nil, shallowContentErrorf("commit %s has a malformed parent header", oid)
		}
		parents = append(parents, parent)
	}
	for ; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "parent ") {
			return nil, shallowContentErrorf("commit %s has a parent header after other headers", oid)
		}
	}
	return parents, nil
}

// commitReader reads objects through one long-lived git cat-file --batch
// process with the sanitizer's isolated environment.
type commitReader struct {
	ctx    context.Context
	cancel context.CancelFunc
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr bytes.Buffer
	done   bool
}

// startCommitReader starts the reader for gitDir. cwd must be outside any
// untrusted tree; both paths are made absolute so --git-dir cannot resolve
// against a different working directory.
func startCommitReader(cwd, gitDir string) (*commitReader, error) {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	absGitDir, err := filepath.Abs(gitDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), shallowWalkTimeout)
	r := &commitReader{ctx: ctx, cancel: cancel}
	r.cmd = exec.CommandContext(ctx, "git", "--no-replace-objects", "--git-dir="+absGitDir, "cat-file", "--batch")
	r.cmd.Dir = absCwd
	r.cmd.Env = isolatedGitEnv()
	r.cmd.WaitDelay = time.Second
	r.cmd.Stderr = &r.stderr
	stdin, err := r.cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	stdout, err := r.cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	if err := r.cmd.Start(); err != nil {
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("git cat-file: %w", ctxErr)
		}
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	r.stdin = stdin
	r.stdout = bufio.NewReader(stdout)
	return r, nil
}

// close stops the process and waits for it. It is safe to call twice.
func (r *commitReader) close() {
	if r.done {
		return
	}
	r.done = true
	_ = r.stdin.Close()
	r.cancel()
	_ = r.cmd.Wait()
}

// failure turns a process or protocol failure into an error: a timeout keeps
// its context error, and any other failure carries Git's stderr. Neither is a
// content rejection.
func (r *commitReader) failure(err error) error {
	// Read the deadline before close cancels the context.
	ctxErr := r.ctx.Err()
	r.close()
	if ctxErr != nil {
		return fmt.Errorf("git cat-file: %w", ctxErr)
	}
	if msg := strings.TrimSpace(r.stderr.String()); msg != "" {
		return fmt.Errorf("git cat-file: %w: %s", err, msg)
	}
	return fmt.Errorf("git cat-file: %w", err)
}

// readCommit returns the body of commit oid. A missing object, another object
// type, or an oversized object is a content failure.
func (r *commitReader) readCommit(oid string) ([]byte, error) {
	if _, err := io.WriteString(r.stdin, oid+"\n"); err != nil {
		return nil, r.failure(err)
	}
	line, err := r.stdout.ReadSlice('\n')
	if err != nil {
		return nil, r.failure(err)
	}
	fields := strings.Fields(string(line))
	if len(fields) == 2 && fields[0] == oid && fields[1] == "missing" {
		return nil, shallowContentErrorf("object %s is missing", oid)
	}
	if len(fields) != 3 || fields[0] != oid {
		return nil, r.failure(fmt.Errorf("unexpected response for %s", oid))
	}
	if fields[1] != "commit" {
		return nil, shallowContentErrorf("object %s is a %s, not a commit", oid, fields[1])
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return nil, r.failure(fmt.Errorf("unexpected object size for %s", oid))
	}
	if size > maxShallowCommitBytes {
		return nil, shallowContentErrorf("commit %s is larger than %d bytes", oid, maxShallowCommitBytes)
	}
	buf := make([]byte, size+1)
	if _, err := io.ReadFull(r.stdout, buf); err != nil {
		return nil, r.failure(err)
	}
	if buf[size] != '\n' {
		return nil, r.failure(fmt.Errorf("unterminated object %s", oid))
	}
	return buf[:size], nil
}

// verifyShallowDeepen checks a returned shallow file that names cutoffs absent
// from the trusted one and returns the canonical file to write: the returned
// entries, sorted and de-duplicated, rebuilt by the host. Every new cutoff must
// be reached by walking parents back from the trusted cutoffs the sandbox
// removed, and every commit read on the way must hash to its object ID. The
// walk stops at returned cutoffs, whose parents a shallow repository lacks.
func verifyShallowDeepen(cwd, gitDir, objectFormat string, trustedData, returnedData []byte) ([]byte, error) {
	hexLen := objectIDHexLen(objectFormat)
	if hexLen == 0 {
		return nil, shallowContentErrorf("the trusted object format %q is not known, so new cutoffs cannot be verified", objectFormat)
	}
	returned, err := parseShallowEntries(returnedData, hexLen)
	if err != nil {
		return nil, err
	}
	trusted := make(map[string]bool)
	var trustedOrder []string
	for _, entry := range strings.Fields(string(trustedData)) {
		if !trusted[entry] {
			trusted[entry] = true
			trustedOrder = append(trustedOrder, entry)
		}
	}
	returnedSet := make(map[string]bool, len(returned))
	pending := make(map[string]bool)
	for _, entry := range returned {
		returnedSet[entry] = true
		if !trusted[entry] {
			pending[entry] = true
		}
	}

	// Only a trusted cutoff the sandbox moved can have new history behind it;
	// one still listed keeps hiding its parents.
	visited := make(map[string]bool)
	var queue []string
	for _, entry := range trustedOrder {
		if returnedSet[entry] {
			continue
		}
		if !validObjectID(entry, hexLen) {
			return nil, shallowContentErrorf("a trusted cutoff is not a %d-character lowercase hex object ID", hexLen)
		}
		visited[entry] = true
		queue = append(queue, entry)
	}

	if len(pending) > 0 && len(queue) > 0 {
		if err := walkToCutoffs(cwd, gitDir, objectFormat, hexLen, queue, visited, returnedSet, pending); err != nil {
			return nil, err
		}
	}
	if len(pending) > 0 {
		return nil, shallowContentErrorf("%d returned cutoff(s) are not ancestors of a trusted cutoff", len(pending))
	}

	sorted := make([]string, 0, len(returnedSet))
	for entry := range returnedSet {
		sorted = append(sorted, entry)
	}
	sort.Strings(sorted)
	var out bytes.Buffer
	for _, entry := range sorted {
		out.WriteString(entry)
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// walkToCutoffs walks parents breadth-first from queue, removing each new
// cutoff it reaches from pending. It stops once pending is empty.
func walkToCutoffs(cwd, gitDir, objectFormat string, hexLen int, queue []string, visited, returned, pending map[string]bool) error {
	reader, err := startCommitReader(cwd, gitDir)
	if err != nil {
		return err
	}
	defer reader.close()
	visits := 0
	for len(queue) > 0 && len(pending) > 0 {
		oid := queue[0]
		queue = queue[1:]
		visits++
		if visits > maxShallowWalkCommits {
			return shallowContentErrorf("verifying new cutoffs needs more than %d commits", maxShallowWalkCommits)
		}
		body, err := reader.readCommit(oid)
		if err != nil {
			return err
		}
		if commitObjectID(objectFormat, body) != oid {
			return shallowContentErrorf("commit object %s does not hash to its object ID", oid)
		}
		if returned[oid] {
			delete(pending, oid)
			continue
		}
		parents, err := commitParents(oid, body, hexLen)
		if err != nil {
			return err
		}
		for _, parent := range parents {
			if visited[parent] {
				continue
			}
			visited[parent] = true
			if returned[parent] && !pending[parent] {
				// A still-trusted returned cutoff: Git already treats it as a
				// boundary, so there is nothing to verify behind it.
				continue
			}
			queue = append(queue, parent)
		}
	}
	return nil
}
