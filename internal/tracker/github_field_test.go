package tracker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func strp(s string) *string     { return &s }
func floatp(f float64) *float64 { return &f }

// githubFieldDefs are the prioritize fields: numeric Reach and RICE Score,
// select Confidence, a date, a text field, an unrelated number, and an
// unsupported multi-select.
func githubFieldDefs(prefix string) []forge.GitHubFieldDefinition {
	return []forge.GitHubFieldDefinition{
		{ID: prefix + "_reach", Name: "RICE Reach", DataType: forge.GitHubFieldNumber},
		{ID: prefix + "_score", Name: "RICE Score", DataType: forge.GitHubFieldNumber},
		{ID: prefix + "_conf", Name: "RICE Confidence", DataType: forge.GitHubFieldSingleSelect,
			Options: []forge.GitHubFieldOption{{ID: "opt_high", Name: "High"}, {ID: "opt_med", Name: "Medium"}, {ID: "opt_low", Name: "Low"}}},
		{ID: prefix + "_due", Name: "Target date", DataType: forge.GitHubFieldDate},
		{ID: prefix + "_notes", Name: "Notes", DataType: forge.GitHubFieldText},
		{ID: prefix + "_other", Name: "Unrelated", DataType: forge.GitHubFieldNumber},
		{ID: prefix + "_teams", Name: "Teams", DataType: "MULTI_SELECT"},
	}
}

// newGitHubFieldFake returns a ForgeClient over a fake holding
// acme/widgets#5, which is an item of project acme/3, with an unrelated
// value set both natively and on the project item.
func newGitHubFieldFake(t *testing.T) (*ForgeClient, *FakeGitHubFieldForge) {
	t.Helper()
	fake := NewFakeGitHubFieldForge()
	fake.IssueFields = githubFieldDefs("IF")
	fake.Projects["acme/3"] = &FakeGitHubProject{ID: "PVT_3", Fields: githubFieldDefs("PF")}
	fake.Issues["acme/widgets#5"] = &FakeGitHubFieldIssue{
		ID:     "I_5",
		Body:   "Steps to reproduce.",
		Values: map[string]forge.GitHubFieldValue{"IF_other": {Number: floatp(42)}},
		Items: map[string]*FakeGitHubProjectItem{
			"PVT_3": {ID: "PVTI_5", Values: map[string]forge.GitHubFieldValue{"PF_other": {Number: floatp(7)}}},
		},
	}
	return NewForgeClient(fake), fake
}

func githubAssign(hidden bool, specs ...string) []FieldAssignment {
	var out []FieldAssignment
	for _, s := range specs {
		head, value, _ := strings.Cut(s, "=")
		name, typ, _ := strings.Cut(head, ":")
		out = append(out, FieldAssignment{Spec: FieldSpec{Name: name, Type: FieldType(typ), Hidden: hidden}, Value: value})
	}
	return out
}

func TestGitHubIssueFields_SetAndGetNative(t *testing.T) {
	c, fake := newGitHubFieldFake(t)
	ctx := context.Background()
	var authorized []string
	authorize := func(p string) error { authorized = append(authorized, p); return nil }

	got, err := c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(false,
		"RICE Reach:number=120", "RICE Confidence:string=Medium", "Target date:date=2026-12-31", "Notes:string=see #3"), authorize)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/widgets"}, authorized)
	require.Len(t, got, 4)
	for _, v := range got {
		assert.True(t, v.Changed, v.Name)
		assert.Equal(t, StorageGitHubIssueField, v.Storage)
	}
	assert.Equal(t, "IF_conf", got[1].FieldID)
	assert.Equal(t, 1, fake.Writes, "native fields share one request")
	values := fake.Issues["acme/widgets#5"].Values
	assert.Equal(t, "opt_med", values["IF_conf"].OptionID, "select is written by option ID")
	assert.Equal(t, 120.0, *values["IF_reach"].Number)
	assert.Equal(t, 42.0, *values["IF_other"].Number, "unrelated field preserved")

	read, err := c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{
		{Name: "RICE Reach"}, {Name: "rice confidence"}, {Name: "Target date", Type: FieldDate}, {Name: "Notes"}, {Name: "IF_score"}, {Name: "Unrelated"},
	})
	require.NoError(t, err)
	assert.Equal(t, 120.0, read[0].Value)
	assert.Equal(t, FieldNumber, read[0].Type)
	assert.Equal(t, "Medium", read[1].Value, "case-insensitive name match")
	assert.Equal(t, "2026-12-31", read[2].Value)
	assert.Equal(t, "see #3", read[3].Value)
	assert.Nil(t, read[4].Value, "unset field, found by node ID")
	assert.True(t, read[4].Valid)
	assert.Equal(t, 42.0, read[5].Value)

	// Repeating the same assignment sends no update.
	got, err = c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(false,
		"RICE Reach:number=120", "RICE Confidence:string=Medium", "Target date:date=2026-12-31", "Notes:string=see #3"), nil)
	require.NoError(t, err)
	for _, v := range got {
		assert.False(t, v.Changed, v.Name)
	}
	assert.Equal(t, 1, fake.Writes)
}

