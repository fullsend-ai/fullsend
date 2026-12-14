package gitlab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestReadVersionedFilePinsBranchCommit(t *testing.T) {
	const tip = "1234567890123456789012345678901234567890"
	const valid = `{"encoding":"base64","content":"eA==","last_commit_id":"file-revision","commit_id":"` + tip + `"}`
	for _, tc := range []struct{ name, branchBody, fileBody string }{
		{"same-named tag", `{"commit":{"id":"` + tip + `"}}`, valid},
		{"missing branch tip", `{}`, valid},
		{"branch decode error", `bad`, valid},
		{"wrong commit", `{"commit":{"id":"` + tip + `"}}`, `{"encoding":"base64","content":"eA==","last_commit_id":"r","commit_id":"tag-tip"}`},
		{"missing revision", `{"commit":{"id":"` + tip + `"}}`, `{"encoding":"base64","content":"eA==","commit_id":"` + tip + `"}`},
		{"wrong encoding", `{"commit":{"id":"` + tip + `"}}`, `{"encoding":"text","content":"x","last_commit_id":"r","commit_id":"` + tip + `"}`},
		{"bad content", `{"commit":{"id":"` + tip + `"}}`, `{"encoding":"base64","content":"!","last_commit_id":"r","commit_id":"` + tip + `"}`},
		{"file decode error", `{"commit":{"id":"` + tip + `"}}`, `bad`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, mux := setupTest(t)
			var branchCalls, fileCalls atomic.Int32
			mux.HandleFunc("GET /api/v4/projects/o%2Fr/repository/branches/state", func(w http.ResponseWriter, _ *http.Request) {
				branchCalls.Add(1)
				fmt.Fprint(w, tc.branchBody)
			})
			mux.HandleFunc("GET /api/v4/projects/o%2Fr/repository/files/journal.json", func(w http.ResponseWriter, r *http.Request) {
				fileCalls.Add(1)
				ref := r.URL.Query().Get("ref")
				if ref == "state" {
					fmt.Fprint(w, `{"encoding":"base64","content":"dGFn","last_commit_id":"tag-revision","commit_id":"tag-tip"}`)
					return
				}
				assert.Equal(t, tip, ref)
				fmt.Fprint(w, tc.fileBody)
			})
			data, rev, err := c.ReadVersionedFile(context.Background(), "o", "r", "state", "journal.json")
			if tc.name == "same-named tag" {
				require.NoError(t, err)
				require.Equal(t, "x", string(data))
				require.Equal(t, "file-revision", rev)
			} else {
				require.Error(t, err)
			}
			// An error must come from the response under test, not from a route that never matched.
			require.Equal(t, int32(1), branchCalls.Load())
			wantFileCalls := int32(1)
			if tc.name == "missing branch tip" || tc.name == "branch decode error" {
				wantFileCalls = 0
			}
			require.Equal(t, wantFileCalls, fileCalls.Load())
		})
	}
}
func TestWriteVersionedFileSendsLastCommitGuard(t *testing.T) {
	c, mux := setupTest(t)
	var put atomic.Int32
	mux.HandleFunc("PUT /api/v4/projects/o%2Fr/repository/files/journal.json", func(w http.ResponseWriter, r *http.Request) {
		put.Add(1)
		var payload map[string]string
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		assert.Equal(t, "file-revision", payload["last_commit_id"])
		assert.Equal(t, "state", payload["branch"])
		assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("next")), payload["content"])
		fmt.Fprint(w, `{"file_path":"journal.json"}`)
	})
	require.NoError(t, c.WriteFileIfRevision(context.Background(), "o", "r", "state", "journal.json", "file-revision", "checkpoint [skip ci]", []byte("next")))
	require.Equal(t, int32(1), put.Load())
}
func TestVersionedWriteConflictAndNoRetry(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusNotFound, http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c, mux := setupTest(t)
			var calls atomic.Int32
			mux.HandleFunc("PUT /api/v4/projects/o%2Fr/repository/files/journal.json", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				fmt.Fprint(w, `{"message":"file has changed"}`)
			})
			err := c.WriteFileIfRevision(context.Background(), "o", "r", "state", "journal.json", "old", "checkpoint", []byte("x"))
			require.Error(t, err)
			require.NotErrorIs(t, err, forge.ErrConflict)
			require.Equal(t, int32(1), calls.Load())
		})
	}
}
func TestVersionedCreateNeverUpserts(t *testing.T) {
	c, mux := setupTest(t)
	var calls atomic.Int32
	mux.HandleFunc("POST /api/v4/projects/o%2Fr/repository/files/journal.json", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload map[string]string
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		assert.NotContains(t, payload, "last_commit_id")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"message":"A file with this name already exists"}`)
	})
	require.ErrorIs(t, c.WriteFileIfRevision(context.Background(), "o", "r", "state", "journal.json", "", "initialize", []byte("x")), forge.ErrConflict)
	require.Equal(t, int32(1), calls.Load())
}

func TestVersionedWriteRecognizesOnlyExactReferenceRaceRejection(t *testing.T) {
	const rejection = "9:reference update: reference does not point to expected object."
	for _, tc := range []struct {
		name     string
		status   int
		message  string
		conflict bool
	}{
		{"missing project", http.StatusNotFound, "404 Project Not Found", false},
		{"missing branch", http.StatusNotFound, "404 Branch Not Found", false},
		{"empty commit message", http.StatusBadRequest, "commit_message is empty", false},
		{"invalid last commit", http.StatusBadRequest, "last_commit_id is invalid", false},
		{"unrelated changed setting", http.StatusBadRequest, "setting changed by administrator", false},
		{"unrelated existing branch", http.StatusBadRequest, "Branch already exists", false},
		{"file revision mismatch", http.StatusBadRequest, "You are attempting to update a file that has changed since you started editing it.", true},
		{"reference CAS rejected", http.StatusBadRequest, rejection, true},
		{"named reference rejected", http.StatusBadRequest, "Could not update refs/heads/state. Please refresh and try again.", true},
		{"different reference", http.StatusBadRequest, "Could not update refs/heads/other. Please refresh and try again.", false},
		{"localized rejection", http.StatusBadRequest, "Der Branch konnte nicht aktualisiert werden.", false},
		{"unknown bad request", http.StatusBadRequest, "reference update failed", false},
		{"same text in server failure", http.StatusInternalServerError, rejection, false},
		{"same text in permission failure", http.StatusForbidden, rejection, false},
		{"same text in rate limit", http.StatusTooManyRequests, rejection, false},
		{"extra suffix is not proof", http.StatusBadRequest, rejection + " Response acknowledgement lost.", false},
		{"extra prefix is not proof", http.StatusBadRequest, "Unknown failure: " + rejection, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, mux := setupTest(t)
			var calls atomic.Int32
			mux.HandleFunc("PUT /api/v4/projects/o%2Fr/repository/files/journal.json", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"message": tc.message}))
			})
			err := c.WriteFileIfRevision(context.Background(), "o", "r", "state", "journal.json", "old", "checkpoint", []byte("next"))
			require.Error(t, err)
			if tc.conflict {
				require.ErrorIs(t, err, forge.ErrConflict)
			} else {
				require.NotErrorIs(t, err, forge.ErrConflict)
			}
			require.Equal(t, int32(1), calls.Load(), "the transport must never replay a conditional write")
		})
	}
}

func TestJournalWriteNeverFollowsRedirect(t *testing.T) {
	c, mux := setupTest(t)
	var calls, redirects atomic.Int32
	mux.HandleFunc("PUT /api/v4/projects/o%2Fr/repository/files/journal.json", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Location", "/unexpected")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/unexpected", func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		w.WriteHeader(http.StatusCreated)
	})
	err := c.WriteFileIfRevision(context.Background(), "o", "r", "state", "journal.json", "old", "checkpoint", []byte(`{}`))
	require.Error(t, err)
	require.EqualValues(t, 1, calls.Load())
	require.Zero(t, redirects.Load())
}

func TestVersionedCreateAcceptsCreated(t *testing.T) {
	c, mux := setupTest(t)
	var calls atomic.Int32
	mux.HandleFunc("POST /api/v4/projects/o%2Fr/repository/files/journal.json", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode create payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, exists := payload["last_commit_id"]; exists {
			t.Error("create sent last_commit_id")
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"file_path":"journal.json","branch":"state"}`)
	})
	if err := c.WriteFileIfRevision(context.Background(), "o", "r", "state", "journal.json", "", "initialize", []byte("x")); err != nil {
		t.Fatalf("create versioned file: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("create calls = %d, want 1", got)
	}
}
