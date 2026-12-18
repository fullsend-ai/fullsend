package forgejostack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Defaults of the persistent local stack that the forgejo-local Make
// targets manage (see LocalUp). It is separate from the disposable
// forgejo-dev stack: its own container names, volumes, and fixed port.
const (
	// LocalStackName is the local stack's name: its container-name and
	// volume-name prefix and the value of StackLabel on its containers.
	LocalStackName = "fullsend-forgejo-local"
	// LocalPort is the local stack's fixed loopback port.
	LocalPort = 3917
	// LocalStateFile, in the state directory, holds the LocalState.
	LocalStateFile = "state.json"
	// LocalEnvFile, in the state directory, holds the shell assignments
	// that point an ENVIRONMENT=forgejo-ext behaviour run at the stack.
	LocalEnvFile = "env"
)

// Fixtures the local stack seeds besides the agent-definition
// repository.
const (
	// LocalFixtureOrg owns the seeded repositories.
	LocalFixtureOrg = "fullsend-local"
	// LocalWorkflowHostRepo is the repository to declare with
	// workflow_host: true in repos.yaml, so repos install publishes the
	// Forgejo workflow bundle to it.
	LocalWorkflowHostRepo = "workflows"
	// LocalConsumerRepo is the consumer repository the local actors are
	// collaborators of.
	LocalConsumerRepo = "consumer"

	localTokenName = "fullsend-behaviour"
)

// Access-token scopes of the seeded tokens. The admin token is the
// BEHAVIOUR_FORGEJO_TOKEN of forgejo-ext runs.
var (
	localAdminTokenScopes = []string{
		"write:admin", "write:issue", "write:misc", "write:notification",
		"write:organization", "write:package", "write:repository", "write:user",
	}
	localActorTokenScopes = []string{"write:issue", "write:repository", "read:organization", "read:user"}
)

// localActorSpecs are the local-only actor accounts seeded for
// permission coverage, keyed by role. Permission is the actor's
// collaborator permission on the consumer repository; the outsider has
// none.
var localActorSpecs = []struct {
	Role, Login, Permission string
}{
	{Role: "write", Login: "fullsend-write", Permission: "write"},
	{Role: "read", Login: "fullsend-read", Permission: "read"},
	{Role: "outsider", Login: "fullsend-outsider"},
}

// LocalActor is a seeded local-only actor account.
type LocalActor struct {
	Login    string `json:"login"`
	Password string `json:"password"`
	Token    string `json:"token,omitempty"`
	// Permission is the actor's collaborator permission on the consumer
	// repository; empty means none.
	Permission string `json:"permission,omitempty"`
}

// LocalState is the local stack's state file (LocalStateFile). It holds
// generated local credentials, so it lives only in the ignored state
// directory, readable by the developer alone.
type LocalState struct {
	Name  string          `json:"name"`
	Port  int             `json:"port"`
	URL   string          `json:"url,omitempty"`
	Stack PersistentState `json:"stack"`
	// AdminUser and AdminToken are the local admin account and its API
	// token.
	AdminUser  string `json:"admin_user,omitempty"`
	AdminToken string `json:"admin_token,omitempty"`
	// Actors are the seeded actor accounts, keyed by role (write, read,
	// outsider).
	Actors map[string]*LocalActor `json:"actors,omitempty"`
	// WorkflowHostRepo and ConsumerRepo are the seeded repositories, as
	// owner/name.
	WorkflowHostRepo string `json:"workflow_host_repo,omitempty"`
	ConsumerRepo     string `json:"consumer_repo,omitempty"`
	// FixturesSeeded records that every fixture above exists.
	FixturesSeeded bool `json:"fixtures_seeded"`
}

// LocalConfig configures LocalUp, LocalDown, and LocalReset.
type LocalConfig struct {
	// Engine is the host container engine. Required.
	Engine Engine
	// SocketPath is the engine socket's host path, mounted into the
	// runner. Required by LocalUp and LocalReset.
	SocketPath string
	// StateDir is the host directory of LocalStateFile and LocalEnvFile.
	// Required.
	StateDir string
	// Name is the stack's name. Empty uses LocalStackName.
	Name string
	// Port is the stack's loopback port. 0 uses LocalPort.
	Port int
	// Logf receives progress messages. Nil discards them.
	Logf func(string, ...any)
	// HTTPClient, HealthTimeout, JobTimeout, and PollInterval are passed
	// to Start.
	HTTPClient    *http.Client
	HealthTimeout time.Duration
	JobTimeout    time.Duration
	PollInterval  time.Duration
}

