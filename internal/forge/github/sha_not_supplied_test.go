package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contentsStep is one scripted response of a fake Contents API server.
type contentsStep struct {
	method string
	status int
	body   map[string]any
}

// shaNotSuppliedBody is GitHub's response to a create PUT over a file
// that already exists.
var shaNotSuppliedBody = map[string]any{"message": "Invalid request.\n\n\"sha\" wasn't supplied."}

// scriptedContentsServer answers each request with the next step,
// checking its method, and fails the test on any request past the last
// step. It returns the server and a pointer to the number of requests it
// served.
func scriptedContentsServer(t *testing.T, steps []contentsStep) (*httptest.Server, *int) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls > len(steps) {
			t.Errorf("unexpected request %d: %s %s", calls, r.Method, r.URL)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		step := steps[calls-1]
		assert.Equal(t, step.method, r.Method, "request %d", calls)
		if r.Method == http.MethodPut {
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			_, hasSHA := body["sha"]
			assert.False(t, hasSHA, "request %d: create PUT must not carry a sha", calls)
		}
		w.WriteHeader(step.status)
		if step.body != nil {
			_ = json.NewEncoder(w).Encode(step.body)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

var notFound = map[string]any{"message": "Not Found"}

func TestCreateOrUpdateFileOnBranch_EarlierWriteLanded(t *testing.T) {
	content := []byte("name: bot actor\n")
	srv, calls := scriptedContentsServer(t, []contentsStep{
		{http.MethodGet, http.StatusNotFound, notFound},
		// The PUT is applied but answered 409, so the closure reruns.
		{http.MethodPut, http.StatusConflict, map[string]any{"message": "conflict"}},
		// The rerun's GET reads a lagging replica.
		{http.MethodGet, http.StatusNotFound, notFound},
		{http.MethodPut, http.StatusUnprocessableEntity, shaNotSuppliedBody},
		// The re-read sees the file the first PUT wrote.
		{http.MethodGet, http.StatusOK, map[string]any{"sha": blobSHA(content)}},
	})

	err := newTestClient(t, srv).CreateOrUpdateFileOnBranch(context.Background(), "org", "repo", "behaviour/x", ".github/workflows/x.yml", "msg", content)
	require.NoError(t, err)
	assert.Equal(t, 5, *calls)
}

func TestCreateOrUpdateFileOnBranch_ExistingFileDiffers(t *testing.T) {
	srv, calls := scriptedContentsServer(t, []contentsStep{
		{http.MethodGet, http.StatusNotFound, notFound},
		{http.MethodPut, http.StatusUnprocessableEntity, shaNotSuppliedBody},
		{http.MethodGet, http.StatusOK, map[string]any{"sha": blobSHA([]byte("someone else's"))}},
	})

	err := newTestClient(t, srv).CreateOrUpdateFileOnBranch(context.Background(), "org", "repo", "b", "f.txt", "msg", []byte("mine"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "f.txt already exists with different content")
	assert.Contains(t, err.Error(), "not overwriting")
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
	assert.Equal(t, 3, *calls, "no overwrite and no replay after the re-read")
}

func TestCreateOrUpdateFileOnBranch_ReReadFails(t *testing.T) {
	steps := []contentsStep{
		{http.MethodGet, http.StatusNotFound, notFound},
		{http.MethodPut, http.StatusUnprocessableEntity, shaNotSuppliedBody},
	}
	// The re-read retries the replica lag up to five times.
	for range 5 {
		steps = append(steps, contentsStep{http.MethodGet, http.StatusNotFound, notFound})
	}
	srv, calls := scriptedContentsServer(t, steps)

	err := newTestClient(t, srv).CreateOrUpdateFileOnBranch(context.Background(), "org", "repo", "b", "f.txt", "msg", []byte("mine"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "file exists but re-reading it failed")
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode, "the 422 stays the wrapped error so the closure is not replayed")
	assert.Equal(t, 7, *calls)
}

func TestCreateOrUpdateFileOnBranch_Other422NotResolved(t *testing.T) {
	srv, calls := scriptedContentsServer(t, []contentsStep{
		{http.MethodGet, http.StatusNotFound, notFound},
		{http.MethodPut, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed"}},
	})

	err := newTestClient(t, srv).CreateOrUpdateFileOnBranch(context.Background(), "org", "repo", "b", "f.txt", "msg", []byte("x"))
	require.Error(t, err)
	assert.Equal(t, 2, *calls, "other 422s are returned without a re-read or retry")
}

func TestCreateOrUpdateFile_ReplayedPutLanded(t *testing.T) {
	content := []byte("data")
	srv, calls := scriptedContentsServer(t, []contentsStep{
		{http.MethodGet, http.StatusNotFound, notFound},
		// An ambiguous 5xx that was in fact applied; do() resends the PUT.
		{http.MethodPut, http.StatusBadGateway, map[string]any{"message": "Bad Gateway"}},
		{http.MethodPut, http.StatusUnprocessableEntity, shaNotSuppliedBody},
		{http.MethodGet, http.StatusOK, map[string]any{"sha": blobSHA(content)}},
	})

	err := newTestClient(t, srv).CreateOrUpdateFile(context.Background(), "owner", "repo", "test.txt", "add", content)
	require.NoError(t, err)
	assert.Equal(t, 4, *calls)
}

func TestCreateOrUpdateFile_ExistingFileDiffers(t *testing.T) {
	srv, calls := scriptedContentsServer(t, []contentsStep{
		{http.MethodGet, http.StatusNotFound, notFound},
		{http.MethodPut, http.StatusUnprocessableEntity, shaNotSuppliedBody},
		{http.MethodGet, http.StatusOK, map[string]any{"sha": "0000000000000000000000000000000000000000"}},
	})

	err := newTestClient(t, srv).CreateOrUpdateFile(context.Background(), "owner", "repo", "test.txt", "add", []byte("data"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "test.txt already exists with different content")
	assert.Equal(t, 3, *calls)
}

func TestCreateOrUpdateFile_SHANotSuppliedWithSHASent(t *testing.T) {
	// A sha was sent, so the 422 is not the missed-earlier-write case and
	// is returned as is, without a re-read.
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": "abc123"})
		case 2:
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(shaNotSuppliedBody)
		default:
			t.Errorf("unexpected request %d", calls)
		}
	}))
	defer srv.Close()

	err := newTestClient(t, srv).CreateOrUpdateFile(context.Background(), "owner", "repo", "test.txt", "add", []byte("data"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "already exists")
	assert.Equal(t, 2, calls)
}

func TestIsSHANotSupplied(t *testing.T) {
	assert.True(t, isSHANotSupplied(&APIError{StatusCode: http.StatusUnprocessableEntity, Message: "Invalid request.\n\n\"sha\" wasn't supplied."}))
	assert.True(t, isSHANotSupplied(&APIError{StatusCode: http.StatusUnprocessableEntity, Message: "Invalid request.", Errors: []APIErrorDetail{{Message: `"sha" wasn't supplied.`}}}))
	assert.False(t, isSHANotSupplied(&APIError{StatusCode: http.StatusUnprocessableEntity, Message: "Validation Failed"}))
	assert.False(t, isSHANotSupplied(&APIError{StatusCode: http.StatusConflict, Message: `"sha" wasn't supplied.`}))
	assert.False(t, isSHANotSupplied(assert.AnError))
}
