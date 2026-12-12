package gitlab

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git blob IDs are SHA-1 in SHA-1 repositories; used for integrity comparison, not security.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/url"
	"strings"
)

// VerifiedFile is a repository file read by GetFileContentAtRefVerified.
// Content has been decoded and checked against the response's
// content_sha256 and blob_id.
type VerifiedFile struct {
	Content []byte
	// BlobID is the git object ID of the file at the ref.
	BlobID string
	// CommitID is the commit the Repository Files API resolved the ref to.
	CommitID string
}

// verifiedFileJSONOverhead bounds the JSON fields around the base64 content
// in a Repository Files API response.
const verifiedFileJSONOverhead = 16 << 10

// GetFileContentAtRefVerified reads path at ref through the Repository Files
// API and fails closed where GetFileContentAtRef is lenient: the response
// must be a JSON object whose encoding is base64, whose file_path is path,
// whose decoded content is at most maxBytes, and whose content matches both
// content_sha256 and the git blob hash in blob_id. Any non-200 status is an
// error; a 404 unwraps to forge.ErrNotFound. It exists alongside
// GetFileContentAtRef so that the lenient behaviour other callers rely on
// is unchanged.
func (c *LiveClient) GetFileContentAtRefVerified(ctx context.Context, owner, repo, path, ref string, maxBytes int64) (*VerifiedFile, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("get verified file %s: maxBytes must be positive", path)
	}
	proj := projectPath(owner, repo)
	apiPath := fmt.Sprintf("/projects/%s/repository/files/%s?ref=%s",
		proj, url.PathEscape(path), url.QueryEscape(ref))
	resp, err := c.get(ctx, apiPath)
	if err != nil {
		return nil, fmt.Errorf("get file %s at %s: %w", path, ref, err)
	}
	defer resp.Body.Close()

	limit := int64(base64.StdEncoding.EncodedLen(int(maxBytes))) + verifiedFileJSONOverhead
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read file %s at %s: %w", path, ref, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("file %s at %s: response exceeds the %d-byte file limit", path, ref, maxBytes)
	}

	var file struct {
		FilePath      string `json:"file_path"`
		Size          int64  `json:"size"`
		Encoding      string `json:"encoding"`
		Content       string `json:"content"`
		ContentSHA256 string `json:"content_sha256"`
		BlobID        string `json:"blob_id"`
		CommitID      string `json:"commit_id"`
	}
	if err := json.Unmarshal(body, &file); err != nil {
		return nil, fmt.Errorf("decode file %s at %s: response is not a Repository Files API JSON object: %w", path, ref, err)
	}
	if file.FilePath != path {
		return nil, fmt.Errorf("file %s at %s: response names file_path %q", path, ref, file.FilePath)
	}
	if file.Encoding != "base64" {
		return nil, fmt.Errorf("file %s at %s: unsupported encoding %q (want base64)", path, ref, file.Encoding)
	}
	if file.Size < 0 || file.Size > maxBytes {
		return nil, fmt.Errorf("file %s at %s: size %d exceeds the %d-byte limit", path, ref, file.Size, maxBytes)
	}
	data, err := base64.StdEncoding.Strict().DecodeString(file.Content)
	if err != nil {
		return nil, fmt.Errorf("decode base64 content of %s at %s: %w", path, ref, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s at %s: content exceeds the %d-byte limit", path, ref, maxBytes)
	}
	if int64(len(data)) != file.Size {
		return nil, fmt.Errorf("file %s at %s: decoded %d bytes, response size is %d", path, ref, len(data), file.Size)
	}

	sum := sha256.Sum256(data)
	if want := strings.ToLower(file.ContentSHA256); want == "" || want != hex.EncodeToString(sum[:]) {
		return nil, fmt.Errorf("file %s at %s: content does not match content_sha256", path, ref)
	}
	if err := verifyGitBlobID(file.BlobID, data); err != nil {
		return nil, fmt.Errorf("file %s at %s: %w", path, ref, err)
	}
	return &VerifiedFile{Content: data, BlobID: file.BlobID, CommitID: file.CommitID}, nil
}

// verifyGitBlobID checks that blobID is the git object ID of a blob with
// content data: SHA-1 for a 40-character ID, SHA-256 for a 64-character ID
// (a SHA-256 object-format repository).
func verifyGitBlobID(blobID string, data []byte) error {
	var h hash.Hash
	switch len(blobID) {
	case sha1.Size * 2:
		// nosemgrep: go.lang.security.audit.crypto.use-of-sha1
		h = sha1.New() //nolint:gosec // git object ID format, not a security primitive here.
	case sha256.Size * 2:
		h = sha256.New()
	default:
		return fmt.Errorf("blob_id %q is not a git object ID", blobID)
	}
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	got := h.Sum(nil)
	want, err := hex.DecodeString(blobID)
	if err != nil || !bytes.Equal(got, want) {
		return fmt.Errorf("content does not match blob_id %q", blobID)
	}
	return nil
}
