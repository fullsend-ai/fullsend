# CI run artifact handoff v1

This contract applies to the GitHub Action, the GitLab scaffold, and custom
wrappers that use `fullsend run` and `fullsend prepare-artifacts` together.

1. Check that `fullsend prepare-artifacts --help` succeeds and lists
   `--scan-snapshot-dir`. If it does not, warn and skip the upload, even at
   `metadata`. Do not retry without the flag or change the agent's exit status.
2. Allocate a fresh private handoff directory for each invocation, separate
   from the live output and staging directories. Give `fullsend run` its path
   in `FULLSEND_ARTIFACT_SCAN_SNAPSHOT_DIR`. The runner records the current run's
   identity there and captures eligible output after the scan and before any
   post-script. Wrappers should not create or edit the identity or snapshot.
3. Pass the same path to `fullsend prepare-artifacts --scan-snapshot-dir`.
   Upload only `--artifact-dir` after successful preparation, using the level
   printed on stdout rather than the requested level. Never upload on a
   preparation error or a `none` result. Clean up the handoff even on failure.

| Requested level | With current-run identity | Without current-run identity |
| --- | --- | --- |
| `all` | Stage the captured snapshot as `all` if available; otherwise stage filtered, live metadata for that run as `metadata`. | Fail; no upload. |
| `metadata` | Stage filtered, live metadata for that run. A capture is not required. | Fail; no upload. |
| `none` | Skip upload. | Skip upload. |

An explicitly empty flag supplies no identity. Omitting the flag altogether
selects manual staging from eligible live output across runs; it is not a CI
compatibility fallback. Invalid overlap between paths can prevent safe cleanup,
so a failed preparation is not a guarantee that the staging directory is empty.

Full copies omit symlinks and temporary download files. The snapshot excludes
writes made after capture, such as final telemetry, later eval measurements,
and post-script additions. Both `all` and `metadata` refuse eligible files over
256 MiB each, including in manual staging. See the
[artifact configuration reference](../../../reference/config-reference.md#artifacts)
for the metadata allowlist and filters.

Upgrade the wrapper and CLI together to a CLI release with the flag. Re-sync
the GitLab scaffold when upgrading. Rolling back only the CLI pin can disable
uploads; rolling back both components can restore live-output uploads. Check
what the older pair stages before re-enabling uploads. See the
[upgrade guide](../../../guides/user/run-artifacts-and-private-data.md#upgrading-cli-compatibility).
