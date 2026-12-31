package repofinder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
)

const (
	self    = "github.com/acme/platform"
	public  = "github.com/acme/open"
	private = "github.com/acme/secret"
	unknown = "github.com/acme/unknown"
)

// sources is a Sources whose routes are fakes, recording what they did.
type sources struct {
	fetched []string // "cloneURL token"
	minted  []string
	mintErr error
	fetchFn func(cloneURL string) (map[string][]byte, error)
}

func (s *sources) build(selfPrivate bool) Sources {
	vis := map[string]jirapoll.Visibility{self: jirapoll.VisibilityPrivate, public: jirapoll.VisibilityPublic, private: jirapoll.VisibilityPrivate}
	if !selfPrivate {
		vis[self] = jirapoll.VisibilityPublic
	}
	return Sources{
		Self:        self,
		SelfPrivate: selfPrivate,
		SelfTree: func(context.Context) (map[string][]byte, error) {
			return map[string][]byte{"README.md": []byte("platform")}, nil
		},
		Visibility: func(_ context.Context, id string) jirapoll.Visibility { return vis[id] },
		Fetch: func(_ context.Context, cloneURL, token string) (map[string][]byte, error) {
			s.fetched = append(s.fetched, strings.TrimSpace(cloneURL+" "+token))
			if s.fetchFn != nil {
				return s.fetchFn(cloneURL)
			}
			return map[string][]byte{"main.go": []byte("package main // " + cloneURL)}, nil
		},
		MintRead: func(_ context.Context, id string) (string, error) {
			s.minted = append(s.minted, id)
			return "minted-" + id, s.mintErr
		},
	}
}

// untar returns the files of a snapshots tarball.
func untar(t *testing.T, dir string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, SnapshotsFile))
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		out[hdr.Name] = string(data)
	}
}

// A private lead reads itself from its checkout, a public candidate without
// a credential and a private one with a minted read token.
func TestSnapshot_PrivateLead(t *testing.T) {
	s := &sources{}
	dir := t.TempDir()
	m, err := Snapshot(context.Background(), "PROJ-1", []string{private, public, self, unknown}, s.build(true), dir)
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	want := []Candidate{
		{ID: private, Readable: true, Dir: "candidates/0"},
		{ID: public, Readable: true, Public: false, Dir: "candidates/1"},
		{ID: self, Readable: true, Dir: "candidates/2"},
		{ID: unknown, Readable: true, Dir: "candidates/3"},
	}
	want[1].Public = true
	if !slices.Equal(m.Candidates, want) {
		t.Errorf("candidates = %+v, want %+v", m.Candidates, want)
	}
	if wantFetched := []string{"https://" + private + " minted-" + private, "https://" + public, "https://" + unknown + " minted-" + unknown}; !slices.Equal(s.fetched, wantFetched) {
		t.Errorf("fetched %v, want %v", s.fetched, wantFetched)
	}
	files := untar(t, dir)
	if files["candidates/2/README.md"] != "platform" || !strings.Contains(files["candidates/1/main.go"], public) {
		t.Errorf("snapshots = %v", files)
	}
	read, err := ReadManifest(dir)
	if err != nil || !slices.Equal(read.Candidates, m.Candidates) || read.Issue != "PROJ-1" {
		t.Errorf("ReadManifest() = %+v, %v", read, err)
	}
}

