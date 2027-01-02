package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadFirstRegularFile(t *testing.T) {
	const tip = `[{"sha":"head","commit":{"tree":{"sha":"root"}}}]`
	type entry struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	file := func(name, mode, content string) entry {
		return entry{name, mode, "blob", blobSHA([]byte(content))}
	}
	dir := entry{".github", "040000", "tree", "github"}
	lower := file("CODEOWNERS", "100644", "lower")
	paths := []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}
	for _, tc := range []struct {
		name                   string
		tip                    string
		root, github           []entry
		truncated              bool
		missingTree            bool
		readStatus             int
		raw, wantPath, wantErr string
	}{
		{name: "executable file wins", root: []entry{dir, lower}, github: []entry{file("CODEOWNERS", "100755", "first")}, raw: "first", wantPath: paths[0]},
		{name: "unread lower priority directory is irrelevant", root: []entry{lower, {"docs", "040000", "tree", "unused"}}, raw: "lower", wantPath: paths[1]},
		{name: "existing empty file", root: []entry{dir, file("CODEOWNERS", "100644", "")}, github: []entry{}, wantPath: paths[1]},
		{name: "all absent", root: []entry{dir}, github: []entry{}},
		{name: "symbolic link", root: []entry{dir, lower}, github: []entry{{"CODEOWNERS", "120000", "blob", "link"}}, wantErr: "expected a regular file"},
		{name: "directory", root: []entry{{"CODEOWNERS", "040000", "tree", "dir"}}, wantErr: "expected a regular file"},
		{name: "submodule", root: []entry{{"CODEOWNERS", "160000", "commit", "sub"}}, wantErr: "expected a regular file"},
		{name: "unknown mode", root: []entry{{"CODEOWNERS", "", "blob", "id"}}, wantErr: "expected a regular file"},
		{name: "symbolic link parent", root: []entry{{".github", "120000", "blob", "link"}, lower}, wantErr: "symbolic link"},
		{name: "missing blob ID", root: []entry{{"CODEOWNERS", "100644", "blob", ""}}, wantErr: "regular file"},
		{name: "missing tip", tip: "[]", wantErr: "missing its commit or tree SHA"},
		{name: "unreadable tip", tip: "{", wantErr: "decode default branch tip"},
		{name: "incomplete directory listing", truncated: true, wantErr: "truncated"},
		{name: "missing directory listing", missingTree: true, wantErr: "missing tree listing"},
		{name: "missing pinned body", root: []entry{lower}, readStatus: http.StatusNotFound, wantErr: "reading CODEOWNERS"},
		{name: "incomplete body", root: []entry{lower}, raw: "low", wantErr: "content does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := map[string]int{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				p := strings.TrimPrefix(r.URL.Path, "/repos/org/repo/")
				reads[p]++
				switch p {
				case "commits":
					assert.Equal(t, "1", r.URL.Query().Get("per_page"))
					if tc.tip == "" {
						fmt.Fprint(w, tip)
					} else {
						fmt.Fprint(w, tc.tip)
					}
				case "git/trees/root", "git/trees/github":
					if tc.missingTree {
						fmt.Fprint(w, "{}")
						return
					}
					entries := tc.root
					if p == "git/trees/github" {
						entries = tc.github
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"tree": entries, "truncated": tc.truncated})
				case "contents/CODEOWNERS", "contents/.github/CODEOWNERS":
					assert.Equal(t, "head", r.URL.Query().Get("ref"))
					assert.Equal(t, "application/vnd.github.raw", r.Header.Get("Accept"))
					if tc.readStatus != 0 {
						w.WriteHeader(tc.readStatus)
						return
					}
					fmt.Fprint(w, tc.raw)
				default:
					t.Errorf("unexpected request for %s", p)
					http.NotFound(w, r)
				}
			}))
			path, data, err := newTestClient(t, srv).ReadFirstRegularFile(context.Background(), "org", "repo", paths)
			srv.Close()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, path)
				assert.Nil(t, data)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantPath, path)
				assert.Equal(t, tc.raw, string(data))
			}
			wantReads := 0
			if tc.wantPath != "" || tc.readStatus != 0 || tc.wantErr == "content does not match" {
				wantReads = 1
			}
			assert.Equal(t, wantReads, reads["contents/.github/CODEOWNERS"]+reads["contents/CODEOWNERS"])
			assert.LessOrEqual(t, reads["git/trees/root"], 1)
		})
	}
}
