# herdr-core (hc) backend

Homelab fork. quartermaster can drive its agents through herdr-core (`hc`,
tested against 0.1.22) instead of herdr (0.9.x). herdr stays the default and
its code path is unchanged: every `Herdr` method in `herdr.go` gained one
guard that hands the call to the other backend when one is configured, and
nothing else in `herdr.go` moved. The hc side lives in new files:

| File | What |
| --- | --- |
| `mux.go` | `[mux]` config, the `muxBackend` interface, backend selection, `quartermaster mux` |
| `hc.go` | the hc backend: JSON-RPC client on hc's socket, terminals, worktrees, docs |
| `park.go` | `quartermaster park` (ws-park in Go, for both backends) |
| `hc_test.go` | unit tests against a fake hc socket |
| `hc_integration_test.go` | end-to-end against a real hc in a private session |

Edits to upstream files are one-liners: `firstTab()` instead of slicing a
herdr pane id (dispatch.go, resume.go), `viewRPC()` instead of
`socketRPC{herdrSocket()}` (main.go, configure.go), `muxReadHint()` in the
coordinator guide (context.go), `muxSelfFrom` for the shim's actor
(shim.go), `[mux]` in Config plus its validation (config.go), the `park`/`mux`
dispatch and usage lines (main.go), and `Agent.Tokens` (herdr.go).

## Enabling it

```toml
# ~/.config/quartermaster/config.toml
[mux]
backend = "hc"          # "herdr" (default) or "hc"
# bin = "hc"            # hc's executable; $HC_BIN_PATH overrides
# socket = ""           # default: $HC_SOCKET, `socket` in herdr-core's config.toml,
                        # $XDG_RUNTIME_DIR/herdr-core/<session>.sock, /run/user/<uid>/herdr-core/,
                        # else ~/.local/state/herdr-core/<session>/<session>.sock ($HC_SESSION or "default")
# worktree_dir = ""     # default: <repo>.worktrees/<branch> beside each repo
```

`QUARTERMASTER_MUX=hc` (or `herdr`) overrides the config for one process.
`quartermaster mux` prints the backend, its socket and (hc) the core's
version. A core that is not running is started once with `hc server start`,
as any hc command would.

quartermaster talks to hc over its JSON-RPC socket (plain mode, one request
per connection). It never runs the `hc` CLI except to wake a stopped core.

## How herdr maps onto hc

hc has no workspaces, tabs or panes: only terminals (address `t7`, or
`machine/t7` on an added machine), a name unique among live terminals,
`k=v` labels, and an agent status the program reports itself over OSC 7501.
A worker is **one terminal whose program is the agent**, named exactly as
its herdr agent was (`agentName(bead)`, e.g. `hub-1a2`).

