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

const (
	glReachID      = "gid://gitlab/Issuables::CustomField/1"
	glNotesID      = "gid://gitlab/Issuables::CustomField/2"
	glConfidenceID = "gid://gitlab/Issuables::CustomField/3"
	glOtherID      = "gid://gitlab/Issuables::CustomField/4"
	glHighID       = "gid://gitlab/Issuables::CustomFieldSelectOption/10"
	glLowID        = "gid://gitlab/Issuables::CustomFieldSelectOption/11"
)

// newGitLabFieldFake returns a GitLab field client over a fake holding
// grp/proj#5 with numeric Reach, text Notes, single-select Confidence, and
// an unrelated numeric Other field holding 99.
func newGitLabFieldFake(t *testing.T) (*GitLabFieldClient, *FakeGitLabFieldForge, *forge.GitLabWorkItem) {
	t.Helper()
	fake := NewFakeGitLabFieldForge()
	item := fake.AddWorkItem("grp/proj", &forge.GitLabWorkItem{
		ID: "gid://gitlab/WorkItem/50", IID: 5, ProjectPath: "grp/proj", HasCustomFields: true,
		Description: "Steps to reproduce",
		CustomFields: []forge.GitLabCustomFieldValue{
			{Field: forge.GitLabCustomField{ID: glReachID, Name: "Reach", FieldType: forge.GitLabCustomFieldNumber}},
			{Field: forge.GitLabCustomField{ID: glNotesID, Name: "Notes", FieldType: forge.GitLabCustomFieldText}},
			{Field: forge.GitLabCustomField{ID: glConfidenceID, Name: "Confidence", FieldType: forge.GitLabCustomFieldSingleSelect,
				SelectOptions: []forge.GitLabCustomFieldOption{{ID: glHighID, Value: "High"}, {ID: glLowID, Value: "Low"}}}},
			{Field: forge.GitLabCustomField{ID: glOtherID, Name: "Other", FieldType: forge.GitLabCustomFieldNumber}, Number: new(99.0)},
		},
	})
	return NewGitLabFieldClient(fake), fake, item
}

func assign(name string, typ FieldType, value string) FieldAssignment {
	return FieldAssignment{Spec: FieldSpec{Name: name, Type: typ}, Value: value}
}

func TestGitLabFieldClient_IsTrackerClientWithExactLabels(t *testing.T) {
	c := NewGitLabFieldClient(forge.NewFakeClient())
	assert.True(t, c.exactLabels)
	var _ Client = c
}

func TestGitLabSetIssueFields_RoundTrip(t *testing.T) {
	c, fake, item := newGitLabFieldFake(t)
	ctx := context.Background()
	var authorized []string
	authorize := func(p string) error { authorized = append(authorized, p); return nil }
	assignments := []FieldAssignment{
		assign("Reach", FieldNumber, "8"),
		assign("Notes", FieldString, "ready, go"),
		assign("Confidence", FieldString, "High"),
	}

	for i := range 2 {
		got, err := c.SetIssueFields(ctx, "grp/proj", 5, assignments, authorize)
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.Equal(t, &FieldValue{Name: "Reach", Type: FieldNumber, Storage: StorageGitLabCustomField, FieldID: glReachID, Value: 8.0, Valid: true, Changed: i == 0}, got[0])
		assert.Equal(t, &FieldValue{Name: "Notes", Type: FieldString, Storage: StorageGitLabCustomField, FieldID: glNotesID, Value: "ready, go", Valid: true, Changed: i == 0}, got[1])
		assert.Equal(t, &FieldValue{Name: "Confidence", Type: FieldString, Storage: StorageGitLabCustomField, FieldID: glConfidenceID, Value: "High", Valid: true, Changed: i == 0}, got[2])
	}
	assert.Equal(t, 1, fake.CustomFieldWrites, "all fields in one write; the repeat writes nothing")
	assert.Equal(t, []string{"grp/proj", "grp/proj"}, authorized)
	assert.Equal(t, 99.0, *item.CustomFields[3].Number, "unrelated field preserved")
	assert.Equal(t, []forge.GitLabCustomFieldOption{{ID: glHighID, Value: "High"}}, item.CustomFields[2].SelectedOptions)

	// Changing one field writes only that field.
	got, err := c.SetIssueFields(ctx, "grp/proj", 5, []FieldAssignment{assign("Reach", FieldNumber, "8"), assign("Confidence", FieldString, "Low")}, nil)
	require.NoError(t, err)
	assert.False(t, got[0].Changed)
	assert.True(t, got[1].Changed)
	assert.Equal(t, 2, fake.CustomFieldWrites)

	vals, err := c.GetIssueFields(ctx, "grp/proj", 5, []FieldSpec{{Name: "reach"}, {Name: glNotesID}, {Name: "Confidence", Type: FieldString}, {Name: "Other"}})
	require.NoError(t, err)
	assert.Equal(t, []*FieldValue{
		{Name: "reach", Type: FieldNumber, Storage: StorageGitLabCustomField, FieldID: glReachID, Value: 8.0, Valid: true},
		{Name: glNotesID, Type: FieldString, Storage: StorageGitLabCustomField, FieldID: glNotesID, Value: "ready, go", Valid: true},
		{Name: "Confidence", Type: FieldString, Storage: StorageGitLabCustomField, FieldID: glConfidenceID, Value: "Low", Valid: true},
		{Name: "Other", Type: FieldNumber, Storage: StorageGitLabCustomField, FieldID: glOtherID, Value: 99.0, Valid: true},
	}, vals)
}

