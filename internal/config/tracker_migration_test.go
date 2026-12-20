package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrackerLayerReplacementFor_GitHubKeepsExactGrants(t *testing.T) {
	rep, err := TrackerLayerReplacementFor(&TrackingConfig{GitHub: &GitHubTrackingConfig{AllowedTargets: GitHubAllowedTargets{
		Orgs:  []string{"acme"},
		Repos: []string{"other/repo", "acme/tools"},
	}}})
	require.NoError(t, err)
	assert.Equal(t, "github", rep.Provider)
	assert.Empty(t, rep.Connection.Kind, "the reserved github name implies its kind")
	require.NotNil(t, rep.Connection.AllowedTargets)
	assert.Equal(t, ConnectionAllowedTargets{Orgs: []string{"acme"}, Repos: []string{"other/repo", "acme/tools"}}, *rep.Connection.AllowedTargets)
	assert.Nil(t, rep.Source, "a GitHub block creates no entity source")
}

func TestTrackerLayerReplacementFor_PolicyOnlyBlocks(t *testing.T) {
	gh, err := TrackerLayerReplacementFor(&TrackingConfig{GitHub: &GitHubTrackingConfig{}})
	require.NoError(t, err)
	assert.Equal(t, SecretConnection{}, gh.Connection)
	assert.Nil(t, gh.Source)

	gl, err := TrackerLayerReplacementFor(&TrackingConfig{GitLab: &GitLabTrackingConfig{AllowedTargets: GitLabAllowedTargets{
		Groups: []string{"grp/sub"},
		Repos:  []string{"grp/proj"},
	}}})
	require.NoError(t, err)
	assert.Equal(t, "gitlab", gl.Provider)
	assert.Equal(t, &ConnectionAllowedTargets{Groups: []string{"grp/sub"}, Repos: []string{"grp/proj"}}, gl.Connection.AllowedTargets)
	assert.Nil(t, gl.Source)
}

func TestTrackerLayerReplacementFor_CompleteJira(t *testing.T) {
	enabled := false
	rep, err := TrackerLayerReplacementFor(&TrackingConfig{Jira: &JiraTrackingConfig{
		BaseURL:        "https://acme.atlassian.net",
		APIURL:         "https://api.example.com",
		RunLabel:       "fullsend",
		Project:        "PROJ",
		AllowedTargets: JiraAllowedTargets{Projects: []string{"OTHER"}},
		Poll:           &JiraPollConfig{Enabled: &enabled},
	}})
	require.NoError(t, err)
	assert.Equal(t, SecretConnection{
		Kind:                "jira",
		BaseURL:             "https://acme.atlassian.net",
		APIURL:              "https://api.example.com",
		JiraAgentStartLabel: "fullsend",
		AllowedTargets:      &ConnectionAllowedTargets{Projects: []string{"OTHER", "PROJ"}},
	}, rep.Connection)
	require.NotNil(t, rep.Source)
	assert.Equal(t, []string{"PROJ"}, rep.Source.Projects)
	require.NotNil(t, rep.Source.Query)
	assert.Equal(t, DefaultJiraPollQuery, *rep.Source.Query, "the legacy default query is kept explicitly")
	assert.False(t, rep.Source.DiscoveryEnabled())
	assert.Empty(t, rep.Source.Connection, "the source uses its same-named connection")
}

func TestTrackerLayerReplacementFor_KeepsJiraPollLimits(t *testing.T) {
	limit, hours := 25, 48
	rep, err := TrackerLayerReplacementFor(&TrackingConfig{Jira: &JiraTrackingConfig{
		BaseURL: "https://acme.atlassian.net",
		Project: "PROJ",
		Poll:    &JiraPollConfig{MaxDispatchesPerCycle: &limit, BackfillWindowHours: &hours},
	}})
	require.NoError(t, err)
	require.NotNil(t, rep.Connection.Poll)
	require.NotNil(t, rep.Connection.Poll.MaxDispatchesPerCycle)
	require.NotNil(t, rep.Connection.Poll.BackfillWindowHours)
	assert.Equal(t, 25, *rep.Connection.Poll.MaxDispatchesPerCycle)
	assert.Equal(t, 48, *rep.Connection.Poll.BackfillWindowHours)

	// Only one limit set: the other stays unset so its default still applies.
	rep, err = TrackerLayerReplacementFor(&TrackingConfig{Jira: &JiraTrackingConfig{
		BaseURL: "https://acme.atlassian.net",
		Project: "PROJ",
		Poll:    &JiraPollConfig{BackfillWindowHours: &hours},
	}})
	require.NoError(t, err)
	require.NotNil(t, rep.Connection.Poll)
	assert.Nil(t, rep.Connection.Poll.MaxDispatchesPerCycle)
	require.NotNil(t, rep.Connection.Poll.BackfillWindowHours)
	assert.Equal(t, 48, *rep.Connection.Poll.BackfillWindowHours)

	// No limits: no poll block is written.
	rep, err = TrackerLayerReplacementFor(&TrackingConfig{Jira: &JiraTrackingConfig{
		BaseURL: "https://acme.atlassian.net",
		Project: "PROJ",
	}})
	require.NoError(t, err)
	assert.Nil(t, rep.Connection.Poll)
}

func TestTrackerLayerReplacementFor_Errors(t *testing.T) {
	_, err := TrackerLayerReplacementFor(&TrackingConfig{})
	assert.ErrorContains(t, err, "selects no provider")

	_, err = TrackerLayerReplacementFor(&TrackingConfig{Jira: &JiraTrackingConfig{AllowedTargets: JiraAllowedTargets{Projects: []string{"PROJ"}}}})
	assert.ErrorContains(t, err, "no connections.jira equivalent")

	_, err = TrackerLayerReplacementFor(&TrackingConfig{Jira: &JiraTrackingConfig{BaseURL: "https://acme.atlassian.net"}})
	assert.ErrorContains(t, err, "tracker.jira is incomplete")

	_, err = TrackerLayerReplacementFor(&TrackingConfig{Jira: &JiraTrackingConfig{BaseURL: "http://user:pw@acme.atlassian.net", Project: "PROJ"}})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "pw", "the endpoint is not echoed")
}
