package forge

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

type symlinkClient struct {
	*FakeClient
	links map[string]string
}

func (c symlinkClient) GetSymlinkTargetAtRef(_ context.Context, owner, repo, path, ref string) (string, bool, error) {
	if owner != "acme" || repo != "widgets" || ref != "deadbeef" {
		return "", false, fmt.Errorf("unexpected repository or ref: %s/%s@%s", owner, repo, ref)
	}
	if target, ok := c.links[path]; ok {
		return target, true, nil
	}
	switch path {
	case "cfg", "cfg/sub", "team":
		return "", false, nil
	case "missing", "cfg/missing":
		return "", false, fmt.Errorf("%w: %s", ErrNotFound, path)
	default:
		return "", false, fmt.Errorf("unexpected lookup at %s", path)
	}
}

func TestResolveRemoteSymlinks(t *testing.T) {
	for _, tt := range []struct {
		name, base, dir string
		links           map[string]string
		want, wantErr   string
	}{
		{name: "ordinary directory", base: ".", dir: "./cfg//sub", want: "cfg/sub"},
		{name: "relative to resolved parent", base: "team", dir: ".fullsend/sub", links: map[string]string{"team/.fullsend": "../cfg"}, want: "cfg/sub"},
		{name: "resolve before parent traversal", base: ".", dir: "alias", links: map[string]string{"alias": "inner/..", "inner": "cfg/sub"}, want: "cfg"},
		{name: "optional suffix after link", base: ".", dir: "alias/missing/child", links: map[string]string{"alias": "cfg"}, want: "cfg/missing/child"},
		{name: "missing target before parent traversal", base: ".", dir: "alias", links: map[string]string{"alias": "missing/../cfg"}, wantErr: "missing"},
		{name: "missing suffix of nested target", base: ".", dir: "alias", links: map[string]string{"alias": "inner/missing", "inner": "cfg"}, wantErr: "cfg/missing"},
		{name: "leaves repository", base: "team", dir: "alias", links: map[string]string{"team/alias": "../../cfg"}, wantErr: "leaves the repository"},
		{name: "absolute target", base: ".", dir: "alias", links: map[string]string{"alias": "/cfg"}, wantErr: "cannot be resolved"},
		{name: "empty target", base: ".", dir: "alias", links: map[string]string{"alias": ""}, wantErr: "cannot be resolved"},
		{name: "loop", base: ".", dir: "alias", links: map[string]string{"alias": "alias"}, wantErr: "cannot be resolved"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := symlinkClient{FakeClient: NewFakeClient(), links: tt.links}
			got, err := ResolveRemoteSymlinks(t.Context(), client, "acme", "widgets", "deadbeef", tt.base, tt.dir)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("got %q, %v, want an error containing %q", got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestResolveRemoteSymlinksHopLimit(t *testing.T) {
	// Seven links resolve "a" to "cfg". Subsequent components share the
	// same hop limit even after resolving that chain.
	client := symlinkClient{FakeClient: NewFakeClient(), links: map[string]string{
		"a": "b", "b": "c", "c": "d", "d": "e", "e": "f", "f": "g", "g": "cfg",
		"cfg/h": "sub", "cfg/sub/i": "..",
	}}
	got, err := ResolveRemoteSymlinks(t.Context(), client, "acme", "widgets", "deadbeef", ".", "a/h")
	if err != nil || got != "cfg/sub" {
		t.Errorf("eight links: got %q, %v, want cfg/sub", got, err)
	}
	_, err = ResolveRemoteSymlinks(t.Context(), client, "acme", "widgets", "deadbeef", ".", "a/h/i")
	if err == nil || !strings.Contains(err.Error(), "cannot be resolved") {
		t.Errorf("nine links: got %v, want a resolution error", err)
	}
}

func TestResolveRemoteSymlinksWithoutReader(t *testing.T) {
	got, err := ResolveRemoteSymlinks(t.Context(), NewFakeClient(), "acme", "widgets", "deadbeef", "team", ".fullsend")
	if err != nil || got != "team/.fullsend" {
		t.Errorf("got %q, %v, want team/.fullsend", got, err)
	}
}
