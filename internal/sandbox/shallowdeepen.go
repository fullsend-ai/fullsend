package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git's SHA-1 object format: object IDs are SHA-1 by definition
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// This file verifies a sandbox shallow deepen. A returned .git/shallow cutoff
// the host did not capture is accepted only when it was not already visible to
// the host and the host proves it is an ancestor of a trusted cutoff the
// sandbox moved, walking every commit exposed behind every removed trusted
// cutoff and verifying its bytes hash to its object ID. Git's own ancestry
// commands do not re-hash objects, so a planted loose object with a forged
// parent line could otherwise make an unrelated commit look like an ancestor.

// Limits on the deepen verification. They are variables so tests can lower
// them.
var (
	// maxShallowEntries caps the entries in a returned shallow file.
	maxShallowEntries = 65536
	// maxShallowWalkCommits caps the commit objects the walk queues and reads.
	maxShallowWalkCommits = 200000
	// maxShallowVisibleCommits caps the pre-upload visible commits recorded for
	// a shallow repository.
	maxShallowVisibleCommits = 200000
	// maxShallowCommitBytes caps the size of one commit object.
	maxShallowCommitBytes = int64(1 << 20)
	// shallowWalkTimeout bounds one git dir's walk and visible-commit capture.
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
func commitObjectID(objectFormat string, body []byte) (string, error) {
	var h hash.Hash
	switch objectFormat {
	case "sha1":
		// nosemgrep: go.lang.security.audit.crypto.use-of-sha1
		h = sha1.New() //nolint:gosec // Git's SHA-1 object format: object IDs are SHA-1 by definition
	case "sha256":
		h = sha256.New()
	default:
		return "", shallowContentErrorf("unsupported trusted object format %q", objectFormat)
	}
	header := "commit " + strconv.Itoa(len(body)) + "\x00"
	h.Write([]byte(header))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// captureTrustedVisibleCommits lists every commit visible in a trusted shallow
// git dir (all refs plus HEAD, respecting its .git/shallow boundary and
// ignoring replacement refs). If the count exceeds maxShallowVisibleCommits it
// returns (nil, true, nil) so any later new cutoff fails closed.
func captureTrustedVisibleCommits(cwd, gitDir string) (map[string]struct{}, bool, error) {
	if maxShallowVisibleCommits < 0 {
		return nil, true, nil
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, false, err
	}
	absGitDir, err := filepath.Abs(gitDir)
	if err != nil {
		return nil, false, err
	}

	args := []string{
		"--no-replace-objects",
		"--git-dir=" + absGitDir,
		"rev-list",
		fmt.Sprintf("--max-count=%d", maxShallowVisibleCommits+1),
		"--all",
	}
	// Include HEAD explicitly so a detached HEAD is covered alongside --all.
	// An unborn HEAD exits 1 from rev-parse --verify and is omitted.
	headOut, headErr := runBoundedGit(absCwd, absGitDir, nil, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if headErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(headErr, &exitErr) || exitErr.ExitCode() != 1 {
			return nil, false, fmt.Errorf("resolving trusted HEAD in %s: %w", absGitDir, headErr)
		}
	} else if headOID := strings.TrimSpace(string(headOut)); headOID != "" {
		args = append(args, headOID)
	}
	args = append(args, "--")

	ctx, cancel := context.WithTimeout(context.Background(), shallowWalkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = absCwd
	cmd.Env = isolatedGitEnv()
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, false, fmt.Errorf("git rev-list: %w", ctxErr)
	}
	if runErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, false, fmt.Errorf("git rev-list: %w: %s", runErr, msg)
		}
		return nil, false, fmt.Errorf("git rev-list: %w", runErr)
	}

	visible := make(map[string]struct{})
	scanner := bufio.NewScanner(&stdout)
	for scanner.Scan() {
		oid := strings.TrimSpace(scanner.Text())
		if oid == "" {
			continue
		}
		if len(visible) >= maxShallowVisibleCommits {
			return nil, true, nil
		}
		visible[oid] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, false, fmt.Errorf("reading git rev-list output: %w", err)
	}
	return visible, false, nil
}