func TestGitHubIssueFields_SetAndGetProject(t *testing.T) {
	c, fake := newGitHubFieldFake(t)
	pc := c.WithGitHubProject(forge.GitHubProjectRef{Owner: "acme", Number: 3})
	ctx := context.Background()

	got, err := pc.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(false,
		"RICE Reach:number=120", "RICE Score:number=12.5", "RICE Confidence:string=High"), nil)
	require.NoError(t, err)
	for _, v := range got {
		assert.True(t, v.Changed)
		assert.Equal(t, StorageGitHubProjectField, v.Storage)
	}
	assert.Equal(t, 3, fake.Writes, "project fields are written one request each")
	item := fake.Issues["acme/widgets#5"].Items["PVT_3"]
	assert.Equal(t, 12.5, *item.Values["PF_score"].Number)
	assert.Equal(t, "opt_high", item.Values["PF_conf"].OptionID)
	assert.Equal(t, 7.0, *item.Values["PF_other"].Number, "unrelated project field preserved")
	assert.Empty(t, fake.Issues["acme/widgets#5"].Values["IF_reach"], "native fields untouched")
	assert.NotContains(t, fake.Requests, "SetGitHubIssueFieldValues")

	// Only the changed field is written again.
	got, err = pc.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(false,
		"RICE Reach:number=120", "RICE Score:number=13"), nil)
	require.NoError(t, err)
	assert.False(t, got[0].Changed)
	assert.True(t, got[1].Changed)
	assert.Equal(t, 4, fake.Writes)

	read, err := pc.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "RICE Score"}, {Name: "RICE Confidence"}})
	require.NoError(t, err)
	assert.Equal(t, 13.0, read[0].Value)
	assert.Equal(t, "High", read[1].Value)

	// The original client is unaffected by WithGitHubProject.
	read, err = c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "RICE Score"}})
	require.NoError(t, err)
	assert.Nil(t, read[0].Value)
	assert.Equal(t, StorageGitHubIssueField, read[0].Storage)
}

func TestGitHubIssueFields_ProjectPartialApplication(t *testing.T) {
	c, fake := newGitHubFieldFake(t)
	pc := c.WithGitHubProject(forge.GitHubProjectRef{Owner: "acme", Number: 3})
	fake.WriteError = errors.New("boom")
	fake.WriteErrorAfter = 1
	_, err := pc.SetIssueFields(context.Background(), "acme/widgets", 5, githubAssign(false,
		"RICE Reach:number=1", "RICE Score:number=2"), nil)
	require.Error(t, err)
	var partial *PartialFieldsError
	require.ErrorAs(t, err, &partial)
	assert.Equal(t, []string{"RICE Reach"}, partial.Applied)
	assert.Equal(t, "RICE Score", partial.Failed)

	// A failure on the first write is not partial.
	c, fake = newGitHubFieldFake(t)
	fake.WriteError = fmt.Errorf("denied: %w", forge.ErrForbidden)
	_, err = c.WithGitHubProject(forge.GitHubProjectRef{Owner: "acme", Number: 3}).SetIssueFields(context.Background(), "acme/widgets", 5,
		githubAssign(false, "RICE Reach:number=1", "RICE Score:number=2"), nil)
	require.Error(t, err)
	assert.False(t, IsPartialFields(err))
	assert.True(t, forge.IsForbidden(err))

	// A native write failure is never partial.
	c, fake = newGitHubFieldFake(t)
	fake.WriteError = errors.New("boom")
	_, err = c.SetIssueFields(context.Background(), "acme/widgets", 5, githubAssign(false, "RICE Reach:number=1", "RICE Score:number=2"), nil)
	require.Error(t, err)
	assert.False(t, IsPartialFields(err))
}

