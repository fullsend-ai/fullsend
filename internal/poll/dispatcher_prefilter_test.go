package poll

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// The GitLab dispatcher job script (run-dispatcher-job.sh) ends the job before
// the CLI install for events its jq filter recognizes as never routed (#10174).
// That filter duplicates part of this driver's routing rules. This test runs
// the filter extracted from the shipped script and the webhook driver on the
// same payloads, and fails when the filter would drop a payload the driver
// does not ignore.

const prefilterMarker = forge.ChangesRequestedMarker

var prefilterFilterRE = regexp.MustCompile(`(?s)_fs_noop_filter='(.*?)'\n_fs_noop=""`)

func extractDispatcherPrefilter(t *testing.T) string {
	t.Helper()
	script, err := scaffold.GitLabPerRepoFile(".gitlab/ci/scripts/run-dispatcher-job.sh")
	if err != nil {
		t.Fatalf("read run-dispatcher-job.sh: %v", err)
	}
	m := prefilterFilterRE.FindSubmatch(script)
	if m == nil {
		t.Fatal("could not extract _fs_noop_filter from run-dispatcher-job.sh")
	}
	filter := string(m[1])
	if !strings.Contains(filter, prefilterMarker) {
		t.Fatalf("the script filter must name the changes-requested marker %q (forge.ChangesRequestedMarker)", prefilterMarker)
	}
	return filter
}

// runPrefilter returns the filter's verdict: "dispatch" (continue to the CLI
// install) or the name of the drop it applied.
func runPrefilter(t *testing.T, filter, botIDs string, payload []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "TRIGGER_PAYLOAD")
	if err := os.WriteFile(p, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("jq", "-r", "-s", "--arg", "bot_ids", botIDs, filter, p).Output()
	if err != nil {
		// The script treats a jq failure as "dispatch" (fail open).
		return "dispatch"
	}
	return strings.TrimSpace(string(out))
}

const (
	prefilterPoller  = 100
	prefilterAnalyst = 200
	prefilterCoder   = 300
)

func prefilterNotePayload(t *testing.T, action, noteableType string, userID, noteID, iid int, body string) []byte {
	t.Helper()
	m := map[string]any{
		"object_kind": "note",
		"user":        map[string]any{"id": userID},
		"object_attributes": map[string]any{
			"id": noteID, "action": action, "noteable_type": noteableType, "note": body,
		},
	}
	switch noteableType {
	case "Issue":
		m["issue"] = map[string]any{"iid": iid}
	case "MergeRequest":
		m["merge_request"] = map[string]any{"iid": iid}
	}
	return mustJSON(t, m)
}