// commitParents parses the parent IDs of a commit body: a tree header line,
// then contiguous parent header lines. It is stricter than Git: a parent
// header after other headers fails closed instead of being ignored.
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
		_ = stdin.Close()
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
// type, an oversized object, a stream failure before the header when the
// deadline has not passed, or a truncated/unterminated body after cat-file has
// announced a commit is a content failure. Timeouts, process start failures,
// pipe write failures, and unexpected protocol responses stay untagged.
func (r *commitReader) readCommit(oid string) ([]byte, error) {
	if _, err := io.WriteString(r.stdin, oid+"\n"); err != nil {
		return nil, r.failure(err)
	}
	line, err := r.stdout.ReadSlice('\n')
	if err != nil {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			r.close()
			return nil, fmt.Errorf("git cat-file: %w", ctxErr)
		}
		r.close()
		return nil, shallowContentErrorf("commit %s header is truncated or corrupt: %v", oid, err)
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
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			r.close()
			return nil, fmt.Errorf("git cat-file: %w", ctxErr)
		}
		r.close()
		return nil, shallowContentErrorf("commit %s is truncated or corrupt: %v", oid, err)
	}
	if buf[size] != '\n' {
		r.close()
		return nil, shallowContentErrorf("commit %s has an unterminated object body", oid)
	}
	return buf[:size], nil
}

// verifyShallowDeepen checks a returned shallow file that names cutoffs absent
// from the trusted one and returns the canonical file to write: the returned
// entries, sorted and de-duplicated, rebuilt by the host. Every new cutoff must
// not have been visible in the trusted pre-upload repository, and must be
// reached by walking parents breadth-first from every trusted cutoff the
// sandbox removed until the queue is empty. Returned cutoffs are read and
// hash-checked as leaves without expanding their parents, and every commit
// exposed by the walk must hash to its object ID.
func verifyShallowDeepen(cwd, gitDir, objectFormat string, trustedState shallowState, returnedData []byte) ([]byte, error) {
	hexLen := objectIDHexLen(objectFormat)
	if hexLen == 0 {
		return nil, shallowContentErrorf("the trusted object format %q is not known, so new cutoffs cannot be verified", objectFormat)
	}
	returned, err := parseShallowEntries(returnedData, hexLen)
	if err != nil {
		return nil, err
	}
	if trustedState.Visible == nil {
		if trustedState.VisibleCapped {
			return nil, shallowContentErrorf("trusted repository has more than %d visible commits, so new cutoffs cannot be verified", maxShallowVisibleCommits)
		}
		if trustedState.VisibleErr != "" {
			return nil, shallowContentErrorf("trusted visible commits could not be captured: %s", trustedState.VisibleErr)
		}
		return nil, shallowContentErrorf("trusted visible commits were not captured, so new cutoffs cannot be verified")
	}
	trusted := make(map[string]bool)
	var trustedOrder []string
	for _, entry := range strings.Fields(string(trustedState.Data)) {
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
			if _, visible := trustedState.Visible[entry]; visible {
				return nil, shallowContentErrorf("returned cutoff %s was already visible in the trusted repository", entry)
			}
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
		if len(visited) >= maxShallowWalkCommits {
			return nil, shallowContentErrorf("verifying new cutoffs needs more than %d commits", maxShallowWalkCommits)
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
		return nil, shallowContentErrorf("%d returned cutoff(s) are not ancestors of a trusted cutoff; deepen only the checked-out branch (e.g. git fetch --deepen=<n> origin <branch>) or prepare full history before upload", len(pending))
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

// walkToCutoffs walks parents breadth-first from every removed trusted cutoff
// in queue until the queue is empty, reading and hash-checking every commit
// exposed. Returned cutoffs are read and hash-checked as leaves without
// expanding their parents, and each reached new cutoff is removed from pending.
// Every queued commit counts against maxShallowWalkCommits.
func walkToCutoffs(cwd, gitDir, objectFormat string, hexLen int, queue []string, visited, returned, pending map[string]bool) error {
	reader, err := startCommitReader(cwd, gitDir)
	if err != nil {
		return err
	}
	defer reader.close()
	for len(queue) > 0 {
		oid := queue[0]
		queue[0] = ""
		queue = queue[1:]
		body, err := reader.readCommit(oid)
		if err != nil {
			return err
		}
		actualOID, err := commitObjectID(objectFormat, body)
		if err != nil {
			return err
		}
		if actualOID != oid {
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
			if len(visited) >= maxShallowWalkCommits {
				return shallowContentErrorf("verifying new cutoffs needs more than %d commits", maxShallowWalkCommits)
			}
			visited[parent] = true
			queue = append(queue, parent)
		}
	}
	return nil
}
