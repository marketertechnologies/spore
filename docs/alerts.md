# Usage-limit and login alerts

A usage limit and an expired login belong to the Claude account, not to one pane: when one pane hits them, every Claude Code pane on the host stops. Spore detects both from Claude Code's `StopFailure` hook and tells the coordinator and the operator once per incident.

## Detection

Claude Code fires `StopFailure` instead of `Stop` when an API error ends a turn. The payload carries `error` (`rate_limit`, `authentication_failed`, `server_error`, ...) and `last_assistant_message` (the banner text, for example `You've hit your limit - resets 2:15pm`). `spore hooks stop-failure` is bound host-wide (managed settings drop-in and `bootstrap/handover/settings.json`) and, in a spore pane (`$WT_PROJECT` set):

- puts the failed turn's inbox messages back (see "Inbox messages" below), for any API error;
- for `rate_limit` raises a `usage-limit` alert, for `authentication_failed` or `oauth_org_not_allowed` a `login` alert;
- records the pane under `$XDG_STATE_HOME/spore/alerts/panes/` (default `~/.local/state/spore/alerts/`) for `spore fleet nudge`.
- for `rate_limit` also schedules an automatic resume (see "Automatic resume" below).

Panes read hook settings at start, so a pane started before the hook was bound has no `StopFailure` hook. `spore fleet nudge` also covers those by reading the screen.

## Notices and dedupe

Each alert is claimed with an exclusive file under the alerts dir:

- `<kind>@<project>`: one `spore-alert` notice in that project's coordinator inbox. The coordinator is usually stopped too, so it reads the notice after recovery.
- `<kind>`: one notice per host to the operator, shown with `tmux display-message` on every attached client until a key is pressed, and listed by `spore fleet status` as `alert: <time> <text>`.

A successful turn in any spore pane (its Stop hook, `spore hooks watch-inbox`) drops that pane's record and releases claims older than 15 minutes, so the next incident alerts again while a per-minute 429 burst does not re-alert.

A usage-limit notice quotes the reset time when the banner has one and says when spore resumes the stopped panes ("spore resumes stopped panes at about X"). Claude Code itself does not resume them: after a usage limit current Claude Code shows a "What do you want to do?" menu ("1. Stop and wait for limit to reset", ...) and waits there.

## Automatic resume

