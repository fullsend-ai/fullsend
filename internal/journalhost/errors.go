package journalhost

import "errors"

var (
	errProfileRequired      = errors.New("protected journal profile required")
	errInvalidProfile       = errors.New("invalid protected journal profile")
	errInvalidScope         = errors.New("invalid protected journal scope")
	errWriterRole           = errors.New("registered journal writer role required")
	errWriterCredential     = errors.New("journal writer credential unavailable")
	errProfileChanged       = errors.New("journal host profile changed")
	errVisibilityUnverified = errors.New("journal repository visibility could not be verified")
	errPrivateRepository    = errors.New("journal requires private control repository")
	errProtectionUnverified = errors.New("journal branch protection could not be verified")
	errProtectedBranch      = errors.New("journal requires protected control branch")
	errExperimentalOptIn    = errors.New("journal requires experimental_gitlab opt-in")
	errWriterIdentity       = errors.New("journal writer must use an independent credential and GitLab user; verify other available role credentials")
	errWriterGrants         = errors.New("journal requires writer-only branch push, merge and unprotect grants")
)

// OperatorError returns fixed, non-sensitive guidance for recognized host errors.
func OperatorError(err error) error {
	for _, known := range []error{
		errProfileRequired, errInvalidProfile, errInvalidScope, errWriterRole,
		errWriterCredential, errProfileChanged, errVisibilityUnverified,
		errPrivateRepository, errProtectionUnverified, errProtectedBranch,
		errExperimentalOptIn, errWriterGrants, errWriterIdentity,
	} {
		if errors.Is(err, known) {
			return known
		}
	}
	return nil
}
