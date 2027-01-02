# CLI Internals

This guide provides implementation details for fullsend CLI internals: command structure, installation pipeline, sandbox runtime, and key source files. For running agents locally, see [Running agents locally](../user/running-agents-locally.md).

## CLI Command Tree

```
fullsend
├── admin                                    # Manage fullsend installation for a repository
│   ├── install      <owner/repo>            # Deprecated: use inference provision + github setup / repos install (GitLab)
│   └── foreign                              # Cross-org mint authorization (FULLSEND_FOREIGN_<ROLE>_REPOS)
│       ├── allow                            # Authorize a foreign org/repo to mint for a role
│       ├── list                             # List foreign caller allowlists
│       └── revoke                           # Remove a foreign caller from a role allowlist
├── mint                                     # Token mint management
│   ├── deploy                               # Deploy/update mint Cloud Function
│   ├── delete                               # Tear down mint infrastructure
│   ├── add-role       <role>                # Register role PEM + ROLE_APP_IDS entry
│   ├── remove-role    <role>                # Remove role from mint
│   ├── enroll       <owner/repo>            # Register repo in mint
│   ├── unenroll     <owner/repo>            # Remove repo from mint
│   ├── status       [org]                   # Inspect mint state and PEM health
│   │   ├── --mint-url <url>                 #   Mint service URL ($FULLSEND_MINT_URL)
│   │   ├── --project <id>                   #   GCP project ID (direct infra queries)
│   │   └── --region <region>                #   GCP region (default: us-central1)
│   └── token                                # Mint a short-lived token via OIDC
│       ├── --role <name>                    #   Agent role (triage, coder, review)
│       ├── --repos <list>                   #   Comma-separated repo names
│       ├── --level <name>                   #   Privilege level (read or write; default: write)
│       ├── --mint-url <url>                 #   Mint service URL ($FULLSEND_MINT_URL)
│       └── --audience <string>              #   OIDC audience (default: fullsend-mint)
├── journal <operation>                      # Explicit protected-host recovery journal
│   ├── initialize                           # Create only on a pre-provisioned protected branch
│   ├── read | admit | claim                  # Inspect or admit work and acquire ownership
│   ├── renew | release | update | rebind     # Fenced lease and state transitions
│   └── intent | effect | spend               # Record effects and persistent budget consumption
├── inference                                # Inference credentials (GCP Vertex, OpenAI)
│   ├── provision    <org|owner/repo|group/project> # Create WIF pool/provider for Agent Platform
│   │   ├── --forge <github|gitlab>          #   Forge whose CI identities the provider trusts (default: github)
│   │   ├── --forge-qualified-identity[=<etag>] #   Opt in to forge-qualified repo identities (GitHub repo scope only); optional etag guards a new-provider create
│   │   ├── --gitlab-project-id <id>         #   Numeric GitLab project ID (required with --forge gitlab)
│   │   └── --gitlab-url <url>               #   GitLab instance URL used as OIDC issuer (--forge gitlab only)
│   ├── deprovision  <org|owner/repo>        # Remove WIF access for org or repo
│   ├── status       <org|owner/repo>        # Check WIF health, print config
│   ├── gateway                              # Inference gateway route (ADR 0137)
│   │   └── status   <owner/repo>            # Resolved block and source, and the gateway inside Actions
│   └── openai                               # OpenAI WIF enrolment (GPT on pi or codex)
│       ├── request  <owner/repo>[,...]      # Generate the provider/mapping request for an admin
│       │   ├── --audience <string>          #   Provider audience (default: fullsend://<owner>)
│       │   ├── --project <name|id>          #   OpenAI project to bill the runs to
│       │   ├── --service-account <id>       #   Map an existing service account
│       │   ├── --ref <ref>                  #   Tighten to a ref: emits this ref + refs/pull/*
│       │   ├── --format <json|md>           #   Document format
│       │   └── --out <file>                 #   Write to a file instead of stdout
│       ├── import   [reply.json]            # Record the admin's reply in config.yaml
│       │   ├── --audience/--identity-provider-id/--service-account-id
│       │   ├── --variables                  #   Set FULLSEND_OPENAI_* repo variables instead
│       │   └── --repo <owner/repo>          #   Select from a multi-repo reply; target for --variables
│       └── status   <owner/repo>            # Resolved identifiers, and the exchange inside Actions
├── github                                   # GitHub-only configuration
│   ├── setup        <owner/repo>            # Configure fullsend (no GCP needed)
│   └── set          <owner/repo> <key> <value> # Update a config value
├── repos                                    # Manage per-repo installations via manifest
│   ├── --gitlab-token <token>               #   GitLab access token (overrides GITLAB_TOKEN)
│   ├── --verbose                            #   Show scrubbed API error text; log GitLab requests to stderr
│   ├── install      [repos...]              # Converge declared repos to repos.yaml (provision, repair drift, upgrade); positional args only filter declared entries
│   │   ├── -f, --manifest <path>            #   Path or URL to repos.yaml (default: repos.yaml; must exist)
│   │   ├── --changed-from <path>            #   Select only repos whose resolved config differs from an older repos.yaml, or that it does not declare
│   │   ├── --dry-run                        #   Preview without making changes
│   │   ├── --json                           #   Write one JSON document describing the outcome per repository to stdout (see docs/cli/repos-install.schema.json); progress goes to stderr
│   │   ├── --concurrency <int>              #   Max parallel operations (1-32, default: 4)
│   │   ├── --direct                         #   Push scaffold to default branch (skip PR)
│   │   ├── --scaffold-only                  #   Propose only workflow updates from a GitHub fork
│   │   ├── --scaffold-fork <owner/repo>     #   Use an existing fork for one --scaffold-only target
│   │   ├── --force                          #   Allow scaffold ref downgrades
│   │   ├── --reactivate-schedules           #   Re-enable disabled GitLab pipeline schedules
│   │   ├── --require-manifest-protection    #   Refuse a repo whose rulesets the caller can't bypass don't protect repos.yaml with code owner review
│   │   ├── --vertex-project <id>            #   GCP project ID for Vertex inference (else declared inference.project; never in repos.yaml)
│   │   ├── --vertex-wif-provider <path>     #   Full WIF provider resource name (else declared inference.wif_provider; skips per-repo derivation)
│   │   ├── --openai-api-key <key>           #   FULLSEND_OPENAI_API_KEY for openai-api-key repos (CLI-only; never in repos.yaml)
│   │   ├── --jira-token <token>             #   FULLSEND_JIRA_TOKEN when no OAuth client credentials are configured (CLI-only; never in repos.yaml)
│   │   ├── --jira-email <email>             #   FULLSEND_JIRA_EMAIL for repos whose Jira discovery is enabled (optional; CLI-only)
│   │   ├── --jira-client-id <id>            #   FULLSEND_JIRA_CLIENT_ID instead of --jira-token (CLI-only)
│   │   ├── --jira-client-secret <secret>    #   FULLSEND_JIRA_CLIENT_SECRET instead of --jira-token (CLI-only; never logged)
│   │   ├── --rotate-trace-signing-key       #   New trace signing key pair for GitHub repos; the first rotation gives an existing install its keys
│   │   ├── --fullsend-binary <path>         #   Pre-built binary to vendor (requires a selected repo with vendor: true)
│   │   ├── --fullsend-source <path>         #   Source checkout to vendor from (requires a selected repo with vendor: true)
│   │   ├── --gitlab-role-registry <path>    #   Administrator GitLab role registry JSON
│   │   ├── --gitlab-role-token role=token   #   Administrator-provided GitLab role PAT (repeatable)
│   │   ├── --rotate-gitlab-roles            #   Force-rotate GitLab role credentials
│   │   ├── --rotate-gitlab-role <name>      #   Rotate a specific GitLab role (repeatable)
│   │   ├── --rotate-gitlab-trigger-token    #   Force-rotate the Poller-owned webhook trigger token (rotates nothing on the account route; use --rotate-gitlab-trigger-account)
│   │   ├── --rotate-gitlab-trigger-account  #   Replace the GitLab trigger-only account's key, push entry, and trigger token
│   ├── uninstall    <repos...>              # Tear down fullsend from repos and remove from manifest
│   │   ├── -f, --manifest <path>            #   Path to repos.yaml (default: repos.yaml)
│   │   ├── --dry-run                        #   Preview without making changes
│   │   ├── --yes                            #   Skip confirmation for glob patterns
│   │   ├── --direct                         #   Push file deletions to default branch (skip PR)
│   │   ├── --concurrency <int>              #   Max parallel operations (1-32, default: 4)
│   │   ├── --manifest-only                  #   Remove from manifest without tearing down
│   │   └── --uninstall-only                 #   Tear down without removing from manifest
│   ├── status                               # Compare manifest against actual repo state (includes declared config-preset, undeclared-base and managed configuration drift; both layers are checked before first install)
│   │   ├── -f, --manifest <path>            #   Path or URL to repos.yaml (default: repos.yaml)
│   │   ├── --json                           #   Emit JSON output instead of table
│   │   ├── --repo <owner/repo>              #   Filter to specific repos (repeatable)
│   │   └── --concurrency <int>              #   Max parallel API calls (default: 8)
│   ├── set          <path> <value>          # Set any writable repos.yaml field, validated against the manifest schema (comments and ordering preserved)
│   │   ├── -f, --manifest <path>            #   Path to repos.yaml (default: repos.yaml; created if missing)
│   │   └── --unset                          #   Remove the key at <path> instead of setting it (omit <value>)
│   ├── migrate-tracker                      # Move legacy tracker settings in repos.yaml to connections and entity_sources (previews by default)
│   │   ├── -f, --manifest <path>            #   Path to repos.yaml (default: repos.yaml)
│   │   └── --write                          #   Apply the migration instead of only previewing it
├── agent                                    # Generate and manage agents in config (--fullsend-dir default: .fullsend)
│   ├── new          <name>                   # Generate a complete custom agent and register it
│   │   ├── --role <name>                    #   Mint role: triage|review|coder|retro|prioritize
│   │   ├── --on <preset>                    #   Trigger preset (command:/label:/issue-opened/pr-opened)
│   │   ├── --trigger <cel>                  #   Raw CEL trigger (mutually exclusive with --on)
│   │   ├── --runtime <claude|pi|codex|opencode> #   Runtime in config.yaml; shapes Vertex vs OpenAI harness fields
│   │   ├── --model <alias|id>               #   Model (opus default; OpenAI id or gateway/<model> for codex)
│   │   ├── -f, --file <spec.yaml>           #   Read the agent definition from a spec file
│   │   ├── --validation-loop                #   Add a schema validation_loop
│   │   ├── --no-register                    #   Write files without touching config.yaml
│   │   ├── --force                          #   Overwrite generated files (never shared assets)
│   │   └── --dry-run                        #   Validate and print, writing nothing
│   ├── add          <url-or-path>            # Register an agent (URL auto-pinned)
│   ├── list                                  # List registered agents
│   │   └── --json                           #   Emit JSON output instead of table
│   ├── set          <name>                   # Set an agent's runtime, model or effort (per-repo)
│   │   ├── --runtime <claude|pi|codex|opencode> # Runtime for this agent
│   │   ├── --model <alias|id|provider/id>   #   Model for this agent
│   │   └── --effort <level>                 #   Effort level for this agent
│   ├── update       <name> [sha-or-ref]      # Re-pin URL agent or local harness base
│   │   └── --all                            #   Update every agent that has something to pin (no name)
│   └── remove       <name>                   # Unregister agent from config
├── lint             [agent-name]              # Lint config.yaml and harness definitions
│   ├── --fullsend-dir <path>                #   .fullsend configuration directory (default: .fullsend)
│   ├── --forge <platform>                   #   Forge platform (github, gitlab, forgejo); auto-detected from CI env
│   ├── --strict                             #   Exit non-zero on warning-level diagnostics
│   ├── --offline                            #   Reject network fetches
│   └── --format <text|json>                 #   Output format (default: text)
├── lock             [agent-name]              # Pin remote deps to lock.yaml
│   ├── --all                                #   Lock all harnesses in the harness directory
│   ├── --fullsend-dir <path>                #   .fullsend configuration directory (default: .fullsend)
│   ├── --forge <platform>                   #   Lock only this forge variant; omit for all
│   ├── --update                             #   Force re-resolve even if current
│   ├── --offline                            #   Reject network fetches
│   ├── --max-depth <int>                    #   Max transitive dependency depth
│   └── --max-resources <int>                #   Max total remote resources
├── prepare          <agent-name>              # Pre-pull the sandbox image and run a sandbox preflight
│   ├── --fullsend-dir <path>                #   .fullsend configuration directory (default: .fullsend)
│   ├── --env-file <path>                    #   Load env vars from dotenv file (repeatable)
│   ├── --forge <platform>                   #   Forge platform (github, gitlab, forgejo); auto-detected from CI env
│   ├── --event-file <path>                  #   Normalized event JSON for overlay resolution
│   ├── --json                               #   Print the result as JSON on stdout
│   └── --offline                            #   Reject network fetches
├── run                                      # Execute an agent in a sandbox
│   ├── --fullsend-dir <path>                #   .fullsend configuration directory (default: .fullsend)
│   ├── --target-repo <path>                 #   Path to the target repository
│   ├── --output-dir <path>                  #   Base directory for run output
│   ├── --env-file <path>                    #   Load env vars from dotenv file (repeatable)
│   ├── --forge <platform>                   #   Forge platform (github, gitlab, forgejo); auto-detected from CI env
│   ├── --no-post-script                     #   Skip post-script execution
│   ├── --debug [filter]                     #   Enable agent runtime debug logging
│   ├── --offline                            #   Reject network fetches
│   ├── --check-default-branch-kill-switch   #   Also stop on kill_switch at the head of the default branch (GitHub)
│   ├── --max-depth <int>                    #   Max transitive dependency depth (0 disables)
│   ├── --max-resources <int>                #   Max total remote resources per harness
│   ├── --run-url <url>                      #   CI/CD run URL for status comments
│   ├── --status-repo <owner/repo>           #   Repository for status comments
│   ├── --status-number <int>                #   Issue/PR number for status comments
│   └── --mint-url <url>                     #   Mint service URL for agent and status tokens (default: layered mint_url, then $FULLSEND_MINT_URL)
├── fetch-skill      <url>                    # Fetch a skill at runtime (in-sandbox)
├── bot-role                                 # Resolve the bot role of a comment's actor (pre-/post-script helper)
│   ├── --entity <entity.id>                 #   Canonical entity ID of the entity the run handles (FULLSEND_ENTITY_ID)
│   └── --comment <action id>                #   The comment's action ID (its GraphQL node ID on GitHub)
├── scan                                     # Run security scanner on input/output
│   ├── input                                # Scan event payload for prompt injection
│   ├── output                               # Scan agent output for leaked secrets
│   ├── context                              # Scan context files for prompt injection
│   └── url                                  # Validate URLs against SSRF attacks
├── self-update                              # Replace the local binary with a verified release
│   ├── --version <tag>                      #   Release to install (default: latest)
│   └── --dry-run                            #   Report the update without downloading
├── issues                                   # Read and write issue content across trackers
│   ├── get                                  #   Read issue content and context (title, type, body, comments, labels, state, status, people, parent, links, Jira custom fields)
│   │   ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│   │   ├── --project <project>              #     Project: owner/repo (GitHub/GitLab) or key (Jira)
│   │   ├── --number <int>                   #     Issue number
│   │   ├── --fields <ids>                   #     Jira custom field IDs (customfield_<digits>) to include under custom_fields (Jira only)
│   │   ├── --max-comments <int>             #     Keep only the newest N comments (0: all)
│   │   ├── --max-body-chars <int>           #     Clip the body to N characters (0: no limit)
│   │   └── --max-comment-chars <int>        #     Clip each comment body to N characters (0: no limit)
│   ├── find-duplicates                      #   Find issues whose title exactly matches --title (exit 15 when incomplete without a match)
│   │   ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│   │   ├── --project <project>              #     Project: owner/repo, GitLab project path, or Jira key
│   │   ├── --title <string>                 #     Title to look for
│   │   ├── --state <state>                  #     open, closed, or all (default all)
│   │   ├── --max-candidates <int>           #     Most candidates to read (default 1000, max 10000)
│   │   ├── --connection <name>              #     Named connection whose base_url applies (default: the connection named after --tracker)
│   │   └── --fullsend-dir <path>            #     .fullsend config directory (default --tracker, connection settings)
│   ├── create                               #   Create an issue (prints number, key, URL as JSON)
│   │   ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│   │   ├── --project <project>              #     Project: owner/repo (GitHub/GitLab) or key (Jira)
│   │   ├── --title <string>                 #     Issue title
│   │   ├── --body <string>                  #     Issue description (Markdown), or '-' for stdin
│   │   ├── --type <id-or-name>              #     Jira issue type ID or name (required for Jira; Jira only)
│   │   ├── --parent <key>                   #     Jira parent issue key for sub-tasks (Jira only)
│   │   ├── --connection <name>              #     Named connection whose allowed_targets and base_url apply (default: the connection named after --tracker)
│   │   └── --fullsend-dir <path>            #     .fullsend config directory (default --tracker from config.yaml; supplies the connection settings and allowed_targets)
│   ├── move                                 #   Move an issue to another GitHub or GitLab repository, or another Jira project (close-and-recreate)
│   │   ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│   │   ├── --source <owner/repo#n>          #     Source issue (Jira: PROJECT-123 or PROJECT#123)
│   │   ├── --target <owner/repo>            #     Destination repository or Jira project key (must be an allowed destination)
│   │   ├── --method <method>                #     close-and-recreate (default); native is not implemented
│   │   ├── --connection <name>              #     Named connection whose allowed_targets and base_url apply
│   │   ├── --dry-run                        #     Print the plan as JSON without moving
│   │   └── --fullsend-dir <path>            #     .fullsend config directory (default --tracker and allowed_targets)
│   ├── post-comment                         #   Post a marked comment on an issue or GitLab merge request
│   │   ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│   │   ├── --project <project>              #     Project: owner/repo (GitHub/GitLab) or key (Jira)
│   │   ├── --number <int>                   #     Issue number (merge request IID with --merge-request)
│   │   ├── --merge-request                  #     Post on the GitLab merge request --number names (GitLab only)
│   │   ├── --from-url <url>                 #     Issue, GitHub pull request or GitLab merge request web URL
│   │   ├── --marker <string>                #     Marker identifying this agent's comments (HTML comment or Jira property)
│   │   ├── --only-if-exists                 #     Post only when an earlier marked comment exists
│   │   ├── --connection <name>              #     Named connection whose allowed_targets and base_url apply (default: the connection named after --tracker)
│   │   └── --fullsend-dir <path>            #     .fullsend config directory (default --tracker from config.yaml; supplies the connection settings and allowed_targets)
│   ├── link                                 #   Create a typed link between two issues (Jira only)
│   │   ├── --tracker <tracker>              #     Tracker backend; github/gitlab return "not supported"
│   │   ├── --from <key>                     #     Source issue key (e.g. PROJ-123)
│   │   ├── --to <key>                       #     Target issue key (e.g. PROJ-456)
│   │   ├── --type <name>                    #     Link type name (e.g. Blocks), passed through verbatim
│   │   └── --fullsend-dir <path>            #     .fullsend config directory (default --tracker, Jira connection settings, allowed_targets.projects enforced for --from and --to; HTTP 403 exits 12)
│   ├── add-label                            #   Add a label, keeping the others (idempotent)
│   │   ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│   │   ├── --project <project>              #     owner/repo or an allowed Jira project key
│   │   ├── --number <int>                   #     Issue number
│   │   ├── --label <name>                   #     Label to add
│   │   ├── --only-if-exists                 #     Add only a label the tracker already knows; otherwise exit 13 unchanged
│   │   ├── --color <hex>                    #     Color for a label definition this command creates (GitHub/GitLab)
│   │   ├── --description <text>             #     Description for a label definition this command creates (GitHub/GitLab)
│   │   ├── --connection <name>              #     Named connection whose allowed_targets and base_url apply (default: the connection named after --tracker)
│   │   ├── --token <token>                  #     GitHub/GitLab token; Jira uses runner credentials
│   │   └── --fullsend-dir <path>            #     Config directory (default --tracker, connection settings, allowed targets)
│   ├── remove-label                         #   Remove a label, keeping the others (idempotent); add-label's flags without --only-if-exists, --color, --description
│   │   ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│   │   ├── --project <project>              #     owner/repo or an allowed Jira project key
│   │   ├── --number <int>                   #     Issue number
│   │   ├── --label <name>                   #     Label to remove
│   │   ├── --connection <name>              #     Named connection whose allowed_targets and base_url apply (default: the connection named after --tracker)
│   │   ├── --token <token>                  #     GitHub/GitLab token; Jira uses runner credentials
│   │   └── --fullsend-dir <path>            #     Config directory (default --tracker, connection settings, allowed targets)
│   ├── list-components                      #   Print a Jira project's components as JSON (github/gitlab exit 14)
│   │   ├── --tracker <tracker>              #     Tracker backend; only jira has components
│   │   ├── --project <key>                  #     Jira project key
│   │   ├── --token <token>                  #     Rejected for Jira; Jira uses runner credentials
│   │   └── --fullsend-dir <path>            #     Config directory (default --tracker, connection settings)
│   ├── add-component                        #   Add a defined Jira project component, keeping the others (idempotent)
│   │   ├── --tracker <tracker>              #     Tracker backend; only jira has components (github/gitlab exit 14)
│   │   ├── --project <key>                  #     An allowed Jira project key
│   │   ├── --number <int>                   #     Issue number
│   │   ├── --component <name>               #     Component to add, matched exactly
│   │   ├── --token <token>                  #     Rejected for Jira; Jira uses runner credentials
│   │   └── --fullsend-dir <path>            #     Config directory (default --tracker, connection settings, allowed targets)
│   ├── remove-component                     #   Remove a Jira component, keeping the others (idempotent); same flags as add-component
│   │   ├── --tracker <tracker>              #     Tracker backend; only jira has components (github/gitlab exit 14)
│   │   ├── --project <key>                  #     An allowed Jira project key
│   │   ├── --number <int>                   #     Issue number
│   │   ├── --component <name>               #     Component to remove, matched exactly
│   │   ├── --token <token>                  #     Rejected for Jira; Jira uses runner credentials
│   │   └── --fullsend-dir <path>            #     Config directory (default --tracker, connection settings, allowed targets)
│   ├── get-fields                           #   Print typed issue fields as JSON, several per call (jira, github, gitlab)
│   │   ├── --tracker <tracker>              #     Tracker backend: jira, github, or gitlab
│   │   ├── --project <key|path>             #     Jira project key, GitHub owner/repo, or GitLab full project path
│   │   ├── --number <int>                   #     Issue number
│   │   ├── --field <spec>                   #     NAME or NAME:TYPE (repeatable); string, number, date, or string/select (default: the field's own type)
│   │   ├── --hidden                         #     Use hidden storage for every field (Jira issue entity property; GitHub issue body block; GitLab description block)
│   │   ├── --github-project <owner/n>       #     GitHub only: use this project's fields instead of native issue fields
│   │   ├── --token <token>                  #     GitHub or GitLab token override; rejected for Jira (runner credentials)
│   │   └── --fullsend-dir <path>            #     Config directory (default --tracker, connection settings)
│   ├── set-fields                           #   Set typed issue fields, several per call, keeping the others (idempotent); exit 15 undefined, 16 invalid
│   │   └── (get-fields flags)               #     As get-fields; --field is NAME:TYPE=VALUE (repeatable)
│   └── transition                           #   Change issue lifecycle state (rejects GitHub PR numbers)
│       ├── --tracker <tracker>              #     Tracker backend: github, gitlab, or jira
│       ├── --project <project>              #     owner/repo or Jira project key; checked against allowed_targets on every tracker (the source repository is always allowed)
│       ├── --number <int>                   #     Issue number
│       ├── --state started                  #     Jira only: move to an in-progress status; one selector required
│       ├── --state closed                   #     Portable closure on all trackers; one selector required
│       ├── --transition <name>              #     Exact Jira transition name
│       ├── --status <name>                  #     Exact Jira destination status
│       ├── --resolution <id-or-name>        #     Jira resolution allowed by the transition
│       ├── --reason <reason>                #     GitHub close reason: completed, not-planned, duplicate
│       ├── --if-issue-type <name-or-id,...>  #     Jira-only allowlist; a mismatch skips the transition and comment
│       ├── --comment <text>                 #     Optional Markdown explanation
│       ├── --connection <name>              #     Named connection whose allowed_targets and base_url apply (default: the connection named after --tracker)
│       ├── --token <token>                  #     GitHub/GitLab token; Jira uses runner credentials
│       └── --fullsend-dir <path>            #     Config directory (default --tracker, connection settings, allowed targets)
├── jira                                      # Jira project configuration for the Jira gateway
│   ├── --jira-url <url>                      #   Jira site URL (persistent on the group, required by every subcommand; no config file is read)
│   ├── grant                                 #   Manage the fullsend.grants project entity property
│   │   ├── add <project-key>                 #     Grant a repository access to a Jira project (merges)
│   │   │   ├── --property-key <key>          #       Grants property key (default fullsend.grants; must match the gateway's grants_property_key)
│   │   │   ├── --repository <owner/name>     #       Granted repository (e.g. acme/widget)
│   │   │   ├── --repository-id <id>          #       Repository's numeric database ID
│   │   │   ├── --repository-owner-id <id>    #       Repository owner's numeric database ID
│   │   │   ├── --level <read|write>          #       Access level through the gateway
│   │   │   ├── --force                       #       Change a repository granted at other values, or overwrite an unreadable property
│   │   │   └── --dry-run                     #       Print what would change without writing
│   │   ├── show <project-key>                #     Print the project's grants, validating their shape
│   │   │   └── --property-key <key>          #       Grants property key (default fullsend.grants)
│   │   └── remove <project-key>              #     Remove one repository's grant
│   │       ├── --property-key <key>          #       Grants property key (default fullsend.grants)
│   │       ├── --repository <owner/name>     #       Granted repository to remove (required)
│   │       └── --dry-run                     #       Print what would change without writing
│   └── service-account                       #   Gateway service account's project role membership
│       ├── add <project-key>                 #     Add the service account to a project role
│       │   ├── --email <email>               #       Service account's email, resolved to a Jira account (this or --account-id is required)
│       │   ├── --account-id <id>             #       Service account's Jira account ID; skips the email lookup
│       │   ├── --role <name>                 #       Project role (default Developers, matched case-insensitively; must grant Browse Projects, and write permissions for write grants)
│       │   └── --dry-run                     #       Print what would change without writing
│       └── remove <project-key>              #     Remove the service account from a project role
│           ├── --email <email>               #       Service account's email, resolved to a Jira account (this or --account-id is required)
│           ├── --account-id <id>             #       Service account's Jira account ID; skips the email lookup
│           ├── --role <name>                 #       Project role holding the membership (default Developers, matched case-insensitively)
│           └── --dry-run                     #       Print what would change without writing
├── post-review                              # Post PR/MR review comments (formal review is best-effort)
│   ├── --forge <forge>                      #   Forge backend: github (default) or gitlab
│   ├── --base-url <url>                     #   Forge instance URL (e.g. https://gitlab.example.com)
│   ├── --repo <owner/repo>                  #   Repository in owner/repo format
│   ├── --pr <int>                           #   Pull request / merge request number
│   ├── --result <path>                      #   Path to review result file, or '-' for stdin
│   ├── --token <string>                     #   Forge token (default: $GH_TOKEN / $GITHUB_TOKEN / gh auth token, or $GITLAB_TOKEN)
│   ├── --head-sha <sha>                     #   Expected PR HEAD SHA (skips review if HEAD moved)
│   └── --dry-run                            #   Print what would be posted without API calls
├── review-dedup                             # Skip unchanged synchronize reviews or supersede prior skip notes
│   ├── --repo <owner/repo>                  #   Repository in owner/repo format (required)
│   ├── --pr <int>                           #   Pull request number (required)
│   ├── --token <string>                     #   Forge token (default: $GH_TOKEN / $GITHUB_TOKEN)
│   ├── --forge <forge>                      #   Forge backend (default: github)
│   ├── --base-url <url>                     #   Forge instance URL
│   ├── --app-set <name>                     #   Review bot app-set name
│   ├── --app-client-id <id>                 #   Verified review GitHub App client ID
│   ├── --publish                            #   Publish a new skip note after a skip decision
│   ├── --supersede                          #   Mark existing app-verified skip notes as superseded
│   └── --head-sha <sha>                     #   Head commit included in a superseded skip note
├── fetch-review-threads                      # Fetch PR/MR review threads as JSON
│   ├── --repo <owner/repo>                   #   Repository in owner/repo format (required)
│   ├── --pr <int>                            #   Pull request / merge request number (required)
│   ├── --forge <forge>                       #   Forge backend: github (default) or gitlab
│   ├── --token <string>                      #   Forge token (default: forge environment token)
│   └── --base-url <url>                      #   Forge API base URL
├── post-comment                             # Post issue/PR comments to GitHub (deprecated)
│   └── --token <string>                     #   GitHub token (default: $GH_TOKEN / $GITHUB_TOKEN / gh auth token)
├── eval-measure                             # Score wild-run traces (eval measurements)
│   ├── --telemetry <path>                   #   Path to run-telemetry.jsonl (or --output-dir)
│   ├── --output-dir <path>                  #   CI output base or runDir (managed-job form)
│   ├── --registry <path>                    #   Agents measurement manifest YAML (or --agent)
│   ├── --agent <name>                       #   Agent name for manifest resolution (managed-job form)
│   ├── --fullsend-dir <path>                #   .fullsend dir (local manifest override + fetch cache)
│   ├── --offline                            #   Reject network fetches (local or cached manifest)
│   └── --out-dir <path>                     #   Output dir (default: telemetry directory)
├── prepare-artifacts                        # Build the run artifact copy CI uploads (ADR 0161)
│   ├── --output-dir <path>                  #   Run output directory (required; never modified)
│   ├── --artifact-dir <path>                #   Artifact directory, emptied first (required)
│   ├── --fullsend-dir <path>                #   Directory holding config.yaml (default: .)
│   └── --event-file <path>                  #   Normalized event (default: dispatch payload; else native GitHub event → github; else strictest level)
├── resolve-mr-source                        # Resolve a GitLab MR's source branch, SHA, and project path
│   ├── --project <path>                     #   GitLab project path (default: $CI_PROJECT_PATH)
│   ├── --mr-iid <int>                       #   Merge request IID (required)
│   ├── --gitlab-url <url>                   #   GitLab instance URL (default: https://gitlab.com)
│   └── --token <string>                     #   GitLab token (default: $GITLAB_TOKEN)
├── ci                                       # Hidden workflow helpers
│   └── check-e2e-authorization [PR] [OWNER/REPO]
│       ├── --pr <int>                       #   Pull request number (default: positional or PR_NUMBER)
│       ├── --repo <owner/repo>              #   Repository (default: positional or GITHUB_REPOSITORY)
│       ├── --event-action <action>          #   GitHub event action (default: EVENT_ACTION)
│       ├── --pr-updated-at <time>           #   Frozen pull_request.updated_at (default: PR_UPDATED_AT)
│       ├── --pr-author-login <login>        #   PR author login (default: PR_AUTHOR_LOGIN)
│       ├── --label-actor-login <login>      #   Who applied the label (default: LABEL_ACTOR_LOGIN)
│       ├── --event-label <name>             #   github.event.label.name (default: EVENT_LABEL)
│       ├── --dry-run                        #   Report label removal without calling the API
│       └── --forge-token <token>            #   GitHub token (default: GH_TOKEN / GITHUB_TOKEN / gh auth token)
├── check-protected-branch                   # Fail closed unless a GitLab branch is confirmed not protected
│   ├── --project <path>                     #   GitLab project path to check (required)
│   ├── --branch <string>                    #   Branch name to check (required)
│   ├── --gitlab-url <url>                   #   GitLab instance URL (default: https://gitlab.com)
│   └── --token <string>                     #   GitLab token (default: $GITLAB_TOKEN)
└── reconcile-status                         # Finalize orphaned status comments
    ├── --repo <owner/repo>                  #   Repository in owner/repo format (required for GitHub/GitLab)
    ├── --number <int>                       #   Issue/PR number (required for GitHub/GitLab; derived from entity.key for Jira)
    ├── --run-id <string>                    #   Workflow run ID (marker key)
    ├── --run-url <url>                      #   Workflow run URL (optional)
    ├── --sha <string>                       #   Commit SHA (optional)
    ├── --reason <string>                    #   Termination reason: terminated or cancelled (default: terminated)
    ├── --mint-url <url>                     #   Mint service URL for on-demand token (default: layered mint_url from --fullsend-dir, then $FULLSEND_MINT_URL)
    ├── --role <string>                      #   Agent role for minting (required to mint a token)
    ├── --forge <platform>                   #   Forge platform (github, gitlab, forgejo); auto-detected from CI env
    ├── --fullsend-dir <path>                #   Path to fullsend config directory (completion mode detection, layered mint_url resolution, and tracker routing)
    ├── --job-status <string>                #   Job outcome from CI runner (e.g. success, failure, cancelled)
    ├── --was-skipped                        #   Pre-script decided to skip the run; forces synthesis under on_failure
    └── --review-run                         #   Built-in GitHub review agent; enables current-HEAD-aware cancellation guidance
```

