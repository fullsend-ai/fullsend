package tracker

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
