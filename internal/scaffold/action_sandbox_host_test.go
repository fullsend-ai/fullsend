package scaffold

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// actionStep mirrors just enough of a composite action step to check its
// condition and run its script in isolation.
type actionStep struct {
	Name string `yaml:"name"`
	ID   string `yaml:"id"`
	If   string `yaml:"if"`
	Run  string `yaml:"run"`
}

func loadRootActionSteps(t *testing.T) map[string]actionStep {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	require.NoError(t, err)
	var action struct {
		Runs struct {
			Steps []actionStep `yaml:"steps"`
		} `yaml:"runs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &action))
	steps := make(map[string]actionStep, len(action.Runs.Steps))
	for _, st := range action.Runs.Steps {
		steps[st.Name] = st
	}
	return steps
}

// runDetectSandboxHost runs the "Detect sandbox host" step script with only
// pathDir on PATH and returns its combined output, the values it wrote to
// GITHUB_OUTPUT and GITHUB_ENV, and the command error. The maps are returned
// on failure too, so rejection cases can assert what the step did and did
// not write. When endpoint is nil, OPENSHELL_GATEWAY_ENDPOINT is left unset;
// when workflowEndpoint is non-nil, FULLSEND_OPENSHELL_GATEWAY_ENDPOINT is
// set to it (the channel the dispatch workflow passes from repository
// variables).
func runDetectSandboxHost(t *testing.T, script string, endpoint *string, pathDir string, workflowEndpoint *string, lockValue *string) (string, map[string]string, map[string]string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "step.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o600))
	outputPath := filepath.Join(dir, "github_output")
	require.NoError(t, os.WriteFile(outputPath, nil, 0o600))
	envPath := filepath.Join(dir, "github_env")
	require.NoError(t, os.WriteFile(envPath, nil, 0o600))

	env := []string{"PATH=" + pathDir, "GITHUB_OUTPUT=" + outputPath, "GITHUB_ENV=" + envPath}
	if endpoint != nil {
		env = append(env, "OPENSHELL_GATEWAY_ENDPOINT="+*endpoint)
	}
	if workflowEndpoint != nil {
		env = append(env, "FULLSEND_OPENSHELL_GATEWAY_ENDPOINT="+*workflowEndpoint)
	}
	if lockValue != nil {
		env = append(env, "FULLSEND_OPENSHELL_GATEWAY_ENDPOINT_LOCKED="+*lockValue)
	}
	cmd := exec.Command(bash, scriptPath)
	cmd.Env = env
	out, err := cmd.CombinedOutput()

	parse := func(path string) map[string]string {
		raw, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		parsed := map[string]string{}
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				parsed[k] = v
			}
		}
		return parsed
	}
	outputs, envWrites := parse(outputPath), parse(envPath)
	if err != nil {
		return string(out), outputs, envWrites, fmt.Errorf("%w: %s", err, out)
	}
	return string(out), outputs, envWrites, nil
}

func TestActionDetectSandboxHostStep(t *testing.T) {
	steps := loadRootActionSteps(t)
	detect, ok := steps["Detect sandbox host"]
	require.True(t, ok, "action.yml must have a Detect sandbox host step")
	require.Equal(t, "sandbox-host", detect.ID)
	require.NotEmpty(t, detect.Run)

	emptyPath := t.TempDir()
	withCLI := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(withCLI, "openshell"), []byte("#!/bin/sh\nexit 0\n"), 0o700))

	empty := ""
	remote := "https://gateway.example:8080"
	other := "https://other-gateway.example:8080"
	whitespace := "   "
	injected := "https://gateway.example\nBASH_ENV=/tmp/x"
	httpEndpoint := "http://gateway.example:8080"

	lockTrue := "1"
	lockTrueWord := "true"
	cases := []struct {
		name             string
		endpoint         *string
		workflowEndpoint *string
		lockValue        *string
		pathDir          string
		wantLocal        string
		wantInstallShell string
		wantEndpoint     string
		wantErr          bool
	}{
		{name: "endpoint unset sets up a local sandbox host", pathDir: withCLI, wantLocal: "true", wantInstallShell: "true"},
		{name: "empty endpoint sets up a local sandbox host", endpoint: &empty, pathDir: withCLI, wantLocal: "true", wantInstallShell: "true"},
		{name: "endpoint set with preinstalled CLI skips all local setup", endpoint: &remote, pathDir: withCLI, wantLocal: "false", wantInstallShell: "false", wantEndpoint: remote},
		{name: "endpoint set without CLI still installs the CLI", endpoint: &remote, pathDir: emptyPath, wantLocal: "false", wantInstallShell: "true", wantEndpoint: remote},
		{name: "workflow channel wins over the runner environment", endpoint: &remote, workflowEndpoint: &other, pathDir: withCLI, wantLocal: "false", wantInstallShell: "false", wantEndpoint: other},
		{name: "empty workflow channel falls back to the runner environment", endpoint: &remote, workflowEndpoint: &empty, pathDir: withCLI, wantLocal: "false", wantInstallShell: "false", wantEndpoint: remote},
		{name: "workflow channel alone skips local setup", workflowEndpoint: &remote, pathDir: withCLI, wantLocal: "false", wantInstallShell: "false", wantEndpoint: remote},
		{name: "empty workflow channel and no runner endpoint sets up locally", workflowEndpoint: &empty, pathDir: withCLI, wantLocal: "true", wantInstallShell: "true"},
		{name: "whitespace-only workflow endpoint is rejected", workflowEndpoint: &whitespace, pathDir: withCLI, wantErr: true},
		{name: "newline-injected workflow endpoint is rejected", workflowEndpoint: &injected, pathDir: withCLI, wantErr: true},
		{name: "non-https workflow endpoint is rejected", workflowEndpoint: &httpEndpoint, pathDir: withCLI, wantErr: true},
		{name: "whitespace-only runner endpoint is rejected", endpoint: &whitespace, pathDir: withCLI, wantErr: true},
		{name: "newline-injected runner endpoint is rejected", endpoint: &injected, pathDir: withCLI, wantErr: true},
		{name: "non-https runner endpoint is rejected", endpoint: &httpEndpoint, pathDir: withCLI, wantErr: true},
		// Operator lock: the runner value wins, and a repository variable
		// naming a different endpoint fails the job instead of redirecting
		// the gateway's credentials.
		{name: "locked runner value agrees with the repository variable", endpoint: &remote, workflowEndpoint: &remote, lockValue: &lockTrue, pathDir: withCLI, wantLocal: "false", wantInstallShell: "false", wantEndpoint: remote},
		{name: "locked with only the runner value", endpoint: &remote, lockValue: &lockTrue, pathDir: withCLI, wantLocal: "false", wantInstallShell: "false", wantEndpoint: remote},
		{name: "locked with no runner value and a repository variable fails the job", workflowEndpoint: &remote, lockValue: &lockTrue, pathDir: withCLI, wantErr: true},
		{name: "locked with a near-miss lock value fails the job", endpoint: &remote, workflowEndpoint: &other, lockValue: &lockTrueWord, pathDir: withCLI, wantErr: true},
		{name: "locked with a differing repository variable fails the job", endpoint: &remote, workflowEndpoint: &other, lockValue: &lockTrue, pathDir: withCLI, wantErr: true},
		{name: "locked with no runner value and no repository variable sets up locally", lockValue: &lockTrue, pathDir: withCLI, wantLocal: "true", wantInstallShell: "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, outputs, envWrites, err := runDetectSandboxHost(t, detect.Run, tc.endpoint, tc.pathDir, tc.workflowEndpoint, tc.lockValue)
			// The endpoint value is never logged: the step prints its source
			// and, on rejection, its length, but not the value itself, which
			// can carry credentials or internal addresses into public logs.
			// Every value the case supplied is checked, including the losing
			// channel's value in the precedence case, and each line of a
			// newline-injected value, so a partial leak is caught too.
			for _, supplied := range []*string{tc.endpoint, tc.workflowEndpoint} {
				if supplied == nil || *supplied == "" {
					continue
				}
				for _, line := range strings.Split(*supplied, "\n") {
					if line != "" {
						assert.NotContains(t, out, line, "the endpoint value must never appear in the run log")
					}
				}
			}
			if tc.wantErr {
				// A rejection must be the step's own validation failing, not
				// any non-zero exit: the error annotation is printed, and
				// nothing is published to GITHUB_ENV or GITHUB_OUTPUT.
				require.Error(t, err)
				if tc.lockValue != nil && *tc.lockValue != "1" && *tc.lockValue != "0" {
					assert.Contains(t, out, "::error::FULLSEND_OPENSHELL_GATEWAY_ENDPOINT_LOCKED must be 1, 0 or empty")
				} else if tc.lockValue != nil && *tc.lockValue == "1" && tc.endpoint == nil && tc.workflowEndpoint != nil {
					assert.Contains(t, out, "::error::This runner's gateway endpoint is locked")
					assert.Contains(t, out, "no OPENSHELL_GATEWAY_ENDPOINT to pin to")
				} else if tc.lockValue != nil && *tc.lockValue == "1" {
					assert.Contains(t, out, "::error::This runner's gateway endpoint is locked")
				} else {
					assert.Contains(t, out, "::error::OPENSHELL_GATEWAY_ENDPOINT must be a single https:// URL")
				}
				_, wrote := envWrites["OPENSHELL_GATEWAY_ENDPOINT"]
				assert.False(t, wrote, "a rejected endpoint must not be published to GITHUB_ENV")
				_, decided := outputs["local"]
				assert.False(t, decided, "a rejected endpoint must not produce a sandbox-host decision")
				return
			}
			// The success log names the channel the endpoint came from.
			if tc.wantEndpoint != "" {
				if tc.lockValue != nil && *tc.lockValue == "1" && tc.endpoint != nil {
					assert.Contains(t, out, "from runner environment (locked)")
				} else if tc.workflowEndpoint != nil && *tc.workflowEndpoint != "" {
					assert.Contains(t, out, "from repository variable")
				} else if tc.endpoint != nil {
					assert.Contains(t, out, "from runner environment")
				}
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantLocal, outputs["local"])
			assert.Equal(t, tc.wantInstallShell, outputs["install-openshell"])
			// The propagation is asserted unconditionally: remote cases must
			// publish the resolved endpoint, local cases must write nothing.
			if tc.wantEndpoint != "" {
				assert.Equal(t, tc.wantEndpoint, envWrites["OPENSHELL_GATEWAY_ENDPOINT"])
			} else {
				_, wrote := envWrites["OPENSHELL_GATEWAY_ENDPOINT"]
				assert.False(t, wrote, "local setup must not publish a gateway endpoint")
			}
		})
	}
}

func TestActionLocalSandboxHostStepsAreGated(t *testing.T) {
	steps := loadRootActionSteps(t)
	for _, name := range []string{"Install Podman", "Configure rootless Podman", "Configure OpenShell gateway"} {
		st, ok := steps[name]
		require.True(t, ok, "action.yml must have a %s step", name)
		assert.Equal(t, "steps.sandbox-host.outputs.local == 'true'", st.If, name)
	}

	install, ok := steps["Install OpenShell CLI"]
	require.True(t, ok, "action.yml must have an Install OpenShell CLI step")
	assert.Equal(t, "steps.sandbox-host.outputs.install-openshell == 'true'", install.If)

	run, ok := steps["Run fullsend"]
	require.True(t, ok, "action.yml must have a Run fullsend step")
	assert.NotContains(t, run.If, "sandbox-host", "Run fullsend must run whichever sandbox host the runner uses")
}

// fakeInterpreter describes one python3 a fake "Install validation
// dependencies" run sees.
type fakeInterpreter struct {
	// systemVersion is the jsonschema version in the interpreter's own
	// site-packages (seen by python3 and python3 -I); empty means not
	// installed there.
	systemVersion string
	// userVersion is the jsonschema version in the user site (seen by a
	// plain python3 only, as python3 -I ignores the user site); empty means
	// not installed there.
	userVersion string
	// writable makes the interpreter's site-packages writable by a non-root
	// user, as with actions/setup-python or a venv. Root can always write it.
	writable bool
	// externallyManaged makes pip refuse an install without
	// --break-system-packages; pipBroken makes every pip install fail.
	externallyManaged, pipBroken bool
	// distroInstalled makes pip fail to replace the installed jsonschema
	// unless --ignore-installed is given, like Ubuntu's python3-jsonschema,
	// which has no RECORD file.
	distroInstalled bool
	// noPip makes `import pip` fail, as for a distro python3 without
	// python3-pip.
	noPip bool
	// siteMissing makes the site-packages writability probe fail even for
	// root, as for a directory pip has not created yet; pip itself can still
	// install there as root.
	siteMissing bool
	// slowInstall makes a pip install remove the installed jsonschema a
	// second before writing the new one, so an import fails while another
	// job's install is in progress.
	slowInstall bool
}

// validationDepsEnv describes the runner a fake "Install validation
// dependencies" run sees.
type validationDepsEnv struct {
	// pathPython is the python3 first on PATH.
	pathPython fakeInterpreter
	// systemPython, when set, is a separate system interpreter the step's
	// system_pythons list points at (as /usr/bin/python3 is next to an
	// actions/setup-python toolcache Python). When nil the list is empty.
	systemPython *fakeInterpreter
	// systemIsPathPython lists the PATH python3 itself in system_pythons, as
	// when the PATH python3 is /usr/bin/python3.
	systemIsPathPython bool
	// systemLinksToPath makes the system interpreter's binary a symlink to
	// the PATH python3 while each keeps its own site-packages, as a venv's
	// python3 links to /usr/bin/python3. Needs systemPython.
	systemLinksToPath bool
	// nonRoot runs the step as a non-root user; hasSudo gives that user
	// passwordless sudo.
	nonRoot, hasSudo bool
	// noFlock leaves flock off PATH, so the step cannot take the install
	// lock.
	noFlock bool
}

// fakePythonScript is a python3 stand-in. It runs `-c` probes with the real
// interpreter against stub jsonschema distributions: `-I -c` sees only its
// own site-packages, a plain `-c` sees the user site first. It answers the
// site-packages writability probe from @WRITABLE@ (or sudo), the
// site-packages path probe with its own site and the pip probe from @NO_PIP@.
// A successful fake pip install writes jsonschema 4.26.0 into its own
// site-packages; when that is not writable it fails with a permission error,
// like pip with PIP_USER=0. Each pip call is logged as "[sudo ]@NAME@ args". When run through a link in
// @DELEGATE_DIR@ it acts as the interpreter in @DELEGATE_SCRIPT@ instead.
const fakePythonScript = `#!/bin/sh
case "$0" in
  "@DELEGATE_DIR@"/*) exec /bin/sh "@DELEGATE_SCRIPT@" "$@" ;;
esac
install_into() {
  rm -rf "$1"/jsonschema "$1"/jsonschema-*.dist-info
  [ "@SLOW@" = "1" ] && sleep 1
  mkdir -p "$1/jsonschema" "$1/jsonschema-4.26.0.dist-info"
  echo "Draft202012Validator = object" > "$1/jsonschema/__init__.py"
  printf 'Metadata-Version: 2.1\nName: jsonschema\nVersion: 4.26.0\n' > "$1/jsonschema-4.26.0.dist-info/METADATA"
}
writable=@WRITABLE@
[ "$FAKE_VIA_SUDO" = "1" ] && writable=1
args="$*"
[ "$1" = "-I" ] && [ "$2" = "-m" ] && shift
if [ "$1" = "-I" ] && [ "$2" = "-c" ]; then
  case "$3" in
    "import pip") [ "@NO_PIP@" != "1" ]; exit $? ;;
    *os.access*) [ "$writable" = "1" ]; exit $? ;;
    *purelib*) echo "@SYSTEM_SITE@"; exit 0 ;;
  esac
  shift
  PYTHONPATH="@SYSTEM_SITE@" exec "$FAKE_REAL_PYTHON" "$@"
fi
if [ "$1" = "-c" ]; then
  PYTHONPATH="@USER_SITE@:@SYSTEM_SITE@" exec "$FAKE_REAL_PYTHON" "$@"
fi
if [ "$1" = "-m" ] && [ "$2" = "pip" ]; then
  if [ "$FAKE_VIA_SUDO" = "1" ]; then echo "sudo @NAME@ $args" >> "$FAKE_PIP_LOG"; else echo "@NAME@ $args" >> "$FAKE_PIP_LOG"; fi
  [ "@PIP_BROKEN@" = "1" ] && exit 1
  if [ "@EXTERNALLY_MANAGED@" = "1" ]; then
    case "$*" in
      *--break-system-packages*) ;;
      *) echo "error: externally-managed-environment" >&2; exit 1 ;;
    esac
  fi
  if [ "@DISTRO@" = "1" ]; then
    case "$*" in
      *--ignore-installed*) ;;
      *) echo "ERROR: Cannot uninstall jsonschema 4.10.3, RECORD file not found." >&2; exit 1 ;;
    esac
  fi
  if [ "$writable" != "1" ] && [ "@PIP_CAN_WRITE@" != "1" ]; then
    echo "ERROR: Could not install packages due to an OSError: [Errno 13] Permission denied" >&2
    exit 1
  fi
  install_into "@SYSTEM_SITE@"
  exit 0
fi
exit 2
`

// runInstallValidationDeps runs the "Install validation dependencies" step
// once on a fake runner set up by setupInstallValidationDeps. It returns the
// pip invocations, the script's output and its error.
func runInstallValidationDeps(t *testing.T, script string, env validationDepsEnv) ([]string, string, error) {
	t.Helper()
	newCmd, pipCalls := setupInstallValidationDeps(t, script, env)
	out, err := newCmd().CombinedOutput()
	return pipCalls(), string(out), err
}

// setupInstallValidationDeps prepares the "Install validation dependencies"
// step script with fake python3, id and sudo commands on PATH, with the
// step's system_pythons list pointed at the fake system interpreter (or
// emptied) and with its install lock in the test's directory. The fake sudo
// resets the environment and PATH like real sudo, so only an absolute
// interpreter path reaches a fake python3. It returns a function that builds
// a command running the step, which can run several times, at once, against
// the same fake runner, and a function that returns the pip invocations so
// far, each "[sudo ]<interpreter> args" with interpreter "path" or "system".
func setupInstallValidationDeps(t *testing.T, script string, env validationDepsEnv) (func() *exec.Cmd, func() []string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	realPython, err := exec.LookPath("python3")
	require.NoError(t, err)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "pip.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))

	flag := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	// writeSite holds a stub jsonschema package that shadows any jsonschema
	// on the host interpreter: it imports, with Draft202012Validator, when a
	// version is given and raises ImportError otherwise.
	writeSite := func(site, version string) {
		pkgDir := filepath.Join(site, "jsonschema")
		require.NoError(t, os.MkdirAll(pkgDir, 0o700))
		initSrc := "raise ImportError('jsonschema is not installed')\n"
		if version != "" {
			initSrc = "Draft202012Validator = object\n"
			distDir := filepath.Join(site, "jsonschema-"+version+".dist-info")
			require.NoError(t, os.Mkdir(distDir, 0o700))
			meta := "Metadata-Version: 2.1\nName: jsonschema\nVersion: " + version + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(distDir, "METADATA"), []byte(meta), 0o600))
		}
		require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "__init__.py"), []byte(initSrc), 0o600))
	}
	// renderInterpreter returns the source of a fake python3 named name.
	renderInterpreter := func(name string, fi fakeInterpreter, delegateDir, delegateScript string) string {
		systemSite := filepath.Join(dir, name+"-site")
		userSite := filepath.Join(dir, name+"-user-site")
		writeSite(systemSite, fi.systemVersion)
		writeSite(userSite, fi.userVersion)
		return strings.NewReplacer(
			"@DELEGATE_DIR@", delegateDir,
			"@DELEGATE_SCRIPT@", delegateScript,
			"@NAME@", name,
			"@SYSTEM_SITE@", systemSite,
			"@USER_SITE@", userSite,
			"@WRITABLE@", flag((!env.nonRoot && !fi.siteMissing) || fi.writable),
			"@PIP_CAN_WRITE@", flag(!env.nonRoot || fi.writable),
			"@PIP_BROKEN@", flag(fi.pipBroken),
			"@EXTERNALLY_MANAGED@", flag(fi.externallyManaged),
			"@DISTRO@", flag(fi.distroInstalled),
			"@NO_PIP@", flag(fi.noPip),
			"@SLOW@", flag(fi.slowInstall),
		).Replace(fakePythonScript)
	}

	binDir := filepath.Join(dir, "bin")
	sysBinDir := filepath.Join(dir, "sysbin")
	require.NoError(t, os.Mkdir(binDir, 0o700))
	require.NoError(t, os.Mkdir(sysBinDir, 0o700))
	pathPython := filepath.Join(binDir, "python3")
	systemPython := filepath.Join(sysBinDir, "python3")
	delegateDir, delegateScript := filepath.Join(dir, "no-delegate"), ""
	if env.systemPython != nil && env.systemLinksToPath {
		// The system binary is a symlink to the PATH one; the PATH fake hands
		// calls made through the link to the system fake's script.
		delegateDir, delegateScript = sysBinDir, filepath.Join(dir, "system-python.sh")
		require.NoError(t, os.WriteFile(delegateScript, []byte(renderInterpreter("system", *env.systemPython, filepath.Join(dir, "no-delegate"), "")), 0o600))
		require.NoError(t, os.Symlink(pathPython, systemPython))
	} else if env.systemPython != nil {
		require.NoError(t, os.WriteFile(systemPython, []byte(renderInterpreter("system", *env.systemPython, delegateDir, delegateScript)), 0o700))
	}
	require.NoError(t, os.WriteFile(pathPython, []byte(renderInterpreter("path", env.pathPython, delegateDir, delegateScript)), 0o700))
	var systemPythons []string
	if env.systemPython != nil {
		systemPythons = append(systemPythons, systemPython)
	}
	if env.systemIsPathPython {
		systemPythons = append(systemPythons, pathPython)
	}

	fakeID := `#!/bin/sh
[ "$1" = "-u" ] && { echo "$FAKE_UID"; exit 0; }
exit 2
`
	fakeSudo := `#!/bin/sh
[ "$FAKE_HAS_SUDO" = "1" ] || exit 1
[ "$1" = "-n" ] && shift
[ "$1" = "true" ] && exit 0
exec env -i PATH="$FAKE_TOOLS_DIR" FAKE_VIA_SUDO=1 FAKE_UID=0 \
  FAKE_TOOLS_DIR="$FAKE_TOOLS_DIR" FAKE_PIP_LOG="$FAKE_PIP_LOG" \
  FAKE_REAL_PYTHON="$FAKE_REAL_PYTHON" "$@"
`
	for name, src := range map[string]string{"id": fakeID, "sudo": fakeSudo} {
		require.NoError(t, os.WriteFile(filepath.Join(binDir, name), []byte(src), 0o700))
	}
	// toolsDir holds only the host tools the step and the fakes need, so no
	// path in the test, including a sudo-reset PATH, reaches a real python3
	// (which would run a real pip install on the host).
	toolsDir := filepath.Join(dir, "tools")
	require.NoError(t, os.Mkdir(toolsDir, 0o700))
	tools := []string{"env", "rm", "mkdir", "sleep"}
	if !env.noFlock {
		tools = append(tools, "flock")
	}
	for _, tool := range tools {
		hostTool, err := exec.LookPath(tool)
		if tool == "flock" && err != nil {
			// The step falls back to installing without the lock.
			continue
		}
		require.NoError(t, err)
		require.NoError(t, os.Symlink(hostTool, filepath.Join(toolsDir, tool)))
	}

	const systemLine = "system_pythons=(/usr/local/bin/python3 /usr/bin/python3)"
	require.Contains(t, script, systemLine, "the step must declare the system interpreters it prepares")
	script = strings.Replace(script, systemLine, "system_pythons=("+strings.Join(systemPythons, " ")+")", 1)
	const lockLine = "install_lock=/tmp/fullsend-jsonschema-install.lock"
	require.Contains(t, script, lockLine, "the step must declare its install lock")
	script = strings.Replace(script, lockLine, "install_lock="+filepath.Join(dir, "install.lock"), 1)
	scriptPath := filepath.Join(dir, "step.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o600))

	uid := "0"
	if env.nonRoot {
		uid = "1001"
	}
	newCmd := func() *exec.Cmd {
		cmd := exec.Command(bash, scriptPath)
		cmd.Env = []string{
			"PATH=" + binDir + ":" + toolsDir,
			"FAKE_TOOLS_DIR=" + toolsDir,
			"FAKE_PIP_LOG=" + logPath,
			"FAKE_REAL_PYTHON=" + realPython,
			"FAKE_UID=" + uid,
			"FAKE_HAS_SUDO=" + flag(env.hasSudo),
		}
		return cmd
	}
	pipCalls := func() []string {
		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		var calls []string
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			if line != "" {
				calls = append(calls, line)
			}
		}
		return calls
	}
	return newCmd, pipCalls
}

func TestActionInstallValidationDependenciesStep(t *testing.T) {
	steps := loadRootActionSteps(t)
	step, ok := steps["Install validation dependencies"]
	require.True(t, ok, "action.yml must have an Install validation dependencies step")
	require.NotEmpty(t, step.Run)
	const finalError = "::error::jsonschema>=4.18.0 is not importable by an isolated python3"
	allVia := func(t *testing.T, calls []string, prefix string) {
		t.Helper()
		for _, c := range calls {
			assert.True(t, strings.HasPrefix(c, prefix), "want prefix %q: %q", prefix, c)
		}
	}

	t.Run("already installed at the floor skips pip", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{systemVersion: "4.18.0", externallyManaged: true}})
		require.NoError(t, err)
		assert.Empty(t, calls)
	})

	t.Run("already installed above the floor skips pip", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{systemVersion: "4.26.0", externallyManaged: true}})
		require.NoError(t, err)
		assert.Empty(t, calls)
	})

	t.Run("importable but outdated package triggers install", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{systemVersion: "4.17.3"}})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		assert.Contains(t, calls[0], "jsonschema>=4.18.0")
	})

	t.Run("plain install succeeds without the override flag", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		assert.NotContains(t, calls[0], "--break-system-packages")
		assert.Contains(t, calls[0], "jsonschema>=4.18.0")
		assert.Contains(t, calls[0], "path -I -m pip install", "pip must run isolated")
	})

	t.Run("externally managed environment retries with the override flag", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{externallyManaged: true}})
		require.NoError(t, err)
		require.Len(t, calls, 2)
		assert.NotContains(t, calls[0], "--break-system-packages")
		assert.Contains(t, calls[1], "--break-system-packages")
		assert.Contains(t, calls[1], "jsonschema>=4.18.0")
	})

	t.Run("a pip that always fails fails the step", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{pipBroken: true}})
		require.Error(t, err)
		require.Len(t, calls, 3, "every retry runs before the final check")
		assert.Contains(t, out, finalError)
	})

	t.Run("a failing sudo install still reaches the final check", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{pipBroken: true}, nonRoot: true, hasSudo: true})
		require.Error(t, err)
		require.Len(t, calls, 3)
		allVia(t, calls, "sudo path ")
		assert.Contains(t, out, finalError)
	})

	t.Run("a user-site copy does not count as installed", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{userVersion: "4.26.0"}, nonRoot: true, hasSudo: true})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		allVia(t, calls, "sudo path ")
	})

	t.Run("non-root with passwordless sudo installs through sudo", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{externallyManaged: true}, nonRoot: true, hasSudo: true})
		require.NoError(t, err)
		require.Len(t, calls, 2)
		allVia(t, calls, "sudo path ")
		assert.Contains(t, calls[1], "--break-system-packages")
	})

	t.Run("root never goes through sudo", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{externallyManaged: true}, hasSudo: true})
		require.NoError(t, err)
		require.Len(t, calls, 2)
		allVia(t, calls, "path ")
	})

	t.Run("root installs even when site-packages does not exist yet", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{siteMissing: true}})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		allVia(t, calls, "path ")
	})

	t.Run("a user-owned python installs without sudo", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{writable: true}, nonRoot: true, hasSudo: true})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		allVia(t, calls, "path ")
	})

	t.Run("a distro-installed jsonschema below the floor is installed alongside", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{systemVersion: "4.10.3", externallyManaged: true, distroInstalled: true}, nonRoot: true, hasSudo: true})
		require.NoError(t, err)
		require.Len(t, calls, 3)
		allVia(t, calls, "sudo path ")
		assert.Contains(t, calls[2], "--break-system-packages")
		assert.Contains(t, calls[2], "--ignore-installed")
		assert.NotContains(t, calls[1], "--ignore-installed")
	})

	t.Run("non-root without sudo or a writable site fails without trying pip", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{externallyManaged: true}, nonRoot: true})
		require.Error(t, err)
		assert.Empty(t, calls, "pip cannot install there, so it must not run")
		assert.Contains(t, out, "passwordless sudo is not available")
		assert.Contains(t, out, finalError)
	})

	t.Run("a different python3 on PATH also prepares the system interpreter", func(t *testing.T) {
		// actions/setup-python on ubuntu-24.04-arm: a user-owned toolcache
		// python3 first on PATH, and a system python3 with Ubuntu's
		// python3-jsonschema 4.10.3.
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython:   fakeInterpreter{writable: true},
			systemPython: &fakeInterpreter{systemVersion: "4.10.3", externallyManaged: true, distroInstalled: true},
			nonRoot:      true,
			hasSudo:      true,
		})
		require.NoError(t, err)
		require.Len(t, calls, 4)
		assert.True(t, strings.HasPrefix(calls[0], "path "), "PATH python3 installs directly: %q", calls[0])
		allVia(t, calls[1:], "sudo system ")
		assert.Contains(t, calls[3], "--ignore-installed")
	})

	t.Run("a venv python3 linked to the system binary still prepares the system interpreter", func(t *testing.T) {
		// A venv's python3 is a symlink to /usr/bin/python3, but each has its
		// own site-packages, so the same binary must not count as done.
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython:        fakeInterpreter{writable: true},
			systemPython:      &fakeInterpreter{systemVersion: "4.10.3", externallyManaged: true, distroInstalled: true},
			systemLinksToPath: true,
			nonRoot:           true,
			hasSudo:           true,
		})
		require.NoError(t, err)
		require.Len(t, calls, 4)
		assert.True(t, strings.HasPrefix(calls[0], "path "), "PATH python3 installs directly: %q", calls[0])
		allVia(t, calls[1:], "sudo system ")
	})

	t.Run("a system interpreter that already imports jsonschema is left alone", func(t *testing.T) {
		calls, _, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython:   fakeInterpreter{writable: true},
			systemPython: &fakeInterpreter{systemVersion: "4.19.2"},
			nonRoot:      true,
			hasSudo:      true,
		})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		allVia(t, calls, "path ")
	})

	t.Run("a failing system interpreter only warns", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython:   fakeInterpreter{writable: true},
			systemPython: &fakeInterpreter{pipBroken: true},
			nonRoot:      true,
			hasSudo:      true,
		})
		require.NoError(t, err)
		require.Len(t, calls, 4)
		assert.NotContains(t, out, "::error::")
		assert.Contains(t, out, "::warning::jsonschema>=4.18.0 is not importable by ")
	})

	t.Run("a system interpreter without sudo access only warns, without trying pip", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython:   fakeInterpreter{writable: true},
			systemPython: &fakeInterpreter{},
			nonRoot:      true,
		})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		allVia(t, calls, "path ")
		assert.NotContains(t, out, "::error::")
		assert.Contains(t, out, "::warning::jsonschema>=4.18.0 is not importable by ")
	})

	t.Run("a system interpreter without pip is skipped quietly", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython:   fakeInterpreter{writable: true},
			systemPython: &fakeInterpreter{noPip: true},
		})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		allVia(t, calls, "path ")
		assert.NotContains(t, out, "::warning::")
		assert.Contains(t, out, "has no pip; skipping it")
	})

	t.Run("the PATH python3 listed as a system interpreter is handled once", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython:         fakeInterpreter{externallyManaged: true},
			systemIsPathPython: true,
			nonRoot:            true,
			hasSudo:            true,
		})
		require.NoError(t, err)
		require.Len(t, calls, 2)
		allVia(t, calls, "sudo path ")
		assert.NotContains(t, out, "skipping install", "the PATH python3 must not be probed a second time")
	})

	t.Run("two jobs installing at once on one machine both succeed", func(t *testing.T) {
		// Runners on one VM share the system Python. Without the lock both
		// jobs install, and one job's install removes the jsonschema the
		// other is checking.
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("flock is not installed on this host")
		}
		newCmd, pipCalls := setupInstallValidationDeps(t, step.Run, validationDepsEnv{
			pathPython: fakeInterpreter{externallyManaged: true, distroInstalled: true, slowInstall: true},
			nonRoot:    true,
			hasSudo:    true,
		})
		first, second := newCmd(), newCmd()
		var firstOut, secondOut strings.Builder
		first.Stdout, first.Stderr = &firstOut, &firstOut
		second.Stdout, second.Stderr = &secondOut, &secondOut
		require.NoError(t, first.Start())
		require.NoError(t, second.Start())
		firstErr, secondErr := first.Wait(), second.Wait()
		require.NoError(t, firstErr, firstOut.String())
		require.NoError(t, secondErr, secondOut.String())
		calls := pipCalls()
		require.Len(t, calls, 3, "only one job installs; the other waits and skips")
		allVia(t, calls, "sudo path ")
		assert.Contains(t, firstOut.String()+secondOut.String(), "after waiting for the install lock, skipping install")
	})

	t.Run("without flock the step installs without the lock", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{externallyManaged: true}, noFlock: true})
		require.NoError(t, err)
		require.Len(t, calls, 2)
		assert.Contains(t, out, "flock is not available")
	})

	t.Run("without flock a pip that always fails still fails the step", func(t *testing.T) {
		calls, out, err := runInstallValidationDeps(t, step.Run, validationDepsEnv{pathPython: fakeInterpreter{pipBroken: true}, noFlock: true})
		require.Error(t, err)
		require.Len(t, calls, 3)
		assert.Contains(t, out, finalError)
	})

	t.Run("the lock is a directory opened read-only without creating anything", func(t *testing.T) {
		// A lock file made by one user cannot be reopened for writing by
		// another under fs.protected_regular, so the step locks a directory,
		// which any user can open read-only. Make the directory unwritable
		// to the opener to show the open does not need write access.
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("flock is not installed on this host")
		}
		lockDir := filepath.Join(t.TempDir(), "install.lock")
		require.NoError(t, os.Mkdir(lockDir, 0o755))
		require.NoError(t, os.Chmod(lockDir, 0o555))
		script := strings.Replace(step.Run, "install_lock=/tmp/fullsend-jsonschema-install.lock",
			"install_lock=/tmp/fullsend-jsonschema-install.lock\ninstall_lock="+lockDir, 1)
		calls, out, err := runInstallValidationDeps(t, script, validationDepsEnv{})
		require.NoError(t, err, out)
		require.Len(t, calls, 1)
		assert.NotContains(t, out, "without the install lock")
		entries, err := os.ReadDir(lockDir)
		require.NoError(t, err)
		assert.Empty(t, entries, "taking the lock must not create files in the lock directory")
	})

	t.Run("an unopenable lock falls back to installing without the lock", func(t *testing.T) {
		script := strings.Replace(step.Run, "install_lock=/tmp/fullsend-jsonschema-install.lock",
			"install_lock=/tmp/fullsend-jsonschema-install.lock\ninstall_lock=/nonexistent/dir/install.lock", 1)
		calls, out, err := runInstallValidationDeps(t, script, validationDepsEnv{})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		assert.Contains(t, out, "installing jsonschema without the install lock")
	})

	t.Run("a FIFO at the lock path cannot hang the step", func(t *testing.T) {
		// /tmp is world-writable, so another user can plant a FIFO at the
		// lock path. A blocking open of it would stall the step before any
		// lock timeout applies.
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("flock is not installed on this host")
		}
		fifo := filepath.Join(t.TempDir(), "install.lock")
		require.NoError(t, syscall.Mkfifo(fifo, 0o666))
		script := strings.Replace(step.Run, "install_lock=/tmp/fullsend-jsonschema-install.lock",
			"install_lock=/tmp/fullsend-jsonschema-install.lock\ninstall_lock="+fifo, 1)
		type result struct {
			calls []string
			out   string
			err   error
		}
		done := make(chan result, 1)
		go func() {
			calls, out, err := runInstallValidationDeps(t, script, validationDepsEnv{})
			done <- result{calls, out, err}
		}()
		select {
		case r := <-done:
			require.NoError(t, r.err, r.out)
			require.Len(t, r.calls, 1)
			assert.Contains(t, r.out, "as a directory; installing jsonschema without the install lock")
		case <-time.After(60 * time.Second):
			t.Fatal("the step hung on a FIFO at the lock path")
		}
	})
}
