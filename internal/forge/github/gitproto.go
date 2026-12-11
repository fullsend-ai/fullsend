package github

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// gitAdvertisementMaxBytes bounds how much of a smart-HTTP ref
// advertisement is read. The advertisement lists every ref of the
// repository, pull request refs included, at about 60 bytes each.
const gitAdvertisementMaxBytes = 16 << 20

// gitCommitSHAPattern matches a full commit SHA: 40 lowercase hex digits.
var gitCommitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// PrefersGitProtocolRefLookup reports whether a ref lookup should try
// ResolveRefViaGitProtocol before the REST API (GetRef). It does for a
// client without a token: such requests share GitHub's unauthenticated
// quota of 60 per hour per egress IP address with everything else behind
// that address, and git's smart-HTTP protocol is not subject to it. A client
// with a token has its own quota, so the REST API stays first for it.
func (c *LiveClient) PrefersGitProtocolRefLookup() bool {
	return c.token == ""
}

// ResolveRefViaGitProtocol resolves gitRef ("tags/<tag>" or
// "heads/<branch>") of owner/repo to a commit SHA through git's smart-HTTP
// protocol: the ref advertisement at
// <hostURL>/<owner>/<repo>.git/info/refs?service=git-upload-pack, the one
// `git ls-remote` reads. hostURL is the web URL ("https://<host>") of the
// GitHub instance that serves the repository. Unlike the REST API this has
// no unauthenticated request quota shared per egress IP address (#10214).
// The request goes through the client's HTTP client, so it uses the proxy,
// CA trust and redirect policy the client uses for GitHub, and carries no
// credentials.
func (c *LiveClient) ResolveRefViaGitProtocol(ctx context.Context, hostURL, owner, repo, gitRef string) (string, error) {
	hostURL = strings.TrimRight(hostURL, "/")
	if hostURL == "" {
		return "", errors.New("git protocol lookup needs the host URL")
	}
	url := hostURL + "/" + owner + "/" + repo + ".git/info/refs?service=git-upload-pack"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build git protocol request: %w", err)
	}
	req.Header.Set("Accept", "application/x-git-upload-pack-advertisement")
	req.Header.Set("User-Agent", "fullsend")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("git protocol request to %s: %w", hostURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("git protocol request to %s: unexpected HTTP status %d", hostURL, resp.StatusCode)
	}
	return parseGitRefAdvertisement(resp.Body, gitRef)
}

// parseGitRefAdvertisement reads a smart-HTTP upload-pack ref advertisement
// (protocol v0: the "# service=git-upload-pack" pkt-line, a flush-pkt, then
// one "<sha> <refname>" pkt-line per ref, the first followed by NUL and the
// capability list, then a flush-pkt) and returns the commit SHA of
// refs/<gitRef>. For a tag it prefers the peeled "refs/tags/<tag>^{}"
// entry, which names the commit an annotated tag points at, over the tag
// object. The SHA must be 40 lowercase hex digits. A missing ref or a
// malformed or oversized advertisement is an error.
func parseGitRefAdvertisement(body io.Reader, gitRef string) (string, error) {
	limited := &io.LimitedReader{R: body, N: gitAdvertisementMaxBytes}
	br := bufio.NewReader(limited)
	readPkt := func() (payload []byte, flush bool, err error) {
		payload, flush, err = readGitPktLine(br)
		if errors.Is(err, io.ErrUnexpectedEOF) && limited.N <= 0 {
			err = fmt.Errorf("advertisement is larger than %d bytes", gitAdvertisementMaxBytes)
		}
		return payload, flush, err
	}

	head, flush, err := readPkt()
	if err != nil || flush || !strings.HasPrefix(string(head), "# service=git-upload-pack") {
		return "", fmt.Errorf("not a git-upload-pack ref advertisement%s", errSuffix(err))
	}
	if _, flush, err = readPkt(); err != nil || !flush {
		return "", fmt.Errorf("malformed ref advertisement: no flush-pkt after the service line%s", errSuffix(err))
	}

	want := "refs/" + gitRef
	peeled := want + "^{}"
	isTag := strings.HasPrefix(want, "refs/tags/")
	direct := ""
	for {
		payload, flush, err := readPkt()
		if err != nil {
			if errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				err = errors.New("advertisement ends before its flush-pkt")
			}
			return "", fmt.Errorf("malformed ref advertisement: %w", err)
		}
		if flush {
			break
		}
		line := strings.TrimSuffix(string(payload), "\n")
		if i := strings.IndexByte(line, 0); i >= 0 {
			line = line[:i] // capabilities follow the first ref
		}
		sha, name, ok := strings.Cut(line, " ")
		if !ok || name == "" || !gitCommitSHAPattern.MatchString(sha) {
			return "", fmt.Errorf("malformed ref advertisement: bad ref line %q", truncateForError(line))
		}
		// The peeled entry directly follows its tag's entry.
		if direct != "" && name != peeled {
			return direct, nil
		}
		switch name {
		case peeled:
			return sha, nil
		case want:
			if !isTag {
				return sha, nil
			}
			direct = sha
		}
	}
	if direct != "" {
		return direct, nil
	}
	return "", fmt.Errorf("ref %s not found in the advertisement", want)
}

// readGitPktLine reads one pkt-line. A flush-pkt ("0000") returns
// flush=true. The delimiter and response-end packets of protocol v2, and
// any length below 4, are errors: this reader only handles v0.
func readGitPktLine(r *bufio.Reader) (payload []byte, flush bool, err error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, false, err
	}
	n, err := strconv.ParseUint(string(hdr[:]), 16, 16)
	if err != nil {
		return nil, false, fmt.Errorf("bad pkt-line length %q", hdr[:])
	}
	if n == 0 {
		return nil, true, nil
	}
	if n < 4 {
		return nil, false, fmt.Errorf("bad pkt-line length %q", hdr[:])
	}
	payload = make([]byte, n-4)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, false, err
	}
	return payload, false, nil
}

func errSuffix(err error) string {
	if err == nil {
		return ""
	}
	return ": " + err.Error()
}

// truncateForError shortens s for an error message.
func truncateForError(s string) string {
	const max = 80
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
