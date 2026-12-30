# `spore presence brief`

What is going on, across every project on the host, in a few plain sentences: short enough to be read aloud in under 30 seconds.

```
spore presence brief [--project <name>] [--since 12h] [--json]
```

It is read-only and deterministic: no model call, no network, nothing written. It has no switch and no settings because it neither sends nor listens.

## What it says

In this order, one line per section:

1. **Needs you**: an expired login, a usage limit (with its reset time when one is known), escalated role loops, crash loops. "Nothing needs you." when there is none of these.
2. **Unreadable projects**: any project whose state is missing or damaged. It is never counted as quiet.
3. **Finished** inside the window (`--since`, default `12h`; a Go duration or days such as `2d`): tasks marked done, and role loops that became ready for review. A task closed with `--force` over unmerged commits is said to be closed that way, not done: it may have been dropped or squash-merged.
4. **Running**: tasks with a live session, with the phase and reviewer round of a role loop, or that the review is waiting on the engineer check. When tmux cannot be reached it says that it does not know what is running.
5. **Quiet**: how many projects have nothing in the sections above.

```
Needs you. The usage limit is reached and resets at 2:15 in the afternoon. The review of fix stale banner in web app is escalated.
Finished: add retry in tools is done; and tidy docs in web app is ready for review.
Running: dark mode in web app, in first review round 2.
3 projects are quiet.
```

Slugs and project names are read as words, at most four and three of them; a shortened name never ends on a word such as "the" or "of". Project names that would then sound alike are read whole. A ticket key (`hk-1254`) is an id, so it is left out of a task name when the project's `spore.toml` declares that team under `[matter.linear]`; it stays when what remains would be one word or end on a word such as "to". Other numbers are never dropped. Each section names a few entries and says how many it left out; if the text would still exceed 80 words, sections name fewer entries or give only a count (finished tasks are counted by outcome). Times are spoken in the host's time zone.

`--project` takes the main repo's basename, the name `spore report` uses. The login and the usage limit belong to the account, so they are reported whichever project is chosen, as is a damaged usage-limit state file of any project. A name no project has is answered with "I know of no project called ...".

## Where the facts come from

| Fact | Source |
| --- | --- |
| Projects | state dirs holding a ledger or a recorded project root, plus projects named by a live agent session or an alert |
| Login, usage limit, coordinator crash loop | the alert claims `spore fleet status` lists |
| Reset time | the usage-limit resume state |
| Escalated loop, phase, reviewer round | the role-loop phase derivation over `.spore/<slug>/` |
| Role crash loop | the respawn cap marker of the current round |
| Worker crash loop | the reconciler's crash record |
| Held review | the engineer check gate (`docs/role-loop.md`) |
| Ticket team | `team` under `[matter.linear]` in the project's `spore.toml` |
| Finished | `task.done` and `role.phase` lines in the events ledger (`docs/report.md`) |
| Running | the tmux session list |

Only `status: active` tasks are looked at for escalations, crash loops and running sessions. A crash record is not reported while the session it is about is live again.

## JSON

`--json` prints one object. These names are stable: add fields, do not rename or repurpose them. Lists are never `null` and are not capped. Times are RFC 3339.

| Field | Meaning |
| --- | --- |
| `generated_at`, `since` | when the brief was made, and the start of the window |
| `speech` | the sentences the plain command prints |
| `sessions_known` | false when tmux could not be reached; `running` is then empty and means nothing |
| `alerts_known` | false when the alert claims could not be read |
| `needs_you[]` | `kind` (`login`, `usage_limit`, `escalated`, `crash_loop`); `project` and `task` when it has them; `role` on a crash loop (`coordinator`, `worker`, `engineer`, `reviewer-A`, `reviewer-B`); `resets_at` and `resume_gave_up` on a usage limit |
| `finished[]` | `project`, `task`, `outcome` (`done`, `ready_for_review`, `closed_unmerged`), `at`; newest first |
| `running[]` | `project`, `task`, `type` (`worker`, `role_loop`); for a role loop `phase` (as in `docs/role-loop.md`), `reviewer` (`A`, `B`) and `reviewer_round` (the round being reviewed or revised against); `held_on_check` when the reviewer waits for the engineer check |
| `quiet_projects` | count |
| `unreadable[]` | `project`, `reason`; one entry per reason |
| `left_out` | `needs_you`, `finished`, `running`, `unreadable`: how many entries `speech` did not name (for `unreadable`, how many projects) |

`reason` is one of `no_project_root`, `project_missing`, `history_unreadable` (the ledger cannot be read or holds a damaged line), `tasks_unreadable`, `task_file_corrupt`, `role_state_corrupt`, `limit_state_corrupt`, `worker_state_corrupt`, `unknown_project` (`--project` named nothing on this host).

The command exits 0 when it answered, 1 when the spore state dir itself cannot be read, and 2 on bad flags.

## Forgetting a project

A deleted or renamed repo keeps its state, so it stays listed as unreadable. To forget it, delete (or move away) `${XDG_STATE_HOME:-~/.local/state}/spore/<name>/`. Its history then also leaves `spore report`.

## Limits

- A role loop that became ready before the window is not repeated, although its branch may still be waiting for you. Widen `--since` to hear it again.
- Paused and blocked tasks are not mentioned.
- A tmux server with a custom socket is only seen from inside it.
- A damaged ledger line keeps its project listed as unreadable until the ledger rotates it out.