// A lead not known to be private reads no candidate that is not known to
// be public, and asks the mint for nothing.
func TestSnapshot_PublicLeadReadsOnlyPublic(t *testing.T) {
	s := &sources{}
	m, err := Snapshot(context.Background(), "PROJ-1", []string{private, public, self, unknown}, s.build(false), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range m.Candidates {
		wantReadable := c.ID == public || c.ID == self
		if c.Readable != wantReadable {
			t.Errorf("%s readable = %v, want %v (%s)", c.ID, c.Readable, wantReadable, c.Reason)
		}
	}
	if len(s.minted) != 0 {
		t.Errorf("minted %v for a public lead", s.minted)
	}
	if m.Candidates[2].ID != self || !m.Candidates[2].Public {
		t.Errorf("self = %+v, want public", m.Candidates[2])
	}
}

// Every failure of a route makes the candidate unreadable, with a reason,
// and fails nothing.
func TestSnapshot_Unreadable(t *testing.T) {
	tests := []struct {
		name   string
		id     string
		setup  func(s *sources, src *Sources)
		reason string
	}{
		{name: "not an identity", id: "acme", reason: "not a repository identity"},
		{name: "no checkout", id: self, setup: func(_ *sources, src *Sources) { src.SelfTree = nil }, reason: "checkout is not available"},
		{name: "checkout unreadable", id: self, setup: func(_ *sources, src *Sources) {
			src.SelfTree = func(context.Context) (map[string][]byte, error) { return nil, errors.New("boom") }
		}, reason: "checkout could not be read"},
		{name: "public fetch fails", id: public, setup: func(s *sources, _ *Sources) {
			s.fetchFn = func(string) (map[string][]byte, error) { return nil, errors.New("boom") }
		}, reason: "fetching it failed"},
		{name: "no mint", id: private, setup: func(_ *sources, src *Sources) { src.MintRead = nil }, reason: "no read grant reaches it"},
		{name: "no grant", id: private, setup: func(s *sources, _ *Sources) { s.mintErr = errors.New("403") }, reason: "no read grant reaches it"},
		{name: "private fetch fails", id: private, setup: func(s *sources, _ *Sources) {
			s.fetchFn = func(string) (map[string][]byte, error) { return nil, errors.New("boom") }
		}, reason: "fetching it failed"},
		{name: "no visibility", id: private, setup: func(_ *sources, src *Sources) { src.Visibility = nil; src.SelfPrivate = false },
			reason: "not known to be public"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &sources{}
			src := s.build(true)
			if tt.setup != nil {
				tt.setup(s, &src)
			}
			m, err := Snapshot(context.Background(), "PROJ-1", []string{tt.id}, src, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if c := m.Candidates[0]; c.Readable || !strings.Contains(c.Reason, tt.reason) {
				t.Errorf("candidate = %+v, want unreadable because %q", c, tt.reason)
			}
		})
	}
}

// The snapshot leaves out binary, oversized and unsafe files, and stops at
// the per-candidate budget.
func TestSnapshot_Bounds(t *testing.T) {
	s := &sources{fetchFn: func(string) (map[string][]byte, error) {
		files := map[string][]byte{
			"a.txt":        []byte("ok"),
			"bin.dat":      {0x7f, 'E', 'L', 'F', 0},
			"big.txt":      bytes.Repeat([]byte("x"), maxFileBytes+1),
			"../escape":    []byte("no"),
			".git/config":  []byte("no"),
			"dir/./x":      []byte("no"),
			snapshotMeta:   []byte("forged"),
			"/abs":         []byte("no"),
			"z/filler1.md": bytes.Repeat([]byte("y"), maxFileBytes),
		}
		for i := range maxCandidateBytes / maxFileBytes {
			files["z/filler"+strings.Repeat("0", i+2)+".md"] = bytes.Repeat([]byte("y"), maxFileBytes)
		}
		return files, nil
	}}
	dir := t.TempDir()
	if _, err := Snapshot(context.Background(), "PROJ-1", []string{public}, s.build(true), dir); err != nil {
		t.Fatal(err)
	}
	files := untar(t, dir)
	if files["candidates/0/a.txt"] != "ok" {
		t.Errorf("a.txt missing: %v", keys(files))
	}
	for _, name := range []string{"bin.dat", "big.txt", "../escape", ".git/config", "dir/./x", "/abs"} {
		if _, ok := files["candidates/0/"+name]; ok {
			t.Errorf("%s was kept", name)
		}
	}
	var info snapshotInfo
	if err := json.Unmarshal([]byte(files["candidates/0/"+snapshotMeta]), &info); err != nil {
		t.Fatal(err)
	}
	if info.ID != public || !info.Truncated || info.FilesOmitted < 8 {
		t.Errorf("info = %+v", info)
	}
	total := 0
	for name, data := range files {
		if !strings.HasSuffix(name, snapshotMeta) {
			total += len(data)
		}
	}
	if total > maxCandidateBytes {
		t.Errorf("snapshot holds %d bytes, over the %d budget", total, maxCandidateBytes)
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestSnapshot_WriteErrors(t *testing.T) {
	s := &sources{}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Snapshot(context.Background(), "PROJ-1", []string{public}, s.build(true), filepath.Join(file, "sub")); err == nil {
		t.Error("Snapshot() into a path under a file succeeded")
	}
	if _, err := ReadManifest(t.TempDir()); err == nil {
		t.Error("ReadManifest() of an empty dir succeeded")
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ManifestFile), []byte("{"), 0o644)
	if _, err := ReadManifest(dir); err == nil {
		t.Error("ReadManifest() of bad JSON succeeded")
	}
}

// fakeJira records Apply's writes.
type fakeJira struct {
	labels   []string
	added    []string
	comments []string
	props    []jira.CommentProperty
	issueErr error
	nilIssue bool
	addErr   error
	commErr  error
}

func (f *fakeJira) GetIssue(context.Context, string) (*jira.Issue, error) {
	if f.issueErr != nil || f.nilIssue {
		return nil, f.issueErr
	}
	return &jira.Issue{Key: "PROJ-1", Fields: jira.IssueFields{Labels: f.labels}}, nil
}

func (f *fakeJira) AddIssueLabel(_ context.Context, _, label string) error {
	f.added = append(f.added, label)
	return f.addErr
}

func (f *fakeJira) CreateCommentWithProperties(_ context.Context, _, body string, props []jira.CommentProperty) (*jira.Comment, error) {
	f.comments = append(f.comments, body)
	f.props = append(f.props, props...)
	return &jira.Comment{}, f.commErr
}

var manifest = Manifest{Issue: "PROJ-1", Candidates: []Candidate{
	{ID: self, Readable: true, Public: true, Dir: "candidates/0"},
	{ID: private, Readable: true, Dir: "candidates/1"},
	{ID: public, Readable: true, Public: true, Dir: "candidates/2"},
	{ID: unknown, Reason: "no read grant reaches it"},
	{ID: "github.com/acme/far", Public: true, Reason: "fetching it failed"},
}}

// The chosen readable targets get target: labels; the comment names only
// public repositories, and does not quote the agent's reason while any
// candidate is not known to be public.
func TestApply_Targets(t *testing.T) {
	f := &fakeJira{}
	out, err := Apply(context.Background(), f, manifest, Result{
		Targets: []string{" GitHub.com/Acme/Secret ", public, public, unknown, "github.com/elsewhere/x", unknown},
		Reason:  "The change touches the secret-billing repo, plus " + public + ".",
	})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if want := []string{public, private}; !slices.Equal(out.Targets, want) {
		t.Errorf("targets = %v, want %v", out.Targets, want)
	}
	if want := []string{unknown, "github.com/elsewhere/x"}; !slices.Equal(out.Rejected, want) {
		t.Errorf("rejected = %v, want %v", out.Rejected, want)
	}
	if want := []string{"target:" + public, "target:" + private}; !slices.Equal(f.added, want) {
		t.Errorf("added %v, want %v", f.added, want)
	}
	if len(f.comments) != 1 {
		t.Fatalf("comments = %v", f.comments)
	}
	c := f.comments[0]
	for _, wantIn := range []string{"set the code targets: " + public + ", 1 private repository.", "could not be read, and so were never targets: github.com/acme/far, 1 private repository.", "The agent's reason is not quoted, because not every candidate is known to be public."} {
		if !strings.Contains(c, wantIn) {
			t.Errorf("comment lacks %q:\n%s", wantIn, c)
		}
	}
	if strings.Contains(strings.ToLower(c), "secret") || strings.Contains(c, "unknown") {
		t.Errorf("comment names a private repository:\n%s", c)
	}
	if len(f.props) != 1 || f.props[0].Key != "fullsend.repo-finder" {
		t.Errorf("props = %+v", f.props)
	}
}

// With no readable target, the step stops for a person; the comment is
// posted only while the label is absent.
func TestApply_NoTargetStops(t *testing.T) {
	f := &fakeJira{}
	out, err := Apply(context.Background(), f, manifest, Result{Targets: []string{unknown}, Reason: "Unclear; maybe acme/secret."})
	if err != nil || !out.Stopped {
		t.Fatalf("Apply() = %+v, %v", out, err)
	}
	if !slices.Equal(f.added, []string{"fs:repo-finder:needs-human"}) || len(f.comments) != 1 {
		t.Errorf("added %v, comments %v", f.added, f.comments)
	}
	if !strings.Contains(f.comments[0], "add force-target:<host>/<path>") || strings.Contains(f.comments[0], "secret") {
		t.Errorf("comment:\n%s", f.comments[0])
	}

	f = &fakeJira{labels: []string{"FS:repo-finder:needs-human"}}
	if _, err := Apply(context.Background(), f, manifest, Result{}); err != nil || len(f.comments) != 0 || len(f.added) != 1 {
		t.Errorf("label present: err %v, comments %v, added %v", err, f.comments, f.added)
	}
}

func TestApply_Errors(t *testing.T) {
	boom := errors.New("jira api: 500")
	tests := []struct {
		name   string
		jira   *fakeJira
		result Result
		want   string
	}{
		{name: "label write", jira: &fakeJira{addErr: boom}, result: Result{Targets: []string{public}}, want: "adding target:"},
		{name: "comment", jira: &fakeJira{commErr: boom}, result: Result{Targets: []string{public}}, want: "commenting on PROJ-1"},
		{name: "issue read", jira: &fakeJira{issueErr: boom}, want: "get issue PROJ-1"},
		{name: "no issue", jira: &fakeJira{nilIssue: true}, want: "no issue returned"},
		{name: "stop label", jira: &fakeJira{addErr: boom}, want: "adding fs:repo-finder:needs-human"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Apply(context.Background(), tt.jira, manifest, tt.result); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Apply() = %v, want %q", err, tt.want)
			}
		})
	}
	bad := Manifest{Issue: "PROJ-1", Candidates: []Candidate{{ID: "Bad ID", Readable: true}}}
	if _, err := Apply(context.Background(), &fakeJira{}, bad, Result{Targets: []string{"bad id"}}); err != nil {
		t.Errorf("an id that is not lowercase in the manifest: %v", err)
	}
	bad.Candidates[0].ID = "bad id"
	if _, err := Apply(context.Background(), &fakeJira{}, bad, Result{Targets: []string{"bad id"}}); err == nil {
		t.Error("Apply() wrote a target: label for an invalid identity")
	}
}

