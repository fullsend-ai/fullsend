package marker

import "testing"

// TestValidRunID pins the run-ID charset the grammar accepts: the same
// [a-zA-Z0-9_-]+ the posting doors splice in, and nothing else.
func TestValidRunID(t *testing.T) {
	tests := []struct {
		name  string
		runID string
		valid bool
	}{
		{"digits", "42", true},
		{"mixed case with hyphen and underscore", "Run-ID_1a", true},
		{"empty", "", false},
		{"colon", "4:2", false},
		{"space", "4 2", false},
		{"slash", "a/b", false},
		{"markup delimiter", "a>", false},
	}
	for _, tt := range tests {
		if got := ValidRunID(tt.runID); got != tt.valid {
			t.Errorf("ValidRunID(%q) = %v, want %v (%s)", tt.runID, got, tt.valid, tt.name)
		}
	}
}

// TestConstants pins the opener and closer literals every fullsend
// namespaced marker is built from, so a drifted spelling fails here
// before it reaches any door.
func TestConstants(t *testing.T) {
	if Opener != "<!-- fullsend:" {
		t.Errorf("Opener = %q, want %q", Opener, "<!-- fullsend:")
	}
	if Closer != " -->" {
		t.Errorf("Closer = %q, want %q", Closer, " -->")
	}
}

// TestScoped pins the run-scoping rule: a usable run ID scopes a marker
// that ends in Closer, and everything else keeps the marker as it was.
func TestScoped(t *testing.T) {
	const base = "<!-- fullsend:review-agent -->"
	tests := []struct {
		name  string
		m     string
		runID string
		want  string
	}{
		{"scoped form", base, "42", "<!-- fullsend:review-agent:42 -->"},
		{"underscored run ID", base, "run_1", "<!-- fullsend:review-agent:run_1 -->"},
		{"empty run ID keeps the plain form", base, "", base},
		{"invalid run ID keeps the plain form", base, "4:2", base},
		{"marker without the closer is untouched", "plain text", "42", "plain text"},
	}
	for _, tt := range tests {
		got := Scoped(tt.m, tt.runID)
		if got != tt.want {
			t.Errorf("Scoped(%q, %q) = %q, want %q (%s)", tt.m, tt.runID, got, tt.want, tt.name)
		}
	}
}

// TestUnscopeAndRunScopeIn pins the two directions of the scope split:
// Unscope strips a trailing run scope at the name's last colon, and
// RunScopeIn finds a run scope only when it directly follows the base's
// own stem.
func TestUnscopeAndRunScopeIn(t *testing.T) {
	const base = "<!-- fullsend:review-agent -->"
	tests := []struct {
		name     string
		input    string
		wantBase string
		scoped   bool
	}{
		{"run-scoped form", "<!-- fullsend:review-agent:42 -->", base, true},
		{"plain form is never split", base, base, false},
		{"a scope with a colon of its own is not a scope", "<!-- fullsend:review-agent:42:43 -->", "<!-- fullsend:review-agent:42:43 -->", false},
		{"an invalid scope is not a scope", "<!-- fullsend:review-agent:4 2 -->", "<!-- fullsend:review-agent:4 2 -->", false},
		{"a marker outside the namespace is untouched", "<!-- other:review:42 -->", "<!-- other:review:42 -->", false},
		{"plain text is untouched", "plain text", "plain text", false},
	}
	for _, tt := range tests {
		gotBase, gotScoped := Unscope(tt.input)
		if gotBase != tt.wantBase || gotScoped != tt.scoped {
			t.Errorf("Unscope(%q) = (%q, %v), want (%q, %v) (%s)",
				tt.input, gotBase, gotScoped, tt.wantBase, tt.scoped, tt.name)
		}
	}

	scopeTests := []struct {
		name  string
		s     string
		want  string
		found bool
	}{
		{"scope of the base's own stem", "text\n<!-- fullsend:review-agent:42 -->\nmore", "42", true},
		{"a plain occurrence carries no scope", base, "", false},
		{"a plain occurrence before a scoped one is skipped", base + " x " + "<!-- fullsend:review-agent:42 -->", "42", true},
		{"an invalid-scope occurrence before a valid one is skipped by the rescan", "<!-- fullsend:review-agent:weird id --> x <!-- fullsend:review-agent:42 -->", "42", true},
		{"a stem-extending marker never matches", "<!-- fullsend:review-agent-extras -->", "", false},
		{"a scope outside the run-ID charset never matches", "<!-- fullsend:review-agent:4 2 -->", "", false},
	}
	for _, tt := range scopeTests {
		gotScope, gotFound := RunScopeIn(tt.s, base)
		if gotScope != tt.want || gotFound != tt.found {
			t.Errorf("RunScopeIn(%q, base) = (%q, %v), want (%q, %v) (%s)",
				tt.s, gotScope, gotFound, tt.want, tt.found, tt.name)
		}
	}
}

