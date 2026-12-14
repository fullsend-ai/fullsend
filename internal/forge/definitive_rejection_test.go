package forge

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
)

type fakeRejectionErr struct {
	rejected bool
}

func (e *fakeRejectionErr) Error() string               { return "fake rejection" }
func (e *fakeRejectionErr) IsDefinitiveRejection() bool { return e.rejected }

func TestIsDefinitiveRejection(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "plain error", err: errors.New("boom"), want: false},
		{name: "connection closed", err: io.ErrUnexpectedEOF, want: false},
		{name: "rejection", err: &fakeRejectionErr{rejected: true}, want: true},
		{name: "wrapped rejection", err: fmt.Errorf("create: %w", &fakeRejectionErr{rejected: true}), want: true},
		{name: "ambiguous reporter", err: &fakeRejectionErr{rejected: false}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsDefinitiveRejection(tt.err))
		})
	}
}