func TestGitLabGetIssueFields_UnsetAndInvalidValues(t *testing.T) {
	c, _, item := newGitLabFieldFake(t)
	vals, err := c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{{Name: "Reach"}, {Name: "Notes"}, {Name: "Confidence"}})
	require.NoError(t, err)
	for _, v := range vals {
		assert.Nil(t, v.Value, v.Name)
		assert.True(t, v.Valid, v.Name)
	}

	// A selected option the field no longer offers is not valid.
	item.CustomFields[2].SelectedOptions = []forge.GitLabCustomFieldOption{{ID: "gid://gitlab/Issuables::CustomFieldSelectOption/99", Value: "High"}}
	vals, err = c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{{Name: "Confidence"}})
	require.NoError(t, err)
	assert.False(t, vals[0].Valid)
	assert.Nil(t, vals[0].Value)
	assert.Contains(t, vals[0].Reason, `option "High" is not an allowed value`)

	item.CustomFields[2].SelectedOptions = []forge.GitLabCustomFieldOption{{ID: glHighID}, {ID: glLowID}}
	vals, err = c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{{Name: "Confidence"}})
	require.NoError(t, err)
	assert.False(t, vals[0].Valid)
	assert.Contains(t, vals[0].Reason, "2 options are selected")

	// Setting the same label replaces a retired option.
	c2, fake2, item2 := newGitLabFieldFake(t)
	item2.CustomFields[2].SelectedOptions = []forge.GitLabCustomFieldOption{{ID: "gid://gitlab/Issuables::CustomFieldSelectOption/99", Value: "High"}}
	got, err := c2.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{assign("Confidence", FieldString, "High")}, nil)
	require.NoError(t, err)
	assert.True(t, got[0].Changed)
	assert.Equal(t, 1, fake2.CustomFieldWrites)
}

