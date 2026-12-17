package repos

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduleStaggerOffset_DeterministicAndBounded(t *testing.T) {
	seen := map[int]bool{}
	for i := range 200 {
		owner, repo := "group", fmt.Sprintf("project-%d", i)
		off := scheduleStaggerOffset(owner, repo)
		require.GreaterOrEqual(t, off, 0)
		require.Less(t, off, scheduleStaggerSlots)
		assert.Equal(t, off, scheduleStaggerOffset(owner, repo), "offset is stable across calls")
		seen[off] = true
	}
	assert.Len(t, seen, scheduleStaggerSlots, "distinct projects spread over every offset slot")

	// Pinned values: changing the derivation moves every installed
	// project's schedules, so it must be a deliberate change.
	assert.Equal(t, 11, scheduleStaggerOffset("group", "project"))
	assert.Equal(t, 0, scheduleStaggerOffset("a", "b"))
	assert.Equal(t, 1, scheduleStaggerOffset("a", "c"))
	// GitLab resolves project paths case-insensitively.
	assert.Equal(t, scheduleStaggerOffset("group", "project"), scheduleStaggerOffset("GROUP", "Project"))
}

func TestPipelineScheduleSpecsFor_StaggeredCrons(t *testing.T) {
	cases := []struct {
		owner, repo        string
		slash, event, jira string
	}{
		// Offset 0 keeps the historical minutes: slash every 5 minutes
		// from :00, event at :02,:17,:32,:47 and Jira one minute after
		// the slash poll.
		{"a", "b", "0-59/5 * * * *", "2-59/15 * * * *", "1-59/5 * * * *"},
		{"a", "c", "1-59/5 * * * *", "3-59/15 * * * *", "2-59/5 * * * *"},
		{"group", "project", "1-59/5 * * * *", "13-59/15 * * * *", "2-59/5 * * * *"},
	}
	for _, tc := range cases {
		t.Run(tc.owner+"/"+tc.repo, func(t *testing.T) {
			specs := PipelineScheduleSpecsFor(tc.owner, tc.repo)
			require.Len(t, specs, len(PipelineScheduleSpecs()))
			byDesc := map[string]ScheduleSpec{}
			for _, s := range specs {
				byDesc[s.Description] = s
			}
			assert.Equal(t, tc.slash, byDesc["fullsend slash poll"].Cron)
			assert.Equal(t, tc.event, byDesc["fullsend event poll"].Cron)
			assert.Equal(t, tc.jira, jiraPollScheduleSpec.ForRepo(tc.owner, tc.repo).Cron)
		})
	}
}

func TestPipelineScheduleSpecsFor_PollsNeverShareAMinute(t *testing.T) {
	for i := range 50 {
		owner, repo := "org", fmt.Sprintf("repo-%d", i)
		minutes := map[int]string{}
		specs := append(PipelineScheduleSpecsFor(owner, repo), jiraPollScheduleSpec.ForRepo(owner, repo))
		for _, s := range specs {
			var first, period int
			_, err := fmt.Sscanf(s.Cron, "%d-59/%d * * * *", &first, &period)
			require.NoError(t, err, s.Cron)
			for m := first; m < 60; m += period {
				prev, dup := minutes[m]
				require.False(t, dup, "%s: %q and %q both fire at minute %d", owner+"/"+repo, prev, s.Description, m)
				minutes[m] = s.Description
			}
		}
	}
}

func TestPipelineScheduleSpecs_CanonicalSpecsAreNotMutated(t *testing.T) {
	_ = PipelineScheduleSpecsFor("group", "project")
	for _, s := range PipelineScheduleSpecs() {
		assert.Empty(t, s.Cron, "canonical %q spec carries no project cron", s.Description)
	}
	assert.Empty(t, jiraPollScheduleSpec.Cron)
}

func TestScheduleSpecForRepo_WithoutPeriodLeavesCronEmpty(t *testing.T) {
	assert.Empty(t, ScheduleSpec{Description: "x"}.ForRepo("group", "project").Cron)
}