func (c LocalConfig) withDefaults() (LocalConfig, error) {
	if c.Engine == nil {
		return c, errors.New("forgejo local stack: no container engine configured")
	}
	if c.StateDir == "" {
		return c, errors.New("forgejo local stack: no state directory configured")
	}
	if c.Name == "" {
		c.Name = LocalStackName
	}
	if c.Port == 0 {
		c.Port = LocalPort
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return c, nil
}

// LocalUp starts the persistent local stack, or restarts it on its kept
// state, and returns once it is ready and seeded. It is idempotent: it
// first removes any containers a previous LocalUp left (keeping the
// volumes), then starts Forgejo and the runner on the stack's volumes
// and waits for the same readiness as Start. The first LocalUp, and the
// first after LocalReset, seeds the agent-definition repository, the
// local admin and its API token, the workflow-host and consumer
// repositories, and the local actor accounts with their tokens. It
// records every generated credential in the state directory before
// using it, and writes LocalEnvFile for forgejo-ext runs.
func LocalUp(ctx context.Context, cfg LocalConfig) (*LocalState, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	state, err := LoadLocalState(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if state == nil {
		state = &LocalState{Name: cfg.Name, Port: cfg.Port}
	} else if state.Name != cfg.Name || state.Port != cfg.Port {
		return nil, fmt.Errorf("forgejo local stack: the state in %s belongs to stack %s on port %d, not %s on port %d; "+
			"use the same settings, or reset the stack", cfg.StateDir, state.Name, state.Port, cfg.Name, cfg.Port)
	}
	if err := removeLocalContainers(ctx, cfg); err != nil {
		return nil, err
	}
	stack, startErr := Start(ctx, Config{
		Engine:        cfg.Engine,
		SocketPath:    cfg.SocketPath,
		Port:          cfg.Port,
		Name:          cfg.Name,
		Logf:          cfg.Logf,
		HTTPClient:    cfg.HTTPClient,
		HealthTimeout: cfg.HealthTimeout,
		JobTimeout:    cfg.JobTimeout,
		PollInterval:  cfg.PollInterval,
		State:         &state.Stack,
	})
	// Save even after a failed start: Start may have generated the
	// stack's secrets and created the admin user with them.
	saveErr := SaveLocalState(cfg.StateDir, state)
	if startErr != nil {
		return nil, errors.Join(fmt.Errorf("forgejo local stack: %w (state kept in %s; reset the stack if it keeps failing)", startErr, cfg.StateDir), saveErr)
	}
	if saveErr != nil {
		return nil, saveErr
	}
	state.URL = stack.URL()
	state.AdminUser = adminUser
	if !state.FixturesSeeded {
		cfg.Logf("forgejo-local: seeding the workflow-host and consumer repositories and the local actor accounts")
		save := func() error { return SaveLocalState(cfg.StateDir, state) }
		if err := seedLocalFixtures(ctx, stack, state, save); err != nil {
			return nil, errors.Join(fmt.Errorf("forgejo local stack: seeding fixtures: %w (reset the stack if it keeps failing)", err), save())
		}
		state.FixturesSeeded = true
	}
	if err := SaveLocalState(cfg.StateDir, state); err != nil {
		return nil, err
	}
	if err := writeLocalEnv(cfg.StateDir, state); err != nil {
		return nil, err
	}
	cfg.Logf("forgejo-local: stack %s ready at %s; state in %s", state.Name, state.URL, cfg.StateDir)
	return state, nil
}

// LocalDown stops and removes the local stack's containers, including
// leftover job containers. It keeps the volumes and the state
// directory, so the next LocalUp resumes with the same data.
func LocalDown(ctx context.Context, cfg LocalConfig) error {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return err
	}
	if err := removeLocalContainers(ctx, cfg); err != nil {
		return err
	}
	cfg.Logf("forgejo-local: stack %s stopped; its state is kept", cfg.Name)
	return nil
}

// LocalReset removes the local stack's containers, volumes, and state
// files, then seeds a fresh stack with LocalUp. The engine must
// implement VolumeRemover.
func LocalReset(ctx context.Context, cfg LocalConfig) (*LocalState, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	remover, ok := cfg.Engine.(VolumeRemover)
	if !ok {
		return nil, errors.New("forgejo local stack: the container engine cannot remove volumes")
	}
	if err := removeLocalContainers(ctx, cfg); err != nil {
		return nil, err
	}
	var errs []error
	for _, v := range VolumeNames(cfg.Name) {
		if err := remover.RemoveVolume(ctx, v); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		// Keep the state files: a surviving volume still needs the
		// credentials and seeding flags recorded in them.
		return nil, fmt.Errorf("forgejo local stack %s: reset: %w (state kept in %s; run reset again)", cfg.Name, err, cfg.StateDir)
	}
	for _, f := range []string{LocalStateFile, LocalEnvFile} {
		if err := os.Remove(filepath.Join(cfg.StateDir, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("forgejo local stack %s: reset: %w", cfg.Name, err)
	}
	cfg.Logf("forgejo-local: stack %s state removed; reseeding", cfg.Name)
	return LocalUp(ctx, cfg)
}

// removeLocalContainers stops the stack's runner, then Forgejo, so
// Forgejo shuts down cleanly, and removes every container labelled with
// the stack's name. Removal keeps named volumes.
func removeLocalContainers(ctx context.Context, cfg LocalConfig) error {
	var errs []error
	for _, role := range []string{"runner", "forgejo"} {
		if err := cfg.Engine.StopContainer(ctx, cfg.Name+"-"+role, runnerStopPeriod); err != nil {
			errs = append(errs, err)
		}
	}
	ids, err := cfg.Engine.ListContainers(ctx, StackLabel, cfg.Name)
	if err != nil {
		errs = append(errs, err)
	}
	for _, id := range ids {
		if err := cfg.Engine.RemoveContainer(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("forgejo local stack %s: removing containers: %w", cfg.Name, err)
	}
	return nil
}

// seedLocalFixtures creates the local admin's token, the fixture
// organization and repositories, and the actor accounts with their
// collaborator permissions and tokens. Each credential is saved before
// it is used, and a fixture that already exists is kept, so a seeding
// interrupted part-way resumes on the next LocalUp.
func seedLocalFixtures(ctx context.Context, s *Stack, st *LocalState, save func() error) error {
	if st.Actors == nil {
		st.Actors = map[string]*LocalActor{}
	}
	for _, spec := range localActorSpecs {
		a := st.Actors[spec.Role]
		if a == nil {
			a = &LocalActor{Login: spec.Login, Permission: spec.Permission}
			st.Actors[spec.Role] = a
		}
		if a.Password == "" {
			password, err := randomHex(16)
			if err != nil {
				return err
			}
			a.Password = password
		}
	}
	st.WorkflowHostRepo = LocalFixtureOrg + "/" + LocalWorkflowHostRepo
	st.ConsumerRepo = LocalFixtureOrg + "/" + LocalConsumerRepo
	if err := save(); err != nil {
		return err
	}

	if st.AdminToken == "" {
		token, err := s.createToken(ctx, adminUser, s.adminPassword, localAdminTokenScopes)
		if err != nil {
			return fmt.Errorf("creating the admin API token: %w", err)
		}
		st.AdminToken = token
		if err := save(); err != nil {
			return err
		}
	}
	if err := s.apiCreate(ctx, "api/v1/orgs", map[string]any{
		"username": LocalFixtureOrg, "visibility": "public",
	}); err != nil {
		return fmt.Errorf("creating organization %s: %w", LocalFixtureOrg, err)
	}
	for _, repo := range []string{LocalWorkflowHostRepo, LocalConsumerRepo} {
		if err := s.apiCreate(ctx, "api/v1/orgs/"+LocalFixtureOrg+"/repos", map[string]any{
			"name": repo, "auto_init": true, "default_branch": defaultBranch, "private": false,
		}); err != nil {
			return fmt.Errorf("creating repository %s/%s: %w", LocalFixtureOrg, repo, err)
		}
		if err := s.apiExpect(ctx, http.MethodPatch, "api/v1/repos/"+LocalFixtureOrg+"/"+repo,
			map[string]any{"has_actions": true}, http.StatusOK); err != nil {
			return fmt.Errorf("enabling Actions on %s/%s: %w", LocalFixtureOrg, repo, err)
		}
	}
	for _, spec := range localActorSpecs {
		a := st.Actors[spec.Role]
		if err := s.apiCreate(ctx, "api/v1/admin/users", map[string]any{
			"username": a.Login, "email": a.Login + "@example.com", "password": a.Password,
			"must_change_password": false, "visibility": "public",
		}); err != nil {
			return fmt.Errorf("creating actor %s: %w", a.Login, err)
		}
		if a.Permission != "" {
			if err := s.apiExpect(ctx, http.MethodPut,
				"api/v1/repos/"+LocalFixtureOrg+"/"+LocalConsumerRepo+"/collaborators/"+url.PathEscape(a.Login),
				map[string]any{"permission": a.Permission}, http.StatusNoContent); err != nil {
				return fmt.Errorf("granting %s %s access to %s: %w", a.Login, a.Permission, st.ConsumerRepo, err)
			}
		}
		if a.Token == "" {
			token, err := s.createToken(ctx, a.Login, a.Password, localActorTokenScopes)
			if err != nil {
				return fmt.Errorf("creating the API token of %s: %w", a.Login, err)
			}
			a.Token = token
			if err := save(); err != nil {
				return err
			}
		}
	}
	return nil
}

// apiCreate is an authenticated POST that creates a resource; one that
// already exists (HTTP 409 or 422) is kept.
func (s *Stack) apiCreate(ctx context.Context, path string, body any) error {
	status, data, err := s.api(ctx, http.MethodPost, path, body, true)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusCreated, http.StatusConflict, http.StatusUnprocessableEntity:
		return nil
	}
	return fmt.Errorf("POST %s: HTTP %d: %s", path, status, truncate(data))
}

// createToken creates user's localTokenName API token with scopes,
// authenticating as user. A token of that name left by an interrupted
// seeding, whose value was never saved, is deleted first.
func (s *Stack) createToken(ctx context.Context, user, password string, scopes []string) (string, error) {
	tokens := "api/v1/users/" + url.PathEscape(user) + "/tokens"
	status, data, err := s.apiAs(ctx, http.MethodDelete, tokens+"/"+localTokenName, nil, user, password)
	if err != nil {
		return "", err
	}
	if status != http.StatusNoContent && status != http.StatusNotFound {
		return "", fmt.Errorf("DELETE %s/%s: HTTP %d: %s", tokens, localTokenName, status, truncate(data))
	}
	status, data, err = s.apiAs(ctx, http.MethodPost, tokens, map[string]any{"name": localTokenName, "scopes": scopes}, user, password)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("POST %s: HTTP %d: %s", tokens, status, truncate(data))
	}
	var out struct {
		SHA1 string `json:"sha1"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("POST %s: %w", tokens, err)
	}
	if out.SHA1 == "" {
		return "", fmt.Errorf("POST %s: response has no token", tokens)
	}
	return out.SHA1, nil
}

// LoadLocalState reads the state file in dir; it returns nil and no
// error when there is none.
func LoadLocalState(dir string) (*LocalState, error) {
	data, err := os.ReadFile(filepath.Join(dir, LocalStateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("forgejo local stack: reading state: %w", err)
	}
	var st LocalState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("forgejo local stack: parsing %s: %w", filepath.Join(dir, LocalStateFile), err)
	}
	return &st, nil
}

// SaveLocalState writes st to the state file in dir, creating dir if
// needed. Both are readable by the owner only.
func SaveLocalState(dir string, st *LocalState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("forgejo local stack: encoding state: %w", err)
	}
	return writePrivateFile(dir, LocalStateFile, append(data, '\n'))
}

// writeLocalEnv writes LocalEnvFile: shell assignments that select
// ENVIRONMENT=forgejo-ext against the local stack with its admin token.
func writeLocalEnv(dir string, st *LocalState) error {
	var b strings.Builder
	b.WriteString("# Written by make forgejo-local-up: local Forgejo stack credentials. Never commit this file.\n")
	for _, kv := range [][2]string{
		{"ENVIRONMENT", "forgejo-ext"},
		{"BEHAVIOUR_FORGEJO_URL", st.URL},
		{"BEHAVIOUR_FORGEJO_TOKEN", st.AdminToken},
	} {
		fmt.Fprintf(&b, "%s=%s\n", kv[0], shellQuote(kv[1]))
	}
	return writePrivateFile(dir, LocalEnvFile, []byte(b.String()))
}

// writePrivateFile atomically replaces dir/name with data, mode 0600,
// creating dir with mode 0700 if needed. It refuses a pre-existing dir
// that is group- or world-writable, since another user could then replace
// the file.
func writePrivateFile(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("forgejo local stack: creating %s: %w", dir, err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("forgejo local stack: checking %s: %w", dir, err)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("forgejo local stack: %s is writable by other users (mode %04o); "+
			"use a private directory or run chmod go-w on it", dir, fi.Mode().Perm())
	}
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return fmt.Errorf("forgejo local stack: writing %s: %w", name, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("forgejo local stack: writing %s: %w", name, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("forgejo local stack: writing %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("forgejo local stack: writing %s: %w", name, err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return fmt.Errorf("forgejo local stack: writing %s: %w", name, err)
	}
	return nil
}

// shellQuote single-quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
