package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeFake stands in for Jira behind a gateway client. The first POST to
// postPath fails with a post-send transport error; whether Jira applied it,
// and after how many reads the result shows, is up to the test.
type writeFake struct {
	t        *testing.T
	postPath string

	mu sync.Mutex
	// applyFirst makes the failed first POST take effect in Jira.
	applyFirst bool
	// visibleAfter is how many reads must happen before an applied write
	// shows in reads.
	visibleAfter int
	// readErr makes every read fail with a 400.
	readErr bool
	// postErrs are transport errors returned by the POSTs, in order; the
	// default is a response timeout on the first POST only.
	postErrs []error
	// bodyFailFirst makes the first POST succeed in Jira and answer 2xx
	// with a body that fails while it is read.
	bodyFailFirst bool
	// startStatus is the status an issue shows before a write applies; the
	// default is "To Do" (ID 1).
	startStatus Status
	// appliedStatus is the status an issue shows once a write applies; the
	// default is "In Review" (ID 3).
	appliedStatus *Status

	posts   [][]byte
	reads   int
	applied [][]byte // request bodies Jira applied
	// readQueries are the request bodies of searches, or URL queries of GETs.
	readQueries []string
}

// failingReader fails every read with err.
type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func newWriteFake(t *testing.T, postPath string) *writeFake {
	return &writeFake{t: t, postPath: postPath, postErrs: []error{&timeoutErr{}}}
}

func (f *writeFake) client(t *testing.T) *LiveClient {
	t.Helper()
	c := newTenantClient(t, roundTripFunc(f.roundTrip), WithCloudID(testCloudID))
	c.writeCheckDelays = []time.Duration{0, 0, 0}
	return c
}

const fakeAPIPrefix = "/ex/jira/" + testCloudID + "/rest/api/3"

func (f *writeFake) roundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(req.URL.Path, fakeAPIPrefix)
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	if req.Method == http.MethodPost && path == f.postPath {
		n := len(f.posts)
		f.posts = append(f.posts, body)
		if n == 0 && f.bodyFailFirst {
			f.applied = append(f.applied, body)
			resp := f.writeResponse(req)
			resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"id":"2`), failingReader{io.ErrUnexpectedEOF}))
			return resp, nil
		}
		if n < len(f.postErrs) && f.postErrs[n] != nil {
			if n == 0 && f.applyFirst {
				f.applied = append(f.applied, body)
			}
			return nil, f.postErrs[n]
		}
		f.applied = append(f.applied, body)
		return f.writeResponse(req), nil
	}
	f.reads++
	if req.Method == http.MethodPost {
		f.readQueries = append(f.readQueries, string(body))
	} else {
		f.readQueries = append(f.readQueries, req.URL.RawQuery)
	}
	if f.readErr {
		return testResponse(req, http.StatusBadRequest, `{"errorMessages":["read refused"]}`), nil
	}
	visible := f.applied
	if f.reads <= f.visibleAfter {
		visible = nil
	}
	return f.readResponse(req, path, visible), nil
}

func (f *writeFake) writeResponse(req *http.Request) *http.Response {
	switch {
	case strings.HasSuffix(f.postPath, "/comment"):
		return testResponse(req, http.StatusCreated, `{"id":"20002"}`)
	case f.postPath == "/issue":
		return testResponse(req, http.StatusCreated, `{"id":"30003","key":"PROJ-9"}`)
	default:
		return testResponse(req, http.StatusNoContent, "")
	}
}

