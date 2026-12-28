package forge

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGitLabMutationError(t *testing.T) {
	assert.Equal(t, "gitlab graphql: workItemUpdate failed",
		(&GitLabMutationError{Mutation: "workItemUpdate"}).Error())
	assert.Equal(t, "gitlab graphql: workItemUpdate failed: a; b",
		(&GitLabMutationError{Mutation: "workItemUpdate", Messages: []string{"a", "b"}}).Error())
}
