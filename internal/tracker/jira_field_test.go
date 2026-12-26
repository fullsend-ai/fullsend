package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// newFieldFake returns a Jira client over a fake holding PROJ-5 with
// the prioritize fields: numeric Reach and RICE Score, select
// Confidence, a native Due date, and an unrelated field.
func newFieldFake(t *testing.T) (*JiraClient, *FakeJiraClient) {
	t.Helper()
	jc, fake, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Issues = map[string]*jira.Issue{
		"PROJ-5": {Key: "PROJ-5", Fields: jira.IssueFields{Project: &jira.ProjectRef{Key: "PROJ"}}},
	}
	confidence := jira.EditMetaField{Key: "customfield_3", Name: "Confidence", Schema: jira.FieldSchema{Type: "option"},
		AllowedValues: []jira.FieldOption{{ID: "10", Value: "High"}, {ID: "11", Value: "Medium"}, {ID: "12", Value: "Low"}}}
	fake.FieldState = &FakeJiraFields{
		Defined: []jira.Field{
			{ID: "customfield_1", Name: "Reach", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_2", Name: "RICE Score", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_3", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "option"}},
			{ID: "duedate", Name: "Due date", Schema: jira.FieldSchema{Type: "date", System: "duedate"}},
			{ID: "customfield_9", Name: "Due date", Custom: true, Schema: jira.FieldSchema{Type: "date"}},
			{ID: "customfield_4", Name: "Notes", Custom: true, Schema: jira.FieldSchema{Type: "string"}},
			{ID: "customfield_5", Name: "Unrelated", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_6", Name: "Hidden from screen", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			{ID: "customfield_7", Name: "Teams", Custom: true, Schema: jira.FieldSchema{Type: "array", Items: "option"}},
		},
		EditMeta: map[string]jira.EditMetaField{
			"customfield_1": {Key: "customfield_1", Schema: jira.FieldSchema{Type: "number"}},
			"customfield_2": {Key: "customfield_2", Schema: jira.FieldSchema{Type: "number"}},
			"customfield_3": confidence,
			"duedate":       {Key: "duedate", Schema: jira.FieldSchema{Type: "date"}},
			"customfield_4": {Key: "customfield_4", Schema: jira.FieldSchema{Type: "string"}},
			"customfield_5": {Key: "customfield_5", Schema: jira.FieldSchema{Type: "number"}},
		},
		Values: map[string]map[string]json.RawMessage{
			"PROJ-5": {"customfield_5": json.RawMessage(`42`)},
		},
	}
	return jc, fake
}

// getIssueField reads one field through GetIssueFields. It is a test
// convenience for the single-field cases; the Fielder contract is plural.
func getIssueField(ctx context.Context, c *JiraClient, project string, number int, spec FieldSpec) (*FieldValue, error) {
	got, err := c.GetIssueFields(ctx, project, number, []FieldSpec{spec})
	if err != nil {
		return nil, err
	}
	return got[0], nil
}

// setIssueField writes one field through SetIssueFields. It is a test
// convenience for the single-field cases; the Fielder contract is plural.
func setIssueField(ctx context.Context, c *JiraClient, project string, number int, spec FieldSpec, value string, authorize ProjectAuthorizer) (*FieldValue, error) {
	got, err := c.SetIssueFields(ctx, project, number, []FieldAssignment{{Spec: spec, Value: value}}, authorize)
	if err != nil {
		return nil, err
	}
	return got[0], nil
}

func TestJiraSetIssueField_NumberAndSelect(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()

	fv, err := setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Reach", Type: FieldNumber}, "8", nil)
	require.NoError(t, err)
	assert.True(t, fv.Changed)
	assert.Equal(t, "customfield_1", fv.FieldID)
	assert.Equal(t, StorageJiraField, fv.Storage)
	assert.Equal(t, 8.0, fv.Value)
	assert.JSONEq(t, `8`, string(fake.FieldState.Values["PROJ-5"]["customfield_1"]))

	fv, err = setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString}, "Medium", nil)
	require.NoError(t, err)
	assert.True(t, fv.Changed)
	assert.Equal(t, "Medium", fv.Value)
	assert.JSONEq(t, `{"id":"11","value":"Medium"}`, string(fake.FieldState.Values["PROJ-5"]["customfield_3"]),
		"the option is written by ID")

	assert.JSONEq(t, `42`, string(fake.FieldState.Values["PROJ-5"]["customfield_5"]), "unrelated fields are preserved")
	assert.Equal(t, 2, fake.FieldState.FieldWrites)

	got, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Confidence"})
	require.NoError(t, err)
	assert.Equal(t, &FieldValue{Name: "Confidence", Type: FieldString, Storage: StorageJiraField, FieldID: "customfield_3", Value: "Medium", Valid: true}, got)
	got, err = getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "reach", Type: FieldNumber})
	require.NoError(t, err)
	assert.Equal(t, 8.0, got.Value, "names match without regard to case when nothing matches exactly")
}

