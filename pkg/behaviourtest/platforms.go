package behaviourtest

import "github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/env"

// Layer names the integration layer a platform serves. A repository can
// use one platform per layer, for example a GitLab forge with Jira
// work-item tracking.
type Layer string

const (
	// LayerForge covers Git change tracking: pull and merge requests, CI
	// execution and code review.
	LayerForge Layer = "forge"
	// LayerTracker covers work-item tracking: issues, slash commands,
	// labels and status notifications.
	LayerTracker Layer = "tracker"
)

// DriverState says how far a behaviour-test driver is implemented.
type DriverState string

const (
	// DriverReal is a driver that talks to the real platform.
	DriverReal DriverState = "real"
	// DriverStub is a driver whose operations return
	// drivers.ErrNotImplemented.
	DriverStub DriverState = "stub"
	// DriverMock is a driver backed by a local mock of the platform. It
	// serves only the scenarios written for it (tagged @only:<id>).
	DriverMock DriverState = "mock"
	// DriverAbsent means no driver exists for the platform.
	DriverAbsent DriverState = "none"
	// DriverUnwired is driver code the suite cannot select yet: the runner
	// config or install environment rejects it.
	DriverUnwired DriverState = "not wired"
)

// DriverKind names the role a driver plays in the behaviour suite.
type DriverKind string

const (
	// DriverKindSCM is a driver selected by BEHAVIOUR_SCM (newSCMDriver).
	DriverKindSCM DriverKind = "scm"
	// DriverKindCI is a driver selected by BEHAVIOUR_CI (newCIDriver).
	DriverKindCI DriverKind = "ci"
	// DriverKindTracker is a work-item tracker driver or mock that steps
	// use directly.
	DriverKindTracker DriverKind = "tracker"
)

// PlatformDriver describes one driver package a platform uses.
type PlatformDriver struct {
	// Kind is the role of the driver.
	Kind DriverKind
	// Name is the BEHAVIOUR_SCM or BEHAVIOUR_CI value that selects the
	// driver. It is empty for tracker drivers.
	Name string
	// Package is the repository-relative path of the driver package.
	Package string
	// State is how far this driver is implemented.
	State DriverState
}

// Platform is the compatibility metadata for one platform in one layer.
// The platform compatibility page (docs/reference/platform-compatibility.md)
// is generated from this table and the feature files.
type Platform struct {
	// ID is the platform key that @skip:<id> and @only:<id> tags use. It
	// is unique within a layer.
	ID string
	// Name is the display name.
	Name string
	// Layer is the integration layer the platform serves.
	Layer Layer
	// State is the overall driver state the compatibility page uses: a
	// stub or absent driver means the platform cannot run scenarios.
	State DriverState
	// Drivers lists the driver packages the platform uses.
	Drivers []PlatformDriver
	// CIJob describes the CI job that runs the platform's scenarios. It
	// is empty when no CI job runs them.
	CIJob string
}

// githubCIJob is the CI coverage of the GitHub drivers.
const githubCIJob = "`behaviour-github-emulator.yml` on every pull request, against a GitHub emulator (a local service that serves the GitHub API); " +
	"`e2e.yml` `behaviour` job against live GitHub in the merge queue, on main and when a maintainer requests it"

// jiraCIJob is the CI coverage of the Jira mock, which runs inside the
// GitHub jobs.
const jiraCIJob = "The same CI jobs as GitHub, against a local mock Jira server (not a real Jira instance)"

// Platforms returns the compatibility metadata for every behaviour-test
// platform, forge layer first. Every name newSCMDriver and newCIDriver
// accept must appear here (TestPlatformsCoverDriverSelection).
func Platforms() []Platform {
	return []Platform{
		{
			ID:    "github",
			Name:  "GitHub",
			Layer: LayerForge,
			State: DriverReal,
			Drivers: []PlatformDriver{
				{Kind: DriverKindSCM, Name: "github", Package: "pkg/behaviourtest/drivers/scm/github", State: DriverReal},
				{Kind: DriverKindCI, Name: "githubactions", Package: "pkg/behaviourtest/drivers/ci/githubactions", State: DriverReal},
			},
			CIJob: githubCIJob,
		},
		{
			ID:    "gitlab",
			Name:  "GitLab",
			Layer: LayerForge,
			// env.RunnerConfig.Validate rejects BEHAVIOUR_CI=gitlabci, no install
			// environment serves GitLab, and newSCMDriver passes the GitLab driver a
			// GitHub client.
			State: DriverUnwired,
			Drivers: []PlatformDriver{
				{Kind: DriverKindSCM, Name: "gitlab", Package: "pkg/behaviourtest/drivers/scm/gitlab", State: DriverUnwired},
				{Kind: DriverKindCI, Name: "gitlabci", Package: "pkg/behaviourtest/drivers/ci/gitlabci", State: DriverUnwired},
			},
		},
		{
			ID:    "forgejo",
			Name:  "Forgejo",
			Layer: LayerForge,
			// The SCM driver is a stub, so no scenario can run end to end.
			State: DriverStub,
			Drivers: []PlatformDriver{
				{Kind: DriverKindSCM, Name: env.SCMForgejo, Package: "pkg/behaviourtest/drivers/scm/forgejo", State: DriverStub},
				{Kind: DriverKindCI, Name: env.CIForgejoActions, Package: "pkg/behaviourtest/drivers/ci/forgejoactions", State: DriverReal},
			},
			CIJob: "`e2e.yml` `forgejo-behaviour` job, which runs only `@forgejo` scenarios",
		},
		{
			ID:    "github",
			Name:  "GitHub Issues",
			Layer: LayerTracker,
			State: DriverReal,
			Drivers: []PlatformDriver{
				{Kind: DriverKindSCM, Name: "github", Package: "pkg/behaviourtest/drivers/scm/github", State: DriverReal},
			},
			CIJob: githubCIJob,
		},
		{
			ID:    "gitlab",
			Name:  "GitLab Issues",
			Layer: LayerTracker,
			State: DriverUnwired,
			Drivers: []PlatformDriver{
				{Kind: DriverKindSCM, Name: "gitlab", Package: "pkg/behaviourtest/drivers/scm/gitlab", State: DriverUnwired},
			},
		},
		{
			ID:    "jira",
			Name:  "Jira",
			Layer: LayerTracker,
			State: DriverMock,
			Drivers: []PlatformDriver{
				{Kind: DriverKindTracker, Package: "pkg/behaviourtest/drivers/jiramock", State: DriverMock},
			},
			CIJob: jiraCIJob,
		},
	}
}
