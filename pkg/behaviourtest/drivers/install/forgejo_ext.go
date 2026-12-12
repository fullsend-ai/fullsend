package install

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge/forgejo"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/env"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/install/forgejostack"
)

// ForgejoExtCapacity is the forgejo-ext driver's Capacity: the same
// initial concurrent scenario capacity as forgejo-dev, which the local
// stack's runner matches.
const ForgejoExtCapacity = forgejostack.RunnerCapacity

// ForgejoAgentsRefEnv optionally pins the commit of the external
// instance's fullsend-ai/agents repository that fullsend resolves
// built-in agents from. Unset, the driver uses the head of its main
// branch.
const ForgejoAgentsRefEnv = "BEHAVIOUR_FORGEJO_AGENTS_REF"

// forgejoExtDriverName labels the forgejo-ext driver in not-implemented
// errors.
const forgejoExtDriverName = "forgejo-ext install"

// forgejoExtConnectTimeout bounds the factory's checks of the instance.
const forgejoExtConnectTimeout = 2 * time.Minute

// forgejoExtAgentsBranch is the branch of the agent-definition
// repository the driver pins when ForgejoAgentsRefEnv is unset.
const forgejoExtAgentsBranch = "main"

// forgejoExtClient is the part of *forgejo.LiveClient the driver uses.
// Both calls are reads.
type forgejoExtClient interface {
	CurrentUser(ctx context.Context) (string, error)
	GetBranchRef(ctx context.Context, owner, repo, branch string) (string, error)
}

// forgejoExtClientFactory builds the client for the external instance.
type forgejoExtClientFactory func(baseURL, token string) (forgejoExtClient, error)

// forgejoExtDriver is the install Driver for ENVIRONMENT=forgejo-ext.
//
// It is a client of an existing Forgejo instance, given by
// BEHAVIOUR_FORGEJO_URL and BEHAVIOUR_FORGEJO_TOKEN, and never manages
// that instance's lifecycle: it does not start, stop, reset, or erase it,
// and Finalize does nothing. Use the forgejo-local Make targets to run a
// local instance for it. AgentSourceEnv reports the instance's
// fullsend-ai/agents repository. Repository allocation and release are
// not implemented yet: they return an error that satisfies
// errors.Is(err, drivers.ErrNotImplemented). It never falls back to the
// GitHub pool drivers.
type forgejoExtDriver struct {
	agentSourceEnv map[string]string
}

var (
	_ Driver                 = (*forgejoExtDriver)(nil)
	_ AgentSourceEnvReporter = (*forgejoExtDriver)(nil)
)

// NewForgejoExt is the install Factory for ENVIRONMENT=forgejo-ext. It
// authenticates to the instance at BEHAVIOUR_FORGEJO_URL with
// BEHAVIOUR_FORGEJO_TOKEN and resolves the instance's agent-definition
// repository, failing with an infrastructure-classified error when
// either check fails. pool's GitHub layout and credentials do not apply
// to Forgejo; only its Logf is used.
func NewForgejoExt(pool PoolConfig) (Driver, error) {
	return newForgejoExt(pool, os.Getenv, func(baseURL, token string) (forgejoExtClient, error) {
		return forgejo.New(baseURL, token, nil)
	})
}

func newForgejoExt(pool PoolConfig, getenv func(string) string, newClient forgejoExtClientFactory) (Driver, error) {
	baseURL := strings.TrimSpace(getenv(env.ForgejoURLEnv))
	token := strings.TrimSpace(getenv(env.ForgejoTokenEnv))
	if baseURL == "" || token == "" {
		return nil, fmt.Errorf("forgejo-ext: %s and %s are required", env.ForgejoURLEnv, env.ForgejoTokenEnv)
	}
	client, err := newClient(baseURL, token)
	if err != nil {
		return nil, fmt.Errorf("forgejo-ext: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), forgejoExtConnectTimeout)
	defer cancel()
	login, err := client.CurrentUser(ctx)
	if err != nil {
		return nil, behaviourfail.Mark(fmt.Errorf("forgejo-ext: authenticating to %s with %s: %w", baseURL, env.ForgejoTokenEnv, err), "forgejo-ext: connect")
	}
	ref := strings.TrimSpace(getenv(ForgejoAgentsRefEnv))
	if ref == "" {
		ref, err = client.GetBranchRef(ctx, forgejostack.AgentsOwner, forgejostack.AgentsRepo, forgejoExtAgentsBranch)
		if err != nil {
			return nil, behaviourfail.Mark(fmt.Errorf("forgejo-ext: resolving branch %s of the agent-definition repository %s/%s on %s: %w "+
				"(make forgejo-local-up seeds it on the local stack)",
				forgejoExtAgentsBranch, forgejostack.AgentsOwner, forgejostack.AgentsRepo, baseURL, err), "forgejo-ext: agent definitions")
		}
	}
	poolLogf(pool)("forgejo-ext: using the external Forgejo instance %s as %s, agent definitions %s/%s at %s; "+
		"the suite never starts, stops, or resets it", baseURL, login, forgejostack.AgentsOwner, forgejostack.AgentsRepo, ref)
	return &forgejoExtDriver{agentSourceEnv: forgejostack.AgentSourceEnvFor(baseURL, ref)}, nil
}

func (d *forgejoExtDriver) AllocateRepo(context.Context) (string, error) {
	return "", drivers.NotImplemented(forgejoExtDriverName, "AllocateRepo")
}

func (d *forgejoExtDriver) DeallocateRepo(context.Context, string) error {
	return drivers.NotImplemented(forgejoExtDriverName, "DeallocateRepo")
}

// Finalize does nothing: the external instance outlives the run, and
// the driver holds no other resources.
func (d *forgejoExtDriver) Finalize(context.Context) error {
	return nil
}

// AgentSourceEnv returns the environment that makes fullsend resolve
// built-in agents from the instance's fullsend-ai/agents repository at
// the resolved commit, so no scenario needs live GitHub for them.
func (d *forgejoExtDriver) AgentSourceEnv() map[string]string {
	return maps.Clone(d.agentSourceEnv)
}

func (d *forgejoExtDriver) Capacity() int {
	return ForgejoExtCapacity
}
