package forgejo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestSearchIssuesByTitle_NotSupported(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	c, err := New(srv.URL, "t", srv.Client())
	require.NoError(t, err)
	res, err := c.SearchIssuesByTitle(context.Background(), "o", "r", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1})
	assert.True(t, forge.IsNotSupported(err), "%v", err)
	assert.Nil(t, res, "an unsupported search never looks like an empty result")
	assert.Zero(t, hits)
}