// readResponse answers a check read with the writes visible so far.
func (f *writeFake) readResponse(req *http.Request, path string, visible [][]byte) *http.Response {
	switch {
	case strings.HasSuffix(path, "/comment"):
		page := CommentPage{Comments: []Comment{{ID: "10000", Properties: []CommentProperty{{Key: writeIDPropertyKey, Value: json.RawMessage(`{"id":"someone-else"}`)}}}}}
		for _, b := range visible {
			var r commentRequest
			require.NoError(f.t, json.Unmarshal(b, &r))
			page.Comments = append([]Comment{{ID: "10001", Properties: r.Properties}}, page.Comments...)
		}
		page.Total = len(page.Comments)
		data, _ := json.Marshal(page)
		return testResponse(req, http.StatusOK, string(data))
	case path == "/search/jql":
		result := SearchResult{IsLast: true, Issues: []Issue{{ID: "1", Key: "PROJ-1",
			Properties: map[string]json.RawMessage{writeIDPropertyKey: json.RawMessage(`{"id":"someone-else"}`)}}}}
		for _, b := range visible {
			var r struct {
				Properties []EntityPropertyValue `json:"properties"`
			}
			require.NoError(f.t, json.Unmarshal(b, &r))
			require.Len(f.t, r.Properties, 1)
			result.Issues = append([]Issue{{ID: "30003", Key: "PROJ-9",
				Properties: map[string]json.RawMessage{r.Properties[0].Key: r.Properties[0].Value}}}, result.Issues...)
		}
		data, _ := json.Marshal(result)
		return testResponse(req, http.StatusOK, string(data))
	case strings.HasPrefix(path, "/issue/"):
		status := Status{ID: "1", Name: "To Do"}
		if f.startStatus != (Status{}) {
			status = f.startStatus
		}
		if len(visible) > 0 {
			status = Status{ID: "3", Name: "In Review"}
			if f.appliedStatus != nil {
				status = *f.appliedStatus
			}
		}
		data, _ := json.Marshal(map[string]any{"key": "PROJ-1", "fields": map[string]any{"status": status}})
		return testResponse(req, http.StatusOK, string(data))
	}
	f.t.Errorf("unexpected request %s %s", req.Method, path)
	return testResponse(req, http.StatusNotFound, "{}")
}

// commentWriteID returns the write ID property of a comment request body.
func commentWriteID(t *testing.T, body []byte) string {
	t.Helper()
	var r commentRequest
	require.NoError(t, json.Unmarshal(body, &r))
	for _, p := range r.Properties {
		if p.Key == writeIDPropertyKey {
			var v writeIDProperty
			require.NoError(t, json.Unmarshal(p.Value, &v))
			return v.ID
		}
	}
	t.Fatal("comment request has no write ID")
	return ""
}

func TestWriteIDValue(t *testing.T) {
	t.Parallel()
	v := writeIDValue("abc")
	assert.JSONEq(t, `{"id":"abc"}`, string(v), "Jira only accepts a JSON object as a create-time property value")
	assert.True(t, hasWriteID(v, "abc"))
	assert.False(t, hasWriteID(v, "other"))
	assert.False(t, hasWriteID(json.RawMessage(`"abc"`), "abc"), "a bare string is not a write ID value")
	assert.False(t, hasWriteID(json.RawMessage(`null`), ""))
	assert.False(t, hasWriteID(json.RawMessage(`{}`), ""))
	assert.False(t, hasWriteID(nil, "abc"))
}

func TestCreateComment_PostSendFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		applyFirst   bool
		visibleAfter int
		wantPosts    int
		wantReads    int
		wantID       string
	}{
		{name: "applied: found, not repeated", applyFirst: true, wantPosts: 1, wantReads: 1, wantID: "10001"},
		{name: "applied, visible on the third check", applyFirst: true, visibleAfter: 2, wantPosts: 1, wantReads: 3, wantID: "10001"},
		{name: "not applied: repeated once", wantPosts: 2, wantReads: 3, wantID: "20002"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newWriteFake(t, "/issue/PROJ-1/comment")
			f.applyFirst, f.visibleAfter = tt.applyFirst, tt.visibleAfter
			comment, err := f.client(t).CreateComment(context.Background(), "PROJ-1", "triage result")
			require.NoError(t, err)
			assert.Equal(t, tt.wantID, comment.ID)
			require.Len(t, f.posts, tt.wantPosts)
			assert.Equal(t, tt.wantReads, f.reads)
			assert.Len(t, f.applied, 1, "the comment exists exactly once")
			if tt.wantPosts == 2 {
				assert.Equal(t, f.posts[0], f.posts[1], "the repeat is the same request, with the same write ID")
			}
			assert.NotEmpty(t, commentWriteID(t, f.posts[0]))
			assert.Contains(t, f.readQueries[0], "orderBy=-created")
			assert.Contains(t, f.readQueries[0], "expand=properties")
		})
	}
}

