# Issue Commands

Read and write issue content across GitHub, GitLab, and Jira from
custom agent scripts using `fullsend issues get`,
`fullsend issues find-duplicates`,
`fullsend issues create`, `fullsend issues move`,
`fullsend issues post-comment`, `fullsend issues link`,
`fullsend issues transition`, `fullsend issues add-label`,
`fullsend issues remove-label`, and, for Jira project components,
`fullsend issues list-components`, `fullsend issues add-component`, and
`fullsend issues remove-component`, and, for typed fields,
`fullsend issues get-fields` and `fullsend issues set-fields`.

## When to use

The built-in agent pipeline handles comment posting automatically for
GitHub-sourced events and for Jira-sourced triage and code runs. Use these
commands when:

- An agent needs to **close an issue** or execute a configured Jira workflow transition.

- A custom agent needs to post results back to **Jira** or **GitLab**.
- An agent script needs to **read** issue content (title, body, labels,
  comments) and context (state, status, people, timestamps, parent, links)
  from any tracker as structured JSON, optionally bounded in size.
- A script needs to **check for an existing issue with the same title**
  before filing one, without writing JQL or provider search syntax.
- An agent needs to **post a marked comment** (findable by its hidden
  marker) on a non-GitHub tracker.
- A workflow depends on **typed issue links** in Jira (for example, a
  bug that blocks a task).
- A planning or decomposition script needs to **create** issues,
  including Jira sub-tasks under a parent issue.
- An agent needs to **move** an issue to another GitHub or GitLab
  repository, or another Jira project.
- A triage or retro script needs to **add or remove a label** on an issue
  the same way on every tracker.
- A script needs to **list a Jira project's components**, or **add or
  remove one component** on an issue without overwriting the others.