func TestReadResult(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	_ = os.WriteFile(good, []byte(`{"targets":["`+public+`"],"reason":"fits"}`), 0o644)
	if r, err := ReadResult(good); err != nil || !slices.Equal(r.Targets, []string{public}) || r.Reason != "fits" {
		t.Errorf("ReadResult() = %+v, %v", r, err)
	}
	extra := filepath.Join(dir, "extra.json")
	_ = os.WriteFile(extra, []byte(`{"targets":[],"reason":"","labels":["x"]}`), 0o644)
	if _, err := ReadResult(extra); err == nil {
		t.Error("ReadResult() accepted an unknown field")
	}
	if _, err := ReadResult(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("ReadResult() of a missing file succeeded")
	}
}

// With every candidate public, the reason is quoted.
func TestApply_PublicReasonQuoted(t *testing.T) {
	f := &fakeJira{}
	if _, err := Apply(context.Background(), f, allPublic, Result{Targets: []string{public}, Reason: "It owns the API.\nAnd the docs."}); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if len(f.comments) != 1 || !strings.Contains(f.comments[0], "Reason given by the agent:\n\n> It owns the API.\n> And the docs.") {
		t.Errorf("comments = %q", f.comments)
	}
}

var allPublic = Manifest{Issue: "PROJ-1", Candidates: []Candidate{
	{ID: self, Readable: true, Public: true, Dir: "candidates/0"},
	{ID: public, Readable: true, Public: true, Dir: "candidates/1"},
}}

