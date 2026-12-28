package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

func TestJiraSetIssueFields_VisibleInOneRequest(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()
	assignments := []FieldAssignment{
		{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "8"},
		{Spec: FieldSpec{Name: "Confidence", Type: FieldString}, Value: "Medium"},
		{Spec: FieldSpec{Name: "Notes", Type: FieldString}, Value: "ok"},
	}
	got, err := jc.SetIssueFields(ctx, "PROJ", 5, assignments, nil)
	require.NoError(t, err)
	require.Len(t, got, 3)
	for i, name := range []string{"Reach", "Confidence", "Notes"} {
		assert.Equal(t, name, got[i].Name, "results keep request order")
		assert.True(t, got[i].Changed)
		assert.True(t, got[i].Valid)
	}
	assert.Equal(t, 1, fake.FieldState.FieldWrites, "all visible fields share one update")
	assert.Equal(t, []string{"ListFields", "GetIssueFieldValues", "GetEditMeta", "UpdateIssueFields"}, fake.FieldState.Requests)

	// Unrelated fields are kept.
	assert.JSONEq(t, `42`, string(fake.FieldState.Values["PROJ-5"]["customfield_5"]))

	// Repeating sends nothing; changing one field writes only that field.
	fake.FieldState.Requests = nil
	got, err = jc.SetIssueFields(ctx, "PROJ", 5, assignments, nil)
	require.NoError(t, err)
	for _, fv := range got {
		assert.False(t, fv.Changed)
	}
	assert.Equal(t, 1, fake.FieldState.FieldWrites)
	assert.NotContains(t, fake.FieldState.Requests, "UpdateIssueFields")

	assignments[0].Value = "9"
	got, err = jc.SetIssueFields(ctx, "PROJ", 5, assignments, nil)
	require.NoError(t, err)
	assert.True(t, got[0].Changed)
	assert.False(t, got[1].Changed)
	assert.False(t, got[2].Changed)
	assert.Equal(t, 2, fake.FieldState.FieldWrites)
}

func TestJiraGetIssueFields_Visible(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()
	_, err := jc.SetIssueFields(ctx, "PROJ", 5, []FieldAssignment{
		{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "8"},
		{Spec: FieldSpec{Name: "Confidence", Type: FieldString}, Value: "High"},
	}, nil)
	require.NoError(t, err)

	fake.FieldState.Requests = nil
	got, err := jc.GetIssueFields(ctx, "PROJ", 5, []FieldSpec{{Name: "Confidence"}, {Name: "Reach", Type: FieldNumber}, {Name: "Notes"}})
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, "High", got[0].Value)
	assert.Equal(t, 8.0, got[1].Value)
	assert.Nil(t, got[2].Value)
	assert.True(t, got[2].Valid)
	assert.Equal(t, []string{"ListFields", "GetIssueFieldValues", "GetEditMeta"}, fake.FieldState.Requests, "one read and one metadata request for all fields")

	// One invalid stored option does not hide the others.
	fake.FieldState.EditMeta["customfield_3"] = jira.EditMetaField{Key: "customfield_3", AllowedValues: []jira.FieldOption{{ID: "11", Value: "Medium"}}}
	got, err = jc.GetIssueFields(ctx, "PROJ", 5, []FieldSpec{{Name: "Confidence"}, {Name: "Reach"}})
	require.NoError(t, err)
	assert.False(t, got[0].Valid)
	assert.Contains(t, got[0].Reason, "not an allowed value")
	assert.True(t, got[1].Valid)
	assert.Equal(t, 8.0, got[1].Value)
}

