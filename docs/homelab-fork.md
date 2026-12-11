# Homelab fork

This fork ([simonellistonball/herdr-quartermaster](https://github.com/simonellistonball/herdr-quartermaster))
tracks upstream `main` by merging it, and keeps these additions on top:

- **Gitea**: PRs, checks, reviews and Actions runs on Gitea hosts, through `gt` (below).
- **MCP sets**: each worker starts with only the MCP servers its bead needs (below).
- **Worker slots**: `[hosts.<name>] slots` caps live workers per host on every dispatch path.
- **herdr-core (hc)**: `[mux] backend = "hc"` drives agents through hc terminals instead
  of herdr; see [hc-backend.md](hc-backend.md). Upstream features built on herdr
  workspaces and panes (role workspaces, shift handoffs, pi RPC adoption) say so
  and stop under hc. Every hc agent carries `herdr.space`/`herdr.tab` labels, so
  the Herdr app shows each worker in a space of its own, nested under its repo.
- **Board detail**: bead descriptions and notes laid out as lists and paragraphs.

The human decider is set with upstream's `operator` setting (`operator = "SEB"`
in the homelab config), not a fork rename.

## Gitea

This fork also follows PRs and Actions runs on Gitea. A repository whose
`origin` is on one of `gitea_hosts` is read through Gitea's REST API by way of
[`gt`](https://gitea.com/gitea/cli) (`gt api`), which must be logged in to each
host (`gt auth login --host <host>`); every other repository goes through `gh`
as before, so GitHub and Gitea repos can sit in the same `repos`.

```toml
gitea_hosts = ["gitea.example.com"]  # default: the host of $GITEA_HOST, if set
gitea_cli = "gt"                     # default
```

Bead notes that link `https://<gitea host>/<owner>/<repo>/pulls/<n>` and
`.../actions/runs/<id>` are followed like GitHub's. Prompts and worker briefs
for a Gitea repo name `gt` commands (`gt pr checks`, `gt pr view --comments`,
`gt pr merge --auto --squash`, `gt run view --log`); the two `gh pr merge`
flags gt lacks become the API calls behind them (`--match-head-commit` is a
`POST .../pulls/<n>/merge` with `head_commit_id`, `--disable-auto` a
`DELETE .../pulls/<n>/merge`).

A base branch that requires no approving review (common on Gitea) would
otherwise leave every merge to the operator, because the merge gate wants an
independent current-head review. The coordinator's approval stands in for it:
`quartermaster review approve <bead> --pr <url> --head <sha> --by coordinator`
records it in quartermaster's journal, pinned to that head (the bead gets a
`REVIEW APPROVED:` note as a mirror; a note alone never counts), and the worker
merges at that head once `quartermaster review check` passes. A new head voids
it. It waives only the independent review: checks, threads, ownership and the
dial still apply. The journal is on the coordinator's host, so a worker on
another host finds no approval and leaves the merge to the operator.
`review approve` refuses a worker session (`QUARTERMASTER_BEAD` on it or any
ancestor process, read from Linux `/proc`; where the tree can't be read, as on
macOS, it refuses outright) and always runs the bead's merge check, even `--by`
the operator. That stops mistakes and casual misuse, not a worker on the same
Unix account that sets out to forge a record: detaching from its process tree
(`setsid`, `systemd-run --user`, `at`) or appending to the journal takes one
command. A real boundary needs an identity
the worker doesn't hold, such as the coordinator reviewing through its own forge
account.

Where Gitea has no equivalent, quartermaster approximates:

- `reviewDecision` and `mergeStateStatus` come from the PR's reviews, its head's
  combined commit status and the base branch's protection rule (required
  contexts, which may be globs, and required approvals). A required context
  that hasn't reported counts as pending, as GitHub's EXPECTED does. `warning`
  and `skipped` statuses pass.
- Review threads are review comments grouped by file and line: resolved when
  any comment in the group is, outdated when Gitea no longer places them.
- Gitea's scheduled merge (auto-merge) isn't read, so a Gitea PR never reports
  auto-merge on, and the "auto-merge was turned off" nudge never fires.
- `verify` (stale-bead checks) stays GitHub-only and skips Gitea PRs and runs.

Gitea's API has no rate limit to budget for, but each pass costs one `gt api`
call per repository listing plus three or four per open PR, so many repos
with a short `gh_seconds` mean many requests.

## MCP sets

Every MCP server a Claude session loads costs it context on every request, and
a session loads all it can find: the user's and the project's servers, every
installed plugin's, and the claude.ai connectors of the account it runs on (45
servers and 79 MCP tools in one homelab workspace, against 1 and 1 with
codegraph alone). With `[mcp] strict`, each claude worker starts with
`--strict-mcp-config` and only the servers its bead needs:

- `[mcp] default`, the minimum every worker gets (unset: the catalogue's
  `defaultOn`),
- `[mcp.repos] <repo>`, for every bead in that repository,
- one per `mcp:<name>` label on the bead.

```toml
[mcp]
strict = true
catalog = "~/.config/cws/mcp-catalog.json"  # default; {"servers": {...}, "descriptions": {...}, "defaultOn": [...]}
# default = ["codegraph"]                   # unset: the catalogue's defaultOn
coordinator = []                            # the coordinator's set; unset: default

[mcp.repos]
radar = ["playwright"]
```

The catalogue is that file's servers plus those in `~/.claude.json`: the
user's, and the bead's repository's own ("local" scope, keyed by its main
checkout). `quartermaster mcp list [<bead>]` shows them, with what a bead gets.
The coordinator picks servers at dispatch (`dispatch <bead> --mcp a,b`, or
`quartermaster mcp add <bead> a b`), and its guide tells it to add only what the
task needs. A worker that finds it needs another runs `quartermaster mcp add`
itself; the ticker then relaunches it once idle with `--continue`, keeping its
conversation, as it does for a launch-mode change. A worker running without
strict, or with another set than its bead's, is relaunched the same way.
Dispatch refuses a bead that names a server no catalogue defines. Each
worker's config is written to `<state dir>/mcp/<agent>.json`, readable by the
user only, since server definitions can hold tokens. Remote hosts and other
agent kinds are unaffected.