// Verify keeps only candidates the step lists, once each, and public only
// what the host still sees as public.
func TestVerify(t *testing.T) {
	tampered := Manifest{Issue: "PROJ-1", Candidates: []Candidate{
		{ID: self, Readable: true, Public: true},
		{ID: private, Readable: true, Public: true}, // claims public
		{ID: public, Readable: true, Public: true},
		{ID: public, Readable: true, Public: true}, // repeated
		{ID: "github.com/acme/injected", Readable: true, Public: true},
		{ID: unknown, Public: false},
	}}
	vis := func(_ context.Context, id string) jirapoll.Visibility {
		switch id {
		case self, public:
			return jirapoll.VisibilityPublic
		case private:
			return jirapoll.VisibilityPrivate
		}
		return jirapoll.VisibilityUnknown
	}
	got := Verify(context.Background(), tampered, []string{self, private, public, unknown}, vis)
	want := []Candidate{
		{ID: self, Readable: true, Public: true},
		{ID: private, Readable: true},
		{ID: public, Readable: true, Public: true},
		{ID: unknown},
	}
	if got.Issue != "PROJ-1" || !slices.Equal(got.Candidates, want) {
		t.Errorf("Verify() = %+v, want %+v", got.Candidates, want)
	}
	if got := Verify(context.Background(), tampered, []string{public}, nil); len(got.Candidates) != 1 || got.Candidates[0].Public {
		t.Errorf("Verify() without a lookup = %+v, want %s not public", got.Candidates, public)
	}
}

func TestReasonNoteBounds(t *testing.T) {
	long := strings.Repeat("é", maxReasonRunes+10)
	note := reasonNote(allPublic, long)
	if !strings.HasSuffix(note, "…") || strings.Count(note, "é") != maxReasonRunes {
		t.Errorf("reason not cut at %d runes", maxReasonRunes)
	}
	if reasonNote(manifest, "  ") != "" {
		t.Error("an empty reason was quoted")
	}
	if got := quote("a\nb"); got != "> a\n> b" {
		t.Errorf("quote() = %q", got)
	}
}
