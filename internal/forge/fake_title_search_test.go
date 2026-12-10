package forge

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFakeClient_SearchIssuesByTitle(t *testing.T) {
	fc := NewFakeClient()
	fc.OpenIssues = map[string][]Issue{"o/r": {
		{Number: 1, Title: "Flaky checkout timeout", Labels: []string{"bug"}},
		{Number: 2, Title: "flaky CHECKOUT", State: IssueStateClosed},
		{Number: 3, Title: "Checkout-flaky", State: IssueStateOpen},
		{Number: 4, Title: "Unrelated"},
	}}
	ctx := context.Background()

	res, err := fc.SearchIssuesByTitle(ctx, "o", "r", IssueTitleQuery{Terms: []string{"flaky", "checkout"}, State: IssueStateAll, MaxResults: 10})
	require.NoError(t, err)
	assert.True(t, res.Complete)
	require.Len(t, res.Issues, 2, "whole words only, without regard to case")
	assert.Equal(t, 1, res.Issues[0].Number)
	assert.Equal(t, IssueStateOpen, res.Issues[0].State, "an empty state counts as open")
	assert.Equal(t, 2, res.Issues[1].Number)

	res, err = fc.SearchIssuesByTitle(ctx, "o", "r", IssueTitleQuery{Terms: []string{"flaky"}, State: IssueStateClosed, MaxResults: 10})
	require.NoError(t, err)
	require.Len(t, res.Issues, 1)
	assert.Equal(t, 2, res.Issues[0].Number)

	res, err = fc.SearchIssuesByTitle(ctx, "o", "r", IssueTitleQuery{State: IssueStateAll, MaxResults: 3})
	require.NoError(t, err)
	assert.False(t, res.Complete, "the bound cut the listing short")
	assert.Len(t, res.Issues, 3)

	res.Issues[0].Labels[0] = "mutated"
	assert.Equal(t, "bug", fc.OpenIssues["o/r"][0].Labels[0], "results are copies")
	require.Len(t, fc.TitleSearches, 3)
	assert.Equal(t, IssueTitleQuery{Terms: []string{"flaky"}, State: IssueStateClosed, MaxResults: 10}, fc.TitleSearches[1])
}
