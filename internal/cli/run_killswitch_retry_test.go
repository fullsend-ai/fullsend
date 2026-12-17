package cli

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// Each attempt starts with one GetRepo, regardless of how many config
// layers it reads.
type killSwitchProbe struct {
	forge.Client
	attempts  int
	onAttempt func(context.Context, int) error
}

func (p *killSwitchProbe) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	p.attempts++
	if p.onAttempt != nil {
		if err := p.onAttempt(ctx, p.attempts); err != nil {
			return nil, err
		}
	}
	return p.Client.GetRepo(ctx, owner, repo)
}

func TestCheckDefaultBranchKillSwitch_PreCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(nil))
	workspace := newWorkspace(t)
	active, err := check(ctx, repos.ForgeGitHub, workspace, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{})
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, active)
	assert.Empty(t, *tokens)
}

func TestCheckDefaultBranchKillSwitch_Deadline(t *testing.T) {
	workspace := newWorkspace(t)
	probe := &killSwitchProbe{Client: newDefaultBranchFake(nil)}
	var deadline time.Time
	probe.onAttempt = func(ctx context.Context, _ int) error {
		deadline, _ = ctx.Deadline()
		return nil
	}

	start := time.Now()
	_, err := fakeKillSwitchCheck(probe)(context.Background(), repos.ForgeGitHub, workspace, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{})
	require.NoError(t, err)
	assert.WithinRange(t, deadline, start.Add(90*time.Second), time.Now().Add(90*time.Second))
}

// Test backoff and blocking forge calls in virtual time, outside checkout
// verification, which runs Git.
func TestDefaultBranchKillSwitch_CancelDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		failure := errors.New("connection refused")
		probe := &killSwitchProbe{onAttempt: func(context.Context, int) error { return failure }}
		reader := killSwitchReader{retryDelay: defaultBranchKillSwitchRetryDelay}
		start := time.Now()
		time.AfterFunc(time.Second, cancel)
		active, err := reader.read(ctx, probe, "acme", "repo", killSwitchDirs{}, false)
		require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
		assert.ErrorIs(t, err, context.Canceled)
		assert.ErrorIs(t, err, failure)
		assert.False(t, active)
		assert.Equal(t, 1, probe.attempts)
		assert.Equal(t, time.Second, time.Since(start))
	})
}

func TestDefaultBranchKillSwitch_TimeoutDuringRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), defaultBranchKillSwitchTimeout)
		defer cancel()
		failure := errors.New("interrupted read")
		probe := &killSwitchProbe{onAttempt: func(ctx context.Context, attempt int) error {
			if attempt == 1 {
				return errors.New("temporary failure")
			}
			<-ctx.Done()
			return failure
		}}
		reader := killSwitchReader{retryDelay: defaultBranchKillSwitchRetryDelay}
		start := time.Now()
		active, err := reader.read(ctx, probe, "acme", "repo", killSwitchDirs{}, false)
		require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorIs(t, err, failure)
		assert.False(t, active)
		assert.Equal(t, 2, probe.attempts)
		assert.Equal(t, 90*time.Second, time.Since(start))
	})
}