func TestGitHubIssueFields_Errors(t *testing.T) {
	ctx := context.Background()
	project := forge.GitHubProjectRef{Owner: "acme", Number: 3}
	for _, tc := range []struct {
		name    string
		project bool
		set     []string
		get     []FieldSpec
		check   func(error) bool
		message string
	}{
		{name: "missing native", get: []FieldSpec{{Name: "Nope"}}, check: IsFieldUndefined, message: "an organization administrator must create the issue field"},
		{name: "missing project", project: true, set: []string{"Nope:number=1"}, check: IsFieldUndefined, message: "a project administrator must create the field"},
		{name: "wrong type", set: []string{"RICE Reach:string=x"}, check: IsFieldInvalid, message: "holds a number, not a string"},
		{name: "unsupported type", get: []FieldSpec{{Name: "Teams"}}, check: IsFieldInvalid, message: `GitHub type "MULTI_SELECT"`},
		{name: "unknown option", set: []string{"RICE Confidence:string=Huge"}, check: IsFieldInvalid, message: `"Huge" is not an allowed value of field "RICE Confidence" (allowed: "High", "Medium", "Low")`},
		{name: "same field twice", get: []FieldSpec{{Name: "RICE Reach"}, {Name: "IF_reach"}}, check: IsFieldInvalid, message: "are the same GitHub field"},
		{name: "empty visible value", set: []string{"Notes:string="}, check: IsFieldInvalid, message: "clearing a field is not supported"},
		{name: "no type", set: []string{"Notes:=x"}, check: IsFieldInvalid, message: "a field type is required"},
		{name: "bad number", set: []string{"RICE Reach:number=many"}, check: IsFieldInvalid, message: "not a finite number"},
		{name: "missing issue", get: []FieldSpec{{Name: "RICE Reach"}}, check: IsNotFound, message: "acme/widgets#6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newGitHubFieldFake(t)
			if tc.project {
				c = c.WithGitHubProject(project)
			}
			number := 5
			if tc.name == "missing issue" {
				number = 6
			}
			var err error
			if tc.set != nil {
				_, err = c.SetIssueFields(ctx, "acme/widgets", number, githubAssign(false, tc.set...), nil)
			} else {
				_, err = c.GetIssueFields(ctx, "acme/widgets", number, tc.get)
			}
			require.Error(t, err)
			assert.True(t, tc.check(err), "%v", err)
			assert.Contains(t, err.Error(), tc.message)
			assert.Zero(t, fake.Writes)
		})
	}

	t.Run("ambiguous", func(t *testing.T) {
		c, fake := newGitHubFieldFake(t)
		fake.IssueFields = append(fake.IssueFields, forge.GitHubFieldDefinition{ID: "IF_x", Name: "notes", DataType: forge.GitHubFieldText},
			forge.GitHubFieldDefinition{ID: "IF_y", Name: "NOTES", DataType: forge.GitHubFieldText})
		_, err := c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "Notes"}})
		require.NoError(t, err, "an exact match wins over case-insensitive ones")
		_, err = c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "nOtEs"}})
		require.Error(t, err)
		assert.True(t, IsFieldInvalid(err))
		assert.Contains(t, err.Error(), "is ambiguous")
	})

	t.Run("not on project", func(t *testing.T) {
		c, fake := newGitHubFieldFake(t)
		fake.Issues["acme/widgets#5"].Items = nil
		_, err := c.WithGitHubProject(project).SetIssueFields(ctx, "acme/widgets", 5, githubAssign(false, "RICE Reach:number=1"), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not an item of GitHub project acme/3; add it to the project first")
		assert.Zero(t, fake.Writes)
	})

	t.Run("missing project", func(t *testing.T) {
		c, _ := newGitHubFieldFake(t)
		_, err := c.WithGitHubProject(forge.GitHubProjectRef{Owner: "acme", Number: 9}).GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "RICE Reach"}})
		require.Error(t, err)
		assert.True(t, IsNotFound(err))
	})

	t.Run("invalid project string", func(t *testing.T) {
		c, _ := newGitHubFieldFake(t)
		_, err := c.GetIssueFields(ctx, "widgets", 5, []FieldSpec{{Name: "RICE Reach"}})
		require.Error(t, err)
		_, err = c.SetIssueFields(ctx, "widgets", 5, githubAssign(true, "x:number=1"), nil)
		require.Error(t, err)
	})

	t.Run("bad specs", func(t *testing.T) {
		c, _ := newGitHubFieldFake(t)
		_, err := c.GetIssueFields(ctx, "acme/widgets", 5, nil)
		assert.True(t, IsFieldInvalid(err))
		_, err = c.SetIssueFields(ctx, "acme/widgets", 5, nil, nil)
		assert.True(t, IsFieldInvalid(err))
	})
}