func TestJiraSetIssueField_RetiredOptionWithSameLabelIsReplaced(t *testing.T) {
	jc, fake := newFieldFake(t)
	// The stored option is retired (ID 99) but shares its label with the
	// allowed option "High" (ID 10).
	fake.FieldState.Values["PROJ-5"]["customfield_3"] = json.RawMessage(`{"id":"99","value":"High"}`)

	fv, err := setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString}, "High", nil)
	require.NoError(t, err)
	assert.True(t, fv.Changed, "a stored option with another ID is not the assigned one")
	assert.JSONEq(t, `{"id":"10","value":"High"}`, string(fake.FieldState.Values["PROJ-5"]["customfield_3"]))
	assert.Equal(t, 1, fake.FieldState.FieldWrites)

	fv, err = setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString}, "High", nil)
	require.NoError(t, err)
	assert.False(t, fv.Changed)
	assert.Equal(t, 1, fake.FieldState.FieldWrites)
}

func TestJiraGetIssueField_RetiredOptionWithSameLabelIsInvalid(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()
	spec := FieldSpec{Name: "Confidence", Type: FieldString}
	// The stored option is retired (ID 99) but shares its label with the
	// allowed option "High" (ID 10).
	fake.FieldState.Values["PROJ-5"]["customfield_3"] = json.RawMessage(`{"id":"99","value":"High"}`)

	got, err := getIssueField(ctx, jc, "PROJ", 5, spec)
	require.NoError(t, err)
	assert.False(t, got.Valid, "a stored option is valid only if its ID is allowed")
	assert.Nil(t, got.Value)
	assert.Contains(t, got.Reason, `option "High" is not an allowed value`)

	// A stored option whose ID is allowed is valid.
	fake.FieldState.Values["PROJ-5"]["customfield_3"] = json.RawMessage(`{"id":"10","value":"High"}`)
	got, err = getIssueField(ctx, jc, "PROJ", 5, spec)
	require.NoError(t, err)
	assert.True(t, got.Valid)
	assert.Equal(t, "High", got.Value)
}

func TestJiraSetIssueField_RepeatSendsNoUpdate(t *testing.T) {
	jc, fake := newFieldFake(t)
	for _, tc := range []struct {
		spec  FieldSpec
		value string
	}{
		{FieldSpec{Name: "RICE Score", Type: FieldNumber}, "12.5"},
		{FieldSpec{Name: "Confidence", Type: FieldString}, "High"},
		{FieldSpec{Name: "Due date", Type: FieldDate}, "2026-12-31"},
		{FieldSpec{Name: "Notes", Type: FieldString}, "hello"},
		{FieldSpec{Name: "score", Type: FieldNumber, Hidden: true}, "3"},
	} {
		writes := fake.FieldState.FieldWrites + fake.FieldState.PropertyWrites
		for i := range 3 {
			fv, err := setIssueField(context.Background(), jc, "PROJ", 5, tc.spec, tc.value, nil)
			require.NoError(t, err, tc.spec.Name)
			assert.Equal(t, i == 0, fv.Changed, "%s attempt %d", tc.spec.Name, i)
		}
		assert.Equal(t, writes+1, fake.FieldState.FieldWrites+fake.FieldState.PropertyWrites, tc.spec.Name)
	}
	assert.JSONEq(t, `"2026-12-31"`, string(fake.FieldState.Values["PROJ-5"]["duedate"]), "the native field wins over a custom one")
	assert.NotContains(t, fake.FieldState.Values["PROJ-5"], "customfield_9")
}

func TestJiraSetIssueField_ByID(t *testing.T) {
	jc, fake := newFieldFake(t)
	_, err := setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "customfield_1", Type: FieldNumber}, "1", nil)
	require.NoError(t, err)
	assert.JSONEq(t, `1`, string(fake.FieldState.Values["PROJ-5"]["customfield_1"]))
}

