package layers

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestCommitScaffoldFilesResult_NewPRReturnsURL(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "acme"
	printer, _ := newTestPrinter()

	res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
		"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, false, nil)
	require.NoError(t, err)

	require.Len(t, client.CreatedProposals, 1)
	assert.False(t, res.Direct)
	assert.Equal(t, client.CreatedProposals[0].URL, res.ProposalURL)
	assert.NotEmpty(t, res.ProposalURL)
}

func TestCommitScaffoldFilesResult_ExistingPRReturnsItsURL(t *testing.T) {
	for _, changed := range []bool{true, false} {
		t.Run(fmt.Sprintf("branch_updated=%v", changed), func(t *testing.T) {
			client := forge.NewFakeClient()
			client.AuthenticatedUser = "acme"
			client.CommitFilesChanged = &changed
			client.PullRequests = map[string][]forge.ChangeProposal{
				"acme/widget": {
					// A same-named branch of an unrelated fork is another PR.
					{Number: 3, URL: "https://forge.example.com/acme/widget/pull/3", Head: "fullsend/scaffold-install", HeadRepo: "someone/widget", Base: "main"},
					{Number: 7, URL: "https://forge.example.com/acme/widget/pull/7", Head: "fullsend/scaffold-install", HeadRepo: "acme/widget", Base: "main", Author: "acme"},
				},
			}
			client.Errors = map[string]error{
				"CreateChangeProposal": fmt.Errorf("pr exists: %w", forge.ErrAlreadyExists),
			}
			printer, _ := newTestPrinter()

			res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
				"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, false, nil)
			require.NoError(t, err)
			assert.Equal(t, "https://forge.example.com/acme/widget/pull/7", res.ProposalURL)
		})
	}
}

func TestCommitScaffoldFilesResult_ExistingCrossForkPR(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "contributor"
	client.ExistingForks = map[string]string{"acme/widget": "contributor"}
	client.BranchRefs["acme/widget/main"] = "upstream-sha"
	client.PullRequests = map[string][]forge.ChangeProposal{
		"acme/widget": {
			{Number: 9, URL: "https://forge.example.com/acme/widget/pull/9", Head: "fullsend/scaffold-install", HeadRepo: "contributor/widget", Base: "main"},
		},
	}
	client.Errors = map[string]error{
		"CreateCrossRepoChangeProposal": fmt.Errorf("pr exists: %w", forge.ErrAlreadyExists),
	}
	printer, _ := newTestPrinter()

	res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
		"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, false, nil)
	require.NoError(t, err)
	assert.Equal(t, "https://forge.example.com/acme/widget/pull/9", res.ProposalURL)
}

func TestCommitScaffoldFilesResult_ExistingPRNotIdentified(t *testing.T) {
	tests := []struct {
		name string
		prs  []forge.ChangeProposal
	}{
		{name: "no matching PR", prs: []forge.ChangeProposal{
			{Number: 1, URL: "https://forge.example.com/acme/widget/pull/1", Head: "other", HeadRepo: "acme/widget", Base: "main"},
		}},
		{name: "head repository unknown", prs: []forge.ChangeProposal{
			{Number: 2, URL: "https://forge.example.com/acme/widget/pull/2", Head: "fullsend/scaffold-install", Base: "main"},
		}},
		{name: "other base branch", prs: []forge.ChangeProposal{
			{Number: 3, URL: "https://forge.example.com/acme/widget/pull/3", Head: "fullsend/scaffold-install", HeadRepo: "acme/widget", Base: "release"},
		}},
		{name: "two matching PRs", prs: []forge.ChangeProposal{
			{Number: 4, URL: "https://forge.example.com/acme/widget/pull/4", Head: "fullsend/scaffold-install", HeadRepo: "acme/widget", Base: "main"},
			{Number: 5, URL: "https://forge.example.com/acme/widget/pull/5", Head: "fullsend/scaffold-install", HeadRepo: "acme/widget", Base: "main"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := forge.NewFakeClient()
			client.AuthenticatedUser = "acme"
			client.PullRequests = map[string][]forge.ChangeProposal{"acme/widget": tt.prs}
			client.Errors = map[string]error{
				"CreateChangeProposal": fmt.Errorf("pr exists: %w", forge.ErrAlreadyExists),
			}
			printer, _ := newTestPrinter()

			res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
				"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, false, nil)
			require.NoError(t, err)
			assert.Empty(t, res.ProposalURL)
		})
	}
}

func TestCommitScaffoldFilesResult_LookupFailureIsAWarning(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "contributor"
	client.ExistingForks = map[string]string{"acme/widget": "contributor"}
	client.BranchRefs["acme/widget/main"] = "upstream-sha"
	client.Errors = map[string]error{
		"CreateCrossRepoChangeProposal": fmt.Errorf("pr exists: %w", forge.ErrAlreadyExists),
		"ListRepoPullRequests":          fmt.Errorf("server error"),
	}
	printer, buf := newTestPrinter()

	res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
		"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, false, nil)
	require.NoError(t, err)
	assert.Empty(t, res.ProposalURL)
	assert.Contains(t, buf.String(), "Could not look up the existing scaffold PR")
}

func TestCommitScaffoldFiles_ExistingPRMakesNoLookup(t *testing.T) {
	// Without a requested URL, the existing PR is not looked up: the
	// cross-fork path lists no PRs, so a failing list call is never made.
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "contributor"
	client.ExistingForks = map[string]string{"acme/widget": "contributor"}
	client.BranchRefs["acme/widget/main"] = "upstream-sha"
	client.Errors = map[string]error{
		"CreateCrossRepoChangeProposal": fmt.Errorf("pr exists: %w", forge.ErrAlreadyExists),
		"ListRepoPullRequests":          fmt.Errorf("server error"),
	}
	printer, buf := newTestPrinter()

	_, err := CommitScaffoldFiles(context.Background(), client, printer,
		"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, false, nil)
	require.NoError(t, err)
	assert.NotContains(t, buf.String(), "Could not look up")
}

func TestCommitScaffoldFilesResult_NoURLWithoutProposal(t *testing.T) {
	t.Run("no changes", func(t *testing.T) {
		client := forge.NewFakeClient()
		client.AuthenticatedUser = "acme"
		client.Errors = map[string]error{
			"CreateChangeProposal": fmt.Errorf("create: %w", forge.ErrNoChanges),
		}
		printer, _ := newTestPrinter()

		res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
			"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, false, nil)
		require.NoError(t, err)
		assert.Empty(t, res.ProposalURL)
	})
	t.Run("direct commit", func(t *testing.T) {
		client := forge.NewFakeClient()
		client.AuthenticatedUser = "acme"
		printer, _ := newTestPrinter()

		res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
			"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, true, nil)
		require.NoError(t, err)
		assert.True(t, res.Direct)
		assert.Empty(t, res.ProposalURL)
		assert.Empty(t, client.CreatedProposals)
	})
	t.Run("direct falls back to a PR", func(t *testing.T) {
		client := forge.NewFakeClient()
		client.AuthenticatedUser = "acme"
		client.Errors = map[string]error{
			"CommitFiles": fmt.Errorf("push: %w", forge.ErrBranchProtected),
		}
		printer, _ := newTestPrinter()

		res, err := CommitScaffoldFilesResult(context.Background(), client, printer,
			"acme", "widget", "main", testMeta("msg", "title", "body"), testFiles, true, nil)
		require.NoError(t, err)
		require.Len(t, client.CreatedProposals, 1)
		assert.False(t, res.Direct)
		assert.Equal(t, client.CreatedProposals[0].URL, res.ProposalURL)
	})
}
