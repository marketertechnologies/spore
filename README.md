<p align="center">
  <img src="docs/logo.png" alt="spore" width="850">
</p>

# spore

[![CI](https://github.com/versality/spore/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/versality/spore/actions/workflows/ci.yml)
[![Coverage](https://codecov.io/gh/versality/spore/branch/main/graph/badge.svg)](https://codecov.io/gh/versality/spore)

Spore is a small, local harness for LLM coding agents. It plants rules,
task files, hooks, validation gates, and tmux worker sessions into an
existing repo so agents can work on explicit tasks without turning the
project into a SaaS workflow.

**Status:** beta. The kernel, bootstrap stage gates, fleet coordinator,
budget tracking, and evidence-gated task closes are in place and are
being dogfooded on live projects.

## What It Feels Like

Spore keeps agent work inside the repo and tools you already trust. It
adds just enough structure for agents to take real tasks without hiding
their work in chat:

- tasks are explicit work orders, not remembered prompt context;
- each active task gets its own git worktree and tmux session;
- a coordinator starts workers, watches progress, and reaps stale
  sessions;
- hooks and lints stop obvious bad moves before task close;
- done requires evidence: commits, changed files, tests, or a written
  reason a proof does not apply.

The result is closer to a disciplined local workshop than a hosted
agent platform. You can attach to tmux, read the task file, inspect the
branch, kill the fleet, or run the same checks yourself.

## Operator Flow

Install the CLI with Nix:

```sh
nix profile install github:versality/spore
```

Or build from a checkout with Go 1.25+:

```sh
go build -o ~/.local/bin/spore ./cmd/spore
```

Adopt an existing project:

```sh
cd /path/to/project
spore bootstrap
```

`spore bootstrap` is re-entrant. Each run checks what it can prove,
records the completed gates, then prints the first blocker that still
needs operator or repo work. It exits 0 once every stage is done and 3
while a stage blocks, so a script can tell the two apart. In plain terms, bootstrap moves through:

1. map the repo and collect project facts;
2. find the test and validation commands;
3. document how credentials are supplied without storing secrets;
4. confirm the README matches the real workflow;
5. run validation and confirm the pilot/agent rules are aligned;
6. enable the worker fleet.

The CLI still uses short stage ids such as `repo-mapped`,
`validation-green`, and `worker-fleet-ready` so agents can resume the
same bootstrap without guessing.

When the project is worker-ready, create work and start the fleet:

```sh
spore task new "first task"
spore fleet enable
spore fleet reconcile
```

Worker sessions live under tmux names like
`spore/<project>/<slug>`. The coordinator session is
`spore/<project>/coordinator`.

Fresh-server install uses nixos-anywhere:

```sh
spore infect 203.0.113.7 --ssh-key ~/.ssh/id_ed25519
```

`spore infect` is destructive: it wipes the target host and installs
NixOS over SSH. Point it only at a freshly provisioned Linux VM that is
root-reachable over SSH, can kexec, and has no data worth keeping. The
machine running spore needs Nix with flakes enabled plus `ssh` and
`ssh-keygen` on PATH.

The `--ssh-key` value is the private key nixos-anywhere uses to log
into the target during install. Its `.pub` sibling must exist because
spore writes that public key into the installed system for post-install
root SSH access:

```sh
ssh-keygen -y -f ~/.ssh/id_ed25519 > ~/.ssh/id_ed25519.pub
```

By default spore stages the bundled minimal flake from
`bootstrap/flake/`. Pass `--flake <path-or-attr>` when the target needs
your own NixOS config, disk layout, packages, or host settings:

```sh
spore infect 203.0.113.7 \
  --ssh-key ~/.ssh/id_ed25519 \
  --flake ./nixos#web-1
```

The kickstart path is one command that installs NixOS, copies the
current repo to the box, and starts the coordinator handoff surface
under the `spore` user. Choose the initial coordinator provider and
model explicitly:

```sh
spore infect 203.0.113.7 \
  --ssh-key ~/.ssh/id_ed25519 \
  --repo /path/to/project \
  --coordinator-agent claude \
  --coordinator-model sonnet

ssh -t spore@203.0.113.7
```

For a Codex-backed coordinator, use the Codex provider, model, and
reasoning effort instead:

```sh
spore infect 203.0.113.7 \
  --ssh-key ~/.ssh/id_ed25519 \
  --repo /path/to/project \
  --coordinator-agent codex \
  --coordinator-model gpt-5.5 \
  --coordinator-effort high
```

If the selected agent needs interactive login, `ssh -t spore@<ip>`
attaches to the coordinator tmux pane and leaves the agent login chooser
visible.

See [docs/infect.md](docs/infect.md) for full flag behavior and
failure hints.

## Matter Plugins

Matter plugins pull work from external sources (Linear, GitHub
Issues, ad-hoc adapters) and mirror local task transitions back to
them. Configure one or more in `spore.toml` under
`[matter.<name>]`, or via `SPORE_MATTER_<NAME>__<KEY>` env vars
when the NixOS module is the source of truth (the loader merges
both).

The fleet reconciler runs `Sync` against every enabled matter
before it enumerates tasks, so new upstream tickets land as
`tasks/<slug>.md` files automatically on the next pass. When a
task carrying matter metadata flips to done, an `OnDone` hook
mirrors the close back upstream; a fallback sweep on the next
`Sync` covers misses (reconciler off, adapter down, task edited
out of band).

Tasks created by a matter carry three frontmatter keys: `matter`
(adapter name), `matter_id` (upstream id), and `matter_url`
(deep link, optional).

### Linear

The bundled `linear` adapter polls a configured team for issues in
a ready state, projects each one to `tasks/<slug>.md`, pushes the
issue to in-progress, and mirrors `status: done` flips back to a
configured done state.

```toml
# spore.toml
[matter.linear]
enabled = true
team = "MAR"                       # team key, required
ready_state = "Ready"              # default
in_progress_state = "In Progress"  # default
done_state = "Done"                # default
api_key_env = "LINEAR_API_KEY"
# or, when the NixOS module supplies the secret via systemd:
# api_key_file = "linear-api-key"
```

For NixOS deployments, configure the same shape under
`services.spore-fleet.matters.linear`. Secrets ride systemd
`LoadCredential` and never enter Nix evaluation or `/nix/store`.
See [nixosModules/spore-fleet.nix](nixosModules/spore-fleet.nix).

## Worker Mix

The fleet reconciler picks a worker agent (Claude, Codex, or any
binary on PATH) for each task it spawns. Default behaviour without
`spore.toml` is "all Claude". To run a mix, declare a default,
optionally a ratio, and optionally rules keyed on a task's
`complexity:` extra:

```toml
# spore.toml
[fleet.workers]
default = "claude"

[fleet.workers.ratio]
claude = 70
codex = 30

[fleet.workers.rules]
mechanical = "codex"
deep = "claude"
```

Selection precedence:

1. An explicit `agent:` already in the task frontmatter wins.
2. A rule whose key matches the task's `complexity:` value wins next.
3. Otherwise the ratio balancer picks the agent whose currently
   spawned share is furthest below its target share, so the active
   fleet converges on the configured split.
4. Otherwise `default` (or `claude` when omitted) is used.

The picked agent is written back into the task's frontmatter
`agent:` when reconcile spawns the session, so downstream tools see
the same answer the launcher used. Coordinator agent selection lives
under the separate `[coordinator]` section and is never subject to
the worker ratio.

A project without `spore.toml` (or an operator who must not edit it)
sets the worker default host-side instead:

```
spore fleet worker-agent            # print the effective default and its source
spore fleet worker-agent codex      # write it to <state dir>/workers.toml
spore fleet worker-agent --clear    # drop the host-side key
```

`<state dir>` is `$XDG_STATE_HOME/spore/<project>`. The file takes the
same `[fleet.workers]` tables; a key or table set there wins over
`spore.toml` (a ratio or rules table replaces the whole map). Role-loop
panes (`loop: role`) take the task's `agent:`, else this effective
`default`, else `claude`; they never use ratio or rules, so one task's
engineer and reviewers stay on one agent. `SPORE_AGENT_BINARY` is the
claude worker launcher and is ignored for `agent: codex`, which starts
codex on the brief directly.

### Model and effort per role

Each role can pin the model and effort its agent CLI starts with. Unset keys keep the CLI default:

```toml
# spore.toml
[agents.coordinator]
model = "opus"
effort = "high"        # low|medium|high|xhigh|max (very-high = xhigh)

[agents.worker]
model = "sonnet"

[agents.engineer]
effort = "xhigh"

[agents.reviewer]      # both reviewer slots
model = "sonnet"

[agents.reviewer.B]    # one slot, over [agents.reviewer] key by key
effort = "low"
```

A task overrides its own panes with `model:` and `effort:` in the frontmatter, for every pane that runs the task's agent (a reviewer slot pinned to another agent keeps its config). Claude gets `--model` / `--effort`; codex gets `-m` / `model_reasoning_effort` and rejects `max`. An unset codex effort still follows the task's `complexity:`, an unset codex model `SPORE_CODEX_MODEL`. `[agents.coordinator]` `model` wins over `[coordinator]` `model`; `spore coordinator swap` to the other driver drops the effort. Launchers read `SPORE_AGENT_MODEL` / `SPORE_AGENT_EFFORT` (worker) and `SPORE_COORDINATOR_MODEL` / `SPORE_COORDINATOR_EFFORT` (coordinator). `spore fleet status` and `spore task status` print what each pane resolves to. Unknown `[agents.*]` tables and keys warn on stderr. The reviewer slot `effort` under `[fleet.reviewers.<A|B>]` is the `/code-review` level, not this one.

### Coordinator token caps

The coordinator's Stop hook (`spore coordinator token-monitor`) reads the context size when a turn ends and asks for a wrap past three caps. Unset keys keep the defaults:

```toml
# spore.toml
[coordinator]
token_soft = 650000    # default 250000: one reminder, wrap at the next natural break
token_wrap = 720000    # default 290000: finish the unit in flight, then wrap
token_force = 750000   # default 300000: wrap immediately
```

Each cap comes from its env var (`SPORE_COORDINATOR_TOKEN_SOFT`, `_WRAP`, `_FORCE`), else `spore.toml`, else the default. The env vars reach coordinator sessions from the reconciler's environment, so `services.spore-fleet.extraEnv` sets them host-wide. A new value reaches a coordinator when its tmux session is next created (kill it and let the reconciler spawn it), not on a respawn inside the session. A tmux server that itself inherited one of these vars keeps handing it to new sessions after the var is removed: clear it with `tmux set-environment -g -u SPORE_COORDINATOR_TOKEN_FORCE` (same for `_SOFT`, `_WRAP`). A `spore.toml` edit takes effect on the next Stop, without a respawn.

Setting only the force cap moves the unset ones with it: wrap = force - 10000, soft = force - 50000 (a force of 50000 or less keeps the default proportions instead). An unset soft cap that would land at or above the wrap cap is put 40000 under it instead (in the default proportions for a wrap of 40000 or less). A cap you set is never replaced by a derived one. A value that is not a positive integer is ignored, and caps that do not resolve to soft < wrap < force are replaced by safe ones: the defaults, or, when a cap is set below 300000, caps derived from the lowest such one as the force cap (values of 50000 or less are taken for typos and skipped). Both are reported to the operator when a turn ends, by `spore coordinator start|restart|status|swap` and by the reconciler; `spore config check` checks key names only.

The monitor only checks when a turn ends, so one long turn can run far past a cap (408k was seen against the 300k force cap): leave headroom between `token_force` and the model's context window. All three caps must fit the model in use.

## Editor

The coordinator can connect to the operator's VS Code window (Claude
Code's `/ide`) so the editor selection and diagnostics reach it. Off
by default; opt in per project:

```toml
# spore.toml
[editor]
auto_connect_ide = true
```

When on, the kernel spawns the coordinator session with
`CLAUDE_CODE_AUTO_CONNECT_IDE=1`. Claude Code then connects to the
window whose workspace folders contain the project root; with no such
window it stays unconnected. An operator-set
`CLAUDE_CODE_AUTO_CONNECT_IDE` wins over the knob. Workers and role
panes never get it: one Claude Code instance holds a window at a time.
See [docs/todo/editor-integration.md](docs/todo/editor-integration.md).

## Graceful Deployment

When the NixOS module is enabled with `gracefulDeploy.enable =
true` (the default), pre and post activation hooks drain active
workers around `nixos-rebuild switch` and colmena deploys:

- pre-activation disables the kill-switch, tells every worker
  and role loop to wrap up (`spore task tell`; a role loop's tell
  reaches its active pane), waits up to `gracefulDeploy.timeout`
  seconds for their sessions (`spore/<project>/<slug>` and
  `spore-role/<project>/<slug>/<role>`) to exit, then kills any
  holdouts;
- post-activation re-enables the kill-switch so the next
  reconcile pass repopulates the fleet. On `nixos-rebuild switch` /
  `test` this runs as `spore-fleet-graceful-post.service`, which the
  activation script queues in `/run/nixos/activation-restart-list`;
  switch-to-configuration starts it after `/run/current-system`
  points at the new system, so respawned coordinators find their
  SessionStart hooks under `/run/current-system/sw`.

The `preScript` and `postScript` paths are also exposed as
read-only options so a colmena `deployment.preActivation` /
`postActivation` hook can drive the same drain remotely. Set
`gracefulDeploy.enable = false` for one-off worker tiers whose
tasks should never see a wrap-up signal.

## Claude Code Settings and Plugin

The NixOS module writes spore's Claude Code hooks and `permissions.deny` to the managed settings drop-in `/etc/claude-code/managed-settings.d/50-spore.json` (`claudeManagedSettings.enable`, default true), rendered by `spore hooks settings --managed` with commands under `/run/current-system/sw`. It applies to every account on the host; the `block-bg-bash` guard, the force-push guard and the deny rules are not gated to spore sessions. Migration 004 then prunes the same entries from `~/.claude/settings.json` after a backup. Projects drop their duplicated Stop hooks with `spore hooks prune-settings --file .claude/settings.json`.

The repo is also a Claude Code plugin marketplace carrying the spore skills:

```
/plugin marketplace add marketertechnologies/spore
/plugin install spore@spore
```

Details, including the opt-in `claudeManagedSettings.plugin.enable`: [docs/fleet-module.md](docs/fleet-module.md#claude-code-managed-settings).

## Developer Entry

Use the flake dev shell for the toolchain used by CI:

```sh
nix develop
just check
just build
```

`just check` runs formatting checks, Go vet, golangci-lint, Spore's
own lint suite, Go tests, govulncheck, and `nix flake check`.
`just build` builds the Go binary and the flake package.
`just coverage` writes local coverage reports under `coverage/` and is
required in CI before the advisory Codecov upload step runs.

Without entering the shell:

```sh
nix develop --command just check
```

The CLI is plain Go. Start at [cmd/spore/main.go](cmd/spore/main.go)
for command routing.

## Architecture

```mermaid
flowchart TD
    Operator["operator"]

    subgraph Setup["bootstrap setup"]
        Bootstrap["spore bootstrap"]
        Harness["rules, hooks, lints, skills"]
        Bootstrap --> Harness
    end

    subgraph Execution["task execution"]
        Tasks["tasks/*.md"]
        Coordinator["coordinator tmux session"]
        Workers["worker tmux sessions"]
        Worktrees["git worktrees"]
        Project["project repo"]
        Tasks --> Coordinator --> Workers --> Worktrees --> Project
    end

    Operator --> Bootstrap
    Operator --> Tasks
    Harness -.->|guards| Worktrees
```

Main extension points:

- [internal/bootstrap/](internal/bootstrap/) detects bootstrap stages
  and pairs with runbooks in [bootstrap/stages/](bootstrap/stages/).
- [internal/task/](internal/task/) owns task frontmatter, lifecycle,
  worktree creation, inbox handling, and merge close paths.
- [internal/fleet/](internal/fleet/) reconciles active tasks with tmux
  worker sessions and drives the matter sync prelude.
- [internal/matter/](internal/matter/) is the plugin layer for
  external work sources (e.g. [linear](internal/matter/linear/)).
- [internal/hooks/](internal/hooks/) emits and runs Claude Code and
  Codex hook bindings; both agents share the same payload shape, wired
  through `.claude/settings.json` and the user-level
  `~/.codex/hooks.json` (`spore hooks codex-config`). The default
  `permissions.deny` set and the PreToolUse guard are in
  [docs/permissions.md](docs/permissions.md).
- [internal/lints/](internal/lints/) holds portable repo lints.
- [internal/composer/](internal/composer/) renders instruction files
  from rule fragments in [rules/](rules/).
- [nixosModules/spore-fleet.nix](nixosModules/spore-fleet.nix)
  autostarts fleet reconciliation on NixOS hosts.

## Docs

- [docs/design.md](docs/design.md) - origin, design rationale, and
  unresolved tradeoffs.
- [docs/worker-dispatch.md](docs/worker-dispatch.md) - why workers
  are spawned through tmux and how the merge close path works.
- [docs/evidence.md](docs/evidence.md) - the evidence contract for
  task close gates.
- [docs/budget.md](docs/budget.md) - rolling Anthropic spend tracking
  and budget advice.
- [bootstrap/README.md](bootstrap/README.md) - bootstrap layout,
  skills, stage runbooks, and smoke test.

## License

Spore is licensed under the Apache License, Version 2.0. See
[LICENSE](LICENSE) for the full text.