func TestJiraIssueField_Errors(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		spec      FieldSpec
		value     string
		undefined bool
		wantErr   string
	}{
		{"missing", FieldSpec{Name: "Impact", Type: FieldNumber}, "1", true, `no Jira field is named "Impact"`},
		{"not on screen", FieldSpec{Name: "Hidden from screen", Type: FieldNumber}, "1", true, "is not on the edit screen of issue PROJ-5"},
		{"wrong type", FieldSpec{Name: "Reach", Type: FieldString}, "1", false, "holds a number, not a string"},
		{"unsupported shape", FieldSpec{Name: "Teams", Type: FieldString}, "x", false, `Jira type "array of option"`},
		{"bad option", FieldSpec{Name: "Confidence", Type: FieldString}, "Huge", false, `"Huge" is not an allowed value of field "Confidence" (allowed: "High", "Medium", "Low")`},
		{"bad number", FieldSpec{Name: "Reach", Type: FieldNumber}, "lots", false, "is not a finite number"},
		{"bad date", FieldSpec{Name: "Due date", Type: FieldDate}, "31/12/2026", false, "YYYY-MM-DD"},
		{"no type", FieldSpec{Name: "Reach"}, "1", false, "a field type is required"},
		{"empty name", FieldSpec{Name: " ", Type: FieldNumber}, "1", false, "must not be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jc, fake := newFieldFake(t)
			fake.FieldState.Defined = append(fake.FieldState.Defined,
				jira.Field{ID: "customfield_20", Name: "Size", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
				jira.Field{ID: "customfield_21", Name: "Size", Custom: true, Schema: jira.FieldSchema{Type: "number"}})
			_, err := setIssueField(ctx, jc, "PROJ", 5, tc.spec, tc.value, nil)
			require.Error(t, err)
			assert.Equal(t, tc.undefined, IsFieldUndefined(err))
			assert.Equal(t, !tc.undefined, IsFieldInvalid(err))
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Zero(t, fake.FieldState.FieldWrites)
		})
	}

	t.Run("ambiguous", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		fake.FieldState.Defined = append(fake.FieldState.Defined,
			jira.Field{ID: "customfield_20", Name: "Size", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
			jira.Field{ID: "customfield_21", Name: "Size", Custom: true, Schema: jira.FieldSchema{Type: "number"}})
		_, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Size"})
		require.Error(t, err)
		assert.True(t, IsFieldInvalid(err))
		assert.Contains(t, err.Error(), "ambiguous (matches customfield_20, customfield_21)")
	})
	t.Run("get missing field", func(t *testing.T) {
		jc, _ := newFieldFake(t)
		_, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Impact"})
		assert.True(t, IsFieldUndefined(err))
	})
	t.Run("missing issue", func(t *testing.T) {
		jc, _ := newFieldFake(t)
		_, err := getIssueField(ctx, jc, "PROJ", 6, FieldSpec{Name: "Reach"})
		assert.True(t, IsNotFound(err))
		_, err = setIssueField(ctx, jc, "PROJ", 6, FieldSpec{Name: "Reach", Type: FieldNumber}, "1", nil)
		assert.True(t, IsNotFound(err))
		_, err = getIssueField(ctx, jc, "PROJ", 6, FieldSpec{Name: "x", Hidden: true})
		assert.True(t, IsNotFound(err))
		_, err = setIssueField(ctx, jc, "PROJ", 6, FieldSpec{Name: "x", Type: FieldString, Hidden: true}, "v", nil)
		assert.True(t, IsNotFound(err))
	})
}

// newImpactFake returns newFieldFake with two custom fields named Impact:
// a number (customfield_30) and a select (customfield_31), both on the
// edit screen.
func newImpactFake(t *testing.T) (*JiraClient, *FakeJiraClient) {
	t.Helper()
	jc, fake := newFieldFake(t)
	fake.FieldState.Defined = append(fake.FieldState.Defined,
		jira.Field{ID: "customfield_30", Name: "Impact", Custom: true, Schema: jira.FieldSchema{Type: "number"}},
		jira.Field{ID: "customfield_31", Name: "Impact", Custom: true, Schema: jira.FieldSchema{Type: "option"}})
	fake.FieldState.EditMeta["customfield_30"] = jira.EditMetaField{Key: "customfield_30", Schema: jira.FieldSchema{Type: "number"}}
	fake.FieldState.EditMeta["customfield_31"] = jira.EditMetaField{Key: "customfield_31", Schema: jira.FieldSchema{Type: "option"},
		AllowedValues: []jira.FieldOption{{ID: "20", Value: "Massive"}, {ID: "21", Value: "Minimal"}}}
	return jc, fake
}