| herdr (0.9.5) | hc (0.1.22) | Notes |
| --- | --- | --- |
| `agent list` | `terminal.list` | Live terminals with a `qm.kind` label, or that ever reported a status. `name`→Name (else the address), `address`→PaneID, `status.state`→Status, `status_ms`→Seq, `foreground.cwd`/`cwd`→Cwd, labels `qm.sh_*`→Tokens. Machine terminals are filtered by their `machine/` prefix. Native pi-rpc workers are merged in as before. |
| agent_status idle/working/blocked/done/unknown | OSC 7501 idle/working/blocked/done/error, null | `error`→`blocked` (a person is needed); no report→`unknown`. |
| state_change_seq | `status_ms` (else `created_ms`) | Changes whenever the status word changes; only compared and sorted. |
| `worktree create --base` | `git worktree add -b <branch> <dir> origin/<base>` (else `<base>`) | Run locally, or through `machine.exec` (`on`) for a host's machine. |
| `worktree open` | finds the branch's worktree in `git worktree list`, else `git worktree add <dir> <branch>` | |
| `worktree list` | `git worktree list --porcelain` | First entry is the main checkout (not linked). `open_workspace_id` is always empty, so resolve and sweep remove worktrees with git, as upstream already does for unopened ones. |
| `worktree remove --workspace` | (unused) | Never reached: hc worktrees carry no workspace id. |
| `workspace create` (coordinator) | remembered; the terminal starts at agent start | |
| `workspace get` / `rename` | unsupported (error) | Only used to relabel herdr-era coordinator workspaces, which hc has none of. |
| `tab rename` | label `qm.title` | Set on the pending terminal before it starts. |
| `pane run <env>` | recorded, then run before the agent: `terminal.run` `line` = `<env>\nexec <agent argv>` | The agent is the terminal's program, so `/exit` ends the terminal (as herdr's agent left the pane). On a live terminal, `terminal.send`. |
| `agent start --kind --pane --timeout 30000` | `terminal.run {name, cwd, line, labels, env, no_parent, outlive_parent, no_notify}`, then `terminal.get` until the first idle/done report (30 s) | Not ready in 30 s → `agent_not_ready`, so dispatch queues the brief for the ticker, as with herdr. Finished terminals of the same name are removed first. |
| `pane process-info` | `terminal.get` → `foreground.argv`, plus the launch argv from label `qm.argv` | An agent may rewrite its process title; the launch-mode and MCP checks need the args. |
| `pane list --workspace` | unsupported (error) | Only reached with a workspace id, which hc never gives. |
| `agent prompt` | `terminal.send` | hc refuses a `blocked` agent (it would answer its dialog); quartermaster passes the error on. hc waits up to 60 s for a person's unfinished draft. |
| `agent read --source visible --lines N` | `terminal.read {lines: 0}`, trailing blank rows dropped, last N lines | |
| `agent send-keys` | `terminal.keys` | Same names (enter, up, down, esc, digits); `ctrl-x`→`ctrl+x`. Keys work while blocked. |
| `agent rename` | unsupported (error) | hc names are fixed at start; only herdr-era legacy names were renamed. |
| `agent focus` | no-op | hc draws nothing. A person takes a worker over with `hc attach <name>` (Ctrl+\ detaches). |
| `notification show` | doc `quartermaster-notifications` (last 50 `{at,title,body}`) | hc has no notifications; a client (herdr-app, wherdr) can show the doc. Desktop/Slack delivery (`digest --deliver`) is unchanged. |
| `pane report-metadata --token --ttl-ms` (sidebar) | labels `qm.sh_state`, `qm.sh_rank` | Labels have no TTL: a dead ticker leaves its last tokens. Repeats are skipped, so the sidebar keep-alive costs nothing. `ClearState` sets them empty (removes them). |
| `agent.view.set` / `.clear` (socket) | doc `quartermaster-view` (`doc.set`, null to clear) | The same view spec herdr got, for a client that draws a sidebar. |
| `plugin pane open` (board, digest) | `terminal.run` named `qm-board` / `qm-digest` running `quartermaster board` / `digest show` | `hc attach qm-board`. |
| `--machine <label>` | `on: <machine>` for run/exec, `machine/<target>` addresses | The host's `machine` is the hc machine name. ssh/podman `hostExec` (fetch, probes) is unchanged. |
| `workspace close` (ws-park) | `terminal.kill` + `terminal.rm` | `quartermaster park`; the worktree and the conversation stay. |
| herdr event stream | not needed | quartermaster never subscribed to herdr events; the ticker polls `Agents()` each tick, and does on hc too. `events.subscribe` would only shave latency. |
| `HERDR_PANE_ID` | `HC_TERMINAL_ID` | The executor shim's plan actor ("worker <id>") takes whichever is set. |
| `HERDR_SOCKET_PATH` / `herdr_socket` | `[mux] socket` / `HC_SOCKET` | `coordSocket()` returns the hc socket on hc, so `ticker status` names it. |
| (herdr read the screen) | Claude hooks via `--settings` | See below. |

### Agent status: who reports it

herdr inferred state from the screen. hc never does: a program that does not
speak OSC 7501 has no status. So on hc, quartermaster starts Claude with an
extra `--settings '<json>'` whose hooks print OSC 7501 to the terminal
(`/dev/tty`, else the tty of the hook's parent):

| Claude hook | status |
| --- | --- |
| SessionStart | idle |
| UserPromptSubmit, PostToolUse | working |
| PreToolUse `AskUserQuestion` | blocked, kind=question |
| Notification `permission_prompt\|elicitation_dialog` | blocked, kind=permission |
| Stop | done |
| SessionEnd | clear |

These merge with the user's own hooks (bd prime etc.). `--strict-mcp-config`
workers are unaffected: the flag only governs MCP servers.

- **pi**: hc's own docs use pi as their example agent and wait for its 7501
  report, so pi is expected to report natively. Not verified here.
- **codex, muse**: get no hooks. Unless they report 7501 themselves they stay
  `unknown`: dispatch returns "at a startup prompt, the brief is queued" and
  the ticker never delivers it (it waits for idle/done). Use claude or pi
  workers on hc until they do.

### Environment a worker gets

`terminal.run` sets, on top of the core's environment and the `export` line
quartermaster always ran (`BEADS_ACTOR=<kind>`, `BEADS_DIR`, `[agents.<kind>]
env`, the executor socket and shim PATH):

- `QUARTERMASTER_MUX=hc`, so quartermaster commands the worker runs use hc
  whatever their config says;
- `QUARTERMASTER_AGENT=<name>`, the worker's agent name;
- `HC_SOCKET=<socket>` (local workers only), so `hc` inside reaches the same
  core;
- `HC_TERMINAL_ID` (set by hc itself).

`BEADS_ACTOR` is unchanged: the agent kind, set by quartermaster, never
derived from a pane id.

Programs in hc terminals get the core's environment (its login shell's
exports), not the caller's. Anything a worker needs beyond the above belongs
in `[agents.<kind>] env` or the login profile.

