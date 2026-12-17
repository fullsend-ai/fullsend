package repos

import (
	"fmt"
	"hash/fnv"
	"strings"
)

// ScheduleSpec defines a fullsend pipeline schedule for GitLab repos.
// All sites that create, detect, or match pipeline schedules must use
// PipelineScheduleSpecs() to stay in sync, and every site that creates or
// compares a schedule's cron must use ForRepo (or PipelineScheduleSpecsFor)
// so that the per-project minute offset is applied consistently.
type ScheduleSpec struct {
	// ComponentName is the probe component name (e.g., "schedule:slash-poll").
	ComponentName string
	// Description is the human-readable schedule description stored in GitLab.
	Description string
	// Cron is the cron expression for the schedule. It is empty on the
	// canonical specs returned by PipelineScheduleSpecs: the cron depends on
	// the project (see ForRepo).
	Cron string
	// Variables are the CI/CD variables set on the schedule trigger.
	Variables map[string]string

	// period is the schedule's interval in minutes; it divides 60.
	period int
	// phase is the schedule's first minute before the per-project offset.
	// Distinct phases keep a project's own polls off the same minute.
	phase int
}

// scheduleStaggerSlots is the number of distinct per-project minute offsets.
// It is a multiple of every schedule period, so each schedule keeps its
// phase relative to the others (slash, then Jira one minute later, then the
// event poll) whatever the offset.
const scheduleStaggerSlots = 15

// scheduleStaggerOffset returns the deterministic per-project minute offset,
// in [0, scheduleStaggerSlots), for owner/repo. Without it every installed
// project's polls fire on the same minute and queue behind each other on a
// shared runner pool (#10212). The offset is derived from the project path
// (case-insensitively, as GitLab resolves paths), which every schedule site
// has at hand; renaming or transferring a project moves its offset, and the
// schedule reconcilers treat the old cron like any other cron drift.
func scheduleStaggerOffset(owner, repo string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(owner + "/" + repo)))
	return int(h.Sum32() % scheduleStaggerSlots)
}

// ForRepo returns a copy of the spec whose Cron fires every period minutes,
// starting at the spec's phase shifted by owner/repo's stagger offset. The
// result is deterministic, so converging an already staggered schedule
// again reports no drift.
func (s ScheduleSpec) ForRepo(owner, repo string) ScheduleSpec {
	if s.period <= 0 {
		return s
	}
	first := (s.phase + scheduleStaggerOffset(owner, repo)) % s.period
	s.Cron = fmt.Sprintf("%d-59/%d * * * *", first, s.period)
	return s
}

// pipelineScheduleSpecs is the canonical list of fullsend pipeline
// schedules for GitLab repos. convergeSchedules, ProbeComponents, and
// setupGitLabPipelineSchedules all reference this slice (via
// PipelineScheduleSpecs()) so that schedule definitions stay in one
// place. Unexported to prevent external mutation; mirrors the pattern
// used by requiredSecrets/requiredVariables in install.go.
//
// Before the per-project offset the slash poll fires every 5 minutes from
// minute 0 and the event poll every 15 minutes from minute 2.
var pipelineScheduleSpecs = []ScheduleSpec{
	{
		ComponentName: "schedule:slash-poll",
		Description:   "fullsend slash poll",
		period:        5,
		phase:         0,
	},
	{
		ComponentName: "schedule:event-poll",
		Description:   "fullsend event poll",
		period:        15,
		phase:         2,
	},
}

// jiraPollScheduleSpec is the Fullsend-owned GitLab Jira poll schedule
// (#9108). It is deliberately not in pipelineScheduleSpecs: it exists only
// while the repository's effective Jira discovery is enabled (a Jira entity
// source with discovery enabled, including tracker.jira.poll.enabled: true
// normalized in memory), and it
// is converged by gitlabJiraPollReconciler alone. The poll template selects
// the Jira poll mode from this description, and the schedule carries no
// pipeline variables: every Jira setting comes from .fullsend/config.yaml.
// It fires every 5 minutes, one minute after the slash poll.
var jiraPollScheduleSpec = ScheduleSpec{
	ComponentName: "schedule:jira-poll",
	Description:   "fullsend jira poll",
	period:        5,
	phase:         1,
}

// JiraPollScheduleDescription returns the description of the Fullsend-owned
// GitLab Jira poll schedule. Callers that recreate the managed polling
// schedules (PipelineScheduleSpecs) must leave it alone: repos install
// converges it from the effective Jira discovery setting.
func JiraPollScheduleDescription() string {
	return jiraPollScheduleSpec.Description
}

// PipelineScheduleSpecs returns the canonical list of fullsend pipeline
// schedules for GitLab repos. Their Cron is empty; use
// PipelineScheduleSpecsFor when the cron is needed.
func PipelineScheduleSpecs() []ScheduleSpec {
	return pipelineScheduleSpecs
}

// PipelineScheduleSpecsFor returns the canonical pipeline schedules with
// each Cron staggered for owner/repo (see ScheduleSpec.ForRepo).
func PipelineScheduleSpecsFor(owner, repo string) []ScheduleSpec {
	specs := make([]ScheduleSpec, len(pipelineScheduleSpecs))
	for i, s := range pipelineScheduleSpecs {
		specs[i] = s.ForRepo(owner, repo)
	}
	return specs
}

// scheduleSpecByComponent returns the ScheduleSpec for the given
// component name, or nil if not found.
func scheduleSpecByComponent(name string) *ScheduleSpec {
	for i := range pipelineScheduleSpecs {
		if pipelineScheduleSpecs[i].ComponentName == name {
			return &pipelineScheduleSpecs[i]
		}
	}
	return nil
}
