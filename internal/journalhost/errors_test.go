package journalhost

import (
	"errors"
	"fmt"
	"testing"
)

func TestOperatorErrorReturnsOnlyFixedGuidance(t *testing.T) {
	for _, known := range []error{
		errProfileRequired, errInvalidProfile, errInvalidScope, errWriterRole,
		errWriterCredential, errProfileChanged, errVisibilityUnverified,
		errPrivateRepository, errProtectionUnverified, errProtectedBranch,
		errExperimentalOptIn, errWriterGrants, errWriterIdentity,
	} {
		t.Run(known.Error(), func(t *testing.T) {
			if got := OperatorError(fmt.Errorf("private context: %w", known)); got != known {
				t.Errorf("OperatorError = %v, want %v", got, known)
			}
		})
	}
	if got := OperatorError(errors.New(errProfileRequired.Error())); got != nil {
		t.Errorf("OperatorError recognized a coincidental message: %v", got)
	}
}
