package gitlab

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// runnerFixture serves the three endpoints ProjectHasUntaggedRunner reads
// and records which runner details were fetched.
type runnerFixture struct {
	shared, group bool
	runners       []map[string]any
	untagged      map[int]bool
	listStatus    int

	mu      sync.Mutex
	fetched []string
}

func (f *runnerFixture) register(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	mux.HandleFunc("/api/v4/projects/grp%2Fproj", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"shared_runners_enabled": f.shared,
			"group_runners_enabled":  f.group,
		})
	})
	mux.HandleFunc("/api/v4/projects/grp%2Fproj/runners", func(w http.ResponseWriter, r *http.Request) {
		if f.listStatus != 0 {
			writeJSON(t, w, f.listStatus, map[string]any{"message": "403 Forbidden"})
			return
		}
		writeJSON(t, w, http.StatusOK, f.runners)
	})
	mux.HandleFunc("/api/v4/runners/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v4/runners/")
		f.mu.Lock()
		f.fetched = append(f.fetched, id)
		f.mu.Unlock()
		for _, rn := range f.runners {
			if idStr, ok := rn["id"].(int); ok && id == strconv.Itoa(idStr) {
				writeJSON(t, w, http.StatusOK, map[string]any{"id": idStr, "run_untagged": f.untagged[idStr]})
				return
			}
		}
		writeJSON(t, w, http.StatusNotFound, map[string]any{"message": "404 Not Found"})
	})
}

func runner(id int, runnerType string, online, paused bool) map[string]any {
	return map[string]any{"id": id, "runner_type": runnerType, "online": online, "paused": paused}
}

func TestProjectHasUntaggedRunner(t *testing.T) {
	tests := []struct {
		name        string
		fixture     *runnerFixture
		want        bool
		wantFetched []string
	}{
		{
			name:        "an untagged project runner is found and the search stops",
			fixture:     &runnerFixture{runners: []map[string]any{runner(1, "project_type", true, false), runner(2, "project_type", true, false)}, untagged: map[int]bool{1: true, 2: true}},
			want:        true,
			wantFetched: []string{"1"},
		},
		{
			name:        "only tagged runners",
			fixture:     &runnerFixture{shared: true, group: true, runners: []map[string]any{runner(1, "project_type", true, false), runner(2, "instance_type", true, false)}},
			wantFetched: []string{"1", "2"},
		},
		{
			name:        "offline and paused runners are not read",
			fixture:     &runnerFixture{runners: []map[string]any{runner(1, "project_type", false, false), runner(2, "project_type", true, true)}, untagged: map[int]bool{1: true, 2: true}},
			wantFetched: nil,
		},
		{
			name:        "shared runners disabled skips an untagged instance runner",
			fixture:     &runnerFixture{shared: false, runners: []map[string]any{runner(1, "instance_type", true, false), runner(2, "project_type", true, false)}, untagged: map[int]bool{1: true}},
			wantFetched: []string{"2"},
		},
		{
			name:        "shared runners disabled with only a tagged project runner",
			fixture:     &runnerFixture{shared: false, group: true, runners: []map[string]any{runner(1, "project_type", true, false)}},
			wantFetched: []string{"1"},
		},
		{
			name:        "shared runners enabled uses an untagged instance runner",
			fixture:     &runnerFixture{shared: true, runners: []map[string]any{runner(1, "instance_type", true, false)}, untagged: map[int]bool{1: true}},
			want:        true,
			wantFetched: []string{"1"},
		},
		{
			name:        "group runners disabled skips an untagged group runner",
			fixture:     &runnerFixture{group: false, runners: []map[string]any{runner(1, "group_type", true, false)}, untagged: map[int]bool{1: true}},
			wantFetched: nil,
		},
		{
			name:    "no runners",
			fixture: &runnerFixture{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, mux := setupTest(t)
			tt.fixture.register(t, mux)
			got, err := client.ProjectHasUntaggedRunner(context.Background(), "grp", "proj")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantFetched, tt.fixture.fetched)
		})
	}
}

func TestProjectHasUntaggedRunner_LookupFailure(t *testing.T) {
	client, mux := setupTest(t)
	f := &runnerFixture{listStatus: http.StatusForbidden}
	f.register(t, mux)
	got, err := client.ProjectHasUntaggedRunner(context.Background(), "grp", "proj")
	require.Error(t, err)
	assert.False(t, got)
	assert.ErrorIs(t, err, forge.ErrForbidden)
}

func TestProjectHasUntaggedRunner_ProjectLookupFailure(t *testing.T) {
	client, _ := setupTest(t)
	_, err := client.ProjectHasUntaggedRunner(context.Background(), "grp", "proj")
	require.Error(t, err)
}