func TestDispatcherPrefilterDropsOnlyWhatTheDriverIgnores(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	filter := extractDispatcherPrefilter(t)

	const botIDs = "100,200"
	const labelUser = 42

	type fixture struct {
		name    string
		botIDs  string
		payload func(t *testing.T) []byte
		// wantFilter is the verdict the shell filter must reach.
		wantFilter string
		// wantEvents is how many events the driver builds. A payload the
		// filter drops must build none and must not error. A payload the
		// filter forwards may do either.
		wantEvents int
		wantErr    bool
	}

	botNote := func(noteableType string, userID int, body string) func(*testing.T) []byte {
		return func(t *testing.T) []byte {
			iid := 3
			if noteableType == "Issue" {
				iid = 4
			}
			return prefilterNotePayload(t, "create", noteableType, userID, 21, iid, body)
		}
	}

	fixtures := []fixture{
		{
			name:       "MR note edit",
			botIDs:     botIDs,
			payload:    func(t *testing.T) []byte { return noteEditPayload(t, "MergeRequest", labelUser, 21, 3) },
			wantFilter: "note-edit",
		},
		{
			name:       "issue note edit",
			botIDs:     botIDs,
			payload:    func(t *testing.T) []byte { return noteEditPayload(t, "Issue", labelUser, 12, 4) },
			wantFilter: "note-edit",
		},
		{
			name:       "MR update without changes",
			botIDs:     botIDs,
			payload:    func(t *testing.T) []byte { return mrPayload(t, "update", labelUser, 3, nil) },
			wantFilter: "mr-update",
		},
		{
			name:   "MR update with a non-label change",
			botIDs: botIDs,
			payload: func(t *testing.T) []byte {
				return mrPayload(t, "update", labelUser, 3, map[string]any{"title": map[string]any{"previous": "a", "current": "b"}})
			},
			wantFilter: "mr-update",
		},
		{
			name:   "MR update with null changes",
			botIDs: botIDs,
			payload: func(t *testing.T) []byte {
				return mustJSON(t, map[string]any{"object_kind": "merge_request", "user": map[string]any{"id": labelUser}, "object_attributes": map[string]any{"iid": 3, "action": "update"}, "changes": nil})
			},
			wantFilter: "mr-update",
		},
		{
			name:   "MR update with changes.labels",
			botIDs: botIDs,
			payload: func(t *testing.T) []byte {
				return mrPayload(t, "update", labelUser, 3, map[string]any{"labels": labelChange([]string{"a"}, []string{"a", "b"})})
			},
			wantFilter: "dispatch",
		},
		{
			name:       "MR update with explicit changes.labels null",
			botIDs:     botIDs,
			payload:    func(t *testing.T) []byte { return mrPayload(t, "update", labelUser, 3, map[string]any{"labels": nil}) },
			wantFilter: "dispatch",
			wantErr:    true,
		},
		{
			name:       "MR open",
			botIDs:     botIDs,
			payload:    func(t *testing.T) []byte { return mrPayload(t, "open", labelUser, 3, nil) },
			wantFilter: "dispatch",
			wantEvents: 1,
		},
		{
			name:       "human note create",
			botIDs:     botIDs,
			payload:    botNote("MergeRequest", labelUser, "/fs-code"),
			wantFilter: "dispatch",
			wantEvents: 1,
		},
		{
			name:       "Poller note create on an MR",
			botIDs:     botIDs,
			payload:    botNote("MergeRequest", prefilterPoller, "status update"),
			wantFilter: "bot-note",
		},
		{
			name:       "Poller note create on an issue",
			botIDs:     botIDs,
			payload:    botNote("Issue", prefilterPoller, "status update"),
			wantFilter: "bot-note",
		},
		{
			name:       "Analyst note create without the marker",
			botIDs:     botIDs,
			payload:    botNote("MergeRequest", prefilterAnalyst, "review summary"),
			wantFilter: "bot-note",
		},
		{
			name:       "Analyst note create with the changes-requested marker",
			botIDs:     botIDs,
			payload:    botNote("MergeRequest", prefilterAnalyst, "please fix\n"+prefilterMarker),
			wantFilter: "dispatch",
			wantEvents: 1,
		},
		{
			name:       "Poller note create with the changes-requested marker",
			botIDs:     botIDs,
			payload:    botNote("MergeRequest", prefilterPoller, prefilterMarker),
			wantFilter: "dispatch",
		},
		{
			name:       "note by a managed account that is not listed",
			botIDs:     botIDs,
			payload:    botNote("MergeRequest", prefilterCoder, "pushed a fix"),
			wantFilter: "dispatch",
			wantEvents: 1,
		},
		{
			name:       "bot note with the variable unset",
			botIDs:     "",
			payload:    botNote("MergeRequest", prefilterPoller, "status update"),
			wantFilter: "dispatch",
		},
		{
			name:       "bot note with a malformed variable",
			botIDs:     "100,abc",
			payload:    botNote("MergeRequest", prefilterPoller, "status update"),
			wantFilter: "dispatch",
		},
		{
			name:       "bot note with a variable carrying an empty entry",
			botIDs:     "100,",
			payload:    botNote("MergeRequest", prefilterPoller, "status update"),
			wantFilter: "dispatch",
		},
		{
			name:       "bot note with a non-integer variable entry",
			botIDs:     "100.5,200",
			payload:    botNote("MergeRequest", prefilterPoller, "status update"),
			wantFilter: "dispatch",
		},
		{
			name:   "bot note without a body",
			botIDs: botIDs,
			payload: func(t *testing.T) []byte {
				return mustJSON(t, map[string]any{"object_kind": "note", "user": map[string]any{"id": prefilterPoller}, "object_attributes": map[string]any{"id": 21, "action": "create", "noteable_type": "MergeRequest"}, "merge_request": map[string]any{"iid": 3}})
			},
			wantFilter: "dispatch",
		},
		{
			name:   "bot note on an unsupported noteable type",
			botIDs: botIDs,
			payload: func(t *testing.T) []byte {
				return prefilterNotePayload(t, "create", "Snippet", prefilterPoller, 21, 0, "x")
			},
			wantFilter: "dispatch",
			wantErr:    true,
		},
	}

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			payload := fx.payload(t)

			got := runPrefilter(t, filter, fx.botIDs, payload)
			if got != fx.wantFilter {
				t.Fatalf("filter verdict = %q, want %q", got, fx.wantFilter)
			}

			mc := newMockClient()
			mc.memberLevel[labelUser] = 30
			mc.memberLevel[prefilterAnalyst] = 30
			mc.memberLevel[prefilterCoder] = 30
			mc.issue[4] = &Issue{IID: 4, State: "opened", Author: bob}
			mc.mr[3] = sameProjectMR(3, "opened")
			mc.projectPaths[7] = "group/project"
			// Notes exist for the noted authors so a create is built the way
			// the driver would build it; edits and MR updates need none, so a
			// driver that re-fetched them would fail.
			author := func(id int) UserRef { return UserRef{ID: id, Username: "u" + string(rune('a'+id%26))} }
			body := "/fs-code"
			var m struct {
				ObjectAttributes struct {
					Note string `json:"note"`
				} `json:"object_attributes"`
				User struct {
					ID int `json:"id"`
				} `json:"user"`
			}
			if err := json.Unmarshal(payload, &m); err == nil && m.ObjectAttributes.Note != "" {
				body = m.ObjectAttributes.Note
			}
			if m.User.ID != 0 {
				mc.mrNotes[3] = []Note{{ID: 21, Body: body, Author: author(m.User.ID), CreatedAt: recent}}
				mc.notes[4] = []Note{{ID: 21, Body: body, Author: author(m.User.ID), CreatedAt: recent}}
			}
			router := dispatch.NewHarnessRouter([]string{"triage", "code", "review", "fix", "retro"})
			p := New(mc, router, "group/project", Options{
				BotUserID:      prefilterPoller,
				AnalystUserID:  prefilterAnalyst,
				GitLabURL:      "https://gitlab.example.com",
				PipelineRef:    "main",
				DispatchSecret: testDispatchSecret,
			})
			p.now = func() time.Time { return webhookTestNow }

			events, err := p.BuildWebhookEvents(context.Background(), payload)
			if got != "dispatch" {
				// The invariant: whatever the filter drops, the driver
				// ignores without an error and without an event.
				if err != nil {
					t.Fatalf("filter drops %q but the driver fails on it: %v", got, err)
				}
				if len(events) != 0 {
					t.Fatalf("filter drops %q but the driver builds %d event(s)", got, len(events))
				}
				return
			}
			if (err != nil) != fx.wantErr {
				t.Fatalf("driver error = %v, want error %v", err, fx.wantErr)
			}
			if len(events) != fx.wantEvents {
				t.Fatalf("driver built %d event(s), want %d", len(events), fx.wantEvents)
			}
		})
	}
}
