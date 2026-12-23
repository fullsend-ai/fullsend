package layers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestCheckScaffoldFork(t *testing.T) {
	ctx := context.Background()
	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{
		{FullName: "team/regular"},
		{FullName: "team/other", Fork: true, ParentFullName: "other/widget"},
		{FullName: "team/renamed", Fork: true, ParentFullName: "Acme/Widget"},
	}
	for _, tc := range []struct{ fork, want string }{
		{"team/..", "owner/repo"},
		{"team/missing", "checking scaffold fork"},
		{"team/regular", "must be a fork of acme/widget"},
		{"team/other", "must be a fork of acme/widget"},
	} {
		t.Run(tc.fork, func(t *testing.T) {
			_, err := CheckScaffoldFork(ctx, client, "acme", "widget", tc.fork)
			require.ErrorContains(t, err, tc.want)
		})
	}
	fork, err := CheckScaffoldFork(ctx, client, "acme", "widget", "team/renamed")
	require.NoError(t, err)
	assert.Equal(t, ScaffoldFork{owner: "team", repo: "renamed"}, fork)
	assert.Empty(t, client.CreatedForks)
	assert.Empty(t, client.CreatedBranches)
}

func TestCommitScaffoldFromFork(t *testing.T) {
	for _, tc := range []struct {
		name, existing, wantHead, fail string
		fork                           ScaffoldFork
	}{
		{name: "create first fork", wantHead: "contributor/widget"},
		{name: "reuse personal fork", existing: "contributor", wantHead: "contributor/widget"},
		{name: "use named fork", fork: ScaffoldFork{owner: "team", repo: "renamed"}, wantHead: "team/renamed", fail: "FindExistingFork"},
		{name: "discovery fails", fail: "FindExistingFork"},
		{name: "creation fails", fail: "CreateFork"},
		{name: "delivery fails", existing: "contributor", fail: "CreateCrossRepoChangeProposal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := forge.NewFakeClient()
			client.AuthenticatedUser = "contributor"
			client.BranchRefs["acme/widget/main"] = "upstream-sha"
			if tc.existing != "" {
				client.ExistingForks = map[string]string{"acme/widget": tc.existing}
			}
			if tc.fail != "" {
				client.Errors[tc.fail] = forge.ErrForbidden
			}
			printer, _ := newTestPrinter()
			url, err := CommitScaffoldFromFork(context.Background(), client, printer,
				"acme", "widget", "main", tc.fork, testMeta("msg", "upgrade", "body", "fullsend/bump-v1.0.0"), testFiles)
			assert.Empty(t, client.CommittedFiles)
			if tc.wantHead == "" {
				require.Error(t, err)
				assert.Empty(t, url)
				assert.Empty(t, client.CreatedProposals)
				return
			}
			require.NoError(t, err)
			if tc.existing == "" && tc.fork.owner == "" {
				assert.Equal(t, []string{"acme/widget"}, client.CreatedForks)
			} else {
				assert.Empty(t, client.CreatedForks)
			}
			require.Len(t, client.CommittedFilesToBranch, 1)
			commit := client.CommittedFilesToBranch[0]
			assert.Equal(t, tc.wantHead, commit.Owner+"/"+commit.Repo)
			require.Len(t, client.CreatedProposals, 1)
			assert.Equal(t, tc.wantHead, client.CreatedProposals[0].HeadRepo)
			assert.Equal(t, client.CreatedProposals[0].URL, url)
		})
	}
}

func TestCommitScaffoldFromFork_ExistingProposal(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "contributor"
	client.ExistingForks = map[string]string{"acme/widget": "contributor"}
	client.BranchRefs["acme/widget/main"] = "upstream-sha"
	const branch = "fullsend/bump-v1.0.0"
	const existing = "https://forge.example.com/acme/widget/pull/9"
	client.PullRequests = map[string][]forge.ChangeProposal{
		"acme/widget": {
			{Number: 8, URL: "https://forge.example.com/acme/widget/pull/8", Head: branch, HeadRepo: "other/widget", Base: "main"},
			{Number: 9, URL: existing, Head: branch, HeadRepo: "contributor/widget", Base: "main"},
		},
	}
	client.Errors["CreateCrossRepoChangeProposal"] = forge.ErrAlreadyExists
	printer, _ := newTestPrinter()
	url, err := CommitScaffoldFromFork(context.Background(), client, printer,
		"acme", "widget", "main", ScaffoldFork{}, testMeta("msg", "upgrade", "body", branch), testFiles)
	require.NoError(t, err)
	assert.Equal(t, existing, url)
	assert.Empty(t, client.CreatedProposals)
	assert.Empty(t, client.CreatedForks)
}