### Command Decomposition

`fetch-review-threads` emits a JSON object containing `threads` and a
`truncated` flag. GitHub review threads are capped at 20 pages; consumers
must treat `truncated: true` as an incomplete result. GitLab merge-request
discussions are mapped to the same thread model, including resolution state,
comments, positions, and resolver identity when GitLab provides it. Each comment
also includes `author_role` and `author_role_verified`; resolved threads include
`resolved_by_role` and `resolved_by_role_verified`. `verified: true` means the
forge authoritatively established the role, not merely that the lookup request
succeeded. On GitHub, a built-in role, or a custom role that normalizes through
effective permission flags or the legacy `permission` field, is reported with
`verified: true`. A role is `none` with `verified: true` only for an
authoritative non-member result: a 404 from the collaborator permission
endpoint, or an explicit `role_name: none` with no conflicting `permission`. A
role is `none` with `verified: false` when the actor is a bot/unknown, the
permission lookup fails, or a successful response has missing, contradictory,
or unnormalizable permission data. Consumers must treat unverified roles as
untrusted (fail closed).

Each thread carries the same position fields on every forge. A `null` value
means the forge did not report that value. `left` is the old (base) version of
the file and `right` is the new (head) version. Line numbers "on a side" count
lines in that side's version of the file.

| Field | Meaning | GitHub source | GitLab source |
|-------|---------|---------------|---------------|
| `side` | Diff side that `line` and `original_line` refer to (`left` or `right`) | `diffSide`, lowercased | `right` when `new_line` is set, otherwise `left` when `old_line` is set |
| `line` | Last line of the thread's range on `side` in the current diff; `null` when the thread no longer maps onto the current diff | `line` (`null` for outdated threads) | `new_line` on the right side, `old_line` on the left side |
| `start_side` | Side of the first line of a multi-line range; `null` for single-line threads | `startDiffSide`, lowercased | `line_range.start.type` (`old` is `left`, `new` is `right`), otherwise the same rule as `side` |
| `start_line` | First line of a multi-line range on `start_side`; `null` for single-line threads and for outdated multi-line GitHub threads (which keep `start_side` and `original_start_line`) | `startLine` | `line_range.start` line on `start_side`, when it differs from the end |
| `original_line` | Line on `side` in the diff the thread was created against | `originalLine` | Always `null` (not exposed) |
| `original_start_line` | Start line on `start_side` in the diff the thread was created against; for cross-side ranges this is a different file version than `original_line` | `originalStartLine` | Always `null` (not exposed) |
| `old_line` | Current line number in the old (left) file | `line` when `side` is `left` | `old_line` |
| `new_line` | Current line number in the new (right) file | `line` when `side` is `right` | `new_line` |
| `is_outdated` | Whether later pushes made the thread outdated | `isOutdated` | Always `null` (not exposed) |