func TestJiraIssueField_TypeDisambiguatesCustomFields(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit type selects the one matching custom field", func(t *testing.T) {
		jc, fake := newImpactFake(t)
		fv, err := setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Impact", Type: FieldNumber}, "2", nil)
		require.NoError(t, err)
		assert.True(t, fv.Changed)
		assert.Equal(t, "customfield_30", fv.FieldID)
		assert.JSONEq(t, `2`, string(fake.FieldState.Values["PROJ-5"]["customfield_30"]))
		assert.NotContains(t, fake.FieldState.Values["PROJ-5"], "customfield_31")

		got, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Impact", Type: FieldNumber})
		require.NoError(t, err)
		assert.Equal(t, "customfield_30", got.FieldID)
		assert.Equal(t, 2.0, got.Value)

		fv, err = setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "impact", Type: FieldString}, "Minimal", nil)
		require.NoError(t, err)
		assert.Equal(t, "customfield_31", fv.FieldID, "a case-folded name is narrowed the same way")
		assert.JSONEq(t, `{"id":"21","value":"Minimal"}`, string(fake.FieldState.Values["PROJ-5"]["customfield_31"]))
	})

	t.Run("refusals write nothing", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			extra     []jira.Field
			spec      FieldSpec
			undefined bool
			wantErr   string
		}{
			{"two numeric fields", []jira.Field{{ID: "customfield_32", Name: "Impact", Custom: true, Schema: jira.FieldSchema{Type: "number"}}},
				FieldSpec{Name: "Impact", Type: FieldNumber}, false, "ambiguous (matches customfield_30, customfield_32)"},
			{"no candidate holds the type", nil,
				FieldSpec{Name: "Impact", Type: FieldDate}, false, `no Jira field named "Impact" holds a date (matches customfield_30, customfield_31)`},
			{"missing name", nil,
				FieldSpec{Name: "Effort", Type: FieldNumber}, true, `no Jira field is named "Effort"`},
			{"explicit ID keeps its type", nil,
				FieldSpec{Name: "customfield_31", Type: FieldNumber}, false, "holds a string, not a number"},
			{"native field still wins", []jira.Field{{ID: "customfield_33", Name: "Due date", Custom: true, Schema: jira.FieldSchema{Type: "string"}}},
				FieldSpec{Name: "Due date", Type: FieldString}, false, `field "Due date" (duedate) holds a date, not a string`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				jc, fake := newImpactFake(t)
				fake.FieldState.Defined = append(fake.FieldState.Defined, tc.extra...)
				value := "2"
				if tc.spec.Type == FieldDate {
					value = "2026-12-31"
				}
				_, err := setIssueField(ctx, jc, "PROJ", 5, tc.spec, value, nil)
				require.Error(t, err)
				assert.Equal(t, tc.undefined, IsFieldUndefined(err))
				assert.Equal(t, !tc.undefined, IsFieldInvalid(err))
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Zero(t, fake.FieldState.FieldWrites)

				_, err = getIssueField(ctx, jc, "PROJ", 5, tc.spec)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr, "get-fields resolves the same way")
			})
		}
	})

	t.Run("name without a type stays ambiguous", func(t *testing.T) {
		jc, _ := newImpactFake(t)
		_, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Impact"})
		require.Error(t, err)
		assert.True(t, IsFieldInvalid(err))
		assert.Contains(t, err.Error(), "ambiguous (matches customfield_30, customfield_31)")
	})
}

// addJiraFieldOnScreen defines f on the fake's site and puts it on the
// issue's edit screen with the given select options.
func addJiraFieldOnScreen(fake *FakeJiraClient, f jira.Field, options ...jira.FieldOption) {
	fake.FieldState.Defined = append(fake.FieldState.Defined, f)
	fake.FieldState.EditMeta[f.ID] = jira.EditMetaField{Key: f.ID, Schema: f.Schema, AllowedValues: options}
}

// textConfidence turns Confidence (customfield_3) of newFieldFake into a
// plain-text field.
func textConfidence(fake *FakeJiraClient) {
	for i, f := range fake.FieldState.Defined {
		if f.ID == "customfield_3" {
			fake.FieldState.Defined[i].Schema = jira.FieldSchema{Type: "string"}
		}
	}
	fake.FieldState.EditMeta["customfield_3"] = jira.EditMetaField{Key: "customfield_3", Schema: jira.FieldSchema{Type: "string"}}
}