func TestGitLabIssueFields_Errors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		assignments []FieldAssignment
		setup       func(*forge.GitLabWorkItem)
		undefined   bool
		unsupported bool
		want        string
	}{
		{name: "undefined", assignments: []FieldAssignment{assign("Reach", FieldNumber, "1"), assign("Impact", FieldNumber, "1")},
			undefined: true, want: `no GitLab custom field named "Impact" is available for issue grp/proj#5`},
		{name: "wrong type", assignments: []FieldAssignment{assign("Reach", FieldDate, "2026-01-01")}, want: "holds a number, not a date"},
		{name: "bad option", assignments: []FieldAssignment{assign("Confidence", FieldString, "Medium")}, want: `"Medium" is not an allowed value of field "Confidence" (allowed: "High", "Low")`},
		{name: "same field twice", assignments: []FieldAssignment{assign("Reach", FieldNumber, "1"), assign(glReachID, FieldNumber, "2")}, want: "are the same GitLab custom field"},
		{name: "empty value", assignments: []FieldAssignment{assign("Notes", FieldString, "")}, want: "an empty value is not supported"},
		{name: "no type", assignments: []FieldAssignment{assign("Reach", "", "1")}, want: "a field type is required"},
		{name: "bad number", assignments: []FieldAssignment{assign("Reach", FieldNumber, "x")}, want: "not a finite number"},
		{name: "multi select", assignments: []FieldAssignment{assign("Tags", FieldString, "a")},
			setup: func(item *forge.GitLabWorkItem) {
				item.CustomFields = append(item.CustomFields, forge.GitLabCustomFieldValue{Field: forge.GitLabCustomField{ID: "gid://gitlab/Issuables::CustomField/9", Name: "Tags", FieldType: forge.GitLabCustomFieldMultiSelect}})
			},
			want: "has GitLab type MULTI_SELECT, which is not readable or writable"},
		{name: "ambiguous", assignments: []FieldAssignment{assign("reach", FieldNumber, "1")},
			setup: func(item *forge.GitLabWorkItem) {
				item.CustomFields = append(item.CustomFields, forge.GitLabCustomFieldValue{Field: forge.GitLabCustomField{ID: "gid://gitlab/Issuables::CustomField/8", Name: "REACH", FieldType: forge.GitLabCustomFieldNumber}})
			},
			want: `GitLab custom field name "reach" is ambiguous`},
		{name: "no custom fields widget", assignments: []FieldAssignment{assign("Reach", FieldNumber, "1")},
			setup:       func(item *forge.GitLabWorkItem) { item.HasCustomFields = false },
			unsupported: true, want: "GitLab does not offer custom fields for issue grp/proj#5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fake, item := newGitLabFieldFake(t)
			if tc.setup != nil {
				tc.setup(item)
			}
			_, err := c.SetIssueFields(context.Background(), "grp/proj", 5, tc.assignments, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			switch {
			case tc.undefined:
				assert.True(t, IsFieldUndefined(err))
			case tc.unsupported:
				assert.True(t, IsNotSupported(err))
			default:
				assert.True(t, IsFieldInvalid(err), err.Error())
			}
			assert.Zero(t, fake.Writes(), "a failing field blocks the whole write")
		})
	}

	t.Run("get undefined", func(t *testing.T) {
		c, _, _ := newGitLabFieldFake(t)
		_, err := c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{{Name: "Impact"}})
		assert.True(t, IsFieldUndefined(err))
	})
	t.Run("missing issue", func(t *testing.T) {
		c, _, _ := newGitLabFieldFake(t)
		_, err := c.GetIssueFields(context.Background(), "grp/proj", 9, []FieldSpec{{Name: "Reach"}})
		assert.True(t, IsNotFound(err))
		_, err = c.SetIssueFields(context.Background(), "grp/proj", 9, []FieldAssignment{assign("Reach", FieldNumber, "1")}, nil)
		assert.True(t, IsNotFound(err))
	})
	t.Run("bad project", func(t *testing.T) {
		c, fake, _ := newGitLabFieldFake(t)
		_, err := c.GetIssueFields(context.Background(), "proj", 5, []FieldSpec{{Name: "Reach"}})
		assert.ErrorContains(t, err, "invalid project")
		_, err = c.SetIssueFields(context.Background(), "proj", 5, []FieldAssignment{assign("Reach", FieldNumber, "1")}, nil)
		assert.ErrorContains(t, err, "invalid project")
		assert.Empty(t, fake.Requests)
	})
	t.Run("bad specs", func(t *testing.T) {
		c, fake, _ := newGitLabFieldFake(t)
		_, err := c.GetIssueFields(context.Background(), "grp/proj", 5, nil)
		assert.True(t, IsFieldInvalid(err))
		_, err = c.SetIssueFields(context.Background(), "grp/proj", 5, nil, nil)
		assert.True(t, IsFieldInvalid(err))
		assert.Empty(t, fake.Requests)
	})
	t.Run("read error", func(t *testing.T) {
		c, fake, _ := newGitLabFieldFake(t)
		fake.ReadError = errors.New("boom")
		_, err := c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{{Name: "Reach"}})
		assert.ErrorContains(t, err, "boom")
	})
}