## Fork features on hc

- **Slots cap**: `checkSlots` counts `Agents()`, which on hc is every live
  terminal with a `qm.kind` label or a status report (as herdr counted every
  agent). The board terminal (`qm-board`) is not an agent.
- **Gitea, SEB rename, MCP sets**: untouched by the backend. MCP mismatch
  checks read the launch argv from `qm.argv`.
- **Resume**: a parked or exited worker's branch has a worktree and no live
  terminal, so `resume` opens it and starts a new terminal with the kind's
  resume args (`claude --continue`).
- **Sweep / resolve**: git removes worktrees (no workspace ids on hc).
- **Park**: `quartermaster park [--keep N] [--dry-run] [<agent>...]` replaces
  ws-park.sh on both backends (default keep: `$QM_SLOTS`, else this host's
  slots). Same ranking: dead first, then idle/done quiet-longest, needs-you
  last; never the coordinator, a working agent, or one blocked at a prompt.
  herdr's "focused" exclusion has no hc equivalent.
- **Board, ticker, digest**: unchanged; the board's focus key is a no-op on hc
  (attach instead).
- **wherdr**: `quartermaster dispatch|resume|resolve` keep their flags and
  output. Pane ids in messages are terminal names (`started claude on hub-1
  (hub-1, branch ...)`), which `hc attach` accepts.

## Not supported on hc

- pi-rpc adoption and handoff (`rpc prepare`, `rpc handoff-prepare`): they
  read herdr's process info and pi session metadata. They fail with "not
  supported on the hc backend". Native pi-rpc workers themselves (dispatch
  `--backend pi-rpc`) need no multiplexer and still work.
- `Agent.Session` (herdr's agent_session) is empty on hc, so pi's
  session-file features (pi ask/answer over its control socket, the pi
  coordinator inbox) do not engage for pi TUI workers.
- herdr plugin hooks (`startup`, `action`, `configure` as a plugin action):
  hc has no plugins. Start the ticker with `quartermaster ticker start`.
- Notifications and the sidebar exist only as a document and labels for a
  client to render.

## Tests

- `go test -run 'TestHC|TestParkPlan|TestParseWorktrees|TestFirstTab|TestMuxSelf' .`:
  the backend against a fake hc socket (no hc needed).
- `HC_TEST_BIN=/path/to/hc go test -run TestHCIntegration -v .` (or hc on
  PATH): a private core (`HC_SESSION=qmtest-<random>`, its own XDG
  directories, runtime dir under /tmp when $TMPDIR is too long for a socket
  path, stopped at the end) runs the real `dispatch` with a fake bd and a fake
  claude that reports status by running the very hook commands quartermaster
  gives Claude. It checks dispatch → idle → brief → done, a second dispatch
  finding the worker, prompt → working → done, labels as tokens, launch argv,
  keys, park (terminal gone, worktree kept), resume (`--continue`, settled),
  `/exit` ending the terminal, and resolve removing the worktree. Skipped
  without hc.

Remote machines (`on`, `machine/t7`, `machine.exec`) are covered by unit
tests only.

## Labels clients read

Every worker terminal carries `qm.bead` (the bead id exactly as bd has it, since
the terminal name is agentName's lowercased form) and `qm.worktree` (the
worktree path), besides `qm.branch`, `qm.title`, `qm.kind`, `qm.role`, `qm.argv`
and `qm.tool`. wherdr's beads plugin links agents to beads by `qm.bead`, then
`qm.branch` / `qm.worktree`.