func TestJiraIssueField_SelectKind(t *testing.T) {
	ctx := context.Background()
	selectSpec := FieldSpec{Name: "Confidence", Type: FieldString, Kind: FieldKindSelect}

	t.Run("a single select accepts an allowed option", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		fv, err := setIssueField(ctx, jc, "PROJ", 5, selectSpec, "High", nil)
		require.NoError(t, err)
		assert.True(t, fv.Changed)
		assert.Equal(t, "customfield_3", fv.FieldID)
		assert.Equal(t, FieldString, fv.Type)
		assert.JSONEq(t, `{"id":"10","value":"High"}`, string(fake.FieldState.Values["PROJ-5"]["customfield_3"]))

		got, err := getIssueField(ctx, jc, "PROJ", 5, selectSpec)
		require.NoError(t, err)
		assert.Equal(t, "High", got.Value)

		fv, err = setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "customfield_3", Type: FieldString, Kind: FieldKindSelect}, "High", nil)
		require.NoError(t, err, "a field ID that is a single select passes")
		assert.False(t, fv.Changed)
	})

	t.Run("text and select sharing the name resolve to the select", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		addJiraFieldOnScreen(fake, jira.Field{ID: "customfield_40", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "string"}})
		fv, err := setIssueField(ctx, jc, "PROJ", 5, selectSpec, "Medium", nil)
		require.NoError(t, err)
		assert.Equal(t, "customfield_3", fv.FieldID)
		assert.JSONEq(t, `{"id":"11","value":"Medium"}`, string(fake.FieldState.Values["PROJ-5"]["customfield_3"]))
		assert.NotContains(t, fake.FieldState.Values["PROJ-5"], "customfield_40")

		fv, err = setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "confidence", Type: FieldString, Kind: FieldKindSelect}, "Low", nil)
		require.NoError(t, err)
		assert.Equal(t, "customfield_3", fv.FieldID, "a case-folded name is narrowed the same way")

		_, err = setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString}, "High", nil)
		require.Error(t, err, "without the kind, both fields hold a string")
		assert.Contains(t, err.Error(), "ambiguous (matches customfield_3, customfield_40)")
	})

	t.Run("refusals write nothing", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			setup   func(*FakeJiraClient)
			spec    FieldSpec
			value   string
			wantErr string
		}{
			{"plain-text field", textConfidence, selectSpec, "High",
				`field "Confidence" (customfield_3) is not a single select (Jira type "string")`},
			{"two single selects", func(fake *FakeJiraClient) {
				addJiraFieldOnScreen(fake, jira.Field{ID: "customfield_41", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "option"}},
					jira.FieldOption{ID: "30", Value: "High"})
				addJiraFieldOnScreen(fake, jira.Field{ID: "customfield_40", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "string"}})
			}, selectSpec, "High", "ambiguous (matches customfield_3, customfield_41)"},
			{"no same-named field is a select", func(fake *FakeJiraClient) {
				textConfidence(fake)
				addJiraFieldOnScreen(fake, jira.Field{ID: "customfield_40", Name: "Confidence", Custom: true, Schema: jira.FieldSchema{Type: "string"}})
			}, selectSpec, "High", `no Jira field named "Confidence" is a single select (matches customfield_3, customfield_40)`},
			{"explicit ID of a text field", nil, FieldSpec{Name: "customfield_4", Type: FieldString, Kind: FieldKindSelect}, "x",
				`field "customfield_4" (customfield_4) is not a single select (Jira type "string")`},
			{"invalid option", nil, selectSpec, "Huge", `"Huge" is not an allowed value of field "Confidence"`},
			{"native field still wins", func(fake *FakeJiraClient) {
				addJiraFieldOnScreen(fake, jira.Field{ID: "summary", Name: "Summary", Schema: jira.FieldSchema{Type: "string", System: "summary"}})
				addJiraFieldOnScreen(fake, jira.Field{ID: "customfield_43", Name: "Summary", Custom: true, Schema: jira.FieldSchema{Type: "option"}},
					jira.FieldOption{ID: "40", Value: "x"})
			}, FieldSpec{Name: "Summary", Type: FieldString, Kind: FieldKindSelect}, "x", `field "Summary" (summary) is not a single select`},
			{"kind on a number", nil, FieldSpec{Name: "Reach", Type: FieldNumber, Kind: FieldKindSelect}, "1", `requires type string, not "number"`},
			{"unknown kind", nil, FieldSpec{Name: "Confidence", Type: FieldString, Kind: "radio"}, "High", `invalid field kind "radio"`},
			{"hidden field", nil, FieldSpec{Name: "conf", Type: FieldString, Kind: FieldKindSelect, Hidden: true}, "High", "a hidden field cannot require a field kind"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				jc, fake := newFieldFake(t)
				if tc.setup != nil {
					tc.setup(fake)
				}
				_, err := setIssueField(ctx, jc, "PROJ", 5, tc.spec, tc.value, nil)
				require.Error(t, err)
				assert.True(t, IsFieldInvalid(err))
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Zero(t, fake.FieldState.FieldWrites)
				assert.Zero(t, fake.FieldState.PropertyWrites)
			})
		}
	})

	t.Run("get-fields checks the kind too", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		textConfidence(fake)
		_, err := getIssueField(ctx, jc, "PROJ", 5, selectSpec)
		require.Error(t, err)
		assert.True(t, IsFieldInvalid(err))
		assert.Contains(t, err.Error(), "is not a single select")
	})

	t.Run("unconstrained string still writes a text field", func(t *testing.T) {
		jc, fake := newFieldFake(t)
		textConfidence(fake)
		fv, err := setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString}, "High", nil)
		require.NoError(t, err)
		assert.True(t, fv.Changed)
		assert.JSONEq(t, `"High"`, string(fake.FieldState.Values["PROJ-5"]["customfield_3"]))
	})

	t.Run("a bad Confidence blocks a five-field RICE update", func(t *testing.T) {
		rice := func(confidence FieldSpec) []FieldAssignment {
			return []FieldAssignment{
				{Spec: FieldSpec{Name: "Reach", Type: FieldNumber}, Value: "100"},
				{Spec: FieldSpec{Name: "Impact", Type: FieldNumber}, Value: "2"},
				{Spec: confidence, Value: "High"},
				{Spec: FieldSpec{Name: "Effort", Type: FieldNumber}, Value: "3"},
				{Spec: FieldSpec{Name: "RICE Score", Type: FieldNumber}, Value: "66.7"},
			}
		}
		newRiceFake := func(t *testing.T) (*JiraClient, *FakeJiraClient) {
			jc, fake := newImpactFake(t)
			addJiraFieldOnScreen(fake, jira.Field{ID: "customfield_42", Name: "Effort", Custom: true, Schema: jira.FieldSchema{Type: "number"}})
			return jc, fake
		}

		jc, fake := newRiceFake(t)
		textConfidence(fake)
		_, err := jc.SetIssueFields(ctx, "PROJ", 5, rice(selectSpec), nil)
		require.Error(t, err)
		assert.True(t, IsFieldInvalid(err))
		assert.Contains(t, err.Error(), "is not a single select")
		assert.Zero(t, fake.FieldState.FieldWrites)
		assert.Empty(t, fake.FieldState.Values["PROJ-5"]["customfield_1"])

		jc, fake = newRiceFake(t)
		got, err := jc.SetIssueFields(ctx, "PROJ", 5, rice(selectSpec), nil)
		require.NoError(t, err)
		require.Len(t, got, 5)
		assert.Equal(t, "customfield_30", got[1].FieldID, "Impact:number still picks the numeric Impact")
		assert.Equal(t, "customfield_3", got[2].FieldID)
		assert.Equal(t, 1, fake.FieldState.FieldWrites, "all five fields in one update")
	})
}