func TestGitHubIssueFields_SelectKind(t *testing.T) {
	ctx := context.Background()
	selectSpec := func(name string) FieldSpec {
		return FieldSpec{Name: name, Type: FieldString, Kind: FieldKindSelect}
	}
	for _, project := range []bool{false, true} {
		c, fake := newGitHubFieldFake(t)
		prefix := "IF"
		if project {
			c, prefix = c.WithGitHubProject(forge.GitHubProjectRef{Owner: "acme", Number: 3}), "PF"
		}
		got, err := c.SetIssueFields(ctx, "acme/widgets", 5, []FieldAssignment{{Spec: selectSpec("RICE Confidence"), Value: "High"}}, nil)
		require.NoError(t, err)
		assert.Equal(t, prefix+"_conf", got[0].FieldID)
		assert.Equal(t, 1, fake.Writes)

		_, err = c.SetIssueFields(ctx, "acme/widgets", 5, []FieldAssignment{
			{Spec: selectSpec("RICE Confidence"), Value: "Low"}, {Spec: selectSpec(prefix + "_notes"), Value: "x"},
		}, nil)
		require.Error(t, err)
		assert.True(t, IsFieldInvalid(err))
		assert.Contains(t, err.Error(), `field "`+prefix+`_notes" (`+prefix+`_notes) is not a single select (GitHub type TEXT)`)
		assert.Equal(t, 1, fake.Writes, "a text field blocks the whole write")

		_, err = c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{selectSpec("Notes")})
		assert.ErrorContains(t, err, "is not a single select")
	}
}

func TestGitHubIssueFields_StoredValueValidity(t *testing.T) {
	c, fake := newGitHubFieldFake(t)
	fake.Issues["acme/widgets#5"].Values = map[string]forge.GitHubFieldValue{
		"IF_conf":  {OptionID: "opt_retired", OptionName: "Retired"},
		"IF_due":   {Date: strp("someday")},
		"IF_reach": {Text: strp("not a number")},
		"IF_notes": {Text: strp("ok")},
	}
	got, err := c.GetIssueFields(context.Background(), "acme/widgets", 5, []FieldSpec{
		{Name: "RICE Confidence"}, {Name: "Target date"}, {Name: "RICE Reach"}, {Name: "Notes"},
	})
	require.NoError(t, err)
	assert.False(t, got[0].Valid)
	assert.Contains(t, got[0].Reason, `option "Retired" is not an allowed value`)
	assert.False(t, got[1].Valid)
	assert.Contains(t, got[1].Reason, `"someday" is not a date`)
	assert.False(t, got[2].Valid)
	assert.Nil(t, got[2].Value)
	assert.True(t, got[3].Valid, "one invalid field does not hide the others")
	assert.Equal(t, "ok", got[3].Value)

	// Setting a field over an invalid stored value replaces it.
	res, err := c.SetIssueFields(context.Background(), "acme/widgets", 5, githubAssign(false, "RICE Confidence:string=Low"), nil)
	require.NoError(t, err)
	assert.True(t, res[0].Changed)
	assert.Equal(t, "opt_low", fake.Issues["acme/widgets#5"].Values["IF_conf"].OptionID)
}