func TestJiraIssueFields_HiddenManyFields(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()
	assignments := []FieldAssignment{
		{Spec: FieldSpec{Name: "score", Type: FieldNumber, Hidden: true}, Value: "3.5"},
		{Spec: FieldSpec{Name: "last-run", Type: FieldDate, Hidden: true}, Value: "2026-01-02"},
		{Spec: FieldSpec{Name: "note", Type: FieldString, Hidden: true}, Value: "hi"},
	}
	got, err := jc.SetIssueFields(ctx, "PROJ", 5, assignments, nil)
	require.NoError(t, err)
	require.Len(t, got, 3)
	for _, fv := range got {
		assert.True(t, fv.Changed)
		assert.True(t, fv.Hidden)
	}
	assert.Equal(t, 3, fake.FieldState.PropertyWrites)
	assert.Zero(t, fake.FieldState.FieldWrites)

	got, err = jc.SetIssueFields(ctx, "PROJ", 5, assignments, nil)
	require.NoError(t, err)
	for _, fv := range got {
		assert.False(t, fv.Changed)
	}
	assert.Equal(t, 3, fake.FieldState.PropertyWrites)

	read, err := jc.GetIssueFields(ctx, "PROJ", 5, []FieldSpec{
		{Name: "note", Hidden: true}, {Name: "score", Hidden: true}, {Name: "unset", Hidden: true},
	})
	require.NoError(t, err)
	assert.Equal(t, "hi", read[0].Value)
	assert.Equal(t, 3.5, read[1].Value)
	assert.Nil(t, read[2].Value)
	assert.True(t, read[2].Valid)
}

func TestJiraIssueFields_HiddenAuthorizedOnceBeforeWrites(t *testing.T) {
	jc, fake := newFieldFake(t)
	calls := 0
	_, err := jc.SetIssueFields(context.Background(), "PROJ", 5, []FieldAssignment{
		{Spec: FieldSpec{Name: "a", Type: FieldString, Hidden: true}, Value: "1"},
		{Spec: FieldSpec{Name: "b", Type: FieldString, Hidden: true}, Value: "2"},
	}, func(string) error { calls++; return fmt.Errorf("denied") })
	require.Error(t, err)
	assert.Equal(t, 1, calls)
	assert.Zero(t, fake.FieldState.PropertyWrites)
}