func TestCreateComment_UniqueWriteIDs(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue/PROJ-1/comment")
	f.postErrs = nil
	c := f.client(t)
	_, err := c.CreateComment(context.Background(), "PROJ-1", "one")
	require.NoError(t, err)
	_, err = c.CreateComment(context.Background(), "PROJ-1", "two")
	require.NoError(t, err)
	require.Len(t, f.posts, 2)
	assert.NotEqual(t, commentWriteID(t, f.posts[0]), commentWriteID(t, f.posts[1]))
	assert.Zero(t, f.reads, "a write that succeeds is not checked")
}

func TestCreateComment_CheckFailsNoRepeat(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue/PROJ-1/comment")
	f.readErr = true
	_, err := f.client(t).CreateComment(context.Background(), "PROJ-1", "triage result")
	require.Error(t, err)
	assert.ErrorIs(t, err, errOutcomeUnknown)
	assert.Contains(t, err.Error(), "could not check whether it was applied")
	assert.Contains(t, err.Error(), "read refused")
	assert.Len(t, f.posts, 1, "an unconfirmed write is not repeated blind")
	assert.Equal(t, 3, f.reads)
}

func TestCreateComment_RepeatFails(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue/PROJ-1/comment")
	f.postErrs = []error{&timeoutErr{}, io.ErrUnexpectedEOF}
	_, err := f.client(t).CreateComment(context.Background(), "PROJ-1", "triage result")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repeat of unconfirmed write")
	assert.Len(t, f.posts, 2, "the write is repeated only once")
	assert.Equal(t, 3, f.reads, "the repeat's failure is not checked again")
}

func TestCreateComment_ContextEndsWhileChecking(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var posts, reads int
	c := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			reads++
			return testResponse(req, http.StatusOK, `{"comments":[],"total":0}`), nil
		}
		posts++
		// The context ends while confirmWrite waits for its first check,
		// after do has returned the failure.
		time.AfterFunc(50*time.Millisecond, cancel)
		return nil, &timeoutErr{}
	}), WithCloudID(testCloudID))
	c.writeCheckDelays = []time.Duration{time.Hour}
	_, err := c.CreateComment(ctx, "PROJ-1", "triage result")
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, errOutcomeUnknown)
	assert.Contains(t, err.Error(), "stopped checking")
	assert.Equal(t, 1, posts)
	assert.Zero(t, reads)
}

func TestCreateComment_4xxNotChecked(t *testing.T) {
	t.Parallel()
	var posts, reads int
	c := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			reads++
		} else {
			posts++
		}
		return testResponse(req, http.StatusBadRequest, `{"errorMessages":["bad"]}`), nil
	}), WithCloudID(testCloudID))
	c.writeCheckDelays = []time.Duration{0}
	_, err := c.CreateComment(context.Background(), "PROJ-1", "x")
	require.Error(t, err)
	assert.NotErrorIs(t, err, errOutcomeUnknown)
	assert.Equal(t, 1, posts)
	assert.Zero(t, reads)
}

func TestApplyTransition_PostSendFailure(t *testing.T) {
	t.Parallel()
	review := Transition{ID: "21", Name: "Review", To: Status{ID: "3", Name: "In Review"}}
	tests := []struct {
		name         string
		applyFirst   bool
		visibleAfter int
		wantPosts    int
		wantReads    int
	}{
		// Each case starts with a read of the status before the write.
		{name: "applied: status shows target, not repeated", applyFirst: true, wantPosts: 1, wantReads: 2},
		{name: "applied, visible on the second check", applyFirst: true, visibleAfter: 2, wantPosts: 1, wantReads: 3},
		{name: "not applied: repeated once", wantPosts: 2, wantReads: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newWriteFake(t, "/issue/PROJ-1/transitions")
			f.applyFirst, f.visibleAfter = tt.applyFirst, tt.visibleAfter
			err := f.client(t).ApplyTransition(context.Background(), "PROJ-1", review, nil, "**Ready**")
			require.NoError(t, err)
			require.Len(t, f.posts, tt.wantPosts)
			assert.Equal(t, tt.wantReads, f.reads)
			assert.Len(t, f.applied, 1, "the transition and its comment are applied once")
			if tt.wantPosts == 2 {
				assert.Equal(t, f.posts[0], f.posts[1])
			}
			assert.Equal(t, "fields=status", f.readQueries[0])
		})
	}
}