func TestDecodeGitHubFieldValue_Mismatches(t *testing.T) {
	for _, dataType := range []string{forge.GitHubFieldText, forge.GitHubFieldNumber, forge.GitHubFieldDate, forge.GitHubFieldSingleSelect, "ITERATION"} {
		_, err := decodeGitHubFieldValue(forge.GitHubFieldDefinition{DataType: dataType}, forge.GitHubFieldValue{}, true)
		assert.Error(t, err, dataType)
	}
}

func TestGitHubIssueFields_AuthorizeBeforeWrite(t *testing.T) {
	denied := errors.New("denied")
	for _, hidden := range []bool{false, true} {
		for _, project := range []bool{false, true} {
			c, fake := newGitHubFieldFake(t)
			fake.Issues["acme/widgets#5"].Repository = "other/moved"
			if project {
				c = c.WithGitHubProject(forge.GitHubProjectRef{Owner: "acme", Number: 3})
			}
			var seen string
			_, err := c.SetIssueFields(context.Background(), "acme/widgets", 5, githubAssign(hidden, "RICE Reach:number=1"),
				func(p string) error { seen = p; return denied })
			require.ErrorIs(t, err, denied)
			assert.Equal(t, "other/moved", seen, "the repository the read reported is authorized")
			assert.Zero(t, fake.Writes)
		}
	}
}

func TestGitHubIssueFields_NotSupportedWithoutFieldAPI(t *testing.T) {
	c := NewForgeClient(forge.NewFakeClient())
	_, err := c.GetIssueFields(context.Background(), "acme/widgets", 5, []FieldSpec{{Name: "x"}})
	assert.True(t, IsNotSupported(err))
	_, err = c.SetIssueFields(context.Background(), "acme/widgets", 5, githubAssign(false, "x:number=1"), nil)
	assert.True(t, IsNotSupported(err))
}