The `StopFailure` hook parses the reset time out of the banner (`resets 1am (UTC)`, `resets 2:15pm (Europe/Oslo)`, `resets Dec 3, 1am (UTC)`, `resets 14:00`; without a zone the host's zone, without a date the next occurrence) and writes a resume schedule to `<coordinator state dir>/<project>/limit-resume.json` (default `~/.local/state/spore/coordinator/<project>/`): fire at the reset plus 1 to 5 minutes of random jitter. A banner with no parsable reset time (or a zone that does not load) falls back to a retry every 30 minutes. Every stopped pane reports the same incident, so a pending schedule for the same reset is kept, not re-jittered. Each new schedule appends a `limit.resume.scheduled` event to the project ledger.

Nothing sleeps. The reconcile pass (systemd timer, every `interval`) reads the schedule and, once it is due, claims it under the lock (marks it firing and moves it 30 minutes out, so a concurrent pass does nothing and a pass that dies mid-way is retried) and resumes each of the project's panes stopped on the limit: the panes the hook recorded with a `usage-limit` record whose screen still shows the limit (the menu, an API error not being retried, or the limit banner just above the input box; a record of a pane resumed by hand is dropped, not typed into), plus any other `spore/<project>/` or `spore-role/<project>/` pane whose screen shows the limit menu. For each pane:

1. If the limit menu is on screen, press Escape, wait a second, and check the capture again: the menu must be gone and the real input box back. If not, the pane is left alone this time.
2. Type the "continue" message through the verified wake path (text, settle, Enter, check the box emptied).

Enter is never pressed while any selection menu is on screen: the input-box detection rejects a U+276F line that is a numbered option (`U+276F 1. Stop and wait`) or sits next to one, so every wake path (role-loop wakes, the nudge, the resume) skips a pane showing a menu, and the wake re-checks for a menu before each Enter (its own pasted text, such as a numbered list, is told apart from a menu; a wake whose Enter landed just before a menu opened counts as delivered). A menu other than the limit menu (a trust prompt, an `AskUserQuestion` dialog) is never dismissed: only the operator answers those. The limit menu is recognised by its block alone (from the rule line framing it down to its options, or from the "What do you want to do?" header when no rule is drawn within 15 lines above the highlighted option or the nearest rule belongs to the transcript): it must ask "What do you want to do?" and either have an option naming the limit or sit right under the limit banner (the three lines above the block mention a limit and a reset). A question dialog that mentions a limit, or a transcript that does, does not match.

The pass appends a `limit.resume.fired` event with the counts. When every pane resumed, the schedule is kept as spent (`fired_at`); a pane that could not be woken keeps it 30 minutes out. A pane that hits the limit again re-arms it through its own `StopFailure`: a report while the pass is firing, within 15 minutes after a spent resume, or once the pending resume came due counts as a retry of the same incident and arms one 30 minutes out (unless the banner names a new reset still ahead, which starts a fresh incident). The pass only rewrites the schedule it loaded, so a re-arm made while it was still waking other panes is kept. Every schedule write takes a lock next to the file (`limit-resume.json.lock`). Retries of one incident are counted; past 48 (a day) the incident is marked given up, the coordinator is told to nudge by hand, and for 24 hours further reports without a new future reset do not re-arm it.

The role-loop stall detector treats a role pane on the limit menu, or with a live `usage-limit` record and a screen still stopped on the limit, as waiting, not stalled: the coordinator gets one `<slug>: <role> waiting for usage limit, resets at X` notice per reset and no stall notice. A record whose pane works again is dropped and the stall check runs as usual. A pane the hook missed gets a schedule from its screen (not after a give-up); once the schedule is due the pane goes through the same resume path.

## Coordinator crash loop

A coordinator that dies fast 3 times in a row is left down (see `docs/fleet-module.md`, "Reconcile pass resilience"). Its own inbox is the one place nobody reads then, so the pass also raises a per-project operator alert, claim `coordinator-crash@<project>`: shown once on every attached tmux client and listed by `spore fleet status` as `alert: <time> [<project>] coordinator: ...` until a pass sees the coordinator alive again or runs with the fleet disabled. The usage-limit and login cooldown does not apply to it.

## Recovery

Login expired:

1. Run `/login` once in any Claude Code pane (for example `tmux attach -t spore/<project>/coordinator`). It rewrites `~/.claude/.credentials.json` for every pane. Do not restart panes: they pick up the new login on their next request and keep their context.
2. Run `spore fleet nudge` from a shell on the host. It types a "continue" message into every pane the hook recorded and into any other `spore/` or `spore-role/` pane whose screen shows `Please run /login` or an `API Error` that is not being retried. It never types into `spore/pilot/` sessions. `--dry-run` lists the panes. It first asks `claude auth status --json` and refuses while that reports `loggedIn: false` or a past `loginExpiresAt` (a blanked credentials file reads as logged out), so a nudge before `/login` does not fail every pane again. Without a readable status (no `claude` on `PATH`) it goes ahead. Inside the Claude Code sandbox the credentials file is masked with `/dev/null`, so the CLI reports logged out on a logged-in host; when `~/.claude/.credentials.json` (or `$CLAUDE_CONFIG_DIR/.credentials.json`) exists but is not a readable, non-empty regular file, the logged-out answer is treated as unknown and the nudge goes ahead with a warning. The file is only stat-ed and opened, never read. `--dry-run` never refuses; it prints the logged-out state as a warning.

Usage limit: nothing to do; spore resumes the panes after the reset. `spore fleet nudge` also recognises the limit menu (its output says `usage limit menu`) and closes it the same way, but it skips a usage-limited pane whose reset time is still ahead, printing `resets at X`; `--force` nudges it anyway, for example after buying more usage. The reset time comes from the schedule while its incident is pending or its reset is ahead, else from the newest screen line naming the limit and a reset; a date-less time read off a screen resolves to its nearest occurrence, so a `resets 1am` banner still on screen at 04:00 counts as passed.

Check: `spore fleet status` (alerts), and the panes' inboxes drain within a minute.

## Inbox messages

`spore hooks watch-inbox` claims messages into `inbox/inflight/`, not `inbox/read/`. The next Stop hook only runs after a successful turn, so it acks them into `read/`. On `StopFailure` they go back into the inbox as `redeliver-<name>.json`, and the next drain (after the nudge or the automatic resume) delivers them again, marked `redelivered`. A message Claude Code already kept in its context may therefore arrive twice.

Delivery waits for the turn to end. An open menu (`AskUserQuestion`, a trust prompt, a permission prompt) keeps the turn open, so messages wait until someone answers it: spore never types into a menu.

### Wake limit

Claude Code caps consecutive wakes by an `asyncRewake` hook (measured on 2.1.358: 9 in a row). Past the cap the next message is claimed into `inflight/` but its text never reaches the model, later messages stay in the inbox, and the pane shows "background hooks hit their wake limit". Only a typed line resets the cap; Claude Code then attaches the parked output to that line's turn, so the claim is acked by that turn's Stop hook as usual and nothing is requeued.

The reconcile pass types that line. It looks at every `spore/<project>/` coordinator and worker session it did not just reap (never `spore/pilot/`; role panes have no inbox and are woken by typing already) for a message that has waited 90 seconds in the inbox or in `inflight/`, and types one "spore inbox wake" line through the verified wake path when the pane is idle: an empty input box framed by its two rules (faint placeholder or suggestion text counts as empty; the upper rule of a named session carries the name), no "esc to interrupt" footer, the same transcript on two captures 1.5 seconds apart. It does not type into a pane that is mid-turn, shows a menu, has typed text in the box, is in tmux copy mode, or is stopped on a usage limit or a login error (the `StopFailure` record, or the banner under the last prompt). It does not read the wake-limit banner, so it also covers any other way a pane ends up idle with mail and no watcher, a turn interrupted with Escape included. A claim made before the pane's current process started belongs to an agent that is gone and is ignored.

One pane is woken at most once in 5 minutes while the messages it was woken for still wait, and after 3 such wakes once an hour; when they drain, the count starts over. A wake line that was typed but never submitted (Enter swallowed, or a menu opened first) is not typed again: when the box holds only that line, the pass presses Enter. A claimed message gets those 3 wakes only: a turn that can deliver it also acks or requeues it, so one still in `inflight/` belongs to another session of the pane (a turn interrupted with Escape, then `/clear`) and is left for the 24h sweep. State is in `<project state dir>/fleet/inbox-wake/<slug>.json`. Each wake appends an `inbox.wake` event to the project ledger.

## Blank credentials file

On a failed OAuth refresh Claude Code itself writes an empty login into `~/.claude/.credentials.json` (`accessToken: ""`, `expiresAt: 0`), which logs out every pane on the host. This is Claude Code's behavior, reproduced with a standalone `claude -p` and no spore code involved. Spore never writes that file: `spore budget` reads it and, on a 401, marks the budget stale instead of refreshing (see `docs/budget.md`). Recovery is the `/login` plus `spore fleet nudge` above. To check the login without printing tokens, run `claude auth status --json` (it exits 1 and reports `loggedIn: false` when logged out).

## Phone alerts

The notices above end in `tmux display-message` and the coordinator inbox, so nobody sees them while no client is attached. `spore presence notify` sends one short text to the operator's phone through [ntfy](https://ntfy.sh). One way only: nothing reads replies. Off until configured.

### Turn it on

1. Pick a long random topic and subscribe to it in the ntfy app. On a public ntfy server the topic is the only secret.
2. Write `~/.config/spore/presence/notify.toml` (directory 0700, file 0600) as the agent user:

   ```toml
   url = "https://<your ntfy server>"
   topic = "<your topic>"
   # token = "<access token>"
   # kinds = ["login", "login-expiry", "usage-limit", "finished", "needs-you"]
   ```

   `XDG_CONFIG_HOME` does not move this file (it does move `talk.toml`, see `docs/presence-talk.md`). `url` must be HTTPS (plain HTTP only for loopback). Without `kinds` every kind is sent. A group- or world-readable file is refused.
3. `spore presence notify --test` sends a test message.
4. Run a pass every minute: `services.spore-fleet.presence.notify.enable = true`, or your own timer. It needs `claude` on `PATH` and must run outside the Claude Code sandbox, which hides the settings; inside it the command says so and fails.

### What is sent

| kind | text | from |
| --- | --- | --- |
| `login` | `spore: logged out of Claude, run /login` | the `login` claim, or `claude auth status --json` |
| `login-expiry` | `spore: Claude login ends <time>, run /login` | `loginExpiresAt`, 7 and 2 days before |
| `usage-limit` | `spore: usage limit reached, resets <time>` | the `usage-limit` claim; the time from the resume schedule, when known |
| `finished` | `<project>: finished, <slug>`, or `closed with unmerged commits, <slug>` when a forced done comes before the message is sent | `role.phase` done or `task.done`, one message for both |
| `needs-you` | `<project>: needs you, <slug> escalated` or `keeps crashing`, or `coordinator keeps crashing` | escalation (`role.phase`, `state/escalated-*`), `*.crashloop` events, the `coordinator-crash@<project>` claim |

`finished` is also the text for a role loop that is only ready for review, where `spore presence brief` says `is ready for review`. A forced done after that message sends nothing more, so the phone keeps `finished` while the brief says `closed with unmerged commits`.

The text is a fixed template plus the project, the slug and a parsed time. Event text, code, paths, tokens and email addresses never leave the host; project and slug are cut to 48 characters and scrubbed.

### Behavior

- Each incident is sent once. The sender keeps its own record in `<state dir>/spore/presence/notify.json`, because claims are released after a later successful turn; a claim released and raised again is a new incident. Agents can write that dir while the sender runs outside their sandbox, so the record holds no message text (it is rebuilt from the fixed templates), no symlinked file or dir there is followed, and a record that is not a plain file of sane size is set aside as `notify.json.corrupt`.
- The first run records the current position of every ledger and escalation marker and sends no history. A claim or a logged-out state that is live then is sent.
- After a long stop, ledger events and escalation markers older than 7 days are not sent.
- What happens while a kind is left out of `kinds` is not sent after it is added back. A claim, logged-out state or login-expiry window that is still live then is current state and is sent.
- A failed send is not recorded and is retried on the next pass; a pass stops at its first failure. Send timeout is 10 seconds, redirects are not followed, and errors never name the URL, topic or token. Undelivered ledger messages are dropped after 7 days. The usage-limit and login messages are not queued: one whose claim or logged-out state ends before it could be sent is not sent. Finished tasks, escalations and crashes read from the ledger are queued, so they are still sent after they are over.
- A project whose files cannot be read is reported on stderr and the command exits non-zero after sending the rest.
- `--dry-run` prints what a pass would send and records nothing.

### Not covered

- The host being off or offline: nothing runs to send the message.
- A coordinator waiting on a question menu: no signal exists for that.
- Login and login-expiry messages need a `claude` on `PATH` that can read the credentials file; without one only the `login` claim is reported.