func TestApplyTransition_SelfTransitionNotConfirmedByStatus(t *testing.T) {
	t.Parallel()
	review := Transition{ID: "21", Name: "Review", To: Status{ID: "3", Name: "In Review"}}
	f := newWriteFake(t, "/issue/PROJ-1/transitions")
	f.startStatus = Status{ID: "3", Name: "In Review"}
	err := f.client(t).ApplyTransition(context.Background(), "PROJ-1", review, map[string]any{"resolution": "x"}, "**Ready**")
	require.ErrorIs(t, err, errOutcomeUnknown)
	assert.Len(t, f.posts, 1, "a status that already matched proves nothing, and the write is not repeated")
	assert.Equal(t, 1, f.reads, "only the status before the write is read")
}

// TestApplyTransition_StatusComparedByID covers the target and the issue's
// status differing in name or in ID, before the write and in the check.
func TestApplyTransition_StatusComparedByID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		target        Status
		start         Status
		applied       Status
		wantPosts     int
		wantReads     int
		wantErrUnsure bool
	}{
		{
			name:      "renamed status: same ID, new name, confirmed",
			target:    Status{ID: "3", Name: "In Review"},
			applied:   Status{ID: "3", Name: "Code Review"},
			wantPosts: 1, wantReads: 2,
		},
		{
			name:      "other status with the target's name: different ID, not confirmed, repeated",
			target:    Status{ID: "3", Name: "In Review"},
			applied:   Status{ID: "7", Name: "In Review"},
			wantPosts: 2, wantReads: 4,
		},
		{
			name:          "before the write the issue is in a status with the target's ID under another name: not checked",
			target:        Status{ID: "3", Name: "In Review"},
			start:         Status{ID: "3", Name: "Code Review"},
			wantPosts:     1,
			wantReads:     1,
			wantErrUnsure: true,
		},
		{
			name:      "before the write the issue is in another status with the target's name: checked by ID",
			target:    Status{ID: "3", Name: "In Review"},
			start:     Status{ID: "7", Name: "In Review"},
			applied:   Status{ID: "3", Name: "In Review"},
			wantPosts: 1, wantReads: 2,
		},
		{
			name:      "target without an ID: falls back to the name",
			target:    Status{Name: "In Review"},
			applied:   Status{ID: "3", Name: "In Review"},
			wantPosts: 1, wantReads: 2,
		},
		{
			name:      "target without an ID: a different name is not confirmed",
			target:    Status{Name: "In Review"},
			applied:   Status{ID: "3", Name: "Code Review"},
			wantPosts: 2, wantReads: 4,
		},
		{
			name:      "target with an ID only: confirmed by ID",
			target:    Status{ID: "3"},
			applied:   Status{ID: "3", Name: "Whatever"},
			wantPosts: 1, wantReads: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newWriteFake(t, "/issue/PROJ-1/transitions")
			f.applyFirst = tt.applied != (Status{})
			f.startStatus = tt.start
			if tt.applied != (Status{}) {
				f.appliedStatus = &tt.applied
			}
			err := f.client(t).ApplyTransition(context.Background(), "PROJ-1", Transition{ID: "21", To: tt.target}, nil, "")
			if tt.wantErrUnsure {
				require.ErrorIs(t, err, errOutcomeUnknown)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, f.posts, tt.wantPosts)
			assert.Equal(t, tt.wantReads, f.reads)
		})
	}
}

func TestApplyTransition_StatusReadFailsBeforeWrite(t *testing.T) {
	t.Parallel()
	review := Transition{ID: "21", Name: "Review", To: Status{ID: "3", Name: "In Review"}}
	f := newWriteFake(t, "/issue/PROJ-1/transitions")
	f.readErr = true
	err := f.client(t).ApplyTransition(context.Background(), "PROJ-1", review, nil, "")
	require.ErrorIs(t, err, errOutcomeUnknown)
	assert.Len(t, f.posts, 1)
	assert.Equal(t, 1, f.reads)
}