func TestGitHubHiddenFields_RoundTrip(t *testing.T) {
	c, fake := newGitHubFieldFake(t)
	ctx := context.Background()
	issue := fake.Issues["acme/widgets#5"]

	got, err := c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(true,
		"rice/reach:number=120", "note:string=a --> b <tag> & c", "due:date=2026-01-02", "empty:string="), nil)
	require.NoError(t, err)
	for _, v := range got {
		assert.True(t, v.Changed)
		assert.True(t, v.Hidden)
		assert.Equal(t, StorageGitHubIssueBody, v.Storage)
	}
	assert.Equal(t, 1, fake.Writes, "hidden fields share one body update")
	assert.True(t, strings.HasPrefix(issue.Body, "Steps to reproduce.\n\n<!-- fullsend:fields {"), issue.Body)
	assert.Equal(t, 1, strings.Count(issue.Body, "-->"), "a value cannot end the comment early")

	read, err := c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{
		{Name: "rice/reach", Hidden: true}, {Name: "note", Hidden: true}, {Name: "due", Hidden: true}, {Name: "empty", Hidden: true}, {Name: "unset", Hidden: true},
	})
	require.NoError(t, err)
	assert.Equal(t, 120.0, read[0].Value)
	assert.Equal(t, FieldNumber, read[0].Type)
	assert.Equal(t, "a --> b <tag> & c", read[1].Value)
	assert.Equal(t, "2026-01-02", read[2].Value)
	assert.Equal(t, "", read[3].Value)
	assert.Nil(t, read[4].Value)
	assert.True(t, read[4].Valid)

	// Updating one field replaces the block in place and keeps the others;
	// text after the block is kept too.
	issue.Body += "\n\nA later edit."
	_, err = c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(true, "rice/reach:number=121", "due:date=2026-01-02"), nil)
	require.NoError(t, err)
	assert.Equal(t, 2, fake.Writes)
	assert.Equal(t, 1, strings.Count(issue.Body, "<!-- fullsend:fields "))
	assert.True(t, strings.HasPrefix(issue.Body, "Steps to reproduce.\n\n<!-- fullsend:fields {"))
	assert.True(t, strings.HasSuffix(issue.Body, " -->\n\nA later edit."), issue.Body)
	read, err = c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "rice/reach", Hidden: true}, {Name: "note", Hidden: true}})
	require.NoError(t, err)
	assert.Equal(t, 121.0, read[0].Value)
	assert.Equal(t, "a --> b <tag> & c", read[1].Value)

	// A repeat sends no update.
	got, err = c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(true, "rice/reach:number=121"), nil)
	require.NoError(t, err)
	assert.False(t, got[0].Changed)
	assert.Equal(t, 2, fake.Writes)

	// Hidden fields do not touch visible ones.
	assert.Equal(t, 42.0, *issue.Values["IF_other"].Number)
	assert.NotContains(t, fake.Requests, "SetGitHubIssueFieldValues")

	// A read with another type is reported as invalid.
	read, err = c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "rice/reach", Type: FieldString, Hidden: true}})
	require.NoError(t, err)
	assert.False(t, read[0].Valid)
	assert.Contains(t, read[0].Reason, "stored as a number, not a string")
}

func TestGitHubHiddenFields_EmptyBodyAndBadBlocks(t *testing.T) {
	ctx := context.Background()
	c, fake := newGitHubFieldFake(t)
	issue := fake.Issues["acme/widgets#5"]
	issue.Body = ""
	_, err := c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(true, "k:number=1"), nil)
	require.NoError(t, err)
	assert.Equal(t, `<!-- fullsend:fields {"k":{"type":"number","value":1}} -->`, issue.Body)

	for name, body := range map[string]string{
		"two blocks": issue.Body + "\n" + issue.Body,
		"not json":   "<!-- fullsend:fields {oops -->",
		"null":       "<!-- fullsend:fields null -->",
	} {
		issue.Body = body
		writes := fake.Writes
		_, err := c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(true, "k:number=2"), nil)
		require.Error(t, err, name)
		assert.True(t, IsFieldInvalid(err), name)
		assert.Equal(t, writes, fake.Writes, name)
		_, err = c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "k", Hidden: true}})
		require.Error(t, err, name)
	}

	// An entry that is not a fullsend field reads as invalid, and a set
	// replaces it.
	issue.Body = `<!-- fullsend:fields {"k":"raw"} -->`
	read, err := c.GetIssueFields(ctx, "acme/widgets", 5, []FieldSpec{{Name: "k", Hidden: true}})
	require.NoError(t, err)
	assert.False(t, read[0].Valid)
	_, err = c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(true, "k:number=2"), nil)
	require.NoError(t, err)
	assert.Equal(t, `<!-- fullsend:fields {"k":{"type":"number","value":2}} -->`, issue.Body)

	// Read and write failures pass through; a missing issue is not found.
	_, err = c.GetIssueFields(ctx, "acme/widgets", 6, []FieldSpec{{Name: "k", Hidden: true}})
	assert.True(t, IsNotFound(err))
	_, err = c.SetIssueFields(ctx, "acme/widgets", 6, githubAssign(true, "k:number=2"), nil)
	assert.True(t, IsNotFound(err))
	fake.WriteError = fmt.Errorf("nope: %w", forge.ErrForbidden)
	_, err = c.SetIssueFields(ctx, "acme/widgets", 5, githubAssign(true, "k:number=3"), nil)
	assert.True(t, forge.IsForbidden(err))
}
