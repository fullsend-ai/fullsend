package supersede

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const newestURL = "https://gitlab.example.com/o/r/-/merge_requests/1#note_102"

// foldingClient is a forge that folds by editing. Its comments carry no
// node ID, as on GitLab.
type foldingClient struct {
	*forge.FakeClient
	failID int
}

func (c *foldingClient) ReplaceCommentBody(ctx context.Context, owner, repo string, _, commentID int, body string) error {
	if commentID == c.failID {
		return errors.New("forbidden")
	}
	return c.UpdateIssueComment(ctx, owner, repo, commentID, body)
}

func newFoldingClient(comments ...forge.IssueComment) *foldingClient {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{"o/r/1": comments}
	return &foldingClient{FakeClient: client}
}

func editedIDs(client *foldingClient) []int {
	var ids []int
	for _, u := range client.UpdatedComments {
		ids = append(ids, u.CommentID)
	}
	return ids
}

func TestMinimize_FoldsByEditingOwnEarlierResultsOnly(t *testing.T) {
	client := newFoldingClient(
		forge.IssueComment{ID: 100, Body: testMarker + "\nFirst result.", Author: "bot"},
		forge.IssueComment{ID: 101, Body: testMarker + "\nPlanted by someone else.", Author: "mallory"},
		forge.IssueComment{ID: 102, Body: "<!-- fullsend:other-result -->\nAnother agent's result.", Author: "bot"},
		forge.IssueComment{ID: 103, Body: testMarker + "\nThis run.", Author: "bot"},
		forge.IssueComment{ID: 104, Body: testMarker + "\nA concurrent run posted later.", Author: "bot"},
	)
	newest := forge.IssueComment{ID: 103, Author: "bot", HTMLURL: newestURL}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))

	assert.Equal(t, []int{100}, editedIDs(client))
	assert.Equal(t, testMarker+"\n<!-- fullsend:superseded -->\n<details>\n"+
		`<summary>Superseded by <a href="`+newestURL+`">a newer result</a></summary>`+
		"\n\nFirst result.\n\n</details>\n", client.UpdatedComments[0].Body)
	assert.Empty(t, client.MinimizedComments)
	assert.Contains(t, out.String(), "Folded 1 of 1 superseded comment(s)")
}

func TestMinimize_FoldsByEditingOnlyOnce(t *testing.T) {
	client := newFoldingClient(
		forge.IssueComment{ID: 100, Body: testMarker + "\nFirst result.", Author: "bot"},
		forge.IssueComment{ID: 101, Body: testMarker + "\nSecond result.", Author: "bot"},
		forge.IssueComment{ID: 102, Body: testMarker + "\nThird result.", Author: "bot"},
	)
	for _, id := range []int{101, 102} {
		newest := forge.IssueComment{ID: id, Author: "bot"}
		Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(io.Discard))
	}
	assert.Equal(t, []int{100, 101}, editedIDs(client), "a folded comment is not folded again")
}

func TestMinimize_FoldFailureContinues(t *testing.T) {
	client := newFoldingClient(
		forge.IssueComment{ID: 100, Body: testMarker + "\nOlder.", Author: "bot"},
		forge.IssueComment{ID: 101, Body: testMarker + "\nOld.", Author: "bot"},
	)
	client.failID = 100
	newest := forge.IssueComment{ID: 102, Author: "bot"}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Equal(t, []int{101}, editedIDs(client))
	assert.Contains(t, out.String(), "Could not fold comment 100")
	assert.Contains(t, out.String(), "Folded 1 of 2 superseded comment(s)")
}

func TestFoldBody(t *testing.T) {
	ledger := "<!-- fullsend:review-findings-v2:eyJ2IjoyfQ== -->"
	head := "<!-- **Head SHA:** e4af5ebb5201831953d67206fc0e98c0dd592885 -->"
	open := foldedMarker + "\n<details>\n<summary>Superseded by a newer result</summary>\n\n"
	for name, tc := range map[string]struct{ body, want string }{
		"every leading marker line stays on top": {
			testMarker + "\n" + ledger + "\n\n" + head + "\n\n## Review\n\nText.\n",
			testMarker + "\n" + ledger + "\n\n" + head + "\n\n" + open + "## Review\n\nText.\n\n</details>\n",
		},
		"a later HTML comment stays in the text": {
			testMarker + "\nText.\n" + head,
			testMarker + "\n" + open + "Text.\n" + head + "\n\n</details>\n",
		},
		"a line with text between comments is text": {
			testMarker + "\n<!-- a --> Text. <!-- b -->",
			testMarker + "\n" + open + "<!-- a --> Text. <!-- b -->\n\n</details>\n",
		},
		"an unclosed comment is text": {
			testMarker + "\n<!-- open",
			testMarker + "\n" + open + "<!-- open\n\n</details>\n",
		},
		"an indented first line keeps its indentation": {
			testMarker + "\n\n    code\n\nText.\n",
			testMarker + "\n\n" + open + "    code\n\nText.\n\n</details>\n",
		},
		"marker only": {
			testMarker,
			testMarker + "\n" + open + "\n\n</details>\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := foldBody(tc.body, "")
			assert.Equal(t, tc.want, got)
			assert.True(t, strings.HasPrefix(got, testMarker))
			assert.True(t, isFolded(got))
			assert.False(t, isFolded(tc.body))
		})
	}
}

func TestFoldBody_EscapesURL(t *testing.T) {
	assert.Contains(t, foldBody(testMarker+"\nText.", `https://x/"><script>`), `<a href="https://x/&#34;&gt;&lt;script&gt;">`)
}

func TestIsFolded_IgnoresQuotedMarker(t *testing.T) {
	assert.False(t, isFolded(testMarker+"\nText.\n"+foldedMarker))
}

// The real GitLab client must edit the note on the merge request it was
// listed on, without scanning for the note's parent.
func TestMinimize_GitLabClientEditsTheNoteInPlace(t *testing.T) {
	const notes = "/api/v4/projects/o%2Fr/merge_requests/1/notes"
	edited := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch path := r.URL.EscapedPath(); {
		case r.Method == http.MethodGet && path == notes:
			assert.NoError(t, json.NewEncoder(w).Encode([]map[string]any{
				{"id": 100, "body": testMarker + "\nFirst result.", "author": map[string]any{"username": "bot"}},
				{"id": 102, "body": testMarker + "\nSecond result.", "author": map[string]any{"username": "bot"}},
			}))
		case r.Method == http.MethodPut && strings.HasPrefix(path, notes+"/"):
			var body map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			edited[strings.TrimPrefix(path, notes+"/")] = body["body"]
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := gitlab.New("test-token", gitlab.WithBaseURL(srv.URL), gitlab.WithNoteTarget("merge_requests"))
	require.NoError(t, err)

	newest := forge.IssueComment{ID: 102, Author: "bot", HTMLURL: newestURL}
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(io.Discard))

	assert.Equal(t, map[string]string{"100": foldBody(testMarker+"\nFirst result.", newestURL)}, edited)
}
