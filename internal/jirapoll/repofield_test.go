package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestRepoIDFromURL(t *testing.T) {
	tests := []struct {
		raw  string
		want string // "" for an error
	}{
		{"https://github.com/acme/platform", "github.com/acme/platform"},
		{"https://GitHub.com/Acme/Platform", "github.com/acme/platform"},
		{"https://github.com/acme/platform.git", "github.com/acme/platform"},
		{"https://github.com/acme/platform/", "github.com/acme/platform"},
		{" https://github.com/acme/platform ", "github.com/acme/platform"},
		{"https://gitlab.example.com:443/group/sub/project", "gitlab.example.com/group/sub/project"},
		{"https://gitlab.example.com:80/group/project", "gitlab.example.com:80/group/project"},
		{"https://github.com/Org/Repo.GIT", "github.com/org/repo"},
		{"https://gitlab.example.com:8443/group/project", "gitlab.example.com:8443/group/project"},
		{"HTTPS://github.com/acme/platform", "github.com/acme/platform"},
		{"http://github.com/acme/platform", ""},
		{"git@github.com:acme/platform.git", ""},
		{"ssh://git@github.com/acme/platform", ""},
		{"https://user@github.com/acme/platform", ""},
		{"https://github.com/acme/platform?ref=main", ""},
		{"https://github.com/acme/platform?", ""},
		{"https://github.com/acme/platform#readme", ""},
		{"https://github.com/acme/../platform", ""},
		{"https://github.com/acme/./platform", ""},
		{"https://github.com", ""},
		{"https://github.com/", ""},
		{"https://github.com/acme%20x/platform", ""},
		{"https:github.com/acme/platform", ""},
		{"://bad", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := repoIDFromURL(tt.raw)
			if tt.want == "" {
				if err == nil || !errors.Is(err, errInvalidRepoField) {
					t.Errorf("repoIDFromURL(%q) = %q, %v; want an errInvalidRepoField error", tt.raw, got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("repoIDFromURL(%q) = %q, %v; want %q", tt.raw, got, err, tt.want)
			}
		})
	}
}

func TestRepositoryFieldTarget(t *testing.T) {
	const field = "customfield_10933"
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	tests := []struct {
		name      string
		field     string
		values    map[string]json.RawMessage
		getErr    error
		wantID    string
		wantOK    bool
		wantErr   bool
		invalid   bool // the error wraps errInvalidRepoField
		wantCalls int
	}{
		{name: "no field configured", wantCalls: 0},
		{name: "a repository URL", field: field, values: map[string]json.RawMessage{field: raw(`"https://github.com/Acme/Platform"`)}, wantID: "github.com/acme/platform", wantOK: true, wantCalls: 1},
		{name: "field absent", field: field, values: map[string]json.RawMessage{}, wantCalls: 1},
		{name: "field null", field: field, values: map[string]json.RawMessage{field: raw(`null`)}, wantCalls: 1},
		{name: "field empty", field: field, values: map[string]json.RawMessage{field: raw(`"  "`)}, wantCalls: 1},
		{name: "not a string", field: field, values: map[string]json.RawMessage{field: raw(`{"url":"https://github.com/a/b"}`)}, wantErr: true, invalid: true, wantCalls: 1},
		{name: "not a repository URL", field: field, values: map[string]json.RawMessage{field: raw(`"https://github.com/a/b?x=1"`)}, wantErr: true, invalid: true, wantCalls: 1},
		{name: "read fails", field: field, getErr: errors.New("jira api: 500"), wantErr: true, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMockClient()
			mc.fieldValues = map[string]map[string]json.RawMessage{"PROJ-1": tt.values}
			mc.fieldErr = tt.getErr
			p := newTestPoller(mc, nil, Options{RepositoryURLField: tt.field})
			id, ok, err := p.repositoryFieldTarget(context.Background(), "PROJ-1")
			if (err != nil) != tt.wantErr || id != tt.wantID || ok != tt.wantOK {
				t.Errorf("repositoryFieldTarget = (%q, %v, %v), want (%q, %v, error %v)", id, ok, err, tt.wantID, tt.wantOK, tt.wantErr)
			}
			if tt.invalid != errors.Is(err, errInvalidRepoField) {
				t.Errorf("error %v: wraps errInvalidRepoField = %v, want %v", err, !tt.invalid, tt.invalid)
			}
			if len(mc.fieldReads) != tt.wantCalls {
				t.Errorf("read the field %d times, want %d", len(mc.fieldReads), tt.wantCalls)
			}
			for _, r := range mc.fieldReads {
				if r != "PROJ-1 "+field {
					t.Errorf("read %q", r)
				}
			}
		})
	}
}