To match a finding reported against the head revision, compare `path` and
`new_line`. The table distinguishes the cases the two forges previously
conflated:

- A GitHub outdated thread has `is_outdated: true`, a `null` `line`, and its
  creation position in `original_line`.
- A GitLab removed-line discussion has `side: "left"`, `old_line` set,
  `new_line: null`, and `is_outdated: null`. A `null` `new_line` alone never
  means a thread is outdated.
- A GitLab comment on an unchanged context line has both `old_line` and
  `new_line`. GitHub reports only the line on the thread's `side`, so the other
  field is `null`.

**Migration from the earlier model.** Earlier releases emitted only `line` and
`original_line`, with forge-specific meanings. On GitHub, `line` and
`original_line` keep their meaning. On GitLab, read the old-file line from
`old_line` instead of `original_line`, which is now always `null`. Read the
new-file line from `new_line` instead of `line`: for a removed-line discussion,
`line` is now the old-file line on the `left` side rather than `null`.

The `mint`, `inference`, and `github` subcommands decompose setup into role-specific operations for organizations that separate GCP and GitHub responsibilities:

| Install Phase | Standalone Command | Required Access |
|---------------|--------------------|-----------------|
| Phases 1-3: Mint deployment | `fullsend mint deploy` | GCP project (mint): `roles/iam.serviceAccountAdmin`, `roles/iam.workloadIdentityPoolAdmin`, `roles/cloudfunctions.developer`, `roles/run.admin`; with `--pem-dir` also `roles/secretmanager.admin`, `roles/resourcemanager.projectIamAdmin`; with `--otlp-headers-file` also `roles/secretmanager.admin` |
| Phases 1-3: Mint enrollment | `fullsend mint enroll` | GCP project (mint): `roles/cloudfunctions.viewer`, `roles/run.admin`, `roles/iam.workloadIdentityPoolAdmin` |
| Phase 4: WIF provisioning | `fullsend inference provision` | GCP project (inference): `roles/iam.workloadIdentityPoolAdmin`, `roles/resourcemanager.projectIamAdmin`; optionally `roles/serviceusage.serviceUsageAdmin` to enable missing APIs |
| Phases 5-7: GitHub setup + enrollment | `fullsend github setup` | GitHub only |