func TestCreateComment_BodyReadFailureConfirmed(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue/PROJ-1/comment")
	f.bodyFailFirst = true
	comment, err := f.client(t).CreateComment(context.Background(), "PROJ-1", "triage result")
	require.NoError(t, err)
	assert.Equal(t, "10001", comment.ID)
	assert.Len(t, f.posts, 1, "a comment found by its write ID is not posted again")
	assert.Equal(t, 1, f.reads)
}

func TestCreateIssue_BodyReadFailureConfirmed(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue")
	f.bodyFailFirst = true
	created, err := f.client(t).CreateIssue(context.Background(), CreateIssueInput{ProjectKey: "PROJ", IssueType: "Task", Summary: "s"})
	require.NoError(t, err)
	assert.Equal(t, "PROJ-9", created.Key)
	assert.Len(t, f.posts, 1)
	assert.Len(t, f.applied, 1)
}

// neverVisible keeps an applied write out of every check read.
const neverVisible = 1 << 30

func TestCreateComment_BodyReadFailureNeverFoundNotRepeated(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue/PROJ-1/comment")
	f.bodyFailFirst = true
	f.visibleAfter = neverVisible
	_, err := f.client(t).CreateComment(context.Background(), "PROJ-1", "triage result")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the write was applied but its result could not be read")
	assert.ErrorIs(t, err, errWriteApplied)
	assert.Len(t, f.posts, 1, "Jira answered 2xx, so the comment is never posted again")
	assert.Len(t, f.applied, 1)
	assert.Equal(t, 3, f.reads, "every check ran")
}

func TestCreateIssue_BodyReadFailureNeverFoundNotRepeated(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue")
	f.bodyFailFirst = true
	f.visibleAfter = neverVisible
	created, err := f.client(t).CreateIssue(context.Background(), CreateIssueInput{ProjectKey: "PROJ", IssueType: "Task", Summary: "s"})
	require.Error(t, err)
	assert.Nil(t, created)
	assert.Contains(t, err.Error(), "the write was applied but its result could not be read")
	assert.ErrorIs(t, err, errWriteApplied)
	assert.Len(t, f.posts, 1, "Jira answered 2xx, so the issue is never created again")
	assert.Len(t, f.applied, 1)
	assert.Equal(t, 3, f.reads, "every check ran")
}

func TestCreateComment_BodyReadFailureCancelledNotMarked(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := testResponse(req, http.StatusCreated, "")
		cancel()
		resp.Body = io.NopCloser(failingReader{io.ErrUnexpectedEOF})
		return resp, nil
	}), WithCloudID(testCloudID))
	_, err := c.CreateComment(ctx, "PROJ-1", "x")
	require.Error(t, err)
	assert.NotErrorIs(t, err, errOutcomeUnknown, "a caller's cancelled context is reported as is")
}

func TestApplyTransition_NoTargetStatusNotChecked(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue/PROJ-1/transitions")
	err := f.client(t).ApplyTransition(context.Background(), "PROJ-1", Transition{ID: "21"}, nil, "")
	require.ErrorIs(t, err, errOutcomeUnknown)
	assert.Len(t, f.posts, 1)
	assert.Zero(t, f.reads)
}

// createIssueWriteID returns the write ID property of a create request.
func createIssueWriteID(t *testing.T, body []byte) string {
	t.Helper()
	var r struct {
		Properties []EntityPropertyValue `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(body, &r))
	require.Len(t, r.Properties, 1)
	require.Equal(t, writeIDPropertyKey, r.Properties[0].Key)
	var v writeIDProperty
	require.NoError(t, json.Unmarshal(r.Properties[0].Value, &v))
	return v.ID
}

func TestCreateIssue_PostSendFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		applyFirst   bool
		visibleAfter int
		wantPosts    int
		wantReads    int
	}{
		{name: "applied: found by write ID, not repeated", applyFirst: true, wantPosts: 1, wantReads: 1},
		{name: "applied, indexed by the third check", applyFirst: true, visibleAfter: 2, wantPosts: 1, wantReads: 3},
		{name: "not applied: repeated once", wantPosts: 2, wantReads: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newWriteFake(t, "/issue")
			f.applyFirst, f.visibleAfter = tt.applyFirst, tt.visibleAfter
			created, err := f.client(t).CreateIssue(context.Background(), CreateIssueInput{ProjectKey: `PR"OJ`, IssueType: "Task", Summary: "t"})
			require.NoError(t, err)
			assert.Equal(t, "PROJ-9", created.Key)
			assert.Equal(t, "30003", created.ID)
			require.Len(t, f.posts, tt.wantPosts)
			assert.Equal(t, tt.wantReads, f.reads)
			assert.Len(t, f.applied, 1, "the issue exists exactly once")
			assert.NotEmpty(t, createIssueWriteID(t, f.posts[0]))
			if tt.wantPosts == 2 {
				assert.Equal(t, f.posts[0], f.posts[1], "the repeat carries the same write ID")
			}
			var search searchRequest
			require.NoError(t, json.Unmarshal([]byte(f.readQueries[0]), &search))
			assert.Equal(t, `project = "PR\"OJ" AND creator = currentUser() AND created >= -15m ORDER BY created DESC`, search.JQL)
			assert.Equal(t, []string{writeIDPropertyKey}, search.Properties)
		})
	}
}