func TestGitLabIssueFields_SelectKind(t *testing.T) {
	ctx := context.Background()
	selectSpec := func(name string) FieldSpec {
		return FieldSpec{Name: name, Type: FieldString, Kind: FieldKindSelect}
	}
	c, fake, _ := newGitLabFieldFake(t)
	got, err := c.SetIssueFields(ctx, "grp/proj", 5, []FieldAssignment{{Spec: selectSpec("Confidence"), Value: "High"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, glConfidenceID, got[0].FieldID)
	assert.Equal(t, 1, fake.CustomFieldWrites)

	_, err = c.SetIssueFields(ctx, "grp/proj", 5, []FieldAssignment{
		{Spec: selectSpec("Confidence"), Value: "Low"}, {Spec: selectSpec("Notes"), Value: "x"},
	}, nil)
	require.Error(t, err)
	assert.True(t, IsFieldInvalid(err))
	assert.Contains(t, err.Error(), `field "Notes" (`+glNotesID+`) is not a single select (GitLab type TEXT)`)
	assert.Equal(t, 1, fake.CustomFieldWrites, "a text field blocks the whole write")

	_, err = c.GetIssueFields(ctx, "grp/proj", 5, []FieldSpec{selectSpec(glNotesID)})
	assert.ErrorContains(t, err, "is not a single select")
}

func TestGitLabIssueFields_NotSupportedWithoutWorkItemAPI(t *testing.T) {
	c := NewGitLabFieldClient(forge.NewFakeClient())
	_, err := c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{{Name: "Reach"}})
	assert.True(t, IsNotSupported(err))
	_, err = c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{assign("Reach", FieldNumber, "1")}, nil)
	assert.True(t, IsNotSupported(err))
}

func TestGitLabSetIssueFields_AuthorizeBeforeWrite(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		c, fake, item := newGitLabFieldFake(t)
		item.ProjectPath = "other/moved"
		var got string
		denied := errors.New("denied")
		a := assign("Reach", FieldNumber, "1")
		a.Spec.Hidden = hidden
		_, err := c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{a}, func(p string) error {
			got = p
			return denied
		})
		assert.ErrorIs(t, err, denied)
		assert.Equal(t, "other/moved", got, "authorized with the project GitLab reports")
		assert.Zero(t, fake.Writes())
		assert.Equal(t, []string{"GetGitLabWorkItemFields"}, fake.Requests)
	}
}

func TestGitLabSetIssueFields_ProviderErrors(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		c, fake, _ := newGitLabFieldFake(t)
		fake.UpdateError = fmt.Errorf("update: %w", &forge.GitLabMutationError{Mutation: "workItemUpdate", Messages: []string{"Text value is too long"}})
		a := assign("Notes", FieldString, "x")
		a.Spec.Hidden = hidden
		_, err := c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{a}, nil)
		require.Error(t, err)
		assert.True(t, IsFieldInvalid(err))
		assert.Contains(t, err.Error(), "GitLab rejected the")
		assert.Contains(t, err.Error(), "Text value is too long")

		fake.UpdateError = fmt.Errorf("update: %w", forge.ErrForbidden)
		_, err = c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{a}, nil)
		assert.True(t, forge.IsForbidden(err))
		assert.False(t, IsFieldInvalid(err))

		fake.UpdateError = fmt.Errorf("update: %w", forge.ErrNotFound)
		_, err = c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{a}, nil)
		assert.True(t, IsNotFound(err))
	}
}

