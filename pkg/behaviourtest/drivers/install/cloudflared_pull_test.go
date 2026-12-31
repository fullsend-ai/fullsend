package install

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
)

// cloudflaredAuthRefusedOut is podman's output when Docker Hub refused
// the cloudflared pull, as in run 49897009828 (#10814).
const cloudflaredAuthRefusedOut = "Trying to pull docker.io/cloudflare/cloudflared:2025.2.0...\n" +
	"Error: initializing source docker://cloudflare/cloudflared:2025.2.0: unable to retrieve auth token: " +
	"invalid username/password: unauthorized: incorrect username or password\n"

// cloudflaredNameInUseOut is podman's output for a start failure that
// has nothing to do with the image pull.
const cloudflaredNameInUseOut = "Error: creating container storage: the container name \"bt-tunnel\" is already in use\n"

func TestMarkCloudflaredPullFailure(t *testing.T) {
	tests := []struct {
		name   string
		out    string
		marked bool
	}{
		{name: "auth refused", out: cloudflaredAuthRefusedOut, marked: true},
		{
			name: "rate limited",
			out: "Error: initializing source docker://cloudflare/cloudflared:2025.2.0: reading manifest 2025.2.0 in " +
				"docker.io/cloudflare/cloudflared: toomanyrequests: You have reached your unauthenticated pull rate limit.\n",
			marked: true,
		},
		{
			name:   "too many requests",
			out:    "Error: copying system image from manifest list: fetching blob: too many requests to registry\n",
			marked: true,
		},
		{
			name: "registry unavailable",
			out: "Error: initializing source docker://cloudflare/cloudflared:2025.2.0: pinging container registry " +
				"registry-1.docker.io: received unexpected HTTP status: 503 Service Unavailable\n",
			marked: true,
		},
		{
			name: "registry server error",
			out: "Error: initializing source docker://cloudflare/cloudflared:2025.2.0: reading manifest 2025.2.0 in " +
				"docker.io/cloudflare/cloudflared: StatusCode: 502, <html>bad gateway</html>\n",
			marked: true,
		},
		{
			name: "blob download unavailable",
			out: "Error: copying system image from manifest list: reading blob sha256:0123abcd: " +
				"Error fetching blob: invalid status code from registry 503 (Service Unavailable)\n",
			marked: true,
		},
		{
			name: "blob download rate limited",
			out: "Error: copying system image from manifest list: reading blob sha256:0123abcd: " +
				"Error fetching blob: invalid status code from registry 429 (Too Many Requests)\n",
			marked: true,
		},
		{
			name: "blob download not found",
			out: "Error: copying system image from manifest list: reading blob sha256:0123abcd: " +
				"Error fetching blob: invalid status code from registry 404 (Not Found)\n",
		},
		{name: "name in use", out: cloudflaredNameInUseOut},
		{
			name: "manifest unknown",
			out: "Error: initializing source docker://cloudflare/cloudflared:2025.2.0: reading manifest 2025.2.0 in " +
				"docker.io/cloudflare/cloudflared: manifest unknown\n",
		},
		{
			name: "refusal outside a pull",
			out:  "Error: crun: unauthorized: OCI permission denied\n",
		},
		{name: "no output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cause := errors.New("starting tunnel container: exit status 125")
			err := markCloudflaredPullFailure(cause, []byte(tt.out))
			require.ErrorIs(t, err, cause)
			assert.Equal(t, tt.marked, behaviourfail.Is(err))
			if tt.marked {
				var infra *behaviourfail.InfraError
				require.ErrorAs(t, err, &infra)
				assert.Equal(t, cloudflaredPullFailedReason, infra.Reason)
			}
		})
	}
}

// assertCloudflaredStartClass checks that a failed cloudflared start is
// marked as a refused image pull exactly when pulled is true, and that
// the error still quotes podman's output.
func assertCloudflaredStartClass(t *testing.T, err error, pulled bool, out string) {
	t.Helper()
	require.ErrorContains(t, err, "starting tunnel container")
	require.ErrorContains(t, err, strings.TrimSpace(out))
	assert.Equal(t, pulled, behaviourfail.Is(err))
	if pulled {
		var infra *behaviourfail.InfraError
		require.ErrorAs(t, err, &infra)
		assert.Equal(t, cloudflaredPullFailedReason, infra.Reason)
	}
}

func TestOpenBaoStart_QuickTunnelImagePullFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		out    string
		pulled bool
	}{
		"pull refused":  {out: cloudflaredAuthRefusedOut, pulled: true},
		"other failure": {out: cloudflaredNameInUseOut},
	} {
		t.Run(name, func(t *testing.T) {
			p := &fakePodman{failOn: cloudflaredImage, failOut: tc.out}
			b, _ := newTestOpenBao(t, newFakeBao(t), p)
			err := b.Start(context.Background())
			assertCloudflaredStartClass(t, err, tc.pulled, tc.out)
			assert.Equal(t, 1, countContaining(p.joined(), cloudflaredImage), "a failed container start is not retried")
		})
	}
}

// TestOpenBaoStart_PullFailureAfterServiceFailure pins that a refused
// pull of the replacement tunnel keeps the earlier quick-tunnel service
// failure's identity.
func TestOpenBaoStart_PullFailureAfterServiceFailure(t *testing.T) {
	b, p, _ := newRateLimitedTunnelBao(t)
	recordSleeps(b)
	run := b.run
	tunnelRuns := 0
	b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), cloudflaredImage) {
			tunnelRuns++
			if tunnelRuns == 2 {
				return []byte(cloudflaredAuthRefusedOut), errors.New("exit status 125")
			}
		}
		return run(ctx, env, name, args...)
	}
	err := b.Start(context.Background())
	require.Error(t, err)
	var infra *behaviourfail.InfraError
	require.ErrorAs(t, err, &infra)
	assert.Equal(t, quickTunnelRateLimitReason, infra.Reason)
	assert.Contains(t, err.Error(), "after an earlier quick-tunnel service failure")
	assert.Contains(t, err.Error(), "unauthorized: incorrect username or password")
	assert.Equal(t, 1, countContaining(p.joined(), cloudflaredImage), "the refused second start never reached podman")
}

func TestOpenBaoStart_NamedTunnelImagePullFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		out    string
		pulled bool
	}{
		"pull refused":  {out: cloudflaredAuthRefusedOut, pulled: true},
		"other failure": {out: cloudflaredNameInUseOut},
	} {
		t.Run(name, func(t *testing.T) {
			s := newNamedTunnelSetup(t)
			s.p.failOn = cloudflaredImage
			s.p.failOut = tc.out
			err := s.b.Start(context.Background())
			assertCloudflaredStartClass(t, err, tc.pulled, tc.out)
			assert.False(t, s.b.cleanupPending())
		})
	}
}

func TestTraceCollector_TunnelImagePullFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		out    string
		pulled bool
	}{
		"pull refused":  {out: cloudflaredAuthRefusedOut, pulled: true},
		"other failure": {out: cloudflaredNameInUseOut},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeCollectorEnv(t)
			c := newTestTraceCollector(t, f, nil, t.TempDir())
			run := c.run
			c.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "run" && argAfter(args, "--name") == c.tunnelName {
					return []byte(tc.out), errors.New("exit status 125")
				}
				return run(ctx, env, name, args...)
			}
			err := c.Start(context.Background())
			assertCloudflaredStartClass(t, err, tc.pulled, tc.out)
		})
	}
}