func TestCreateIssue_SearchFailsNoRepeat(t *testing.T) {
	t.Parallel()
	f := newWriteFake(t, "/issue")
	f.readErr = true
	_, err := f.client(t).CreateIssue(context.Background(), CreateIssueInput{ProjectKey: "PROJ", IssueType: "Task", Summary: "t"})
	require.ErrorIs(t, err, errOutcomeUnknown)
	assert.Len(t, f.posts, 1, "no second issue is created without a successful check")
}

func TestDo_OutcomeUnknownOnlyForPostSendWriteFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		method      string
		path        string
		err         error
		cancelled   bool
		wantUnknown bool
	}{
		{name: "POST response timeout", method: http.MethodPost, path: "/issue", err: &timeoutErr{}, wantUnknown: true},
		{name: "POST connect errors to the last attempt", method: http.MethodPost, path: "/issue", err: connectErr()},
		{name: "GET response timeout after retries", method: http.MethodGet, path: "/myself", err: &timeoutErr{}},
		{name: "search POST is idempotent", method: http.MethodPost, path: "/search/jql", err: io.ErrUnexpectedEOF},
		{name: "caller cancelled", method: http.MethodPost, path: "/issue", err: context.Canceled, cancelled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := newTenantClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tt.cancelled {
					cancel()
				}
				return nil, tt.err
			}), WithCloudID(testCloudID))
			err := c.do(ctx, tt.method, tt.path, strings.NewReader(`{}`), nil)
			require.Error(t, err)
			assert.Equal(t, tt.wantUnknown, errors.Is(err, errOutcomeUnknown), "%v", err)
		})
	}
}

// TestConfirmWrite_Logs is not parallel: it redirects the standard logger.
func TestConfirmWrite_Logs(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	f := newWriteFake(t, "/issue/PROJ-1/comment")
	f.applyFirst = true
	_, err := f.client(t).CreateComment(context.Background(), "PROJ-1", "a")
	require.NoError(t, err)
	writeID := commentWriteID(t, f.posts[0])

	g := newWriteFake(t, "/issue/PROJ-1/comment")
	_, err = g.client(t).CreateComment(context.Background(), "PROJ-1", "b")
	require.NoError(t, err)
	repeatID := commentWriteID(t, g.posts[0])

	out := buf.String()
	assert.Contains(t, out, "jira: POST /issue/PROJ-1/comment: outcome unknown for write "+writeID+": ")
	assert.Contains(t, out, "checking whether it was applied")
	assert.Contains(t, out, "jira: POST /issue/PROJ-1/comment: write "+writeID+" found on check 1/3; not repeating it")
	assert.Contains(t, out, "jira: POST /issue/PROJ-1/comment: write "+repeatID+" not found after 3 checks; repeating it once")
}

func TestWriteChecks_Default(t *testing.T) {
	t.Parallel()
	c, err := New(testToken, WithBaseURL("https://example.atlassian.net"))
	require.NoError(t, err)
	delays := c.writeChecks()
	assert.Equal(t, defaultWriteCheckDelays, delays)
	var total time.Duration
	for _, d := range delays {
		total += d
	}
	assert.Less(t, total, requestTimeout, "checking takes less time than the failed request already did")
}
