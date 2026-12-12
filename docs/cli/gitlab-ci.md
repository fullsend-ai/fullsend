---
sidebar_label: fullsend gitlab-ci
---

# fullsend gitlab-ci

Helper commands for the fullsend GitLab CI jobs. They are hidden from
`fullsend --help` because the jobs, not people, run them.

## fullsend gitlab-ci write-scripts

Write the scripts that the GitLab control jobs (the poll job and the webhook
dispatcher job) source to a new directory. The scripts come from the GitLab
scaffold embedded in the `fullsend` binary, so the job does not need a checkout
of the repository to get them.

A future release changes the GitLab control job templates to run this command
instead of checking out the repository. In this release the templates are
unchanged and still source the scripts from the checkout.

### Usage

```bash
fullsend gitlab-ci write-scripts --fullsend-version <version> [--out <dir>]
```

### Flags

| Flag | Description |
|------|-------------|
| `--fullsend-version` | Required. The fullsend CLI version that `install-fullsend-cli.sh` installs, such as `v0.60.0`, `latest`, or a commit SHA. It is filled in for the `__FULLSEND_VERSION__` placeholder, as `fullsend repos install` does. It must start with a letter or digit, contain only letters, digits, `.`, `_`, `+`, and `-`, and be at most 128 characters |
| `--out` | Directory to create. It must not already exist, as a directory, file, or symlink, and its parent must exist. Defaults to a new temporary directory |

### What it does

1. Checks `--fullsend-version`. It must match
   `^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`, the rule `fullsend repos install`
   applies to the pinned version in a committed `install-fullsend-cli.sh`, so
   it cannot add shell syntax to the script. The placeholder itself is
   refused.
2. Fills the version in to the embedded scripts. If a script contains any
   other placeholder of the form `__NAME__`, the command stops without writing
   anything.
3. Creates the directory with mode `0700`, then writes these scripts, each
   with mode `0500`, whatever the umask:
   - `install-fullsend-cli.sh`
   - `pin-ci-job-identity.sh`
   - `run-dispatcher-job.sh`
   - `run-poll-job.sh`
   - `select-gitlab-role-token.sh`
   - `trust-ci-server-ca.sh`

   The agent job's scripts, `run-agent-job.sh` and `checkout-mr-source.sh`,
   are not written.
4. Prints the absolute path of the directory and a newline on stdout, and
   nothing else, so a job can capture it.

If a step fails after the directory is created, the command removes the
scripts it wrote and the directory, and prints nothing on stdout.

### Examples

```bash
# Write the scripts to a new temporary directory
dir="$(fullsend gitlab-ci write-scripts --fullsend-version v0.60.0)"
. "${dir}/install-fullsend-cli.sh"

# Write the scripts to a directory that does not exist yet
fullsend gitlab-ci write-scripts --fullsend-version latest --out ./control-scripts
```
