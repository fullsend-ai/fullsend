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

func TestDecodeHiddenFieldValue(t *testing.T) {
	for raw, wantErr := range map[string]string{
		`"plain"`:                         "not a fullsend field",
		`{"type":"blob","value":1}`:       "unknown type",
		`{"value":1}`:                     "unknown type",
		`{"type":"number","value":"x"}`:   "is not a number",
		`{"type":"string","value":1}`:     "is not a string",
		`{"type":"date","value":"later"}`: "is not a date",
	} {
		_, _, err := decodeHiddenFieldValue(json.RawMessage(raw))
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), wantErr, raw)
	}
	typ, v, err := decodeHiddenFieldValue(json.RawMessage(`{"type":"string","value":null}`))
	require.NoError(t, err)
	assert.Equal(t, FieldString, typ)
	assert.Nil(t, v)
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