func TestGitLabHiddenFields_RoundTrip(t *testing.T) {
	c, fake, item := newGitLabFieldFake(t)
	ctx := context.Background()
	hidden := func(name string, typ FieldType, value string) FieldAssignment {
		a := assign(name, typ, value)
		a.Spec.Hidden = true
		return a
	}
	var authorized string
	got, err := c.SetIssueFields(ctx, "grp/proj", 5, []FieldAssignment{
		hidden("rice", FieldNumber, "3.5"),
		hidden("note", FieldString, "a --> b <c> & d"),
		hidden("due", FieldDate, "2026-02-03"),
	}, func(p string) error { authorized = p; return nil })
	require.NoError(t, err)
	assert.Equal(t, "grp/proj", authorized)
	assert.Equal(t, &FieldValue{Name: "rice", Type: FieldNumber, Hidden: true, Storage: StorageGitLabIssueDescription, FieldID: "rice", Value: 3.5, Valid: true, Changed: true}, got[0])
	assert.Equal(t, 1, fake.DescriptionWrites, "all hidden fields in one description update")
	assert.Zero(t, fake.CustomFieldWrites)
	require.True(t, strings.HasPrefix(item.Description, "Steps to reproduce\n\n<!-- fullsend:fields {"), item.Description)
	assert.Equal(t, 1, strings.Count(item.Description, "-->"), "the value cannot end the comment early")
	assert.Equal(t, 99.0, *item.CustomFields[3].Number)

	// A repeat writes nothing; a change rewrites only the block.
	got, err = c.SetIssueFields(ctx, "grp/proj", 5, []FieldAssignment{hidden("rice", FieldNumber, "3.5")}, nil)
	require.NoError(t, err)
	assert.False(t, got[0].Changed)
	assert.Equal(t, 1, fake.DescriptionWrites)
	item.Description += "\n\nMore text added later."
	_, err = c.SetIssueFields(ctx, "grp/proj", 5, []FieldAssignment{hidden("rice", FieldNumber, "4")}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, fake.DescriptionWrites)
	assert.True(t, strings.HasPrefix(item.Description, "Steps to reproduce\n\n<!-- fullsend:fields {"))
	assert.True(t, strings.HasSuffix(item.Description, " -->\n\nMore text added later."), item.Description)
	assert.Equal(t, 1, strings.Count(item.Description, "fullsend:fields"))

	vals, err := c.GetIssueFields(ctx, "grp/proj", 5, []FieldSpec{
		{Name: "rice", Hidden: true}, {Name: "note", Hidden: true}, {Name: "due", Type: FieldDate, Hidden: true},
		{Name: "missing", Hidden: true},
	})
	require.NoError(t, err)
	assert.Equal(t, []*FieldValue{
		{Name: "rice", Type: FieldNumber, Hidden: true, Storage: StorageGitLabIssueDescription, FieldID: "rice", Value: 4.0, Valid: true},
		{Name: "note", Type: FieldString, Hidden: true, Storage: StorageGitLabIssueDescription, FieldID: "note", Value: "a --> b <c> & d", Valid: true},
		{Name: "due", Type: FieldDate, Hidden: true, Storage: StorageGitLabIssueDescription, FieldID: "due", Value: "2026-02-03", Valid: true},
		{Name: "missing", Hidden: true, Storage: StorageGitLabIssueDescription, FieldID: "missing", Valid: true},
	}, vals)

	vals, err = c.GetIssueFields(ctx, "grp/proj", 5, []FieldSpec{{Name: "rice", Type: FieldString, Hidden: true}})
	require.NoError(t, err)
	assert.False(t, vals[0].Valid)
	assert.Equal(t, "stored as a number, not a string", vals[0].Reason)
}

func TestGitLabHiddenFields_EmptyDescriptionAndBadBlocks(t *testing.T) {
	c, fake, item := newGitLabFieldFake(t)
	item.Description = ""
	a := assign("rice", FieldNumber, "1")
	a.Spec.Hidden = true
	_, err := c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{a}, nil)
	require.NoError(t, err)
	assert.Equal(t, `<!-- fullsend:fields {"rice":{"type":"number","value":1}} -->`, item.Description)

	for _, desc := range []string{
		"<!-- fullsend:fields {} --> and <!-- fullsend:fields {} -->",
		"<!-- fullsend:fields [1] -->",
		"<!-- fullsend:fields null -->",
	} {
		item.Description = desc
		_, err := c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{a}, nil)
		require.Error(t, err, desc)
		assert.True(t, IsFieldInvalid(err), desc)
		_, err = c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{a.Spec})
		assert.True(t, IsFieldInvalid(err), desc)
		assert.Equal(t, desc, item.Description, "not rewritten")
	}
	assert.Equal(t, 1, fake.DescriptionWrites)

	// A stored value that is not a fullsend field is reported as not valid.
	item.Description = `<!-- fullsend:fields {"rice":5} -->`
	vals, err := c.GetIssueFields(context.Background(), "grp/proj", 5, []FieldSpec{a.Spec})
	require.NoError(t, err)
	assert.False(t, vals[0].Valid)
	got, err := c.SetIssueFields(context.Background(), "grp/proj", 5, []FieldAssignment{a}, nil)
	require.NoError(t, err)
	assert.True(t, got[0].Changed)
}

func TestGitLabFieldHolds(t *testing.T) {
	v := forge.GitLabCustomFieldValue{}
	assert.False(t, gitLabFieldHolds(v, forge.GitLabCustomFieldInput{}))
	assert.False(t, gitLabFieldHolds(v, forge.GitLabCustomFieldInput{Number: new(1.0)}))
	assert.False(t, gitLabFieldHolds(v, forge.GitLabCustomFieldInput{Text: new("a")}))
	assert.False(t, gitLabFieldHolds(v, forge.GitLabCustomFieldInput{SelectedOptionIDs: []string{"x"}}))
	_, err := decodeGitLabFieldValue(forge.GitLabCustomFieldValue{Field: forge.GitLabCustomField{FieldType: "DATE"}})
	assert.ErrorContains(t, err, "GitLab type DATE is not supported")
}
