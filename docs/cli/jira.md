---
sidebar_label: fullsend jira
---

# fullsend jira

Configure fullsend's Jira integration on Jira projects, for the [Jira gateway](../guides/user/jira-integration.md) (secretless Jira access from the sandbox). These commands are run by a Jira project manager on their own projects; they need no GitHub access.

The gateway decides which repositories a Jira project serves by harvesting the project's `fullsend.grants` entity property: a JSON object keyed by repository, so a project can grant many repositories, each at its own level. The `grant` commands manage that property. The `service-account` commands manage the gateway service account's membership in the project's Developers role, which is what lets the gateway see and act on the project.

A grants property holding two repositories looks like this:

```json
{
  "org1/repo1": {
    "level": "read",
    "repository_id": "123456789",
    "repository_owner_id": "987654321"
  },
  "org2/repo2": {
    "level": "write",
    "repository_id": "987654321",
    "repository_owner_id": "123456789"
  }
}
```

## Commands

| Command | Description |
|---------|-------------|
| `fullsend jira grant add <project-key>` | Grant a repository access to a Jira project |
| `fullsend jira grant show <project-key>` | Show a Jira project's grants |
| `fullsend jira grant remove <project-key>` | Remove one repository's grant from a Jira project |
| `fullsend jira service-account add <project-key>` | Add the gateway service account to a Jira project's Developers role |
| `fullsend jira service-account remove <project-key>` | Remove the gateway service account from a Jira project's Developers role |

## Connection and credentials

The Jira site comes from the required `--jira-url` flag (e.g. `https://acme.atlassian.net`); the commands read no config file and need no `.fullsend` directory. The credentials come from the same environment variables the other Jira commands use:

- `FULLSEND_JIRA_TOKEN` (plus `FULLSEND_JIRA_EMAIL` for a bot user), or
- `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` for a service account's OAuth 2.0 client credentials.

Writing or deleting project properties and project role membership requires the **Administer Projects** permission on the target project, so the account behind those credentials must be a project administrator.

## `jira grant add`

Adds a repository's grant to the `fullsend.grants` property of a Jira project, merging with the repositories it already grants:

```bash
export FULLSEND_JIRA_TOKEN=<api-token>   # a project administrator's token
fullsend jira grant add PROJ \
  --jira-url https://acme.atlassian.net \
  --repository acme/widget \
  --repository-id 123456789 \
  --repository-owner-id 987654321 \
  --level read
```

The repository is named by its full identity, because the gateway matches all three values against the token a run presents:

- `--repository` — the repository as `owner/name` (the grant's key in the property)
- `--repository-id` — the repository's numeric database ID (find it in the repository's GitHub API JSON)
- `--repository-owner-id` — the owner's numeric database ID

`--level` is `read` (read-only Jira access through the gateway) or `write`.

Adding a repository the project already grants at other values is a change, and fails without `--force`; adding an identical grant again is a no-op. A property the command cannot read (a different schema's data, including the earlier single-grant schema) is overwritten only with `--force`, which discards every grant it holds.

`--dry-run` prints what would change without writing to Jira.

## `jira grant show`

Prints the project's `fullsend.grants` property as JSON and checks that it is a value the gateway harvests. The gateway silently skips a property that is not an object keyed by repository, each entry exactly a `level` of `read` or `write`, a `repository_id`, and a `repository_owner_id`; when the property fails that check, `show` prints it anyway, warns on stderr, and exits nonzero. A project with no property prints a notice and exits 0.

## `jira grant remove`

Removes one repository's grant — `--repository owner/name` (required) — from the `fullsend.grants` property; the other granted repositories are untouched, and after the gateway's next table refresh the removed repository no longer has access. Removing the last grant deletes the property. Removing an absent property, or a repository the project does not grant, is reported, not an error.

The service account's Developers role membership is unaffected; remove it with `jira service-account remove` if no grant on the project needs it.

`--dry-run` prints what would change without writing to Jira.

## `jira service-account add`

Adds the gateway's service account to a Jira project's Developers role — the membership that lets the gateway see and act on the project:

```bash
fullsend jira service-account add PROJ \
  --jira-url https://acme.atlassian.net \
  --email gateway-svc@example.com
```

The email address is resolved to a Jira account: exactly one active user must match, or the command fails (resolving an address the caller may not see — for example, without permission to browse users — fails the same way). Adding an account that is already a member is a no-op.

`--dry-run` prints what would change without writing to Jira.

## `jira service-account remove`

Removes the gateway's service account from a Jira project's Developers role, by the same email resolution as `add`. Removing an account that is not a member is a no-op. The removal is project-scoped: the service account stays a member of every other project's Developers role.

`--dry-run` prints what would change without writing to Jira.