// TestRunMarkerBase pins the renaming that derives the hidden run
// marker's base from a result marker.
func TestRunMarkerBase(t *testing.T) {
	tests := []struct {
		name string
		m    string
		want string
	}{
		{"review", "<!-- fullsend:review-agent -->", "<!-- fullsend:review-run -->"},
		{"triage", "<!-- fullsend:triage-agent -->", "<!-- fullsend:triage-run -->"},
		{"a name with no -agent suffix", "<!-- fullsend:risk-assessment -->", "<!-- fullsend:risk-assessment-run -->"},
		{"a name that is only the suffix", "<!-- fullsend:-agent -->", ""},
		{"a run-scoped marker has no run base", "<!-- fullsend:review-agent:42 -->", ""},
		{"outside the namespace", "<!-- my-agent -->", ""},
		{"plain text", "plain text", ""},
	}
	for _, tt := range tests {
		if got := RunMarkerBase(tt.m); got != tt.want {
			t.Errorf("RunMarkerBase(%q) = %q, want %q (%s)", tt.m, got, tt.want, tt.name)
		}
	}
}

// TestScopedMarkerRe pins the scoped-form matcher: the stem may be any
// name a posting door accepts, the scope must be a bare run ID, and the
// plain form never matches.
func TestScopedMarkerRe(t *testing.T) {
	tests := []struct {
		name  string
		s     string
		match bool
	}{
		{"scoped form", "<!-- fullsend:triage-agent:42 -->", true},
		{"underscored stem a custom door accepts", "<!-- fullsend:post_review:42 -->", true},
		{"plain form", "<!-- fullsend:triage-agent -->", false},
		{"stem-extending marker", "<!-- fullsend:triage-agent-extras -->", false},
		{"scope outside the run-ID charset", "<!-- fullsend:triage-agent:4 2 -->", false},
	}
	for _, tt := range tests {
		if got := ScopedMarkerRe.MatchString(tt.s); got != tt.match {
			t.Errorf("ScopedMarkerRe.MatchString(%q) = %v, want %v (%s)", tt.s, got, tt.match, tt.name)
		}
	}
}

// TestScopedFamilyRe pins the family matcher: line-anchored, scoped
// forms of the base only, so a stem-extending marker or a mid-line
// occurrence never matches.
func TestScopedFamilyRe(t *testing.T) {
	re := ScopedFamilyRe("<!-- fullsend:review-agent -->")
	tests := []struct {
		name  string
		s     string
		match bool
	}{
		{"scoped form on its own line", "<!-- fullsend:review-agent:42 -->\nresult", true},
		{"plain form", "<!-- fullsend:review-agent -->", false},
		{"stem-extending marker", "<!-- fullsend:review-agent-extras -->", false},
		{"not at line start", "text <!-- fullsend:review-agent:42 -->", false},
		{"indented", "  <!-- fullsend:review-agent:42 -->", false},
	}
	for _, tt := range tests {
		if got := re.MatchString(tt.s); got != tt.match {
			t.Errorf("ScopedFamilyRe.MatchString(%q) = %v, want %v (%s)", tt.s, got, tt.match, tt.name)
		}
	}
}

// TestScopedFamilyRe_Memoized pins the per-base cache: repeated calls
// for one base return the same compiled matcher, so a fold scanning
// hundreds of comments pays the compile once per base marker, and the
// family rows stay green through the same entry point.
func TestScopedFamilyRe_Memoized(t *testing.T) {
	base := "<!-- fullsend:review-agent -->"
	first := ScopedFamilyRe(base)
	for i := 0; i < 3; i++ {
		if got := ScopedFamilyRe(base); got != first {
			t.Fatalf("ScopedFamilyRe(%q) returned a new matcher on call %d; want the memoized one", base, i+1)
		}
	}
	other := ScopedFamilyRe("<!-- fullsend:triage-agent -->")
	if other == first {
		t.Fatalf("ScopedFamilyRe returned the same matcher for two different bases")
	}
	if !first.MatchString("<!-- fullsend:review-agent:42 -->\n") {
		t.Fatalf("the memoized matcher lost the family match")
	}
	if first.MatchString("<!-- fullsend:review-agent-extras -->\n") {
		t.Fatalf("the memoized matcher matched a stem-extending marker")
	}
}