- A script has an issue's **web URL** (such as `ORIGINATING_URL`) and
  needs to act on that issue without parsing the URL or checking its host
  (see [`--from-url`](#addressing-an-issue-by-url)).
- A script needs to **read or write typed fields** of an issue, several in
  one call (for example, prioritize's Reach, Impact, Effort, Confidence,
  and RICE Score fields) without reading fullsend configuration or calling
  the tracker's REST API.

## Jira connection settings

The Jira commands take every non-secret setting from the
[`tracker.jira`](../../reference/config-reference.md#trackerjira-connection-and-polling-settings)
mapping in the config.yaml under `--fullsend-dir`. There are no Jira URL or
email flags, and no `JIRA_*` environment variables that set them:

```yaml
tracker:
  jira:
    base_url: https://myteam.atlassian.net
    project: PROJ
    # api_url: https://api.atlassian.com  # default
    allowed_targets:
      projects: [OPS]
```

- `base_url` and `project` are required. A config that only selects Jira
  (`jira: {}`) is rejected for Jira API calls.
- Requests go through the API gateway at `api_url`, which defaults to
  `https://api.atlassian.com`. Issue links in the output use `base_url`.
- `project` is the repository's primary project and the default
  `--project`.
- The site's cloud ID is looked up from `base_url` without credentials.
  Under `fullsend run`, for example in a post-script, the cloud ID in the
  `JIRA_API_URL` the run exported is reused instead, when `JIRA_BASE_URL`
  matches `base_url` and `JIRA_API_URL` is under `api_url`. These
  variables never change which site or gateway is called.
- `issues create`, `issues transition`, `issues add-label`,
  `issues remove-label`, `issues add-component`,
  `issues remove-component`, `issues set-fields`, and `issues link` may target only `project` or a project listed
  in `allowed_targets.projects`. Any other project is refused before Jira
  is called.

The same settings can be declared as a
[`connections.jira`](../../reference/config-reference.md#connections) entry
instead of `tracker.jira`. The commands read the resolved connection either
way. With `connections.jira`, the Jira entity sources on that connection
supply the default `--project`. If they scope exactly one project, that
project is the default. If they scope several projects, the default is
ambiguous and `--project` is required. Only the connection's
`allowed_targets.projects` lists the projects that `issues create`,
`issues transition`, `issues add-label`, `issues remove-label`,
`issues add-component`, `issues remove-component`, `issues set-fields`, and `issues link` may target. The default project only fills in an omitted
`--project` and grants no destination, so list it in
`allowed_targets.projects` too if it must be targetable:

```yaml
connections:
  jira:
    kind: jira
    base_url: https://myteam.atlassian.net
    allowed_targets:
      projects: [PROJ, OPS]
entity_sources:
  jira:
    projects: [PROJ]
    query: 'statusCategory != Done'
```

Only the connection named `jira` uses the `FULLSEND_JIRA_*` credentials
below. A Jira connection under another name is refused.

Credentials come only from the environment:

- `FULLSEND_JIRA_TOKEN` (required unless client credentials are set) is a
  scoped Jira API token.
- `FULLSEND_JIRA_EMAIL` (optional) is the bot user's account email. When it
  is set, the token is sent with Basic auth. When it is unset, the token is a
  service-account token sent as a Bearer token.
- `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` are a service
  account's OAuth 2.0 credential, used instead of the token and email. The
  client exchanges them for a short-lived Bearer access token. Setting them
  together with `FULLSEND_JIRA_TOKEN`, or only one of them, is an error.

`--token` is rejected with `--tracker jira`, so the token never appears on
the command line.

## Addressing an issue by URL

The commands that act on one existing issue accept `--from-url` with the
issue's web URL in place of `--tracker`, `--project`, and `--number`.
A script can pass the URL it was given (for example `ORIGINATING_URL`)
and leave URL parsing, host checks, and configuration reads to the CLI:

```bash
fullsend issues get --from-url "$ORIGINATING_URL" \
  --fullsend-dir "$FULLSEND_DIR"

fullsend issues post-comment --from-url "$ORIGINATING_URL" \
  --fullsend-dir "$FULLSEND_DIR" \
  --marker fullsend-retro --result summary.md
```

The URL's shape selects the tracker:

| Tracker | Accepted URL |
|---------|--------------|
| GitHub (github.com or Enterprise) | `https://<host>/<owner>/<repo>/issues/<number>`, or `/pull/<number>` where the command supports pull requests |
| GitLab (gitlab.com or self-managed) | `https://<host>[/<relative root>]/<group>[/<subgroup>...]/<project>/-/issues/<number>` or `/-/work_items/<number>` (the same issue), or `/-/merge_requests/<iid>` where the command supports merge requests |
| Jira | `<base_url>/browse/<PROJECT>-<number>` |

A trailing slash, a query string, and a fragment (such as a comment
anchor) are ignored. A URL with credentials, percent-encoded path
characters, or any other path is rejected with exit code `1`.

**The URL must be on the configured instance.** Before any client is
built or any request is sent, the CLI checks the URL against the instance
the command's client talks to. A URL on any other instance exits with
code `12`. That applies even when it names the same Jira key or the same
repository and number:

- **Jira:** the site in `connections.jira.base_url` (or the legacy
  `tracker.jira.base_url`), including scheme, port, and any context path.
  Requests still go through the configured `api_url` gateway; the URL
  never changes the API endpoint.
- **GitHub:** the instance the command's client uses. For `transition`,
  `add-label`, `remove-label`, `get-fields`, and `set-fields` this is the
  connection's `base_url` (selected by `--connection` for transitions and
  labels). Otherwise, and when
  that connection has no `base_url`, it is the client's environment
  fallback: `GITHUB_API_URL`, default `https://api.github.com`, which
  is `https://github.com`.
- **GitLab:** the connection's `base_url` (transitions and labels), otherwise the first
  set of `FULLSEND_GITLAB_URL`, `GITLAB_API_URL`, and `CI_SERVER_URL`,
  otherwise `https://gitlab.com`.

**Explicit flags.** `--tracker`, `--project`, and `--number` may still be
passed with `--from-url`, but they must agree with it. Project names
compare without regard to case. A contradiction exits with code `1`.
Either `--number` or `--from-url` is required. Without `--from-url`, the
commands behave exactly as before. The URL then still goes through each
command's own checks, such as `allowed_targets` for label, component,
and field changes.

**Pull and merge requests.** GitHub's issue endpoints share a pull
request's number, so `get` and `post-comment` accept a GitHub pull request
URL. GitLab addresses merge requests separately from issues, so only
`post-comment` accepts a GitLab merge request URL, and it posts a merge
request note (see
[Commenting on a GitLab merge request](#commenting-on-a-gitlab-merge-request)).
Every other command sends no request and exits with code `14` when given a
pull or merge request URL it cannot act on. A merge request IID is never
used as an issue number.

**Which commands accept it:**

| Command | `--from-url` |
|---------|--------------|
| `post-comment` | Yes, including GitHub pull requests and GitLab merge requests |
| `get` | Yes, including GitHub pull requests |
| `transition`, `add-label`, `remove-label`, `add-component`, `remove-component`, `get-fields`, `set-fields` | Yes, issues only |
| `create`, `find-duplicates`, `list-components` | No. These address a project, not an issue. Pass `--project`; an originating URL never redirects where a new issue is filed or searched |
| `link` | No. Its two endpoints are Jira keys passed as `--from` and `--to` |

## `fullsend issues get`

Reads an issue's title, body, labels, and comments from the specified
tracker and prints them as JSON.

```bash
fullsend issues get \
  --tracker github \
  --project owner/repo \
  --number 42
```

For Jira, `--project` is the project key and `--number` is the numeric
issue ID (not the human-readable key). `--project` defaults to
`tracker.jira.project`:

```bash
fullsend issues get \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 101
```

The output JSON has `number`, `title`, `body`, `url`, `labels`, and
`comments`. For Jira, it also always includes `issue_type` (for example
`"Bug"`, `"Story"`, or `"Task"`) and `components`, the names of the
issue's project components (`[]` when it has none).

To read Jira custom fields, pass their field IDs with `--fields`. The
raw value of each requested field appears under `custom_fields`. A
requested field that is unset or missing from the issue is `null`:

```bash
fullsend issues get \
  --fullsend-dir .fullsend \
  --tracker jira \
  --project PROJ \
  --number 101 \
  --fields customfield_10875,customfield_12345
```

```json
{
  "number": 101,
  "title": "Widget is broken",
  "body": "...",
  "url": "https://myteam.atlassian.net/browse/PROJ-101",
  "labels": [],
  "issue_type": "Bug",
  "components": ["Backend"],
  "custom_fields": {
    "customfield_10875": "https://github.com/acme/widgets/pull/7",
    "customfield_12345": null
  },
  "comments": []
}
```

Values keep the shape Jira returns, so select-list or user fields are
objects, not strings. GitHub and GitLab output has no `issue_type`,
`components`, or `custom_fields`. For those trackers, `--fields` prints a warning and is
otherwise ignored.

### Issue context

The output also carries the issue's context. These keys were added
alongside the ones above, which keep their meaning:

| Key | Description |
|-----|-------------|
| `key` | Jira only: the issue key as Jira reports it (for example `PROJ-101`) |
| `project` | The Jira project key Jira reports (which can differ from `--project` after a move), or the GitHub/GitLab `owner/repo` |
| `state` | `open` or `closed`. For Jira, `closed` when the status category is Done |
| `status` | The Jira workflow status name (for example `In Review`) |
| `created_at`, `updated_at` | Creation and last-update times exactly as the tracker reports them: RFC 3339 for GitHub and GitLab, Jira's own timestamp format for Jira |
| `reporter` | `{"name": …}` for the account that opened the issue: the login (GitHub), username (GitLab), or display name (Jira). Jira also reports `account_id`, the stable account ID |
| `assignees` | The assignees in the same shape; `[]` when the issue is unassigned |
| `parent` | Jira only: `{"key", "title", "url"}` of the parent (an epic or the parent of a sub-task) |
| `links` | Jira only: typed links, each with `type` (for example `Blocks`), `direction` (`outward`: this issue blocks `key`; `inward`: `key` blocks this issue), `relation` (`blocks` or `is blocked by`), `key`, `title`, and `url`. `[]` when there are none |
| `unavailable_fields` | The fields this tracker does not report. GitHub and GitLab list `issue_type`, `components`, `status`, `parent`, and `links`; Jira lists none |

A value the tracker does not report is `null`. Check
`unavailable_fields` to tell a field the tracker cannot report from one
that is simply empty: on GitHub, `"links": null` with `links` listed means
unavailable, while on Jira `"links": []` means the issue has no links.

### Bounded output and completeness

Comments are listed oldest first. By default every comment is printed in
full. To bound the output, for example before handing it to an agent:

- `--max-comments N` keeps only the newest N comments, still oldest
  first. On Jira, this holds even for an issue with more comments than
  the listing can page through: the newest N are read directly.
- `--max-body-chars N` clips the issue body to N characters.
- `--max-comment-chars N` clips each comment body to N characters.

Limits count characters, not bytes, so a multi-byte character is never
split. The output says what was left out:

| Key | Description |
|-----|-------------|
| `body_truncated` | `--max-body-chars` clipped the body |
| `comments[].truncated` | `--max-comment-chars` clipped this comment |
| `comments_total` | Comments read from the tracker |
| `comments_omitted` | Oldest comments that `--max-comments` dropped |
| `comments_complete` | `false` when the tracker's pagination cap stopped the listing before the last comment and `--max-comments` did not retrieve every comment (Jira reads up to 10,000 comments; GitHub and GitLab fail instead of returning a partial list) |
| `comments_truncated` | `true` when any comment on the issue is missing from `comments`: `comments_omitted` is above 0 or `comments_complete` is `false` |

```bash
fullsend issues get \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 101 \
  --max-comments 50 --max-body-chars 20000 --max-comment-chars 4000
```

```json
{
  "number": 101,
  "title": "Checkout times out",
  "body": "...",
  "url": "https://myteam.atlassian.net/browse/PROJ-101",
  "labels": ["retro"],
  "issue_type": "Bug",
  "components": [],
  "comments": [
    {"id": "10042", "author": "Rita", "body": "...", "created_at": "2026-01-03T09:00:00.000+0000", "truncated": false}
  ],
  "key": "PROJ-101",
  "project": "PROJ",
  "state": "open",
  "status": "In Review",
  "created_at": "2026-01-02T03:04:05.000+0000",
  "updated_at": "2026-01-03T09:00:00.000+0000",
  "reporter": {"name": "Rita", "account_id": "5b10a2844c20165700ede21g"},
  "assignees": [],
  "parent": {"key": "PROJ-90", "title": "Checkout reliability", "url": "https://myteam.atlassian.net/browse/PROJ-90"},
  "links": [
    {"type": "Blocks", "direction": "inward", "relation": "is blocked by", "key": "OPS-7", "title": "Gateway upgrade", "url": "https://myteam.atlassian.net/browse/OPS-7"}
  ],
  "unavailable_fields": [],
  "body_truncated": false,
  "comments_total": 63,
  "comments_omitted": 13,
  "comments_complete": true,
  "comments_truncated": true
}
```

### Exit codes

When Jira refuses one of the command's reads (the issue or its comments)
with HTTP 403, the command prints nothing and exits with code `12`.
That is the same permission-denied code the write commands use. Every
other failure exits with code `1`. That includes an issue that does not
exist (HTTP 404), an invalid credential (HTTP 401), a server error, and
a response that cannot be decoded. A GitHub or GitLab 403 also exits
with code `1`. This command does not check `allowed_targets`.

```bash
fullsend issues get --fullsend-dir .fullsend --tracker jira --number 101 > issue.json
case $? in
  0)  echo "read" ;;
  12) echo "permission denied" ;;
  *)  echo "failed" ;;
esac
```

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `github`, `gitlab`, or `jira` |
| `--project` | GitHub/GitLab | Project identifier: `owner/repo` (GitHub/GitLab) or project key (Jira, default: `tracker.jira.project`) |
| `--number` | Yes, unless `--from-url` | Issue number (must be a positive integer) |
| `--from-url` | No | Issue web URL used instead of `--tracker`, `--project`, and `--number`; a GitHub pull request URL is accepted. See [Addressing an issue by URL](#addressing-an-issue-by-url) |
| `--token` | No | GitHub/GitLab API token (default: env var per tracker). Rejected for Jira |
| `--fields` | Jira only | Comma-separated Jira custom field IDs (`customfield_<digits>`) to include under `custom_fields`. Repeatable. |
| `--max-comments` | No | Keep only the newest N comments, oldest first (default `0`: all) |
| `--max-body-chars` | No | Clip the issue body to N characters (default `0`: no limit) |
| `--max-comment-chars` | No | Clip each comment body to N characters (default `0`: no limit) |
| `--fullsend-dir` | Jira | Path to `.fullsend` config directory. Supplies the default `--tracker` and the [Jira connection settings](#jira-connection-settings) |

## `fullsend issues find-duplicates`

Looks in one project for issues whose title is exactly a given title,
and reports whether the search was complete. Use it before filing an
issue so a rerun does not file a duplicate. It works the same way on
GitHub, GitLab, and Jira, and searches only the project named by
`--project`, never several trackers at once.

```bash
fullsend issues find-duplicates \
  --tracker github \
  --project acme/widgets \
  --title "Retro: flaky e2e timeout in checkout"
```

```json
{
  "tracker": "github",
  "project": "acme/widgets",
  "title": "Retro: flaky e2e timeout in checkout",
  "state": "all",
  "found": true,
  "complete": true,
  "candidates_examined": 4,
  "matches": [
    {"number": 812, "title": "Retro: flaky e2e timeout in checkout", "url": "https://github.com/acme/widgets/issues/812", "state": "closed"}
  ]
}
```

For Jira, `--project` defaults to `tracker.jira.project`, and each match
also has a `key`:

```bash
fullsend issues find-duplicates \
  --fullsend-dir .fullsend \
  --tracker jira \
  --title "Retro: flaky e2e timeout in checkout" \
  --state open
```

### Matching rules

- **Exact title.** Both titles are compared after every run of white
  space is collapsed to one space and the ends are trimmed. Otherwise the
  comparison is exact, including case and punctuation: `Fix login` does
  not match `fix login` or `Fix login.`.
- **Issues only.** Pull requests and merge requests never match.
- **State.** `--state` is `open`, `closed`, or `all` (the default, so a
  closed duplicate still counts). On Jira, an issue is closed when its
  status category is Done.
- **Canonical URLs.** Each match carries the tracker's own issue URL: the
  issue page on GitHub and GitLab, and `<base_url>/browse/<key>` on Jira.

### How the search works

Callers pass only the title. Fullsend never accepts JQL or provider search
syntax. It picks up to three of the title's longest plain words, which are
words made only of letters and digits that are at least three characters
long and are not common stop words such as "the" or "and". It sends those
words to the tracker's own search as candidates:

| Tracker | Candidate search |
|---------|------------------|
| GitHub | The issue search API, limited to the repository, to issues, and to title text, with `is:open` or `is:closed` for `--state` |
| GitLab | The project issues API with `search` limited to titles (`in=title`) and `state` |
| Jira | A JQL search of the project with one `summary ~` text clause per word, and `statusCategory = Done` or `!= Done` for `--state` |

Every exact match contains those words, so the candidate search cannot
exclude one. Fullsend then compares each candidate's title itself.
Words joined to punctuation, such as `post-retro.sh` or `fix:`, are
skipped rather than split, because trackers tokenize punctuation
differently. Quotes, operators, and qualifiers in a title therefore never
reach the provider query. A title with no usable word lists every issue
in `--state`, so it is more likely to reach the candidate limit.

### Completeness and exit codes

At most `--max-candidates` candidates are read (default 1,000, at most
10,000). GitHub's search returns at most 1,000 results for one query.
`complete` is `true` only when the tracker reported that no further
candidate exists. A search stopped by the candidate limit, by GitHub's
result cap, or flagged incomplete by GitHub is not complete.

| Exit code | Meaning |
|-----------|---------|
| `0` | A match was found (`"found": true`), or the search was complete and found none (`"found": false, "complete": true`) |
| `15` | No match was found, but the search was incomplete. The JSON is still printed. The empty `matches` proves nothing |
| `1` | The search failed (credentials, network, or provider error). Nothing is printed on stdout |
| `14` | The tracker client cannot search issues by title |

A failed or incomplete search can never look like "no duplicate":

```bash
if out=$(fullsend issues find-duplicates --tracker gitlab \
    --project group/app --title "$title"); then
  existing=$(jq -r '.matches[0].url // empty' <<<"$out")
  if [[ -n "$existing" ]]; then
    echo "Already filed: $existing"
  else
    : # complete search, no match: safe to create
  fi
else
  echo "Duplicate check failed or was incomplete; not creating" >&2
fi
```

### Search index delay

Tracker search indexes lag recent writes. An issue created seconds ago can
be missing even from a complete search. A script that creates several
issues in one run, or retries a create, must also remember the titles it
created earlier in that run and check them first. The search alone does
not prevent every duplicate.

### Connections and credentials

`find-duplicates` selects its connection the same way as
[`issues create`](#fullsend-issues-create), so a check before a create
reads the instance the create writes to. `--connection` selects a named
connection of the `--tracker` kind, whose `base_url` selects the GitHub or
GitLab instance. Without it, the connection named after the tracker is
used. Jira uses `connections.jira` (or the legacy `tracker.jira`), its API
gateway and cloud ID check, and the `FULLSEND_JIRA_*` credentials (see
[Jira connection settings](#jira-connection-settings)). The lookup is
read-only, so `allowed_targets` does not restrict it.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `github`, `gitlab`, or `jira` |
| `--project` | GitHub/GitLab | `owner/repo` (GitHub), the full project path (GitLab), or the project key (Jira, default: `tracker.jira.project`) |
| `--title` | Yes | The title to look for |
| `--state` | No | `open`, `closed`, or `all` (default `all`) |
| `--max-candidates` | No | Most candidate issues to read, 1 to 10,000 (default 1,000). A search cut short is reported incomplete (exit code `15` without a match) |
| `--connection` | No | Named connection whose `base_url` applies. Its kind must match `--tracker`. Default: the connection named after `--tracker` |
| `--token` | No | GitHub/GitLab API token (default: env var per tracker). Rejected for Jira |
| `--fullsend-dir` | Jira | Path to `.fullsend` config directory. Supplies the default `--tracker`, the connections, and the [Jira connection settings](#jira-connection-settings) |

## `fullsend issues create`

### Prerequisites

You need permission to create issues in the target project and a tracker
API token. For GitHub or GitLab, pass the project as `owner/repo` and supply
the token with `--token` or the relevant
[environment variable](#environment-variables). For Jira, configure the
[Jira connection settings](#jira-connection-settings), set
`FULLSEND_JIRA_TOKEN` (or the OAuth client credentials), and pass
`--fullsend-dir`. `--project` defaults to
`tracker.jira.project`. Jira also requires an issue type;
use the issue type's name or ID with `--type`.
Every destination must be allowed by the selected connection's
[`allowed_targets`](#allowed-destinations).

Creates a new issue and prints its number, URL, and (for Jira) key as
JSON:

```json
{
  "number": 43,
  "key": "PROJ-43",
  "title": "Sub-task title",
  "url": "https://myteam.atlassian.net/browse/PROJ-43"
}
```

`key` is only present for Jira. `--body` is the issue description as
Markdown, or `-` to read it from stdin (capped at 2 MiB). Fullsend caps
Jira issue descriptions at 32 KiB of Markdown — the limit its
Markdown-to-ADF conversion enforces, not a verified Jira Cloud limit —
whether supplied directly or through stdin. Fullsend converts that
Markdown to Atlassian Document Format (ADF), Jira's structured format
for rich text. Whitespace-only
`--body` input (including whitespace read from stdin) is treated as empty
and omitted from the Jira request rather than triggering an ADF conversion
error.

```bash
fullsend issues create \
  --tracker github \
  --project owner/repo \
  --title "Widget is broken" \
  --body "Steps to reproduce..."
```

For Jira, `--type` is required. `--parent` creates the issue under a
parent issue, which is how Jira sub-tasks are created:

```bash
cat plan.md | fullsend issues create \
  --fullsend-dir .fullsend \
  --tracker jira \
  --type 10003 \
  --parent PROJ-42 \
  --title "Sub-task title" \
  --body -
```

`--type` and `--parent` are only implemented for Jira so far. GitHub
and GitLab have their own equivalents (GitHub issue types and
sub-issues, GitLab `issue_type`), but they are not wired up yet.
Passing either flag with `--tracker github` or `--tracker gitlab` is
an error rather than being silently ignored.

### Allowed destinations

`issues create`, `issues move`, `issues transition`, `issues post-comment`,
`issues add-label`, and `issues remove-label` check the destination
(`--project` or `--target`)
against the selected connection's `allowed_targets` before they build a
tracker client or send any request. A denied destination makes no call to
the tracker. `issues move` checks its `--source` repository or project
the same way. The settings are read from
the `config.yaml` under `--fullsend-dir` and the `config.base.yaml` it
layers over. A connection declared under
[`connections`](../../reference/config-reference.md#connections), a legacy
[`tracker.<provider>`](../../reference/config-reference.md#tracker) block,
and a value inherited from the base layer all behave the same.

- **Connection selection.** `--connection <name>` selects a named
  connection. Its kind must match `--tracker`. Without the flag, the
  connection named after the tracker is used (`connections.github`,
  `connections.gitlab`, or `connections.jira`, or the matching legacy
  `tracker` block). An unknown name or a kind mismatch is an ordinary
  error. Only `connections.jira` carries the Jira credentials, so Jira
  accepts no other connection name.
- **GitHub.** A repository listed in `allowed_targets.repos` or owned by
  an organization in `allowed_targets.orgs` is allowed.
- **GitLab.** A project listed in `allowed_targets.repos` is allowed, and
  so is any project in a group in `allowed_targets.groups` or one of its
  subgroups. Groups match whole path segments, so `grp` admits
  `grp/sub/project` but not `grp-other/project`.
- **Jira.** A project key listed in `allowed_targets.projects` is
  allowed, in any letter case.
- **Source repository.** For GitHub and GitLab, the repository the command
  runs for is always allowed without an entry. It is read from
  `GITHUB_REPOSITORY` (GitHub) or `CI_PROJECT_PATH` (GitLab). When the
  instance the client talks to is not the runner's (`GITHUB_SERVER_URL`,
  or `CI_SERVER_URL`), no source repository applies. That instance is the
  connection's `base_url`, or, when it is omitted, the one named by the
  `GITHUB_API_URL` or GitLab URL environment fallbacks. An unset
  `CI_SERVER_URL` on GitLab leaves the runner's instance unknown, so no
  source repository applies.
- **No connection.** Without `--fullsend-dir` or a connection for the
  tracker, GitHub and GitLab allow only the source repository.

GitHub and GitLab paths are compared without regard to letter case. The
selected connection's `base_url` also selects the GitHub or GitLab
instance the client talks to. Without it, the `GITHUB_API_URL` or
GitLab URL environment fallbacks apply.

```yaml
connections:
  github:
    kind: github
    allowed_targets:
      orgs: [acme]
      repos: [fullsend-ai/fullsend]
  upstream:
    kind: github
    base_url: https://github.example.com
    allowed_targets:
      orgs: [corp]
```

```bash
fullsend issues create \
  --fullsend-dir .fullsend \
  --tracker github \
  --connection upstream \
  --project corp/app \
  --title "Follow-up"
```

#### Denied destinations

A denied destination fails with exit code `12`, whether `allowed_targets`
refused it before any request or the tracker refused the create with
HTTP 403 (for example, because the token has no access). The message
explains which of the two happened. Every other failure exits with
code `1`. This includes a malformed `--project`, missing credentials, a
repository the tracker reports as not found, and API and network errors.
Scripts can branch on the exit code instead of parsing the message:

```bash
if fullsend issues create --fullsend-dir .fullsend --tracker github \
    --project acme/widgets --title "Follow-up" > issue.json; then
  echo "created"
elif [ $? -eq 12 ]; then
  echo "destination not allowed"
fi
```

[`fullsend issues transition`](#fullsend-issues-transition),
[`fullsend issues post-comment`](#fullsend-issues-post-comment), and
[`fullsend issues add-label` and `remove-label`](#fullsend-issues-add-label-and-remove-label)
apply the full allowed-destinations check and exit code to the issue's
project.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `github`, `gitlab`, or `jira` |
| `--project` | GitHub/GitLab | Project identifier: `owner/repo` (GitHub), the full project path (GitLab), or project key (Jira, default: `tracker.jira.project`). Must be an [allowed destination](#allowed-destinations) |
| `--connection` | No | Named connection whose `allowed_targets` and `base_url` apply. Its kind must match `--tracker` (default: the connection named after `--tracker`) |
| `--title` | Yes | Issue title |
| `--body` | No | Issue description as Markdown, or `-` to read from stdin (default: empty) |
| `--type` | Jira only (required) | Jira issue type: an all-digit value is an issue type ID (e.g. `10003`), anything else an issue type name (e.g. `Sub-task`) |
| `--parent` | Jira only | Parent issue key (e.g. `PROJ-42`) for sub-task creation |
| `--token` | No | GitHub/GitLab API token (default: env var per tracker). Rejected for Jira |
| `--fullsend-dir` | Jira; GitHub/GitLab beyond the source repository | Path to `.fullsend` config directory. Supplies the default `--tracker`, the connection's [`allowed_targets`](#allowed-destinations), and the [Jira connection settings](#jira-connection-settings) |

## `fullsend issues move`

Moves an issue to another GitHub or GitLab repository, or another Jira
project, by creating a copy at the destination and closing the source
with a cross-link (close-and-recreate). Comments and labels are not
copied. Native tracker transfers (`--method native`) are not implemented.

```bash
fullsend issues move \
  --tracker github \
  --source acme/widgets#42 \
  --target acme/gadgets \
  --fullsend-dir .fullsend
```

```bash
fullsend issues move \
  --tracker jira \
  --source PROJ-42 \
  --target OPS \
  --fullsend-dir .fullsend
```

The command prints JSON naming both sides and the method:

```json
{
  "source_project": "acme/widgets",
  "source_number": 42,
  "dest_project": "acme/gadgets",
  "dest_number": 7,
  "dest_url": "https://github.com/acme/gadgets/issues/7",
  "method": "close-and-recreate"
}
```

`--source` is `owner/repo#number` on GitHub and GitLab (GitLab uses the
full project path, including subgroups: `group/subgroup/project#12`).
On Jira it is `PROJECT-123` or `PROJECT#123`. `--target` is the
destination `owner/repo` (GitLab: the full project path) or, on Jira,
the destination project key. The source and destination must be
different repositories or Jira projects.

The destination must be an [allowed destination](#allowed-destinations).
A denied `--target` exits with status `12` and does not create, comment,
or close anything. The source is checked the same way, because the move
edits, comments on, and closes it. On GitHub and GitLab, the `--source`
repository must be allowed by the connection's `allowed_targets` (the
source repository, `$GITHUB_REPOSITORY` or `$CI_PROJECT_PATH`, is always
allowed). This check runs before any request is sent, including with
`--dry-run`. Before any write, the source issue is read and the
repository it currently lives in must be allowed too. That repository
can differ from `--source` after a repository rename or an issue
transfer. If the new location is allowed, the move uses its current name
and issue number. GitLab can report the same issue as `/-/issues/12` or
`/-/work_items/12`. The second read must confirm the authorized project
and issue number. The command exits `12` without writing if the location
changes between reads, or if either read returns a missing or unusable
location or HTTP 403.

On Jira, both the `--source` project and the
project the source issue currently lives in (Jira resolves an issue's
old keys after a move) must be in `allowed_targets.projects`, otherwise
the command exits `12` before any write. A Jira source that already
lives in the destination project is refused. A tracker 403 while
creating the destination also exits `12`. Failures after the
destination exists (comment or close) are ordinary errors, not exit
`12`.

A private issue is not moved into a public repository. A GitLab
confidential issue is refused, because destination create cannot
preserve confidentiality. A GitHub pull request number is refused. A
Jira sub-task is refused, because destination create requires a parent
in the destination project. A Jira issue with a security level is
refused, because destination create cannot preserve it. The destination
Jira issue uses the source issue type when it is set, otherwise `Task`.
Closing the source uses the same Done/Closed/Resolved discovery as
`fullsend issues transition --state closed`.

A recorded Jira destination is reused only while it still lives in the
`--target` project. If that issue later moved (Jira keeps the old key),
the command refuses instead of commenting on the relocated issue or
closing the source against it. For Jira, the JSON output reports the
canonical (current) `source_project` and `source_number`, even when the
command was called with an earlier key of the issue.

`--dry-run` prints the plan as JSON (`dry_run: true`, no destination
number or URL) without mutating issues.

On GitHub and GitLab, the destination issue body and a bot-authored
comment on both issues record the move with a hidden
`<!-- fullsend:move:... -->` marker. The marker is also appended to the
source issue body right after the destination is created, so a later
run can finish closing the source even if the source comment failed.
Jira renders HTML comments as visible text, so the same payload is
stored as the `fullsend.move` comment and issue entity properties;
visible comments still name the other issue by key.

Pass the canonical repository name in `--target` on GitHub and GitLab.
If the destination repository resolves to a different name (for example
after a rename), the move is refused before anything is created.

`--token` is rejected with `--tracker jira`. Jira credentials come from
`FULLSEND_JIRA_TOKEN` (and `FULLSEND_JIRA_EMAIL` for a bot user) or from
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `github`, `gitlab`, or `jira` |
| `--source` | Yes | Source issue as `owner/repo#number`, or `PROJECT-123` / `PROJECT#123` for Jira. Its repository or project must be allowed by [`allowed_targets`](#allowed-destinations) |
| `--target` | Yes | Destination repository as `owner/repo`, or Jira project key. Must be an [allowed destination](#allowed-destinations) |
| `--method` | No | `close-and-recreate` (default). `native` is not implemented |
| `--connection` | No | Named connection whose `allowed_targets` and `base_url` apply. Its kind must match `--tracker` (default: the connection named after `--tracker`) |
| `--token` | No | API token for GitHub/GitLab (default: env var per tracker). Not accepted for Jira |
| `--dry-run` | No | Print the plan as JSON without moving the issue |
| `--fullsend-dir` | GitHub/GitLab beyond the source repository; Jira | Path to `.fullsend` config directory. Supplies the default `--tracker` and the connection's [`allowed_targets`](#allowed-destinations) |

## `fullsend issues post-comment`

Posts a comment carrying a hidden marker on an issue, or on a GitLab merge
request. The command itself never edits a comment in place; when the run
that posted it completes, its status merges into that comment (one comment
per run, #9335), so the posted body gains the run's status header and a
folded run-details section. That merge happens only when the run's start
comment was posted and this comment is an eligible result; otherwise
(suppressed start comment, later activity pushing past the start with no
result posted, or a review run whose review comment never posted)
completion appears as its own comment. There are no collapsed "Previous
run" sections — the thread itself is
the history. For GitHub and GitLab, the marker is embedded as an invisible
HTML comment in the body. For Jira, the marker is stored as a comment
entity property (Jira has no HTML comments, so a body-embedded marker
would be visible to users).

In CI, a body posted on GitHub or GitLab keeps the plain marker
byte-for-byte on its first line and carries a second hidden marker line
beside it naming the CI run — `<!-- fullsend:triage-run:42 -->` beside
`<!-- fullsend:triage-agent -->` for the triage agent in CI run 42.
Outside CI, and for results posted by older CLIs, the plain marker alone
is what the body carries, so a consumer matching the plain literal keeps
finding every comment. On Jira the property instead holds the
run-scoped form of the marker in CI (see
[Jira marker storage](#jira-marker-storage)); a consumer matching
markers by exact equality should match the marker's base form there —
or parse the scope off any run-scoped value — rather than the exact CI
value:

```bash
# finds the plain form and every run-scoped form of the marker
grep -E '<!-- fullsend:triage-agent( -->|:[a-zA-Z0-9_-]+ -->)'
```

On GitHub, when you post with one of these agent result markers, your
identity's earlier comments with the same marker are minimized as
outdated. They collapse, and a reader can still expand them.

- `<!-- fullsend:review-agent -->`
- `<!-- fullsend:review-skip -->`
- `<!-- fullsend:triage-agent -->`
- `<!-- fullsend:prioritize-agent -->`
- `<!-- fullsend:risk-assessment -->`

Minimizing is best effort: if it fails, the earlier comments stay
expanded. GitLab and Jira cannot minimize comments, and other markers
never minimize anything.

```bash
echo "Triage complete. See PR #99." | fullsend issues post-comment \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 101 \
  --marker "<!-- fullsend:triage-agent -->"
```

### Allowed targets

The project (`--project`, or the project of a `--from-url`) must be an
[allowed destination](#allowed-destinations), checked against the
selected connection's `allowed_targets` before any request is sent,
exactly as for `issues create`. This includes `--connection`, nested
GitLab groups, and the implicitly allowed source repository. A merge
request is checked against its project the same way.

The command then reads the issue, pull request, or merge request once
(one read-only request, made with the name from `--project`) before it
posts or minimizes anything, and checks where it lives now:

- **Jira.** Jira keeps an issue's old keys after the issue moves to
  another project, so the project the issue now belongs to is checked
  against `allowed_targets.projects`.
- **GitHub and GitLab.** A renamed or transferred repository stays
  reachable under its old name, so the repository or project the tracker
  reports is checked against `allowed_targets`. An allowed new location is
  posted to under its new name and the number the tracker reports there.

If that location is not allowed or the tracker does not report one, the
command exits with code `12` and posts and minimizes nothing. A
`--dry-run` without `--only-if-exists` sends no request, so it skips this
read; the `allowed_targets` check still applies.

A denied target exits with code `12`, whether `allowed_targets` refused
it or the tracker refused the read, the comment listing, or the post with
HTTP 403. Every other failure exits with code `1`.

```bash
rc=0
fullsend issues post-comment --fullsend-dir .fullsend --tracker github \
  --project acme/widgets --number 42 \
  --marker "<!-- fullsend:my-agent -->" --result summary.md || rc=$?
case ${rc} in
  0) echo "posted" ;;
  12) echo "target not allowed" ;;
  *) echo "failed" ;;
esac
```

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `github`, `gitlab`, or `jira` |
| `--project` | GitHub/GitLab | Project identifier: `owner/repo` (GitHub/GitLab) or project key (Jira, default: `tracker.jira.project`). Must be an [allowed destination](#allowed-destinations) |
| `--number` | Yes, unless `--from-url` | Issue number, or merge request IID with `--merge-request` (must be a positive integer) |
| `--merge-request` | No | Post on the GitLab merge request whose IID is `--number`, not on an issue. Requires `--tracker gitlab`; implied by a GitLab merge request `--from-url`. See [Commenting on a GitLab merge request](#commenting-on-a-gitlab-merge-request) |
| `--from-url` | No | Issue web URL used instead of `--tracker`, `--project`, and `--number`; a GitHub pull request URL and a GitLab merge request URL are accepted. See [Addressing an issue by URL](#addressing-an-issue-by-url) |
| `--marker` | Yes | Marker identifying this agent's comments (e.g. `<!-- fullsend:my-agent -->`). GitHub/GitLab: hidden HTML comment in body. Jira: comment entity property. |
| `--result` | No | Path to comment body file, or `-` for stdin (default: `-`) |
| `--token` | No | GitHub/GitLab API token (default: env var per tracker). Rejected for Jira |
| `--dry-run` | No | Print what would be posted without posting anything |
| `--only-if-exists` | No | Post only when an earlier comment with this marker exists, so a run with no earlier comment posts nothing. Use it for an all-clear result, so it follows earlier findings at the end of the thread while a clean first run posts nothing. Only a comment whose author is exactly the identity posting matches; if that identity cannot be resolved, the command fails without posting. |
| `--connection` | No | Named connection whose `allowed_targets` and `base_url` apply. Its kind must match `--tracker` (default: the connection named after `--tracker`) |
| `--fullsend-dir` | Jira; GitHub/GitLab beyond the source repository | Path to `.fullsend` config directory. Supplies defaults from its `config.yaml` when flags are omitted, the connection's [`allowed_targets`](#allowed-destinations), and the [Jira connection settings](#jira-connection-settings) |

### Commenting on a GitLab merge request

GitLab keeps merge request notes apart from issue notes, and an issue and
a merge request in the same project can share a number. `post-comment`
therefore posts on a merge request only when you ask for one, in either
of two ways:

```bash
# By URL: gitlab.com or self-managed, nested groups included
fullsend issues post-comment \
  --from-url "https://gitlab.example.com/platform/team/svc/-/merge_requests/42" \
  --marker fullsend-retro --result summary.md

# By project path and merge request IID
fullsend issues post-comment --tracker gitlab \
  --project platform/team/svc --number 42 --merge-request \
  --marker fullsend-retro --result summary.md
```

Without `--merge-request`, `--number` always names an issue. The command
never guesses between an issue and a merge request, and never falls back
to the issue with the same number.

The note goes to the merge request notes endpoint of the GitLab instance
the client uses: the selected connection's `base_url`, otherwise the first
set of `FULLSEND_GITLAB_URL`, `GITLAB_API_URL`, and `CI_SERVER_URL`,
otherwise `https://gitlab.com`. The token is `--token` or `GITLAB_TOKEN`.
The merge request's project must be an
[allowed destination](#allowed-targets), and the merge request is read once
before the note is posted, as described above. A merge request URL goes through the
same instance check as an issue URL (scheme, host, port, and relative URL
root; otherwise exit code `12`).

The marker, `--only-if-exists`, and `--dry-run` work as they do on an
issue. Each run appends a new note with the marker embedded as a hidden
HTML comment. `--only-if-exists` looks only at notes on the merge request
itself, not on an issue with the same number. GitLab cannot minimize
notes, so earlier notes stay visible.

These targets fail before anything is written:

- `--merge-request` with `--tracker github` or `--tracker jira` exits with
  code `14`. A GitHub pull request needs no flag, because GitHub's issue
  endpoints share its number.
- `--merge-request` with a `--from-url` that is not a GitLab merge request
  URL exits with code `1`.
- `--project` or `--number` that contradicts a merge request URL exits
  with code `1`, and a project that is not a full `group/project` path
  does too.

Only `post-comment` accepts merge requests. The other `issues` commands
still reject a GitLab merge request URL with exit code `14`.

### Jira marker storage

For `--tracker jira`, the `--marker` value is stored as an invisible
comment entity property rather than embedded in the visible comment
body. Jira's ADF format has no HTML comment equivalent, so
body-embedded markers would be visible to users. Because the marker
lives in a property, character restrictions do not apply — any
characters valid in the `--marker` flag are fine for Jira.

In CI the property holds the run-scoped form of the marker —
`<!-- fullsend:triage-agent:42 -->` for the triage agent in run 42 —
while outside CI, and for results posted by older CLIs, it holds the
plain base form (`<!-- fullsend:triage-agent -->`), exactly as the
`--marker` flag spells it. One property carries one value, and the
visible Jira body cannot hold a separate run marker line, so the scope
rides in the property itself. Fullsend's own lookups match the plain
base and every scoped form of a marker, but an external consumer that
matches the property by exact equality must match the base form (or
parse the scope off) rather than the exact CI value, or it stops
finding CI-posted results.

## `fullsend issues link`

Creates a typed link from the `--from` issue to the `--to` issue. Only
Jira supports typed issue links; GitHub and GitLab have no first-class
equivalent, so `--tracker github` and `--tracker gitlab` fail with a
"not supported" error.

```bash
fullsend issues link \
  --fullsend-dir .fullsend \
  --tracker jira \
  --from PROJ-123 \
  --to PROJ-456 \
  --type Blocks
```

`--from` and `--to` are Jira issue keys (`PROJECT-NUMBER`); the two
issues may be in different projects. `--type` is the Jira link type
name, such as `Blocks`, `Relates`, or `Cloners`. Link type names are
instance-specific, so the CLI passes `--type` through without
validating it; an unknown name fails with Jira's error. The link is
created in the type's outward direction: the example above records that
`PROJ-123` blocks `PROJ-456`.

The projects of both `--from` and `--to` must be listed in the Jira
connection's `allowed_targets.projects`. The command checks them before it
sends any request. Jira keeps an issue's old keys after the issue moves to
another project. So the command then reads each issue once and checks the
project it belongs to now, before it creates the link. The command exits
with code `12` and creates no link when:

- `allowed_targets` does not list the project of `--from` or `--to`, or
  does not list the project either issue belongs to now.
- Jira does not report an issue's project.
- Jira refuses the read of either issue, or the request that creates the
  link, with HTTP 403.

A move that happens after those reads, before Jira creates the link,
cannot be guarded. Restrict the Jira credential's projects to the ones in
`allowed_targets` as well. Every other failure exits with code `1`.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `github`, `gitlab`, or `jira` (only `jira` supports links) |
| `--from` | Yes | Source issue key (e.g. `PROJ-123`). Its project must be listed in `allowed_targets.projects` |
| `--to` | Yes | Target issue key (e.g. `PROJ-456`). Its project must be listed in `allowed_targets.projects` |
| `--type` | Yes | Link type name (e.g. `Blocks`), passed through verbatim |
| `--token` | No | Rejected for Jira, which reads `FULLSEND_JIRA_TOKEN` or the OAuth client credentials |
| `--fullsend-dir` | Jira | Path to `.fullsend` config directory. Supplies the default `--tracker` and the [Jira connection settings](#jira-connection-settings), including the `allowed_targets.projects` list enforced for `--from` and `--to`. An HTTP 403 from Jira on a read or on linking exits `12` |

## `fullsend issues add-label` and `remove-label`

Adds a label to an issue or removes one from it, keeping the issue's
other labels. The same command works for GitHub, GitLab, and Jira.

```bash
fullsend issues add-label \
  --fullsend-dir .fullsend \
  --tracker gitlab \
  --project grp/sub/proj \
  --number 42 \
  --label needs-info

fullsend issues remove-label \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 42 \
  --label needs-info
```

Both commands are idempotent. The issue is read first. Adding a label it
already has, or removing a label it does not have, succeeds without
sending an update, so repeating a command leaves the same final state
and fires no new label event. A missing issue is an error.

- **Label definitions.** By default `add-label` creates a missing
  label: GitHub and GitLab create the label definition when the label is
  applied to an issue. With `--color` or `--description`, a missing
  GitHub or GitLab label definition is created with that metadata first.
  The metadata applies only when the label is created; an existing
  label's color and description are never changed. Jira labels are free
  text with no definition, color, or description, so Jira accepts
  `--color` and `--description` and ignores them.
- **Only existing labels.** With `--only-if-exists`, `add-label` adds
  the label only when the tracker already knows it: a GitHub repository
  label (matched without regard to letter case), a GitLab project label
  or a label inherited from one of its groups (matched exactly), or a
  label already used on the Jira site (matched exactly). Jira is asked
  with its label suggestions for the labels field and, when the label is
  not among them, a JQL search for issues carrying it, so a label seen
  only on issues the token cannot browse may be missed. When the tracker
  does not know the label, the issue is left unchanged and the command
  exits with code `13`, so a script can tell a skipped add apart from
  success (`0`), a denial (`12`), and a failure (`1`).
  `--only-if-exists` cannot be combined with `--color` or
  `--description`.
- **Labels already on the issue.** When the issue already has the label
  (matched exactly), `add-label` succeeds without looking the label up
  or creating a label definition, with or without `--only-if-exists`.
- **Letter case.** GitHub label names are case-insensitive, so both
  commands match GitHub labels without regard to letter case.
  `remove-label` removes the label under the name the issue carries, and
  an exact match is preferred. GitLab and Jira labels match exactly:
  GitLab treats `Bug` and `bug` as different labels, so `add-label bug`
  on an issue that has `Bug` adds `bug`, and `remove-label bug` leaves
  `Bug` alone.
- **GitLab.** `--label` must not contain a comma, because GitLab takes
  label lists as comma-separated strings.

The issue's project must be an
[allowed destination](#allowed-destinations), checked against the
selected connection's `allowed_targets` before any request is sent,
exactly as for `issues create`. This includes `--connection`, nested
GitLab groups, and the implicitly allowed source repository. A denied
project exits with code `12`, whether `allowed_targets` refused it or
the tracker refused the change, the label lookup, or the label creation
with HTTP 403. Every other failure exits with code `1`.

```bash
rc=0
fullsend issues add-label --fullsend-dir .fullsend --tracker github \
  --project acme/widgets --number 42 --label duplicate --only-if-exists || rc=$?
case ${rc} in
  0) echo "label is on the issue" ;;
  13) echo "label does not exist; issue unchanged" ;;
  12) echo "destination not allowed" ;;
  *) echo "failed" ;;
esac
```

Jira keeps an issue's old keys after the issue moves to another project,
so a key in an allowed project can lead to an issue that now lives in a
project that is not allowed. For Jira, both commands also read the issue
(one read-only request, made with the key built from `--project`, before
the project check) and check the project it currently belongs to against
`allowed_targets` before changing any label. If that project is not
allowed, Jira does not report one, or Jira refuses the read with HTTP 403,
the command exits with code `12` and sends no update.

GitHub and GitLab keep a renamed or transferred repository reachable under
its old name. For these trackers, both commands also read the issue first
(one read-only request, made with the name from `--project`) and check the
repository or project it now lives in against `allowed_targets` before
changing any label. An allowed new location is changed under its new name
and the issue number the tracker reports there (a transferred issue can be
renumbered, so the number from `--number` is not reused).
If the new location is not allowed, the tracker does not report one, or the
tracker refuses the read with HTTP 403, the command exits with code `12`
and sends no update.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `github`, `gitlab`, or `jira` |
| `--project` | GitHub/GitLab | Project identifier: `owner/repo` (GitHub), the full project path (GitLab), or project key (Jira, default: `tracker.jira.project`). Must be an [allowed destination](#allowed-destinations) |
| `--number` | Yes, unless `--from-url` | Issue number (Jira: the issue is `PROJECT-<number>`) |
| `--from-url` | No | Issue web URL used instead of `--tracker`, `--project`, and `--number`. See [Addressing an issue by URL](#addressing-an-issue-by-url) |
| `--label` | Yes | Label name |
| `--only-if-exists` | No | `add-label` only. Add the label only if the tracker already knows it; otherwise change nothing and exit with code `13`. Cannot be combined with `--color` or `--description` |
| `--color` | No | `add-label` only. Color for a label definition the command creates: six hexadecimal digits, with or without a leading `#` (e.g. `0e8a16`). Ignored for Jira |
| `--description` | No | `add-label` only. Description for a label definition the command creates. Ignored for Jira |
| `--connection` | No | Named connection whose `allowed_targets` and `base_url` apply. Its kind must match `--tracker` (default: the connection named after `--tracker`) |
| `--token` | No | GitHub/GitLab API token (default: env var per tracker). Rejected for Jira |
| `--fullsend-dir` | Jira; GitHub/GitLab beyond the source repository | Path to `.fullsend` config directory. Supplies the default `--tracker`, the connection's [`allowed_targets`](#allowed-destinations), and the [Jira connection settings](#jira-connection-settings) |

## `fullsend issues list-components`

Prints the components defined in a Jira project as a JSON array. Each
element has `id` and `name`, and `description` when the component has
one. A project with no components prints `[]`.

```bash
fullsend issues list-components \
  --fullsend-dir .fullsend \
  --tracker jira \
  --project PROJ
```

```json
[
  {
    "id": "10000",
    "name": "Backend",
    "description": "Server-side services"
  },
  {
    "id": "10001",
    "name": "Frontend"
  }
]
```

To read the components an issue has now, use
[`fullsend issues get`](#fullsend-issues-get). Its Jira output includes
`components`.

Only Jira has project components. With `--tracker github` or
`--tracker gitlab`, the command sends no request and exits with code `14`,
so a script can tell a tracker without components apart from a failure.
Exit code `14` is distinct from `13`, which `add-label --only-if-exists`
uses for a skipped add.

When Jira refuses to list the project's components with HTTP 403, the
command prints nothing and exits with code `12`. That is the same
permission-denied code the write commands use. Every other failure
exits with code `1`. That includes a project that does not exist
(HTTP 404), an invalid credential (HTTP 401), a server error, and a
response that cannot be decoded. This command does not check
`allowed_targets`.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend. Only `jira` has components; `github` and `gitlab` exit with code `14` |
| `--project` | No | Jira project key (default: `tracker.jira.project`) |
| `--token` | No | Rejected for Jira, which reads `FULLSEND_JIRA_TOKEN` or the OAuth client credentials |
| `--fullsend-dir` | Jira | Path to `.fullsend` config directory. Supplies the default `--tracker` and the [Jira connection settings](#jira-connection-settings) |

## `fullsend issues add-component` and `remove-component`

Adds a Jira project component to an issue or removes one from it. The
issue keeps its other components.

```bash
fullsend issues add-component \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 42 \
  --component Backend

fullsend issues remove-component \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 42 \
  --component Backend
```

Both commands are idempotent. The issue is read first. Adding a component
it already has, or removing a component it does not have, succeeds without
sending an update. Repeating a command leaves the same final state. A
missing issue is an error.

- **Defined components only.** `add-component` looks the name up among
  the components of the project the issue belongs to. If that project
  does not define the component, the command fails with exit code `1` and
  changes nothing. Use
  [`list-components`](#fullsend-issues-list-components) to see the defined
  names.
- **Exact names.** Component names match exactly, including letter case.
- **Concurrent changes.** Each command sends one incremental Jira update
  for the named component. A component that someone else adds or removes
  at the same time keeps that change.

The issue's project must be listed in the Jira connection's
`allowed_targets.projects`. The command checks it before it sends any
request. Jira keeps an issue's old keys after the issue moves to another
project. So both commands check the project the issue belongs to now,
using the same read of the issue that the component change is resolved
from, before they send any update. The command exits with code `12` and
sends no update when:

- `allowed_targets` does not list `--project`, or does not list the
  project the issue belongs to now.
- Jira does not report the issue's project.
- Jira refuses the read or the change with HTTP 403.

A move that happens after that read, before Jira applies the update,
cannot be guarded. Restrict the Jira credential's writable projects to the
ones in `allowed_targets` as well.

Only Jira has project components. With `--tracker github` or
`--tracker gitlab`, both commands send no request and exit with code `14`
(not `13`, which `add-label --only-if-exists` uses for a skipped add).
They never report success for a change they cannot make. Every other
failure exits with code `1`.

The Jira account needs **Browse Projects** and **Edit Issues** on the
project.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend. Only `jira` has components; `github` and `gitlab` exit with code `14` |
| `--project` | No | Jira project key (default: `tracker.jira.project`). Must be listed in `allowed_targets.projects`. The issue is `PROJECT-<number>` |
| `--number` | Yes, unless `--from-url` | Issue number |
| `--from-url` | No | Issue web URL used instead of `--tracker`, `--project`, and `--number`. See [Addressing an issue by URL](#addressing-an-issue-by-url) |
| `--component` | Yes | Component name, matched exactly |
| `--token` | No | Rejected for Jira, which reads `FULLSEND_JIRA_TOKEN` or the OAuth client credentials |
| `--fullsend-dir` | Jira | Path to `.fullsend` config directory. Supplies the default `--tracker`, `allowed_targets`, and the [Jira connection settings](#jira-connection-settings) |

## `fullsend issues get-fields` and `set-fields`

Read or write typed fields of an issue, several fields in one call. Agents
pass each field's name, type, and value; the CLI resolves the field IDs,
the tracker's encoding, the connection, and the credentials. Agents do not
list fields, check permissions, or call the tracker's API first.
Naming every field in one command saves API round trips: the CLI reads the
field definitions and the issue once for all of them (on Jira, the edit
metadata too), and writes all Jira visible fields, GitHub issue fields,
GitHub hidden fields, GitLab visible fields, or GitLab hidden fields in one
update.

Name each field with a repeated `--field` flag. `get-fields` takes `NAME`
or `NAME:TYPE`. `set-fields` takes `NAME:TYPE=VALUE`. Quote each flag so
the shell keeps spaces. Write the type as `string/select` to require a
single-select field (see [Field contract](#field-contract)).

```bash
fullsend issues set-fields \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 42 \
  --field "RICE Score:number=12.5" \
  --field "Confidence:string/select=High"

fullsend issues get-fields \
  --fullsend-dir .fullsend \
  --tracker jira \
  --number 42 \
  --field "RICE Score" \
  --field Confidence

fullsend issues set-fields \
  --fullsend-dir .fullsend \
  --tracker gitlab \
  --project my-group/my-project \
  --number 42 \
  --field "RICE Score:number=12.5" \
  --field "Confidence:string=High"
```

On GitHub, `--project` is the repository. Add `--github-project OWNER/NUMBER`
to use the fields of a GitHub Project instead of the repository's native
issue fields:

```bash
fullsend issues set-fields \
  --fullsend-dir .fullsend \
  --tracker github \
  --project acme/widgets \
  --github-project acme/3 \
  --number 42 \
  --field "RICE Score:number=12.5" \
  --field "RICE Confidence:string=High"
```

Both commands print one JSON object whose `fields` array has one entry per
`--field`, in the order given:

```json
{
  "fields": [
    {
      "name": "RICE Score",
      "type": "number",
      "hidden": false,
      "storage": "jira-field",
      "field_id": "customfield_10875",
      "value": 12.5,
      "valid": true,
      "changed": true
    },
    {
      "name": "Confidence",
      "type": "string",
      "hidden": false,
      "storage": "jira-field",
      "field_id": "customfield_10876",
      "value": "High",
      "valid": true,
      "changed": false
    }
  ]
}
```

`changed` appears only in `set-fields` output. `value` is `null` when the
field has no value. `get-fields` sets `valid` to `false`, `value` to
`null`, and adds a `reason` when a stored value can't be shown as the
field's type. For example, the stored select option is no longer allowed,
or a hidden value was stored with another type. That affects only that
field's entry. A Jira select option is checked against the issue's edit
metadata. When the field is missing from that metadata (it is off the
issue's edit screen, or the token can't edit the issue), the option can't
be checked, so `get-fields` reports `valid` as `false` with a `reason`
rather than reporting an unchecked value as valid.

### Field contract

- **Types.** Every field is read and written as `string`, `number`, or
  `date` (`YYYY-MM-DD`). A tracker single-select field is read and written
  as a `string` that holds the option's value. `set-fields` needs a type
  for each field. Without one, `get-fields` uses the field's own type. A
  type the field cannot hold is a validation error.
- **Requiring a single select.** A single-select field and a text field
  are both read and written as `string`, so `NAME:string` accepts either.
  Write the type as `string/select`, for example
  `--field "Confidence:string/select=100% (High)"`, to require a
  single-select field (on Jira, a field of schema type `option`). The
  value is still the option's value as a string, and it must be an
  allowed option. A field that is not a single select fails with `16`
  before anything is written, even when it is named by ID. On Jira,
  `string/select` also picks the one single-select field among custom
  fields that share the name, such as a text and a select field both
  named `Confidence`. If several single-select custom fields share the
  name, the name is still ambiguous. A native Jira field still wins over
  custom fields of the same name, and fails with `16` if it is not a
  single select. `/select` needs the `string` type, and hidden fields
  cannot use it. Without `/select`, `string` behaves as before.
- **The `--field` syntax.** In `NAME:TYPE=VALUE`, the name and type come
  before the first `=`, split at the last colon, so a name may contain
  colons but not `=`. The value is everything after the first `=`, so it
  may contain `=`, colons, and commas. `TYPE` is `string`, `number`,
  `date`, or `string/select`. In `get-fields`, the text after the last
  colon is taken as the type only when it is one of these.
- **One kind of storage per call.** By default the fields are visible:
  fields the tracker shows. `--hidden` uses fullsend's hidden storage for
  every field of the call instead. A call is never a mix of the two. The
  tracker UI does not show hidden fields, and they need no administrator
  setup. The `storage` output names the storage that served each field.
  The CLI never falls back from one storage to another. A field can be
  named only once per call. Two names for the same field, such as its
  name and its ID, count as the same field.
- **Only the named fields change.** Every other field stays as it was. If a
  field already has the value, no update is sent for it and the entry
  shows `"changed": false`, so you can repeat the command safely.
  `set-fields` resolves every field and validates every value before it
  writes anything. If any field fails, the command fails, names that
  field, and writes nothing. Jira visible fields, GitHub issue fields,
  GitHub hidden fields, GitLab visible fields, and GitLab hidden fields are
  written in one request, so the change is never partly applied. Jira has
  no batch call for entity properties, and GitHub none for project fields,
  so Jira hidden fields and GitHub project fields are stored one request
  each. If one of those requests fails midway, the earlier fields stay
  written. The error says "partially applied" and names the fields already
  written and the field that failed; it keeps the exit code of the
  underlying cause. Repeat the command to finish the rest.
- **Resolution inside the operation.** The CLI looks the fields up while it
  runs the command. A visible Jira field is matched by display name, or by
  a field ID such as `customfield_10875`. A native Jira field wins over a
  custom field with the same name. A visible GitHub field is matched by
  name, or by its GraphQL node ID. A visible GitLab field is matched by
  name, or by global ID such as `gid://gitlab/Issuables::CustomField/7`.
  Exact name matches win over matches that differ only in letter case.
  When a name matches more than one custom field, the command fails as
  ambiguous. Pass the field ID instead. On Jira, a field with an explicit
  type (`NAME:TYPE`) picks the one same-named custom field that holds
  that type. For example, `Impact:number` selects the numeric `Impact`
  field when a select field is also named `Impact`. If more than one of
  them holds the type, the name is still ambiguous. If none does, the
  command fails with a type error. Both fail with `16`. A field ID
  always selects exactly that field, and its type is still checked.
  `string/select` narrows the same way, keeping only single-select
  fields.

### Storage by tracker

| Tracker | Visible field | Hidden field | Status |
|---------|---------------|--------------|--------|
| Jira | Native field, or a custom field looked up by display name | Issue entity property `fullsend.field.<name>` | Implemented |
| GitHub | Field of the GitHub Project named by `--github-project`, on the issue's item in it; without `--github-project`, a native issue field of the repository's organization | A JSON block in an HTML comment in the issue body | Implemented |
| GitLab | Work item custom field | A JSON block in an HTML comment in the issue description | Implemented |

The `storage` output is `jira-field` or `jira-entity-property` on Jira,
`github-issue-field`, `github-project-field`, or `github-issue-body` on
GitHub, and `gitlab-custom-field` or `gitlab-issue-description` on GitLab.

Rich-text Jira fields (the description, environment, and multi-line text
custom fields) need Atlassian Document Format, so these commands do not
support them. Multi-value fields are not supported either. Both cases
fail with a validation error (`16`). You can't clear a field yet, so an
empty value for a visible field also fails with `16`. Jira stores an
empty text field as unset.

On GitHub, text, number, date, and single-select fields are supported.
Multi-select, iteration, and a project's built-in fields (such as
assignees, labels, or milestone) fail with `16`, and so does an empty
value for a visible field. With `--github-project`, the issue must already
be an item of the project: the command doesn't add it, and fails with
code `1` when it is missing. The CLI reads up to 100 field definitions
and values per issue or project, and fails rather than ignoring more.

GitHub hidden fields are stored in one block at the end of the issue body
(or where the block already is):

```text
<!-- fullsend:fields {"rice":{"type":"number","value":12.5}} -->
```

GitHub doesn't render the comment, but anyone who can edit the issue body,
including its author, can read or change the block, so treat hidden values
as untrusted. `set-fields` replaces only the block and keeps the rest of
the body. GitHub has no conditional update, so if someone edits the body at
the same moment, their edit can be lost. A body with more than one block,
or a block that isn't a JSON object, fails with `16` and is not changed.

### GitLab specifics

- **Visible fields are work item custom fields.** Custom fields need
  GitLab Premium or Ultimate, version 17.11 or later. An owner of the
  top-level group creates them and enables them for the Issue type. The
  CLI reads and writes them through the GitLab GraphQL API. A field that
  is missing, inactive, or not enabled for issues fails with code `15`.
  When GitLab offers no custom fields for the issue at all (for example
  on GitLab Free), the command fails with code `14`.
- **Types.** Text and single-select fields are read and written as
  `string`, and number fields as `number`. A single-select value must be
  the exact name of one of the field's options. The CLI writes it by
  option ID. When a stored option is no longer one of the field's options,
  `get-fields` reports `valid: false`. Multi-select fields, and any other
  custom field type, fail with code `16`. GitLab custom fields cannot be
  read or written as `date`. Hidden fields can.
- **Hidden fields** are stored in one HTML comment in the issue
  description: `<!-- fullsend:fields {...} -->`. It holds a JSON object
  keyed by field name, and each entry is `{"type": ..., "value": ...}`.
  GitLab does not show the comment in the rendered issue. A write replaces
  only that block, or appends one to the description when there is none,
  and keeps the rest of the description. The JSON escapes `<`, `>`, and
  `&`, so a value cannot end the comment early. A description with several
  blocks, or a block that is not a JSON object, fails with code `16` and is
  not rewritten.
- **Trust.** Anyone who can edit the issue description, including the
  issue's author, can change hidden values. Treat hidden values as
  untrusted input.
- **Concurrent edits.** GitLab has no conditional description update. A
  description edit made between the CLI's read and its write can be
  overwritten.

### Authorization

`set-fields` checks the issue's project against the connection's
`allowed_targets` before it sends any request. On Jira that is the `jira`
connection's `allowed_targets.projects`. On GitLab it is the `gitlab`
connection's (or legacy `tracker.gitlab` block's) `allowed_targets.repos`
and `groups`, checked like an
[`issues create` destination](#allowed-destinations). The source
repository is always allowed. It then checks the project the issue
belongs to now on the same read that resolves the change, before any
update. That project can differ from `--project` after a Jira move or a
GitLab project rename or transfer. For GitLab, the CLI writes to the work
item by the global ID that read returned. On Jira this works the same way
as [`add-component`](#fullsend-issues-add-component-and-remove-component).
`get-fields` needs no allowed target, like `issues get`.

On GitHub, `set-fields` checks the repository against the `github`
connection's `allowed_targets` (`repos` and `orgs`, plus the source
repository) before it sends any request. It checks again, on the same read
that resolves the change, with the repository the issue lives in now,
which differs after a rename or transfer. The write then goes to that
issue by its node ID. With `--github-project`, the project's owner must
own the issue's repository or be listed in `allowed_targets.orgs`.

The Jira account needs **Browse Projects**, and **Edit Issues** for
`set-fields`, on the project. The GitHub token needs read access to the
issue (and **Issues: write** for `set-fields`). Issue fields need
organization access to issue fields; project fields need **Projects** read
access (write for `set-fields`) on the project's owner. The GitLab token
(`--token` or `GITLAB_TOKEN`) needs the `read_api` scope for `get-fields`.
For `set-fields` it needs the `api` scope and a role that can edit issues
(Planner, Reporter, or higher). The connection's `base_url`, or the GitLab
URL environment fallbacks, selects the GitLab instance.

### Exit codes

| Code | Meaning |
|------|---------|
| `0` | Success |
| `12` | Denied: the project or repository is not in `allowed_targets`, the tracker does not report the issue's project or repository, the `--github-project` owner is not allowed, or the tracker refuses access (HTTP 403, a GitHub `FORBIDDEN` error, or a GitLab permission refusal) |
| `14` | Not supported: the tracker or client has no field support, or GitLab offers no custom fields for the issue |
| `15` | Field not defined: a tracker administrator must define it first. No Jira field has the name, or the field is not on the issue's edit screen; no GitHub issue field (organization administrator) or project field (project administrator) has the name; no GitLab custom field with the name is active and enabled for issues |
| `16` | Validation error: a malformed `--field`, a malformed value, a select value the field doesn't allow, a type the field can't hold, a field that is not a single select when `string/select` requires one, an ambiguous or repeated name, a value Jira or GitLab rejects, or a malformed GitHub or GitLab hidden block |
| `1` | Any other failure, such as a missing issue, a GitHub issue that is not an item of the `--github-project` project, or a network error |

The exit codes are the stable interface. The text of error messages, including
the code `14` message, can change between releases; scripts should match the
exit code, not the message.

### Compatibility

These commands, with Jira, GitHub, and GitLab support, first ship in the
release after `v0.59.0`. Agents that call them need that fullsend CLI
version or later. `fullsend issues get --fields` is unchanged.

The `string/select` type ships in the same release. A build without it
cannot enforce the constraint and fails closed instead. Its `set-fields`
rejects `string/select` as an invalid type (exit `16`) and writes
nothing. Its `get-fields` takes the whole text as the field name, so the
field is not found (exit `15`). Agents that pass `string/select` need the
first fullsend release after `v0.59.0` or later, or a development build
that includes the type.

### Flags

| Flag | Required | Description |
|------|----------|-------------|
| `--tracker` | Yes (unless config default set) | Tracker backend: `jira`, `github`, or `gitlab` |
| `--project` | No (Jira), Yes (GitHub, GitLab) | Jira project key (default: `tracker.jira.project`, or the one project of the Jira sources on `connections.jira`), GitHub `owner/repo`, or the GitLab full project path (`group/project`) |
| `--github-project` | No (GitHub only) | `OWNER/NUMBER` of a GitHub Project whose fields are the visible fields, instead of the repository's native issue fields |
| `--number` | Yes, unless `--from-url` | Issue number |
| `--from-url` | No | Issue web URL used instead of `--tracker`, `--project`, and `--number`. See [Addressing an issue by URL](#addressing-an-issue-by-url) |
| `--field` | Yes, repeatable | A field to read (`NAME` or `NAME:TYPE`) or write (`NAME:TYPE=VALUE`). `TYPE` is `string`, `number`, `date`, or `string/select` (a string that must be a single-select field). Commas in a value do not split it |
| `--hidden` | No | Use hidden storage instead of visible tracker fields, for every field of the call |
| `--token` | No | GitHub or GitLab token override (GitLab default: `GITLAB_TOKEN`). Not accepted for Jira, which reads its credentials from the environment |
| `--fullsend-dir` | No | Path to the `.fullsend` config directory. Supplies the default `--tracker`, `allowed_targets`, and the connection settings (for GitLab, the instance `base_url`) |

## `fullsend issues transition`

Close an issue through its tracker, start a Jira issue, or execute a named Jira
workflow action:

```bash
fullsend issues transition --tracker github --project owner/repo \
  --number 42 --state closed --comment "Triage complete."

fullsend issues transition --tracker github --project owner/repo \
  --number 42 --state closed --reason duplicate --comment "Duplicate of #17."

fullsend issues transition --fullsend-dir .fullsend --tracker jira \
  --project PROJ --number 42 --state started

fullsend issues transition --fullsend-dir .fullsend --tracker jira \
  --project PROJ --number 42 --transition "Review"

fullsend issues transition --fullsend-dir .fullsend --tracker jira \
  --number 42 --state closed --resolution "Fixed" --comment "Completed."
```

### Flags

Exactly one of `--state`, `--transition`, or `--status` is required:

| Flag | Meaning |
|------|---------|
| `--state closed` | Portable closure on GitHub, GitLab, and Jira. Jira selects the available transition whose destination has status category `done`. |
| `--state started` | Jira only. Selects the available transition whose destination has status category `indeterminate` (in progress). Leaves the status unchanged when the issue is already in progress or done, and still posts a requested comment. GitHub and GitLab return a not-supported error. |
| `--transition NAME` | Exact, case-sensitive Jira transition name, such as `Review`. This names an action, not its destination status. |
| `--status NAME` | Exact Jira destination status name. Requires one available transition to that status. |
| `--if-issue-type NAME_OR_ID,...` | Jira-only allowlist of issue type names or IDs. Matching is exact and surrounding whitespace is ignored. A mismatch prints `skipped: true` and a reason in the JSON result, exits 0, and leaves the issue and comments untouched. |
| `--resolution ID_OR_NAME` | Jira resolution selected from the transition's allowed values. Required when the transition requires a resolution without a default and does not offer exactly one valid allowed value (or, for `--state closed`, does not allow the site default resolution). Not accepted with `--state started`. |
| `--reason REASON` | GitHub only, with `--state closed`. Sets the GitHub close reason: `completed`, `not-planned`, or `duplicate` (sent as GitHub's `completed`, `not_planned`, or `duplicate`). See [Close reasons](#close-reasons). |
| `--comment TEXT` | Optional Markdown explanation. Jira sends it in the same request as the transition; GitHub/GitLab post it after closing. |

`--tracker`, `--project`, `--number`, `--fullsend-dir`, `--connection`,
and `--token` follow the connection and authentication rules above.
`--connection` selects a named connection whose `allowed_targets` and
`base_url` apply; its kind must match `--tracker` (default: the connection
named after `--tracker`). `--from-url` can
replace `--tracker`, `--project`, and `--number` (see
[Addressing an issue by URL](#addressing-an-issue-by-url)); a
GitHub pull request or GitLab merge request URL exits with code `14`. Jira rejects `--token`;
credentials remain in the existing environment variables. `--number` must be
positive. GitHub pull request numbers are rejected before any write. Jira requires
its connection settings in the configuration directory.

The command prints JSON with `changed`, and, where available, `transition` and
`status`. For Jira, `--state` and `--if-issue-type` also report `issue_type`
and `hierarchy_level` (`-1` sub-task, `0` standard work, `1` epic, higher above
epics) when Jira provides them. The allowlist matches type names or IDs.

Portable closure of an already closed issue returns `changed: false`,
but still posts a requested comment. `--state started` on an issue already in
progress or done also returns `changed: false` and posts a requested comment; a
start never reopens a closed issue. For Jira, supplying `--resolution` on an
already closed issue instead returns an error before posting a comment: no
transition would run to apply that resolution. Explicit named actions can run as self-transitions when the type filter is
omitted or matches. A mismatch skips before transition lookup. The command does not infer that an unavailable action
means the issue is already at the desired destination.

### Allowed targets

The issue's project must be an [allowed destination](#allowed-destinations)
of the selected connection. It is checked before a client is built or any
request is sent, on GitHub, GitLab, and Jira alike, and the
[source repository](#allowed-destinations) is allowed without an entry.

The issue's current location is checked too, before the command
transitions the issue or posts a comment. The command reads the issue once,
using the name built from `--project`:

- **Jira** keeps an issue's earlier keys after the issue moves to another
  project. The project the issue belongs to now must be in
  `allowed_targets.projects`.
- **GitHub and GitLab** keep a renamed or transferred repository reachable
  under its old name. The repository or project the issue lives in now must
  be allowed. An allowed new location is transitioned under its new name and
  the issue number the tracker reports there.

A disallowed project or location exits with code `12` and changes nothing,
not even the comment. So does a project or location the tracker does not
report, and a tracker HTTP 403 on the read. An HTTP 403 on the transition
or the comment also exits with code `12`. A GitHub or GitLab comment is sent
after the close, so the issue can already be closed in that case; the error
says so. Not-found, authentication, API, and network errors exit with
code `1`.

**Jira caveat (time-of-check to time-of-use).** The Jira read and the
transition are separate requests, and the transition addresses the issue by
the key built from `--project`. An issue moved to a disallowed project in the
short window between the two is still transitioned, because Jira keeps
answering to the earlier key. Jira offers no conditional write that would
close this window, so the check narrows it without eliminating it.

### Close reasons

On GitHub, `--reason` records why the issue was closed. The accepted values
are exactly `completed`, `not-planned` (with a hyphen), and `duplicate`; other
spellings, such as `not planned` or `not_planned`, are rejected. Without
`--reason`, the command closes the issue as before and GitHub applies its
default reason. GitHub's `duplicate` reason does not link the canonical issue,
so name it in `--comment`.

`--reason` fails with exit code 1 before any request, so neither the close nor
the comment is written, when:

- the value is not one of the accepted reasons;
- `--state closed` is not the selector (for example with `--state started`,
  `--transition`, or `--status`);
- the tracker is GitLab or Jira (a not-supported error). On Jira, use
  `--resolution` instead.

A successful close prints `{"changed":true,"status":"closed"}` and exits 0.
When the issue is already closed, nothing is closed again and its existing
close reason is kept, even if it differs from `--reason`. The command prints
`{"changed":false,"status":"closed"}`, still posts a requested comment, and
exits 0.

Jira controls allowed source states and account permissions. The account needs
issue visibility and Transition Issues permission (and permission to add a comment
when one is requested). Zero matching actions fail without a write. Multiple
actions matching `--transition` or `--status` also fail without a write.

`--state` selects by Jira status category, so no status names are configured.
When more than one available action reaches the category, the command prefers
Jira's default status names: `In Progress` for a start, and `Done`, `Closed`,
then `Resolved` for a close. If that does not leave exactly one action (none of
the names is available, or several actions reach the same name), nothing is
written, not even the comment. The command prints a skip that lists the
candidates on stdout, then exits with code 11 so that a script checking only the
exit code sees the issue was not moved. Choose one candidate with `--transition`
or `--status`. Exit code 1 still means any other error, including zero matching
transitions, and a failure to write the JSON takes precedence over code 11. A
successful transition and an already-satisfied state still exit 0. Example skip
output:

```json
{"changed":false,"skipped":true,"reason":"2 Jira transitions on \"PROJ-42\" fit lifecycle state \"started\" ...","candidates":[{"transition":"Review","status":"Review"},{"transition":"Code","status":"Coding"}],"issue_type":"Bug","hierarchy_level":0}
```

When Jira requires a resolution without a default, the command selects it
automatically only if the allowed-values list contains exactly one valid ID.
For `--state closed`, it otherwise sends the site default resolution when the
transition allows it. Otherwise, supply `--resolution`; the command never
chooses among different resolution meanings. A supplied `--comment` satisfies a required comment on the
transition screen. Jira validates other required fields against the existing
issue values. If a required field is missing, Jira rejects the transition and
the command reports the API error. Complete those fields in Jira before retrying.

A failure is nonzero. On GitHub/GitLab, a comment failure can leave the issue
closed; the error reports that partial result. When the Jira transition POST
fails before any response arrives (a response timeout or a connection reset),
the command re-reads the issue's status. If the issue now shows the
transition's target status, it counts the transition as applied. Statuses
are compared by ID, so a renamed status still matches; the name is compared
only when an ID is missing. If the target status does not show, the command
sends the transition once more. The check is skipped, and the failure
reported, when the transition has no target status or the issue already had
that status before the request, since the status cannot show whether the
request was applied. 5xx responses are not retried because the action may
have already occurred. Inspect the issue before retrying any uncertain
result; reruns can repeat comments or self-transition side effects. Normal
rejected-request handling for rate limits and expired OAuth credentials
remains in effect.

The command runs only when invoked. It does not install event handlers or
change the built-in code or triage harnesses. It updates issue lifecycle state,
not GitHub Projects fields.

## Config-based default tracker

Set a default tracker in `.fullsend/config.yaml` to avoid passing
`--tracker` on every invocation:

```yaml
tracker:
  jira:
    base_url: https://myteam.atlassian.net
    project: PROJ
```

The provider block that is present under `tracker` selects the default.
For Jira the same block also supplies the
[connection settings](#jira-connection-settings).
Without `tracker`, the one entity connection named `github`, `gitlab`, or
`jira` under `connections` selects the default. If more than one of those
connections is declared, the default is ambiguous and `--tracker` is
required.
Existing configs that use the scalar form (`tracker: jira`) must be migrated
to this form; the scalar is rejected.

Then pass `--fullsend-dir .fullsend` (or let the agent pipeline supply
it). An explicit `--tracker` flag overrides the config default. See
[Layered Config Reference](../infrastructure/layered-config-reference.md)
for how the `tracker` field resolves through the config overlay chain.

## Trust model

A comment counts as this command's own only when it carries the marker
**and** its author is exactly the identity the command posts as: the
login on GitHub and GitLab, where markers are hidden HTML comments in
the body, and the account ID (from `GET /myself`) on Jira, where
markers are comment entity properties. Display names and login shapes
are never trusted. A comment anyone else wrote with the same marker, as
body text or as a comment property on their own comment, never counts,
so it cannot gate `--only-if-exists` and it is never edited.

Every run posts a new comment, so a plain post resolves no identity.
With `--only-if-exists`, if that identity cannot be resolved after a
short retry the command fails with an error naming the cause and posts
nothing — otherwise a planted marker could decide whether the comment
is posted. To recover:

1. Rerun the command. A transient API failure clears on its own.
2. If it fails again, check that the token can read its own identity:
   `GET /user` (or the GraphQL `viewer`) on GitHub, `GET /user` on
   GitLab, `GET /myself` on Jira.

## Environment variables

| Variable | Tracker | Description |
|----------|---------|-------------|
| `GH_TOKEN` or `GITHUB_TOKEN` | GitHub | GitHub API token |
| `GITLAB_TOKEN` | GitLab | GitLab API token |
| `FULLSEND_JIRA_TOKEN` | Jira | Scoped Jira API token (required unless the OAuth client credentials are set) |
| `FULLSEND_JIRA_EMAIL` | Jira | Bot user account email. When it is set, the token is sent with Basic auth. When it is unset, the token is a service-account token sent as a Bearer token |
| `FULLSEND_JIRA_CLIENT_ID`, `FULLSEND_JIRA_CLIENT_SECRET` | Jira | A service account's OAuth 2.0 client credentials, used instead of `FULLSEND_JIRA_TOKEN` |
| `GITHUB_REPOSITORY`, `GITHUB_SERVER_URL` | GitHub | The source repository that `issues create`, `issues move`, `issues transition`, `add-label`, and `remove-label` always allow as a destination, and its instance (default `https://github.com`) |
| `CI_PROJECT_PATH`, `CI_SERVER_URL` | GitLab | The source project that `issues create`, `issues move`, `issues transition`, `add-label`, and `remove-label` always allow as a destination, and its instance |

Jira site and project settings are never read from the environment; see
[Jira connection settings](#jira-connection-settings).

## See also

- [Jira Integration](jira-integration.md) -- polling and dispatch setup
- [Bring Your Own Agent](bring-your-own-agent.md) -- adding custom agents
- [Layered Config Reference](../infrastructure/layered-config-reference.md) -- config field documentation