func TestJiraSetIssueField_AuthorizeBeforeWrite(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		jc, fake := newFieldFake(t)
		var seen string
		denied := errors.New("denied")
		_, err := setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Reach", Type: FieldNumber, Hidden: hidden}, "1",
			func(project string) error { seen = project; return denied })
		require.ErrorIs(t, err, denied)
		assert.Equal(t, "PROJ", seen)
		assert.Zero(t, fake.FieldState.FieldWrites+fake.FieldState.PropertyWrites)
		assert.NotContains(t, fake.FieldState.Requests, "UpdateIssueFields")
		assert.NotContains(t, fake.FieldState.Requests, "SetEntityProperty")
	}
}

func TestJiraSetIssueField_ProviderRejection(t *testing.T) {
	jc, fake := newFieldFake(t)
	fake.FieldState.UpdateError = fmt.Errorf("update: %w", &jira.APIError{StatusCode: http.StatusBadRequest, Message: "bad value"})
	_, err := setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Reach", Type: FieldNumber}, "1", nil)
	assert.True(t, IsFieldInvalid(err))
	assert.Contains(t, err.Error(), "Jira rejected the value")

	fake.FieldState.UpdateError = fmt.Errorf("update: %w", &jira.APIError{StatusCode: http.StatusForbidden})
	_, err = setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Reach", Type: FieldNumber}, "1", nil)
	assert.True(t, forge.IsForbidden(err))
	assert.False(t, IsFieldInvalid(err))
}

func TestJiraSetIssueField_HiddenProviderRejection(t *testing.T) {
	jc, fake := newFieldFake(t)
	spec := FieldSpec{Name: "note", Type: FieldString, Hidden: true}
	fake.FieldState.PropertyError = fmt.Errorf("set property: %w", &jira.APIError{StatusCode: http.StatusBadRequest, Message: "value too large"})
	_, err := setIssueField(context.Background(), jc, "PROJ", 5, spec, "x", nil)
	assert.True(t, IsFieldInvalid(err))
	assert.Contains(t, err.Error(), "Jira rejected the value")
	var apiErr *jira.APIError
	assert.True(t, errors.As(err, &apiErr), "the underlying API error is preserved")

	fake.FieldState.PropertyError = fmt.Errorf("set property: %w", &jira.APIError{StatusCode: http.StatusForbidden})
	_, err = setIssueField(context.Background(), jc, "PROJ", 5, spec, "x", nil)
	assert.True(t, forge.IsForbidden(err))
	assert.False(t, IsFieldInvalid(err))
}

