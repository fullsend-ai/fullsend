package tracker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

func TestSetJiraSelectRequiresUniqueEnabledExactOption(t *testing.T) {
	for _, options := range [][]jira.FieldOption{
		{{ID: "10", Value: "High", Disabled: true}},
		{{ID: "10", Value: "High"}, {ID: "11", Value: "High"}},
		{{ID: "10", Value: "high"}},
		{{Value: "High"}},
	} {
		jc, fake := newFieldFake(t)
		meta := fake.FieldState.EditMeta["customfield_3"]
		meta.AllowedValues = options
		fake.FieldState.EditMeta["customfield_3"] = meta
		_, err := setIssueField(context.Background(), jc, "PROJ", 5, FieldSpec{Name: "Confidence", Type: FieldString, Kind: FieldKindSelect}, "High", nil)
		require.ErrorIs(t, err, ErrFieldInvalid)
		assert.Zero(t, fake.FieldState.FieldWrites)
	}
}
