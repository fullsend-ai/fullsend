---
sidebar_label: fullsend jira
---

# fullsend jira

Bootstrap a Jira project for the [Jira gateway](../guides/user/jira-integration.md) — secretless Jira API access through a proxy that queries Jira with its own service account, so a repository needs no Jira credential. These commands are run by a Jira project manager on their own projects with a temporary API token from their own account; they need no GitHub access, and they configure only the Jira side — a repository's fullsend config gains secretless Jira in a separate, later step.

The gateway decides which repositories a Jira project serves by harvesting the project's `fullsend.grants` entity property: a JSON object keyed by repository, so a project can grant many repositories, each at its own level. The `grant` commands manage that property; its key defaults to `fullsend.grants` and can be overridden with `--property-key` for a gateway deployment whose `grants_property_key` differs — any other key would write a property the gateway never reads. The `service-account` commands manage the gateway service account's membership in a project role (Developers by default), which is what lets the gateway see and act on the project.

At bootstrap, run `service-account add` before `grant add`: the gateway harvests the grants property only from projects it can browse, so a grant has no effect until the service account's role membership exists. A change — membership or grant — takes effect at the gateway's next table refresh, every 300 seconds by default (`grants_refresh_seconds` on the gateway).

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

The gateway's reader is lenient per entry: a malformed entry skips only itself, and the property's other entries still load. The commands parse the same way and preserve malformed entries verbatim — `add` merges around them, `remove` can take one out by its key, and the property is deleted only when nothing at all remains. A property the gateway skips whole (not an object, duplicate keys including case-colliding ones, invalid UTF-8, nesting past 64 levels, or over Jira's 32,768-byte cap) can only be overwritten with `grant add --force`.

## Before you begin

Collect these first. Nothing here needs a GitHub account.

| You need | Where it comes from |
|----------|---------------------|
| The **Administer Projects** permission on the Jira project | You have it as the project's administrator |
| The gateway service account's email address or Jira account ID | The gateway's operator |
| For each repository to grant: its `owner/name`, its repository ID and its owner ID | Whoever administers the repository. One command prints all three: `gh api repos/OWNER/NAME --jq '{full_name, id, owner_id: .owner.id}'` |
| The **Browse users and groups** global permission | Only if you name the service account by `--email`. Without it, use `--account-id` |

## Connection and credentials

All a project administrator needs is the fullsend CLI and a temporary API token from their own Atlassian account — not a service account or bot user, whose use here would defeat the gateway's purpose. The token is only used while configuring the project, so give it a short expiry and revoke it when the configuration is complete:

1. Create an API token in your Atlassian account's security settings (**Settings → Atlassian account → Security → API tokens**).
2. Export the token and your account's email address:

   ```bash
   export FULLSEND_JIRA_TOKEN=<your-api-token>
   export FULLSEND_JIRA_EMAIL=<your-email@example.com>
   ```

3. Add the gateway's service account to your project, so the gateway can browse it:

   ```bash
   fullsend jira service-account add PROJ \
     --jira-url https://acme.atlassian.net \
     --email gateway-svc@example.com
   ```

4. Add the grant for your repository:

   ```bash
   fullsend jira grant add PROJ \
     --jira-url https://acme.atlassian.net \
     --repository acme/widget \
     --repository-id 123456789 \
     --repository-owner-id 987654321 \
     --level read
   ```

5. Revoke the API token from step 1.

The Jira site comes from the required `--jira-url` flag (e.g. `https://acme.atlassian.net`), declared once on the `fullsend jira` group and accepted by every subcommand; the commands read no config file and need no `.fullsend` directory. This is deliberate: in a secretless deployment the repository's Jira config points at the gateway, not the Jira site — and the gateway cannot configure grants, because writing project entity properties needs the Administer Projects permission, which the gateway's service account is deliberately not given. A project manager therefore runs these commands against the real Jira site with their own credentials, at bootstrap and for every later grant change.

The token is a classic Atlassian account API token, so it is checked against your own permissions, never against OAuth scopes. The two variables go together: a token exported without `FULLSEND_JIRA_EMAIL` is refused before any request, because a classic token authenticates with its account's email address. Writing or deleting project properties and project role membership requires the **Administer Projects** permission on the target project, which your account already has as the project's administrator. Resolving `--email` on the service-account commands additionally needs the **Browse users and groups** global permission — without it, Jira returns empty search results and the command reports no matching user; naming the account with `--account-id` skips user search, so that permission is not needed then.

A `jira api: 401` or `jira api: 403` error means your account's permissions do not cover the call — **Administer Projects** for the writes, or **Browse users and groups** for `--email` resolution — or the token has expired or been revoked.

## Commands

Listed in the first-time setup order above:

| Command | Description |
| --------- | ----------- |
| `fullsend jira service-account add <project-key>` | Add the gateway service account to a Jira project role |
| `fullsend jira grant add <project-key>` | Grant a repository access to a Jira project |
| `fullsend jira grant show <project-key>` | Show a Jira project's grants |
| `fullsend jira grant remove <project-key>` | Remove one repository's grant from a Jira project |
| `fullsend jira service-account remove <project-key>` | Remove the gateway service account from a Jira project role |

## `jira grant add`

Adds a repository's grant to the `fullsend.grants` property of a Jira project, merging with the repositories it already grants:

```bash
export FULLSEND_JIRA_TOKEN=<api-token>   # your temporary API token
fullsend jira grant add PROJ \
  --jira-url https://acme.atlassian.net \
  --repository acme/widget \
  --repository-id 123456789 \
  --repository-owner-id 987654321 \
  --level read
```

The repository is named by its full identity, because the gateway matches all three values against the token a run presents:

- `--repository` — the repository as `owner/name` (the grant's key in the property)
- `--repository-id` — the repository's numeric GitHub database ID
- `--repository-owner-id` — the owner's numeric GitHub database ID

A project administrator needs no GitHub account to grant a repository: these are the repository's GitHub identity, and whoever administers the repository supplies them — one command prints all three, `gh api repos/OWNER/NAME --jq '{full_name, id, owner_id: .owner.id}'`.

`--level` is `read` (read-only Jira access through the gateway) or `write`.

Adding a repository the project already grants at other values is a change, and fails without `--force`; adding an identical grant again is a no-op. Repository names are matched case-insensitively — GitHub names are case-insensitive, so `Acme/Widget` is the repository already granted as `acme/widget`: an identical grant is a no-op, a change needs `--force` and is written under the requested spelling as a single key, never both. Malformed entries the gateway skips are preserved untouched, and a malformed entry under the granted repository's own key is replaced without `--force`, since the gateway never served it. A property the command cannot read as a map — not an object, duplicate keys, or over Jira's size cap — is overwritten only with `--force`, which discards every grant it holds.

`--dry-run` prints what would change without writing to Jira.

## `jira grant show`

Prints the project's `fullsend.grants` property as JSON and checks it the way the gateway reads it. The gateway is lenient per entry: a property that is not an object keyed by repository, that holds duplicate keys (including keys differing only in case), or that is over Jira's 32,768-byte cap is skipped whole, while a malformed entry — wrong keys, non-string values, an invalid level or ids, or a key that is not `owner/name` — skips only itself and the property's other entries still load. When either check fails, `show` prints the value anyway, warns on stderr naming what is skipped, and exits nonzero. A project with no property prints a notice and exits 0; a project the site does not have — or the account cannot see — is an error.

## `jira grant remove`

Removes one repository's grant — `--repository owner/name` (required), matched case-insensitively — from the `fullsend.grants` property; the other granted repositories are untouched, and after the gateway's next table refresh the removed repository no longer has access. A malformed entry under the repository's key is removable the same way. The property is deleted only when nothing at all remains — malformed entries are preserved, not discarded with the last grant. Removing an absent property, or a repository the project does not grant, is reported, not an error; a project the site does not have — or the account cannot see — is an error.

The service account's role membership is unaffected; remove it with `jira service-account remove` if no grant on the project needs it.

`--dry-run` reads the property and prints what would be removed, without writing to Jira — an absent property or ungranted repository is reported, not previewed as a change.

## `jira service-account add`

Adds the gateway's service account to a Jira project role — the membership that lets the gateway see and act on the project:

```bash
fullsend jira service-account add PROJ \
  --jira-url https://acme.atlassian.net \
  --email gateway-svc@example.com
```

The email address is resolved to a Jira account: exactly one active user must match, or the command fails (resolving an address the caller may not see — for example, without permission to browse users — fails the same way). The match is case-insensitive, since email addresses are. Membership in the role is checked first, so an account that is already a member is reported rather than re-added — Jira answers 400 for the duplicate add, and the command never attempts it. The check sees direct user actors only: an account already granted the role through a group is not detected, and adding it writes a direct actor — harmless, since its access already existed.

The service account can be named by account ID instead (`--account-id`), which skips the email resolution — the way out when the address is hidden from the caller or shared by several accounts. The ID is the opaque string Jira identifies the account by — like `5b10a2a3c9e99e1a2c1e6f4d`, or `557058:472c64c9-…` for an organization-managed account, to be copied whole, numeric prefix included. It is shown in the user's Jira profile URL, and printed by a `--dry-run` of this command. The two flags are mutually exclusive, and one of them is required:

```bash
fullsend jira service-account add PROJ \
  --jira-url https://acme.atlassian.net \
  --account-id 5b10a2a3c9e99e1a2c1e6f4d
```

The role is `--role`, Developers by default, matched case-insensitively; team-managed projects name their roles Administrator, Member, and Viewer instead, and a company-managed project is not guaranteed a Developers role — when the role is missing, the error lists the roles the project does have. A role is only a carrier: what authorizes the gateway is the project's permission scheme, so the role must grant the service account **Browse Projects** (without it the gateway cannot even harvest the project's grants) and, for write grants, the write permissions the gateway needs. The command cannot check the permission scheme, so verify the gateway reaches the project after adding.

`--dry-run` resolves the account — by email or account ID — and the project's role, and prints what would change, without writing to Jira.

## `jira service-account remove`

Removes the gateway's service account from a Jira project role, naming the account by `--email` or `--account-id` with the same resolution and `--role` selection as `add`. Membership in the role is checked first, so an account that is not a member is reported rather than removed. The check sees direct user actors only: when the account is not a direct member but the role has group actors, the report names the groups and says the account may still hold the role through one of them — such access must be removed in Jira, since these commands cannot remove group-granted membership. When the account is a direct member and the role is also granted to groups, the command removes the direct membership and prints the same note, so "Removed" is not read as "access revoked". The removal is project-scoped: the service account stays a member of every other project's roles.

`--dry-run` resolves the account — by email or account ID — and the project's role, and prints what would change, without writing to Jira.