func TestJiraIssueFields_ValidateBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      []FieldAssignment
		wantErr string
	}{
		{"no fields", nil, "at least one field is required"},
		{"duplicate", []FieldAssignment{
			{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "1"},
			{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "2"},
		}, `field "Reach" is named more than once`},
		{"same field by name and ID", []FieldAssignment{
			{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "1"},
			{Spec: FieldSpec{Name: "customfield_1", Type: FieldNumber}, Value: "2"},
		}, "are the same Jira field (customfield_1)"},
		{"mixed hidden and visible", []FieldAssignment{
			{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "1"},
			{Spec: FieldSpec{Name: "x", Type: FieldNumber, Hidden: true}, Value: "2"},
		}, "all hidden or all visible"},
		{"bad second value", []FieldAssignment{
			{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "1"},
			{Spec: FieldSpec{Name: "RICE Score", Type: FieldNumber}, Value: "lots"},
		}, `field "RICE Score": value "lots" is not a finite number`},
		{"empty visible text", []FieldAssignment{
			{Spec: FieldSpec{Name: "Notes", Type: FieldString}, Value: ""},
		}, `field "Notes": an empty value is not supported for a Jira field`},
		{"missing type", []FieldAssignment{
			{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "1"},
			{Spec: FieldSpec{Name: "RICE Score"}, Value: "1"},
		}, `a field type is required to set field "RICE Score"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jc, fake := newFieldFake(t)
			_, err := jc.SetIssueFields(context.Background(), "PROJ", 5, tc.in, nil)
			require.Error(t, err)
			assert.True(t, IsFieldInvalid(err))
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Zero(t, fake.FieldState.FieldWrites+fake.FieldState.PropertyWrites)
		})
	}

	jc, _ := newFieldFake(t)
	_, err := jc.GetIssueFields(context.Background(), "PROJ", 5, nil)
	assert.True(t, IsFieldInvalid(err))
}

func TestJiraSetIssueFields_OneBadFieldWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		second    FieldAssignment
		undefined bool
	}{
		{"undefined", FieldAssignment{Spec: FieldSpec{Name: "Impact", Type: FieldNumber}, Value: "1"}, true},
		{"off screen", FieldAssignment{Spec: FieldSpec{Name: "Hidden from screen", Type: FieldNumber}, Value: "1"}, true},
		{"bad option", FieldAssignment{Spec: FieldSpec{Name: "Confidence", Type: FieldString}, Value: "Huge"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jc, fake := newFieldFake(t)
			_, err := jc.SetIssueFields(context.Background(), "PROJ", 5, []FieldAssignment{
				{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "8"},
				tc.second,
			}, nil)
			require.Error(t, err)
			assert.Equal(t, tc.undefined, IsFieldUndefined(err))
			assert.Equal(t, !tc.undefined, IsFieldInvalid(err))
			assert.Contains(t, err.Error(), tc.second.Spec.Name)
			assert.Zero(t, fake.FieldState.FieldWrites, "the valid field is not written either")
		})
	}
}

func TestJiraSetIssueFields_ProviderRejectionNamesFields(t *testing.T) {
	jc, fake := newFieldFake(t)
	fake.FieldState.UpdateError = fmt.Errorf("update: %w", &jira.APIError{StatusCode: http.StatusBadRequest, Message: "bad value"})
	_, err := jc.SetIssueFields(context.Background(), "PROJ", 5, []FieldAssignment{
		{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "1"},
		{Spec: FieldSpec{Name: "Notes", Type: FieldString}, Value: "x"},
	}, nil)
	assert.True(t, IsFieldInvalid(err))
	assert.Contains(t, err.Error(), `"Reach", "Notes"`)
}

func TestJiraSetIssueFields_HiddenPartialApplication(t *testing.T) {
	assignments := []FieldAssignment{
		{Spec: FieldSpec{Name: "first", Type: FieldString, Hidden: true}, Value: "a"},
		{Spec: FieldSpec{Name: "second", Type: FieldString, Hidden: true}, Value: "b"},
		{Spec: FieldSpec{Name: "third", Type: FieldString, Hidden: true}, Value: "c"},
	}

	t.Run("later write fails after an earlier one", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		fake.FieldState.PropertyError = fmt.Errorf("put: %w", &jira.APIError{StatusCode: http.StatusBadRequest, Message: "bad value"})
		fake.FieldState.PropertyErrorAfter = 1
		_, err := jc.SetIssueFields(context.Background(), "PROJ", 5, assignments, nil)
		require.Error(t, err)
		var partial *PartialFieldsError
		require.ErrorAs(t, err, &partial)
		assert.True(t, IsPartialFields(err))
		assert.Equal(t, []string{"first"}, partial.Applied)
		assert.Equal(t, "second", partial.Failed)
		assert.True(t, IsFieldInvalid(err), "the cause is kept")
		assert.Contains(t, err.Error(), "partially applied")
		assert.Contains(t, err.Error(), `"first"`)
		assert.Contains(t, err.Error(), `"second"`)
		assert.Equal(t, 1, fake.FieldState.PropertyWrites)
	})

	t.Run("first write fails with nothing applied", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		fake.FieldState.PropertyError = fmt.Errorf("put: %w", &jira.APIError{StatusCode: http.StatusBadRequest, Message: "bad value"})
		_, err := jc.SetIssueFields(context.Background(), "PROJ", 5, assignments, nil)
		require.Error(t, err)
		assert.False(t, IsPartialFields(err))
		assert.True(t, IsFieldInvalid(err))
		assert.Zero(t, fake.FieldState.PropertyWrites)
	})

	t.Run("unchanged earlier fields are not reported as applied", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		_, err := jc.SetIssueFields(context.Background(), "PROJ", 5, assignments[:1], nil)
		require.NoError(t, err)
		fake.FieldState.PropertyError = errors.New("boom")
		fake.FieldState.PropertyErrorAfter = fake.FieldState.PropertyWrites
		_, err = jc.SetIssueFields(context.Background(), "PROJ", 5, assignments, nil)
		require.Error(t, err)
		assert.False(t, IsPartialFields(err), "the first field was already stored, so nothing was written by this call")
	})
}