The typical handoff: a GCP admin runs `mint deploy`, `mint enroll`, and `inference provision`, then passes the mint URL and WIF provider resource name to a GitHub maintainer who runs `github setup --mint-url=... --inference-wif-provider=...`. See [Advanced setup](../infrastructure/advanced-setup.md).

> **Deprecated:** The `admin install` command is deprecated. Use the
> standalone commands above instead (GitLab projects: see
> [Installing Fullsend](../getting-started/configuring-gitlab.md#installing-fullsend)). See the
> [Unified Installation Flow](#unified-installation-flow) section below for
> how the phases are structured internally.

### Token Resolution Chain

All commands that interact with GitHub resolve authentication in this order:

```
GH_TOKEN env var  →  GITHUB_TOKEN env var  →  `gh auth token` CLI
```

### Install Mode Detection

The `install` command accepts only an `owner/repo` target. An org-only
argument is rejected before any forge call, because per-org installation
has been removed:

```
fullsend admin install <owner>/<repo>     → Per-repo mode (single repo bootstrap)
fullsend admin install <org>              → error: requires an owner/repo target
```

---

## Unified Installation Flow

`fullsend admin install` runs a single per-repo pipeline. Per-org installation (the `.fullsend` config repo, org-wide WIF, and org enrollment) has been removed from the CLI.

### Shared Pipeline

```
┌─────────────────────────────────────────────────────────────────┐
│                   Per-Repo Install Pipeline                     │
├─────────────────────────────────────────────────────────────────┤
│                                                                 │
│  fullsend admin install <owner/repo>                            │
│  ┌──────────────────────┐                                       │
│  │ Parse target          │                                      │
│  │  "acme/repo" → repo  │                                       │
│  │  "acme"      → error │                                       │
│  └──────────┬───────────┘                                       │
│             ▼                                                   │
│  ┌────────────────────────────────────────────────────────────┐ │
│  │ Phase 1: Discover (read-only)                              │ │
│  │                                                            │ │
│  │  a. Discover mint   --mint-url / --mint-project / default  │ │
│  │     └─ DiscoverMint() → check if GCF exists, get URL       │ │
│  │  b. Resolve existing app IDs from mint env vars            │ │
│  │     └─ ROLE_APP_IDS (role → app ID, shared) → skip app     │ │
│  │        creation when all roles are present                 │ │
│  └──────────┬─────────────────────────────────────────────────┘ │
│             ▼                                                   │
│  ┌────────────────────────────────────────────────────────────┐ │
│  │ Phase 2: App setup (shared: runAppSetup)                   │ │
│  │                                                            │ │
│  │  For each role in --agents:                                │ │
│  │    - Create/reuse GitHub App ({appSet}-{role} --app-set)   │ │
│  │    - Download PEM key from App creation flow               │ │
│  │    - Store PEM in GCP Secret Manager                       │ │
│  │    - Record App ID + Client ID                             │ │
│  │                                                            │ │
│  │  Shared code: runAppSetup() → []AgentCredentials           │ │
│  └──────────┬─────────────────────────────────────────────────┘ │
│             ▼                                                   │
│  ┌────────────────────────────────────────────────────────────┐ │
│  │ Phase 3: Mint provisioning                                 │ │
│  │                                                            │ │
│  │  If mint not found → deploy GCF (Provision)                │ │
│  │  If mint exists    → verify mint URL (verifyMintURL)       │ │
│  │                    → store PEMs in Secret Manager          │ │
│  │                                                            │ │
│  │  Uses gcf.NewProvisioner with a shared Config{}            │ │
│  └──────────┬─────────────────────────────────────────────────┘ │
│             ▼                                                   │
│  ┌────────────────────────────────────────────────────────────┐ │
│  │ Phase 4: WIF provisioning (inference auth)                 │ │
│  │                                                            │ │
│  │  ProvisionWIF() → create pool, provider, IAM               │ │
│  │  Repo-scoped WIF provider (mintcore.BuildRepoProviderID)   │ │
│  └──────────┬─────────────────────────────────────────────────┘ │
│             ▼                                                   │
│  ┌────────────────────────────────────────────────────────────┐ │
│  │ Phase 5: Write scaffold + config files                     │ │
│  │                                                            │ │
│  │  CommitScaffoldFiles() delivery modes:                     │ │
│  │    Default (PR):  create feature branch → commit → open PR │ │
│  │    --direct:      try CommitFiles (default branch)         │ │
│  │      if ErrBranchProtected → fall back to PR mode          │ │
│  │  ┌──────────────────────────────────────────┐              │ │
│  │  │ Write .fullsend/ dir in the target repo  │              │ │
│  │  │ Push shim workflow template              │              │ │
│  │  │ Vendor fullsend binary (opt)             │              │ │
│  │  └──────────────────────────────────────────┘              │ │
│  └──────────┬─────────────────────────────────────────────────┘ │
│             ▼                                                   │
│  ┌────────────────────────────────────────────────────────────┐ │
│  │ Phase 6: Set secrets & variables                           │ │
│  │                                                            │ │
│  │  Writes the credential set to the target repo:             │ │
│  │    Secrets (install-time only, not managed by sync):       │ │
│  │              FULLSEND_GCP_PROJECT_ID                       │ │
│  │              FULLSEND_GCP_WIF_PROVIDER                     │ │
│  │    Variables (managed by sync):                            │ │
│  │              FULLSEND_GCP_REGION                           │ │
│  │              FULLSEND_MINT_URL                             │ │
│  │              FULLSEND_REVIEW_CLIENT_ID (best-effort)       │ │
│  │              FULLSEND_APP_SET (GitHub only)                │ │
│  │                                                            │ │
│  │  ┌──────────────────────────────────────────┐              │ │
│  │  │ secrets → target repo                    │              │ │
│  │  │ + FULLSEND_PER_REPO_INSTALL=true         │              │ │
│  │  │                                          │              │ │
│  │  │ NOTE: Phase 6 runs before Phase 5        │              │ │
│  │  │ (vars/secrets before scaffold commit)    │              │ │
│  │  │ to prevent a race window (#6122)         │              │ │
│  │  └──────────────────────────────────────────┘              │ │
│  │                                                            │ │
│  │  No enrollment phase: the repo is self-contained.          │ │
│  └────────────────────────────────────────────────────────────┘ │
│                                                                 │
└─────────────────────────────────────────────────────────────────┘
```

### Per-Repo Phase Details

| Phase | Code | Per-repo behavior |
|-------|------|-------------------|
| **1. Discover** | `DiscoverMint()`, resolve app IDs | Single repo validation |
| **2. App setup** | `runAppSetup()` → PEMs + App IDs | Excludes "fullsend" role |
| **3. Mint** | `gcf.Provision()` | Deploys the mint if absent, otherwise verifies the existing mint's URL; no org is registered (use `mint enroll <owner/repo>` separately to add repositories) |
| **4. WIF** | `ProvisionWIF()` | `mintcore.BuildRepoProviderID()` (repo-scoped, GitHub only; GitLab uses shared `gitlab-oidc` provider) |
| **5. Scaffold** | `repos.BuildScaffoldFiles()` (via `scaffold.CollectPerRepoInstallFiles()`) | Writes `.fullsend/` dir + shim workflow + thin caller workflows + optional binary in target repo (committed after secrets, see #6122) |
| **6. Secrets** | Repository secret and variable writes | Target repo + `FULLSEND_PER_REPO_INSTALL` (written before scaffold commit, see #6122) |

### Install orchestration

`runPerRepoInstall()` delegates to `repos.Install()` (from `internal/repos`) for the core install logic (multi-component installation check, WIF provisioning, scaffold commit, variable/secret writes), while `runGitHubSetupPerRepo()` handles GitHub-specific setup. The CLI no longer composes a layer stack for installation, and `internal/layers` no longer ships concrete `Layer` implementations; it keeps the `Layer` interface, `AgentCredentials`, and the vendoring helpers. Vendoring (when `--vendor` is set) and stale asset cleanup are handled inline or via shared helpers.

### Binary acquisition (`internal/binary`)

Linux binary resolution for `fullsend run` and vendoring lives in `internal/binary`:

| Function | Policy |
|----------|--------|
| `ResolveForRun` | Release download (released CLI only) → cross-compile → latest release |
| `ResolveForVendor` | Cross-compile → matching release (released CLI only) → fail (no latest) |
| `ResolveExplicit` | Validate linux/{arch} ELF for `--fullsend-binary` |

Cross-compiled binaries are built with `-trimpath` and `-ldflags "-s -w"`.
The vendoring cross-compile also sets the `fullsend_runner` build tag
(`binary.RunnerBuildTag`). With that tag, `internal/cli/root_runner.go`
leaves out the installer and admin commands (`admin`, `github`, `jira`, `mint`,
`repos`, `self-update`), which workflows and agents never run from
`.fullsend/bin/fullsend`. This keeps the vendored binary under the GitHub
blob API's single-request size limit
([#10287](https://github.com/fullsend-ai/fullsend/issues/10287)). A source
tree that predates the tag builds the full CLI. The release-download
fallback still vendors the full release binary. When an upload goes over
the limit, `createBlobFromFile` reports the file size and the limit.

`fullsend self-update` (`internal/selfupdate`) uses the release helpers in
`internal/binary` (`ResolveLatestReleaseTag`, `FetchReleaseFile`,
`ChecksumForAsset`, `ExtractFullsendFromTarGz`) for the current OS and
architecture. Before it trusts `checksums.txt`, it verifies
`checksums.txt.sigstore.json` with sigstore-go against the identity of the
release workflow for the exact tag. See
[`fullsend self-update`](../../cli/self-update.md#signature-verification).

Vendoring commit messages use title + body (upload and stale delete). `admin install` and `github setup` remove stale vendored assets at `.fullsend/bin/fullsend` when `--vendor` is not set. `repos install` removes them for GitHub repositories whose `repos.yaml` settings resolve `vendor: false`. The read-only plan comes from `scaffold.FindStaleVendoredAssets` and `internal/repos/stale_vendored.go`, and install, dry run and `repos status` all use it. The deletions and any caller rewrites go into the scaffold commit. Ownership comes from the embedded `.defaults/` layout plus the explicit historical lists in `internal/scaffold/vendorhistory.go`, never from the manifest alone. On an established install with stale assets, `convergeEstablishedPhases` completes this planning before any variable or secret write and reuses the plan for the scaffold commit.

---

## OpenShell Sandbox Runtime

### Sandbox Lifecycle

```
┌─────────────────────────────────────────────────────────────────┐
│                   Sandbox Lifecycle (run.go)                    │
├─────────────────────────────────────────────────────────────────┤
│                                                                 │
│  ┌─────────────┐                                                │
│  │ Load harness │ LoadWithBase: unmarshal → compose base →      │
│  │              │ ResolveForge(--forge / env) → Validate        │
│  └──────┬──────┘                                                │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ EnsureAvailable() │ Verify openshell binary exists           │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ CheckGateway()    │ Start/verify gateway service             │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ ImportProfileVerified() │ Import openshell provider profiles │
│  │                   │ (from resolved openshell.profiles;       │
│  │                   │  drops the os.TempDir() content cache    │
│  │                   │  and confirms the gateway lists each     │
│  │                   │  profile — see #7218. On GitLab, a       │
│  │                   │  fullsend-gitlab-forge profile is        │
│  │                   │  auto-generated from the forge host URL  │
│  │                   │  — see #6615 — and each profile that     │
│  │                   │  issues GITLAB_TOKEN is bound only to    │
│  │                   │  the forge host — see #8683. The run     │
│  │                   │  stops if such a profile cannot be       │
│  │                   │  limited to that host, or if no host     │
│  │                   │  resolves while one is imported)         │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ EnsureProvider()  │ Register inference provider              │
│  │                   │ (bare-key credential form)               │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ Pre-script        │ Run harness.pre_script (host-side).      │
│  │                   │ skipped=true or exit 78 skips (#4718,582)│
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ Create()          │ openshell sandbox create                 │
│  │                   │ --image {harness.image}                  │
│  │                   │ Returns sandbox ID                       │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────────────────────────────┐                   │
│  │ bootstrapSandbox()                       │                   │
│  │                                          │                   │
│  │  UploadDir (tar) to /sandbox/workspace:  │                   │
│  │  ├── fullsend binary (cross-compiled)    │                   │
│  │  ├── skills/ directory                   │                   │
│  │  └── plugins/ directory                  │                   │
│  │                                          │                   │
│  │  Upload (single file):                   │                   │
│  │  ├── .env file (bootstrapEnv)            │                   │
│  │  ├── host_files (expanded ${VAR} paths)  │                   │
│  │  ├── agent definition file               │                   │
│  │  └── security hooks                      │                   │
│  │                                          │                   │
│  │  bootstrapEnv() writes:                  │                   │
│  │  ├── PATH=/usr/local/go/bin:             │                   │
│  │  │     $HOME/go/bin:$PATH:               │                   │
│  │  │     /sandbox/workspace/bin (last)     │                   │
│  │  ├── readonly FULLSEND_RUNNER_PATH       │                   │
│  │  ├── CLAUDE_CONFIG_DIR=/sandbox/claude-config│               │
│  │  ├── FULLSEND_OUTPUT_DIR=...             │                   │
│  │  ├── FULLSEND_FETCH_URL=... (if allow_runtime_fetch)│        │
│  │  ├── FULLSEND_FETCH_TOKEN=<run token> (if above)│            │
│  │  ├── sources .env.d/*.env files          │                   │
│  │  ├── PATH=$FULLSEND_RUNNER_PATH:$PATH    │                   │
│  │  └── sources .fullsend/iteration.env     │                   │
│  │      (FULLSEND_TIMEOUT_MINUTES +         │                   │
│  │       FULLSEND_ITERATION_DEADLINE +      │                   │
│  │       TRACEPARENT, rewritten before      │                   │
│  │       every iteration)                   │                   │
│  └──────────┬───────────────────────────────┘                   │
│             ▼                                                   │
│  ┌──────────────────┐                                           │
│  │ Copy source code  │ UploadDir() tar of target repo           │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ Security scan     │ Run host-side scanners on input          │
│  │ (input)           │ (injection detection, SSRF, etc.)        │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────────────────────────────┐                   │
│  │ Exec() — Run agent in sandbox            │                   │
│  │                                          │                   │
│  │ Command built by buildRunCommand():      │                   │
│  │  cd {repoDir} &&                         │                   │
│  │  { readonly FULLSEND_CLAUDE_BIN= first   │                   │
│  │    claude on the trusted PATH that the   │                   │
│  │    agent cannot write, else exit 127;    │                   │
│  │    node too for a node script } &&       │                   │
│  │  envDataLoad {envFile} (pinned python3   │                   │
│  │    reads .env as data; eval its exports)&&│                  │
│  │  unset -f claude &&                      │                   │
│  │  unset LD_* PYTHON* NODE_* BUN_OPTIONS &&│                   │
│  │  unset CLAUDE_CODE_{SAFE_MODE,SIMPLE,    │                   │
│  │    SHELL_PREFIX,SUBPROCESS_ENV_SCRUB} && │                   │
│  │  [$NODE] "$FULLSEND_CLAUDE_BIN" --print  │                   │
│  │    --verbose                             │                   │
│  │    --output-format stream-json           │                   │
│  │    [--settings {hooksSettingsPath}]      │                   │
│  │    --disallowedTools {deniedTools}       │                   │
│  │    --model {model}                       │                   │
│  │    --effort {effort}                     │                   │
│  │    --agent {agent}                       │                   │
│  │    --dangerously-skip-permissions        │                   │
│  │    'Run the agent task'                  │                   │
│  │                                          │                   │
│  │ Background: OIDC refresh about every 4m  │                   │
│  └──────────┬───────────────────────────────┘                   │
│             ▼                                                   │
│  ┌──────────────────┐                                           │
│  │ Extract output    │ SafeDownload() with sanitization:        │
│  │                   │ - Sanitize tree and rebuild Git config   │
│  │                   │ - Restore host settings and shallow      │
│  │                   │ - Validate root; reject unknown layouts  │
│  │                   │ With validation_loop: failures clean up  │
│  │                   │ the repo dir and retry; a validation     │
│  │                   │ failure may get feedback for another     │
│  │                   │ iteration; without feedback rejected     │
│  │                   │ output stops, other failures retry.      │
│  │                   │ Output files are kept for the sweep.     │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────────────────────────────┐                   │
│  │ Validation loop (if configured)          │                   │
│  │                                          │                   │
│  │ Phase 1 — inline validation:             │                   │
│  │ for i := 1; i <= max_iterations; i++ {   │                   │
│  │   if i > 1: ClearIterationArtifacts      │                   │
│  │     (sweep stray processes, clear output)│                   │
│  │   write iteration.env incl. TRACEPARENT  │                   │
│  │   run agent                              │                   │
│  │   if killed at timeout: sweep stray      │                   │
│  │     processes (agent still runs, #7042)  │                   │
│  │   extract output                         │                   │
│  │   SafeDownload (validation may retry)    │                   │
│  │   run validation script                  │                   │
│  │   if pass → break (early exit)           │                   │
│  │   if killed at timeout → break (#7042)   │                   │
│  │   feed feedback → next iteration         │                   │
│  │ }                                        │                   │
│  │                                          │                   │
│  │ Phase 2 — post-loop sweep (#5393):       │                   │
│  │ if no inline pass:                       │                   │
│  │   for i := latest..1 {                   │                   │
│  │     run validation on iteration-i dir    │                   │
│  │     TARGET_REPO_DIR="" (repo dir is      │                   │
│  │       unreliable across iterations)      │                   │
│  │     if pass → use this iteration; break  │                   │
│  │   }                                      │                   │
│  └──────────┬───────────────────────────────┘                   │
│             ▼                                                   │
│  ┌──────────────────┐                                           │
│  │ Post-script       │ Run harness.post_script (host-side)      │
│  │                   │ REPO_DIR set only when last SafeDownload │
│  │                   │ succeeded and validated iteration is the │
│  │                   │ latest; empty otherwise. post-fix.sh and │
│  │                   │ post-code.sh both fail closed on empty   │
│  │                   │ REPO_DIR in their own script logic; the  │
│  │                   │ other validation_loop post-scripts don't │
│  │                   │ reference REPO_DIR at all. code.yaml has │
│  │                   │ no validation_loop, so post-code.sh      │
│  │                   │ can't currently hit this path, but the   │
│  │                   │ check is real, not dead code. There is   │
│  │                   │ no per-iteration repo checkout, so post- │
│  │                   │ fix.sh cannot recover a sweep-validated  │
│  │                   │ non-final iteration; it fails closed     │
│  │                   │ instead of pushing (known limitation,    │
│  │                   │ see #5393).                              │
│  │                   │                                          │
│  │                   │ FULLSEND_VALIDATED_ITERATION_DIR is an   │
│  │                   │ absolute path to the validated           │
│  │                   │ iteration's output dir (independent of   │
│  │                   │ cwd / a relative --output-dir), for      │
│  │                   │ forward compatibility. The scaffold-     │
│  │                   │ embedded post-scripts don't consume it   │
│  │                   │ yet (tracked in fullsend-ai/agents#411)  │
│  │                   │ — they still scan for the last iteration │
│  │                   │ blindly.                                 │
│  │                   │                                          │
│  │                   │ FULLSEND_AGENT_EXIT_REASON is set when   │
│  │                   │ the agent hit a behavioral limit rather  │
│  │                   │ than crashing or succeeding. Known       │
│  │                   │ subtypes: error_max_turns (turn limit),  │
│  │                   │ error_max_budget_usd (cost limit).       │
│  │                   │ Unlike other agent failures (which skip  │
│  │                   │ it unless there is no validation_loop    │
│  │                   │ and a result file parses, #8305),        │
│  │                   │ behavioral exits still run the           │
│  │                   │ post-script so it can report accurately  │
│  │                   │ instead of emitting a misleading "no     │
│  │                   │ changes needed" message. See #6877.      │
│  │                   │                                          │
│  │                   │ FULLSEND_AGENT_EXIT_CODE is set when a   │
│  │                   │ run without a validation_loop runs the   │
│  │                   │ post-script after a failed agent. See    │
│  │                   │ #8305.                                   │
│  └──────┬───────────┘                                           │
│         ▼                                                       │
│  ┌──────────────────┐                                           │
│  │ Delete()          │ openshell sandbox delete                 │
│  │                   │ Cleanup sandbox resources                │
│  └──────────────────┘                                           │
│                                                                 │
└─────────────────────────────────────────────────────────────────┘
```

The `bootstrapEnv()` writes and the `iteration.env` names in this diagram are
the runner's exports. The full, machine-checkable inventory — what every
sandbox receives, per gate and per runtime, and what arrives only through
harness configuration — is the generated [sandbox environment
contract](../../normative/sandbox-env/v1/README.md).

### Sandbox Constants

```go
SandboxWorkspace       = "/sandbox/workspace"
SandboxClaudeConfig    = "/sandbox/claude-config"
SandboxCodexConfig     = "/sandbox/codex-config"
SandboxPiConfig        = "/sandbox/pi-config"
SandboxPiExtensionsDir = "/usr/local/share/pi-extensions"   // image-baked, read-only pi extensions (loaded only via -e)
```

For sandbox workspace layout, agent rule layering, and security scanning
details, see [Agent runtimes](../../runtimes.md).

### Key Sandbox Operations

| Operation | CLI Command | Purpose |
|-----------|------------|---------|
| `EnsureAvailable()` | Check `openshell` binary | Verify runtime available |
| `CheckGateway()` | `openshell gateway ...` | Start inference gateway |
| `ImportProfile()` | `openshell provider profile import ...` | Import openshell provider profile (hash-cached) |
| `ImportProfileVerified()` | Forget cache → import → `list-profiles` | Same, then confirm the gateway lists it (#7218) |
| `EnsureProvider()` | `openshell provider ...` | Register model provider (bare-key form) |
| `Create()` | `openshell sandbox create --image ...` | Spin up container |
| `Exec()` | `openshell sandbox exec ...` | Run command in sandbox |
| `ExecStreamReader()` | `openshell sandbox exec ...` | Streaming stdout reader |
| `Upload()` | `openshell sandbox upload ...` | Copy files into sandbox |
| `UploadDir()` | tar -czf + Upload + Exec extract | Copy directory preserving symlinks |
| `UploadDirs()` | One archive + Upload + Exec extract | Copy several directories (the harness skills) in one round trip |
| `UploadFiles()` | One uncompressed tar + Upload + Exec extract and `mv` | Copy several files to exact paths, with their modes, in one round trip (the fullsend binary, hook scripts, persona files, the `.env`, output schema and host files, and the Codex, pi and OpenCode bootstrap files) |
| `Download()` | `openshell sandbox download ...` | Copy files out of sandbox |
| `SafeDownload()` | Staged download + sanitize | Retry into a fresh staging directory, remove unsupported symlinks, hook entries and per-worktree config, rebuild Git configuration, remove ancestry overrides, restore host settings and the storage format, reject redirecting or unsupported Git layouts, then publish the sanitized tree |
| `CollectLogs()` | Download logs dir | Extract sandbox logs |
| `ExtractTranscripts()` | Download transcripts | Extract conversation transcripts |
| `Delete()` | `openshell sandbox delete` | Destroy container |

### Security: sanitizeDownload()

After downloading files from the sandbox, `sanitizeDownload()` walks and
validates the whole tree, including Git metadata. It:

- **Removes unsupported symlinks** — absolute targets and targets that
  resolve outside the repository are removed; relative in-repo symlinks are
  kept.
- **Removes hooks and per-worktree config** — deletes `hooks` entries and
  `config.worktree` files by case-insensitive name in the supported `.git/`
  directories and recognized submodule stores, whether they are directories,
  files, or symlinks.
- **Removes ancestry overrides and redirects** — deletes `.git/refs/replace/`,
  `.git/info/grafts`, and `.git/objects/info/commit-graph*`, filters
  replacement records out of `.git/packed-refs`, and rejects `commondir`
  redirects and alternate object stores (`objects/info/alternates` and
  `http-alternates`). These checks apply to the supported `.git/` directories
  and recognized submodule stores.
- **Rebuilds Git configuration** — the downloaded configuration is never
  reused. Each repository and submodule store keeps only its declared storage
  format (`repositoryformatversion`, plus the object and ref storage
  extensions); includes, hook paths, fsmonitor commands, filters, credential
  helpers, aliases, URL rewrites, and other executable or credential
  settings are dropped.

Sanitization covers the supported `.git/` directories and recognized submodule
stores. A bare-shaped subdirectory — one holding `HEAD`, `objects`, and `refs`
but no `.git` component — is rejected: Git adopts such a directory as a
repository, and its executable configuration would reach the host. Bare
repositories are not a supported target, and a checkout target containing a
nested `.git` directory, such as a vendored clone, is rejected before upload;
submodules through `.git/modules` are the supported nested layout.

Before upload, Fullsend captures a small set of settings from the host
checkout and restores them after download: the commit identity, the
working-copy hints (including the sparse-checkout booleans), every remote's
fetch and push destinations and push settings, branch tracking, submodule
activation (`submodule.<name>.url` and `.active`, whose destinations are
checked like remote destinations), the `http.<url>.sslCAInfo` and
`.sslCAPath` certificate authority paths CI runners write for private-CA
instances, and the repository storage format. The CA values must be absolute
paths outside the target repository: Git resolves a relative value against the
working tree, and the downloaded checkout could supply a file at any path
inside the repository, so capture fails before upload for a relative value or
one that resolves into the repository, whether directly,
through a symlink (including a dangling one), or through `..` after a
repository component. A non-empty value must never traverse the repository,
not just end outside it. Fullsend requires an explicitly absolute path, so it
also rejects a `~/` value even though Git expands it. A path whose symlinks
cannot be resolved also fails capture. A `sslCAPath` value is checked as a list, since OpenSSL searches every
directory in a separator-delimited list: each element must meet the same
requirement, and a symlink among a directory's entries that resolves into the
repository also fails capture. A CA directory that cannot be read fails
capture too, since its entries cannot be ruled out. Remote
and push destinations are restored in their original order, so push behaviour
is not silently changed. A relative local destination in the target checkout
is restored as the absolute target it named on the host; a relative local
destination in a submodule's own config fails the run instead of being
rebased to a different path, and values from the host's per-worktree config
are included. A relative local submodule destination is resolved against the
trusted checkout that owns it, so it keeps naming the same host path after
the download. Settings outside this list (for example
`remote.<name>.tagOpt`, `submodule.<name>.update`, and `core.worktree`) are
dropped, as are executable settings such as `filter.lfs.*` and
`core.sshCommand`; an LFS checkout therefore comes back with its filters
unset. A destination naming the `ext` transport helper — whose address is an
arbitrary command — or a relative local destination that does not exist on
the host, fails the run rather than being carried over. Other helper
transports are named binaries Git resolves from the host PATH, like unknown
URL schemes, and are restored like any other host-chosen destination.

It rejects downloads with a non-directory or symlinked root `.git`, a root
`.git` file, registered worktrees (`.git/worktrees/`), `.git/commondir`
redirects, alternate object stores, a symlinked module store, a module store
whose declared storage format changed, an unrecognised directory under
`.git/modules/` that Git could still adopt as a store, and repository
extensions it cannot reproduce (such as partial clone or precious objects). A
normal initialized submodule is supported: its in-tree `.git` gitfile must
resolve into the owning checkout's `.git/modules` store, which is sanitized
like the rest of the repository. A gitfile anywhere else, or one naming a
store layout this code does not support, is rejected.

The selected target may be a plain directory or a normal, non-bare checkout
with a real root `.git` directory; a root `.git` file (for example a linked
worktree) or a symlinked `.git` is unsupported. Normal submodules inside the
checkout use the in-tree gitfiles described above. A target without `.git` is a
plain directory unless it has the bare or redirected shape: `HEAD` plus either
`commondir` or both `objects` and `refs`. That shape is detected by presence
alone, without reading Git metadata. These names can occur in ordinary trees,
so only the full combination is rejected. A plain target that already contains
a nested Git checkout is rejected; use a plain directory without Git metadata
or a normal checkout. Fullsend validates the host target after the pre-script
and before upload, then sanitizes and validates the returned tree after
download and before publication, because the agent can alter `.git`. A plain
target may return either a plain directory or a valid checkout; a checkout
target must return a valid checkout. A plain target has no
host settings to restore, so the returned checkout keeps only its declared
storage format. Otherwise, the download is rejected and the local destination
is left unchanged. With a `validation_loop` and `feedback_mode: append`, a
repository-validation failure sends fixed feedback for the next iteration, when
one remains. Without `append`, directly rejected repository output stops the
retries, while other validation, transport, and publication failures keep the
ordinary clean-up-and-retry behavior. A timed-out iteration or the last
iteration stops retries either way. Extracted output files stay in place for
the output-only post-loop sweep.

Git metadata outside the target's root `.git/` directory—for example, selected
through `GIT_DIR` or `--git-dir`—is outside this sanitization guarantee.

Reftable ref storage (`.git/reftable`) is supported when the host Git where
the Fullsend CLI runs is 2.53 or newer; native Git validates its refs, and
known ancestry overrides such as replacement refs are still removed. Older
host Git rejects a reftable input at the pre-upload check and again after
download. File-based repositories keep their existing compatibility; the
Git 2.53+ requirement applies to host-side reftable sanitization. The sandbox
also needs a reftable-capable Git to operate on such a checkout. Native ref
operations use a temporary Git directory with host-created configuration, so
downloaded configuration cannot run hooks during sanitization.

Shallow state is handled separately from sanitization. Fullsend snapshots the
root repository's and every module store's trusted `.git/shallow` state — and,
when cutoffs are present, the set of commits already visible to the host —
immediately before upload. Before publication, host validation, and the
post-script, Fullsend restores the trusted `.git/shallow` bytes (or absence)
unless a verified deepen moved the boundary, in which case the host writes the
verified cutoffs. Removing entries or unshallowing is allowed, and restores the
original trusted marker; fetching objects without changing the boundary is also
allowed.

A sandbox `git fetch --deepen` that only moves the boundary to older commits
the host could not already see is accepted. Fullsend rejects any new cutoff
that was already visible before upload, so a deepen cannot narrow history on a
branch or merge the host already had. If capturing the pre-upload visible
commit set fails (for example on a dangling ref or timeout) or exceeds its cap,
the run itself does not fail when the boundary stays unchanged, but any new
cutoff returned by the sandbox is rejected. Fullsend walks parents
breadth-first from every trusted cutoff the sandbox removed until the queue is
empty, treating returned cutoffs as leaves without expanding their parents. It
reads commits with `git cat-file --batch` and re-hashes every exposed commit
in Go against the trusted object format (SHA-1 or SHA-256), because Git's
ancestry commands do not re-hash objects and a planted loose object could
forge a parent. Every exposed commit must be present and hash to its object
ID, and every new cutoff must be reached by that walk. Verification is bounded
to 65,536 entries in a returned shallow file, 200,000 commits walked, 200,000
visible commits captured, 1 MiB per commit object, and 60 s per git dir. On
success the host writes the sorted, de-duplicated cutoffs so host post-steps
see the deepened boundary.

Any other new boundary is rejected as a content failure before publication,
because agent-chosen cutoffs cannot be trusted. This includes a shallow fetch
of an unrelated branch, a new cutoff that was already visible before upload, a
cutoff added when the trusted snapshot has no shallow marker or its visible
commit set failed capture or exceeded the cap, a missing, truncated, or forged
commit, a malformed entry, and a walk that exceeds its entry-count,
commit-count, or commit-size cap. A walk timeout is not a content rejection;
it fails the download as a retryable error. The simple alternative is to
prepare history before upload, for example by setting `GIT_DEPTH: "0"` on a
GitLab job or `fetch-depth: 0` on `actions/checkout` in GitHub Actions.
Restoration does not undo history rewrites or recover missing objects.

A store the snapshot does not name fails the download when it returns a
non-empty shallow boundary — a submodule cannot be shallow-initialized inside
the sandbox — and an empty marker is removed; a plain target contributes no
trusted marker, so a checkout created in the sandbox must not introduce a
shallow boundary.

---

## Workflow Deployment & Scaffold System

### Scaffold Architecture

The fullsend binary embeds the installation scaffold using Go's `embed.FS`:

```go
//go:embed all:fullsend-repo
var content embed.FS
```

### File Categories

```
fullsend-repo/                      (embedded template)
├── .github/
│   ├── workflows/                  → Thin callers installed to target repo
│   ├── actions/                    → Upstream-only (not installed)
│   └── scripts/                    → Upstream-only (not installed)
├── agents/                         → Layered (runtime, not installed)
├── skills/                         → Layered (runtime, not installed)
├── schemas/                        → Layered (runtime, not installed)
├── harness/                        → Layered (runtime, not installed)
├── providers/                      → Built into the binary (not installed or layered)
├── profiles/                       → Built into the binary (not installed or layered)
├── scripts/                        → Layered (runtime, not installed)
├── env/                            → Layered (runtime, not installed)
├── templates/
│   ├── shim-per-repo.yaml          → Rendered to .github/workflows/fullsend.yaml
│   └── fork-pr-per-repo.yaml       → Rendered to .github/workflows/fullsend-fork-pr.yaml (GitHub)
└── (other files)                   → Not installed by per-repo installs
```

**Four categories:**

| Category | Installed? | Source | Purpose |
|----------|-----------|--------|---------|
| **Installed** | Yes | Scaffold → target repo | `fullsend.yaml` shim (from `templates/shim-per-repo.yaml`), the `fullsend-fork-pr.yaml` fork PR stub (from `templates/fork-pr-per-repo.yaml`) and the `prioritize.yml` thin caller |
| **Layered** | No (runtime) or yes with `--vendor` | Upstream `@main` sparse checkout, or vendored at install | agents/, skills/, harness/, plugins/, scripts/, schemas/, env/ |
| **Built in** | No | Embedded in the `fullsend` binary; `fullsend run` resolves a bare provider name to it | providers/, profiles/ |
| **Upstream-only** | No (layered) or yes with `--vendor` | Referenced directly or vendored at install | .github/actions/, .github/scripts/ |

Runtime skips upstream fetch when `.defaults/action.yml` is present (vendored); layered installs sparse-checkout `fullsend-ai/fullsend@main` into `.defaults/`.

This repository is itself a per-repo install: its `.github/workflows/fullsend.yaml`, `.github/workflows/fullsend-fork-pr.yaml` and `.github/workflows/prioritize.yml` must be byte-for-byte what `CollectPerRepoInstallFiles` renders from the templates with the default upstream ref and runner. `TestLivePerRepoScaffoldFilesMatchInstallRender` in `internal/scaffold` enforces this, so a template change is paired with a re-render of the live file in the same PR.

### File Mode Tracking

Since `embed.FS` doesn't preserve Unix permissions, executable files are tracked in a static map:

```go
var executableFiles = map[string]struct{}{
    "scripts/fullsend-check-output":          {},
    "scripts/install-precommit-tools.sh":     {},
    "scripts/prepare-sandbox-credentials.sh": {},
    "scripts/resolve-precommit-tools.py":     {},
    "scripts/setup-prioritize.sh":            {},
}
```

`FileMode()` returns `"100755"` for scripts, `"100644"` for everything else. A test (`TestFileModeMatchesFilesystem`) validates this map stays in sync with the actual filesystem.

---

## Complete End-to-End Flow: Issue → Agent Run → PR

```
┌─────────────────────────────────────────────────────────────────┐
│           End-to-End: Issue Triage → Code → Review              │
├─────────────────────────────────────────────────────────────────┤
│                                                                 │
│  1. Issue created on target repo                                │
│     │                                                           │
│     ▼                                                           │
│  2. GitHub webhook → triage workflow dispatched                 │
│     │                                                           │
│     ▼                                                           │
│  3. Triage workflow calls .fullsend reusable workflow           │
│     │                                                           │
│     ▼                                                           │
│  4. Workflow requests OIDC token (id-token: write)              │
│     │                                                           │
│     ▼                                                           │
│  5. POST /v1/token → Mint validates, returns scoped token       │
│     │                                                           │
│     ▼                                                           │
│  6. fullsend run --agent triage                                 │
│     ├── Load harness/triage.yaml                                │
│     ├── Create sandbox                                          │
│     ├── Bootstrap (binary, agent, skills, env)                  │
│     ├── Run claude in sandbox                                   │
│     ├── Extract output                                          │
│     └── Cleanup sandbox                                         │
│     │                                                           │
│     ▼                                                           │
│  7. Triage agent labels issue, assigns priority                 │
│     │                                                           │
│     ▼                                                           │
│  8. Coder workflow dispatched (label trigger)                   │
│     │                                                           │
│     ▼                                                           │
│  9. Repeat steps 4-6 with role=coder                            │
│     ├── Coder agent creates branch, writes code                 │
│     └── Opens PR via GitHub App bot                             │
│     │                                                           │
│     ▼                                                           │
│  10. Review workflow dispatched (PR trigger)                    │
│     │                                                           │
│     ▼                                                           │
│  11. Repeat steps 4-6 with role=review                          │
│      ├── Review agent examines diff                             │
│      └── Posts review comments via forge API (GitHub App or GitLab token) │
│                                                                 │
└─────────────────────────────────────────────────────────────────┘
```

---

## Key Source Files Reference

> **Note:** Line counts are approximate and may drift as the codebase evolves.

| File | Lines | Purpose |
|------|-------|---------|
| `internal/cli/root.go` | ~34 | CLI entry point, command registration |
| `internal/cli/admin.go` | ~1400 | `admin` command group and `admin install` |
| `internal/cli/mint.go` | ~1022 | Mint deploy/enroll/unenroll/status |
| `internal/cli/inference.go` | ~408 | Inference WIF provision/status (GCP) |
| `internal/cli/inference_openai.go` | ~900 | OpenAI WIF enrolment: request document, reply import, status/exchange |
| `internal/cli/github.go` | ~966 | GitHub setup/set/status/uninstall/sync-scaffold/enroll/unenroll |
| `internal/cli/github_client.go` | ~130 | GitHub token resolution and authenticated client construction |
| `internal/cli/issues.go` | ~1250 | Issue read/write commands (`fullsend issues get`, `create`, `post-comment`, `link`, `transition`; transitions are in `issues_transition.go`; move is in `issues_move.go`; labels are in `issues_label.go`; components are in `issues_component.go`) |
| `internal/cli/issues_move.go` | ~330 | `fullsend issues move` close-and-recreate CLI (GitHub/GitLab/Jira) |
| `internal/cli/issues_find_duplicates.go` | ~280 | `fullsend issues find-duplicates`: exact-title lookup through `tracker.FindIssuesByTitle`, the shared connection selection of `issues create`, and the exit-code-15 incomplete-search result |
| `internal/cli/issues_label.go` | ~450 | `fullsend issues add-label` and `remove-label`: idempotent label changes, `--only-if-exists` (exit code 13 when skipped) and label-definition metadata, `allowed_targets` checks (including the location an issue currently lives in after a move, rename, or transfer), and the exit-code-12 denial |
| `internal/cli/issues_component.go` | ~320 | `fullsend issues list-components`, `add-component`, and `remove-component` (Jira only): idempotent component changes, `allowed_targets` checks (including the project a moved issue lives in), the exit-code-12 denial, and the exit-code-14 unsupported-operation error |
| `internal/cli/issues_field.go` | ~570 | `fullsend issues get-fields` and `set-fields` (Jira, GitHub, and GitLab): typed multi-field reads and idempotent writes through `tracker.Fielder` (`tracker.JiraClient`, `tracker.ForgeClient`, `tracker.GitLabFieldClient`), `allowed_targets` checks (including the project a moved issue lives in), and exit codes 12, 14, 15 (field not defined), and 16 (validation error) |
| `internal/cli/issues_target.go` | ~250 | `issues create` and `issues move` destination policy: connection selection, `allowed_targets` checks, and the exit-code-12 denial error |
| `internal/cli/issues_from_url.go` | ~420 | Shared `--from-url` resolution for the single-issue `issues` commands: URL shape to tracker/project/number, the configured-instance check (exit code 12 before any request), explicit-flag conflicts, and the pull/merge request refusal (exit code 14) unless the command opts in (`allowPullRequests`, `allowMergeRequests`; only `post-comment` accepts GitLab merge requests, which it routes to the merge request notes endpoint) |
| `internal/cli/jira.go` | ~115 | `jira` command group and the shared project config (Jira gateway project configuration; the `grant` and `service-account` subcommands are in their own files) |
| `internal/cli/jira_grant.go` | ~315 | `fullsend jira grant add/show/remove` — the `fullsend.grants` project entity property, an object of grants keyed by repository |
| `internal/cli/jira_serviceaccount.go` | ~200 | `fullsend jira service-account add/remove` — the gateway service account's project role membership |
| `internal/cli/tracker_client.go` | ~122 | Tracker client factory (GitHub/GitLab/Jira) |
| `internal/cli/journal.go` | ~170 | Explicit protected-host journal operations and conservative conflict recovery |
| `internal/cli/run.go` | ~1923 | Agent execution lifecycle |
| `internal/mint/main.go` | ~95 | GCF token mint entry point (wiring only) |
| `cmd/mint/` | ~285 | Standalone mint server (no GCP dependency) |
| `internal/mintcore/` | ~1425 | Shared mint library (handler, OIDC verifiers, GitHub API) |
| `internal/dispatch/gcf/provisioner.go` | ~1959 | GCP infrastructure provisioner |
| `internal/dispatch/cf/workersrc/` | ~800 | CF Worker adapter for mint (WASM bridge, I/O only) |
| `internal/sandbox/sandbox.go` | ~459 | OpenShell sandbox operations |
| `internal/harness/harness.go` | ~486 | Harness YAML parsing |
| `internal/layers/layers.go` | ~159 | Layer interface and stack |
| `internal/scaffold/scaffold.go` | ~146 | Embedded template system |
| `internal/inference/inference.go` | ~26 | Provider interface |
| `internal/inference/vertex/vertex.go` | ~80 | Agent Platform (Vertex AI) implementation |
| `internal/inference/actionsoidc/actionsoidc.go` | ~250 | Provider-neutral GitHub Actions OIDC assertion fetch (inference gateway route, and the first step of the OpenAI exchange) |
| `internal/inference/openaiwif/openaiwif.go` | ~260 | OpenAI Workload Identity Federation token exchange (runner-side) |
| `internal/cli/run_openai.go` | ~550 | OpenAI credential resolution, run-scoped provider lifecycle and refresh |
| `internal/config/config.go` | ~264 | Per-repo config structures |

## See Also

- [Running agents locally](../user/running-agents-locally.md) — Run agents locally (binary download, GCP credentials, per-agent env vars)
- [Getting Started](../getting-started/) — Standard per-repo installation
- [Advanced setup](../infrastructure/advanced-setup.md) — Alternative installation paths and setup flags
- [Mint service administration](../infrastructure/mint-administration.md) — Deploying and managing the token mint
- [Infrastructure Reference](../infrastructure/infrastructure-reference.md) — Infrastructure details
- [Configuring Agents](../user/customizing-agents.md) — User configuration guide