func TestJiraSelectRequiresUniqueEnabledExactOption(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []jira.FieldOption
		allowed string
		valid   bool
	}{
		{name: "disabled", options: []jira.FieldOption{{ID: "10", Value: "High", Disabled: true}}},
		{name: "duplicate enabled", options: []jira.FieldOption{{ID: "10", Value: "High"}, {ID: "11", Value: "High"}}},
		{name: "exact case", options: []jira.FieldOption{{ID: "10", Value: "high"}}, allowed: `"high"`},
		{name: "missing ID", options: []jira.FieldOption{{Value: "High"}}},
		{name: "padded ID", options: []jira.FieldOption{{ID: " 10", Value: "High"}}},
		{name: "one enabled match", options: []jira.FieldOption{{ID: "10", Value: "High", Disabled: true}, {ID: "11", Value: "High"}}, valid: true},
		{
			name: "list only usable labels",
			options: []jira.FieldOption{
				{ID: "1", Value: "High", Disabled: true}, {ID: "2", Value: "Medium"},
				{ID: "3", Value: "Medium", Disabled: true}, {ID: "4", Value: "Duplicate"},
				{ID: "5", Value: "Duplicate"}, {Value: "Missing ID"}, {ID: "6", Value: "Low"},
			},
			allowed: `"Medium", "Low"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jc, fake := newFieldFake(t)
			meta := fake.FieldState.EditMeta["customfield_3"]
			meta.AllowedValues = tc.options
			fake.FieldState.EditMeta["customfield_3"] = meta
			spec := FieldSpec{Name: "Confidence", Type: FieldString, Kind: FieldKindSelect}
			if tc.valid {
				fake.FieldState.Values["PROJ-5"]["customfield_3"] = json.RawMessage(`{"id":"10","value":"High"}`)
				got, err := getIssueField(t.Context(), jc, "PROJ", 5, spec)
				require.NoError(t, err)
				assert.False(t, got.Valid, "the stored ID is disabled despite an enabled option with the same label")
				_, err = setIssueField(t.Context(), jc, "PROJ", 5, spec, "High", nil)
				require.NoError(t, err)
				assert.Equal(t, 1, fake.FieldState.FieldWrites)
				assert.Equal(t, "11", storedJiraOptionID(fake.FieldState.Values["PROJ-5"]["customfield_3"]))
				return
			}
			_, err := setIssueField(t.Context(), jc, "PROJ", 5, spec, "High", nil)
			require.ErrorIs(t, err, ErrFieldInvalid)
			assert.ErrorContains(t, err, `(allowed: `+tc.allowed+`)`)
			assert.NotContains(t, fake.FieldState.Requests, "UpdateIssueFields")
		})
	}
}

func TestJiraGetIssueField_Values(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()
	got, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Reach"})
	require.NoError(t, err)
	assert.Nil(t, got.Value, "an unset field reads as null")
	assert.True(t, got.Valid)
	assert.Equal(t, FieldNumber, got.Type, "the field's own type is used")

	// An option that is no longer allowed is reported as invalid.
	fake.FieldState.Values["PROJ-5"]["customfield_3"] = json.RawMessage(`{"id":"99","value":"Retired"}`)
	got, err = getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString})
	require.NoError(t, err)
	assert.False(t, got.Valid)
	assert.Nil(t, got.Value)
	assert.Contains(t, got.Reason, `option "Retired" is not an allowed value`)

	// An empty allowed-values list does not make every option allowed.
	confidence := fake.FieldState.EditMeta["customfield_3"]
	confidence.AllowedValues = nil
	fake.FieldState.EditMeta["customfield_3"] = confidence
	got, err = getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString})
	require.NoError(t, err)
	assert.False(t, got.Valid)
	assert.Nil(t, got.Value)
	assert.Contains(t, got.Reason, `option "Retired" is not an allowed value`)

	// A select field absent from the edit metadata cannot be validated, so
	// it is not reported as valid.
	delete(fake.FieldState.EditMeta, "customfield_3")
	got, err = getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString})
	require.NoError(t, err)
	assert.False(t, got.Valid)
	assert.Nil(t, got.Value)
	assert.Contains(t, got.Reason, "cannot be validated")

	// A stored value of the wrong shape is reported as invalid.
	fake.FieldState.Values["PROJ-5"]["customfield_1"] = json.RawMessage(`"eight"`)
	got, err = getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "Reach"})
	require.NoError(t, err)
	assert.False(t, got.Valid)
	assert.Contains(t, got.Reason, "is not a number")
}

func TestJiraHiddenField_RoundTrip(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()

	got, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "last-run", Hidden: true})
	require.NoError(t, err)
	assert.Equal(t, &FieldValue{Name: "last-run", Hidden: true, Storage: StorageJiraEntityProperty, FieldID: "fullsend.field.last-run", Valid: true}, got)

	for _, tc := range []struct {
		spec  FieldSpec
		value string
		want  any
	}{
		{FieldSpec{Name: "last-run", Type: FieldDate, Hidden: true}, "2026-12-09", "2026-12-09"},
		{FieldSpec{Name: "score", Type: FieldNumber, Hidden: true}, "7.5", 7.5},
		{FieldSpec{Name: "note", Type: FieldString, Hidden: true}, "x y", "x y"},
	} {
		fv, err := setIssueField(ctx, jc, "PROJ", 5, tc.spec, tc.value, nil)
		require.NoError(t, err)
		assert.True(t, fv.Changed)
		got, err := getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: tc.spec.Name, Hidden: true})
		require.NoError(t, err)
		assert.Equal(t, tc.want, got.Value)
		assert.Equal(t, tc.spec.Type, got.Type)
		assert.True(t, got.Valid)
	}
	assert.JSONEq(t, `{"type":"number","value":7.5}`, string(fake.FieldState.Properties["PROJ-5"]["fullsend.field.score"]))
	assert.Len(t, fake.FieldState.Properties["PROJ-5"], 3, "each hidden field is its own property")
	assert.Zero(t, fake.FieldState.FieldWrites, "hidden fields do not touch visible fields")

	// Changing the type rewrites the value.
	fv, err := setIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "score", Type: FieldString, Hidden: true}, "7.5", nil)
	require.NoError(t, err)
	assert.True(t, fv.Changed)

	// Reading with another type reports the value as invalid.
	got, err = getIssueField(ctx, jc, "PROJ", 5, FieldSpec{Name: "score", Type: FieldNumber, Hidden: true})
	require.NoError(t, err)
	assert.False(t, got.Valid)
	assert.Nil(t, got.Value)
	assert.Contains(t, got.Reason, "stored as a string, not a number")
}

func TestJiraFieldType(t *testing.T) {
	for _, tc := range []struct {
		schema jira.FieldSchema
		want   FieldType
		ok     bool
	}{
		{jira.FieldSchema{Type: "number"}, FieldNumber, true},
		{jira.FieldSchema{Type: "date"}, FieldDate, true},
		{jira.FieldSchema{Type: "option"}, FieldString, true},
		{jira.FieldSchema{Type: "string", System: "summary"}, FieldString, true},
		{jira.FieldSchema{Type: "string", System: "description"}, "", false},
		{jira.FieldSchema{Type: "string", Custom: "com.atlassian.jira.plugin.system.customfieldtypes:textarea"}, "", false},
		{jira.FieldSchema{Type: "datetime"}, "", false},
		{jira.FieldSchema{}, "", false},
	} {
		got, ok := jiraFieldType(tc.schema)
		assert.Equal(t, tc.want, got, "%+v", tc.schema)
		assert.Equal(t, tc.ok, ok, "%+v", tc.schema)
	}
	assert.Equal(t, "unknown", jiraSchemaLabel(jira.FieldSchema{}))
}

func TestParseFieldTypeAndValue(t *testing.T) {
	typ, err := ParseFieldType("")
	require.NoError(t, err)
	assert.Empty(t, typ)
	typ, err = ParseFieldType("date")
	require.NoError(t, err)
	assert.Equal(t, FieldDate, typ)
	_, err = ParseFieldType("select")
	assert.True(t, IsFieldInvalid(err))

	for _, tc := range []struct {
		in   string
		typ  FieldType
		kind FieldKind
	}{
		{"", "", ""},
		{"number", FieldNumber, ""},
		{"string/select", FieldString, FieldKindSelect},
	} {
		typ, kind, err := ParseFieldTypeKind(tc.in)
		require.NoError(t, err, tc.in)
		assert.Equal(t, tc.typ, typ, tc.in)
		assert.Equal(t, tc.kind, kind, tc.in)
	}
	for in, want := range map[string]string{
		"string/":       `invalid field kind ""`,
		"string/radio":  `invalid field kind "radio"`,
		"number/select": `requires type string, not "number"`,
		"/select":       `requires type string, not ""`,
		"bool/select":   `invalid field type "bool"`,
	} {
		_, _, err := ParseFieldTypeKind(in)
		require.Error(t, err, in)
		assert.True(t, IsFieldInvalid(err), in)
		assert.Contains(t, err.Error(), want, in)
	}
	assert.Equal(t, "holds a date", fieldConstraintLabel(FieldDate, ""))
	assert.Equal(t, "is a single select", fieldConstraintLabel(FieldString, FieldKindSelect))
	assert.Equal(t, "is a radio", fieldConstraintLabel(FieldString, "radio"))
	assert.False(t, jiraFieldIsKind(jira.FieldSchema{Type: "option"}, "radio"))

	for _, bad := range []string{"NaN", "Inf", "1e999", ""} {
		_, err := ParseFieldValue(FieldNumber, bad)
		assert.True(t, IsFieldInvalid(err), bad)
	}
	v, err := ParseFieldValue(FieldNumber, " 3 ")
	require.NoError(t, err)
	assert.Equal(t, 3.0, v)
	_, err = ParseFieldValue("bool", "true")
	assert.True(t, IsFieldInvalid(err))

	assert.Error(t, ValidateFieldName("a\nb"))
	assert.Error(t, ValidateFieldName(string(make([]byte, 201))))
	assert.NoError(t, ValidateFieldName("RICE Score"))
}

// noFieldsJira is a jiraClient without the field API.
type noFieldsJira struct{ jiraClient }

func TestJiraIssueField_NotSupportedWithoutFieldAPI(t *testing.T) {
	jc, err := NewJiraClient(noFieldsJira{}, "https://acme.atlassian.net")
	require.NoError(t, err)
	_, err = getIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Reach"})
	assert.True(t, IsNotSupported(err))
	_, err = setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Reach", Type: FieldNumber}, "1", nil)
	assert.True(t, IsNotSupported(err))
}

func TestJiraGetIssueField_EditMetaForbiddenKeepsOtherFields(t *testing.T) {
	jc, fake := newFieldFake(t)
	ctx := context.Background()
	fake.FieldState.Values["PROJ-5"]["customfield_3"] = json.RawMessage(`{"id":"10","value":"High"}`)
	fake.FieldState.Values["PROJ-5"]["customfield_1"] = json.RawMessage(`8`)
	fake.FieldState.EditMetaError = fmt.Errorf("editmeta: %w", &jira.APIError{StatusCode: http.StatusForbidden})
	specs := []FieldSpec{{Name: "Reach", Type: FieldNumber}, {Name: "Confidence", Type: FieldString}}

	got, err := jc.GetIssueFields(ctx, "PROJ", 5, specs)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.True(t, got[0].Valid)
	assert.Equal(t, float64(8), got[0].Value)
	assert.False(t, got[1].Valid)
	assert.Nil(t, got[1].Value)
	assert.Contains(t, got[1].Reason, "edit metadata")

	// Other errors are still propagated.
	fake.FieldState.EditMetaError = fmt.Errorf("editmeta: %w", &jira.APIError{StatusCode: http.StatusInternalServerError})
	_, err = jc.GetIssueFields(ctx, "PROJ", 5, specs)
	require.Error(t, err)
}
