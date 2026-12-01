# Permission guardrails

Every spore pane runs `claude --dangerously-skip-permissions`, so prompt-level "never do X" rules are advice, not enforcement. Two harness layers hold regardless of what the model decides.

## permissions.deny

Claude Code evaluates `permissions.deny` in every mode, including `bypassPermissions`, and before any allow rule or PreToolUse hook result (see https://code.claude.com/docs/en/permissions). spore ships this deny set (`hooks.DefaultDeny()` in `internal/hooks/permissions.go`):

| Rule | Why |
| --- | --- |
| `SendMessage` | Inter-pane messaging goes through the file inbox only. Always emitted. |
| `Read(~/.config/spore/**/secrets.env)` | Keeps layered secrets out of the transcript. |
| `Read(~/.config/spore/**/*.pem)` | Keeps GitHub App private keys out of the transcript. |
| `Read(~/.claude/.credentials.json)` | Keeps Claude's own OAuth login out of the transcript. |
| `Edit(~/.claude/.credentials.json)` | Stops the Edit and Write tools overwriting the login, which would log out every Claude Code session on the host. Claude Code's own token refresh writes the file outside its tools. |
| `Bash(*.claude/.credentials.json*)` | Same file, for any Bash command whose text names it (`base64`, `grep`, `jq`, `cp`), which the Read rule does not recognize. Matches the path text, so `/home/<user>/.claude/...` and `$HOME/.claude/...` are covered too. A command that only mentions the path is denied as well: `rg '.claude/.credentials.json' docs/`, a `git commit -m` naming the file, a `sed` edit of a doc that names it, or `AGENT_BUDGET_CREDS=~/.claude/.credentials.json spore budget refresh` (plain `spore budget refresh` uses that path by default and passes). Reword the command or drop the explicit path. |
| `Read(~/.config/spore/**)`, `Read(~/.ssh/**)`, `Read(~/.local/state/spore/*/github-token.json)`, `Read(//var/lib/spore-secrets/**)` | The Read tool ignores the sandbox's `denyRead` and reads any path the agent's uid can; these mirror the sandbox floor (secrets and App keys, SSH keys, GitHub token caches) plus the broker's directory. |
| `Read(~/.bundle/config)` | Keeps bundler's global config, which holds registry and git-source tokens, out of the transcript. The sandbox masks the same path for Bash (docs/sandbox.md). There is no `Bash(*...*)` twin as for the credentials file: a substring rule on `.bundle/config` would also deny agents the project's own `.bundle/config`, which they read and edit routinely. In a project with the sandbox off (`enabled = false`), `cat ~/.bundle/config` therefore still works; keep tokens out of that file (`spore doctor`, `bundle tokens`). |
| `Bash(git push --force *)`, `Bash(git push -f *)` | Force push with the flag first. |
| `Bash(git push * --force)`, `Bash(git push * --force *)`, `Bash(git push * -f)`, `Bash(git push * -f *)` | Force push with the flag after the remote or refspec. |
| `Bash(git push +*)`, `Bash(git push * +*)` | A `+refspec` (`git push origin +branch`, `+HEAD:branch`) force-updates that ref without any flag. `+*` has no space before `*`, so it is a plain glob, not a word-bounded prefix. Any argument starting with `+` is denied, including a push option (`git push -o +ci.skip origin x`); that cost is accepted. |
| `Edit(//**/.git)`, `Edit(//**/.git/**)`, `Edit(//**/*.git/hooks/**)`, `Edit(//**/*.git/config)`, `Edit(//**/.envrc)`, `Edit(//**/.mcp.json)`, `Edit(//**/.claude/settings*.json)`, `Edit(//**/.claude/hooks/**)`, `Edit(//**/.claude/agents/**)`, `Edit(//**/.claude/commands/**)`, `Edit(~/.claude.json)`, `Edit(~/.claude/plugins/**)`, the shell (bash, zsh, fish) and husky startup files, `~/.npmrc`, `~/.yarnrc`, `~/.yarnrc.yml`, tmux, direnv, git, the systemd user unit dirs (`~/.config/systemd/user`, `user.control`, `user.attached`, `~/.local/share/systemd/user`) and `environment.d`, `~/.local/bin`, `~/.ssh`, `~/.config/spore` and `~/.local/state/spore/*/github.toml` | Keeps the Write and Edit tools off files an unsandboxed process later runs (git hooks and config, shell startup, Claude Code settings, hooks and MCP servers). The list and its effect on Bash are in docs/sandbox.md ("File tools versus the Bash sandbox"). |

What still works:

- Claude Code itself reads `~/.claude/.credentials.json` to log in; the rules only stop the agent's tools. `spore budget refresh` reads it from Go, outside the Bash tool's text, so it keeps working.
- `spore-with-secrets <cmd>`: the shim sources the files in a subprocess. Read rules cover Claude's Read tool and file commands it recognizes on the command line (`cat`, `head`, `sed`, ...), not a process that opens the file itself.

The Read rules are a speed bump, not a fence: `grep . secrets.env`, `base64 key.pem`, `source secrets.env; env`, or a copy followed by `cat` still print the contents. For the credentials file, a command that does not spell the path (`cd ~/.claude && cat < .credentials.json`; deny rules do not see input redirects) or a script that opens it gets through. They stop the accidental read, not a determined one. Since 0.60.0 the Claude Code sandbox closes these paths at the OS level for agent Bash commands: see docs/sandbox.md.
- The coordinator launcher reads `~/.config/spore/coordinator-role.md` from the shell, outside Claude's tools. The tools themselves can neither read nor write anything under `~/.config/spore` (since 0.74.0; before, only `secrets.env` and `*.pem` were unreadable). Under `~/.claude` the tools may still write memory (`projects/*/memory/`) and `skills/`; only the login, `settings*.json`, `hooks/` and `plugins/` are denied.
- `git push --force-with-lease` and `--force-if-includes`: the trailing ` *` is word-bounded, so `--force` does not prefix-match them. The GitHub App mirror (`internal/fleet/rolegithub.go`) pushes from Go anyway, outside the Bash tool.
- Plain pushes, including `spore gh exec -- git push -u origin <branch>`.

Deny rules match each subcommand of a compound command and skip leading `VAR=value` assignments, but they do not see through wrappers such as `spore gh exec --` or `git -C dir`. The PreToolUse guard below covers those.

### Where it is rendered

- Host level: `bootstrap/handover/settings.json`, installed to `/home/spore/.claude/settings.json` by `spore infect` and shipped as `share/spore/settings.json` by the flake's shims package. `handover_settings_test.go` fails if its deny list drifts from `hooks.DefaultDeny()`.
- Project level: `spore hooks settings` (`hooks.SettingsWith`) merges the defaults with the repo root's `spore.toml`:

```toml
[permissions]
# Extra rules, merged after the defaults; duplicates are dropped.
# One-line array only.
deny = ["Bash(terraform apply *)", "Read(./.env)"]
# Drop the guardrail set from this file. SendMessage stays.
default_deny = false
```

Claude Code merges `permissions.deny` across user, project and local settings files instead of overriding. `default_deny = false` therefore only removes the defaults from the project-rendered file; on a host whose `~/.claude/settings.json` carries them (every infected host), they still apply. Edit the host file to opt out there. On a host running the spore-fleet module with `claudeManagedSettings.enable` (the default), the defaults ship in `/etc/claude-code/managed-settings.d/50-spore.json`, which no user or project file can lift; opting out there means `claudeManagedSettings.enable = false` (see `docs/fleet-module.md`).

## PreToolUse guard

`spore hooks pretooluse` (`internal/hooks/pretooluse.go`) runs on every Bash call from the host settings, next to `block-bg-bash.pl`. The two do not overlap: `block-bg-bash.pl` rejects `run_in_background`, the Go guard rejects command text. It denies:

- `sudo` at the start of a line.
- `rm -rf /`.
- `git push` with `--force`, `-f`, a short-flag cluster holding `f` (`-fu`) or a `+refspec` word (`+branch`, `+HEAD:branch`, quoted or not) anywhere before the next `|`, `;` or `&`, including behind git options (`git -C dir`, quoted paths, `--no-pager`) and wrappers. A backslash-escaped `\+main` and a `+` push refspec set through `git -c remote.<name>.push=+...` are caught too; the deny rules miss both, so the guard is the only layer there. A push option starting with `+` is denied as a false positive. `--force-with-lease`, `--force-if-includes` and a `+` inside a word (`a+b`) pass. The pattern matches inside quoted text so `bash -c "git push -f"` is caught; a command that only mentions a force push (`rg "git push -f" docs/`) is denied too.

The role loop is unaffected: role panes push through spore commands, which call git from Go, not through the Bash tool.

## Downstream impact

Consumers (marketer, crm-gateway) pick up both layers on their next settings render: the project file on the next `spore hooks settings` run, the host file when `/home/spore/.claude/settings.json` is reinstalled from `share/spore/settings.json` (a fresh `spore infect`, or by hand on an existing host; the nix module does not manage that file, see `docs/host-nix-snippet.md`). A running session reads settings at start, so panes pick the rules up on their next spawn or respawn. A workflow that relied on an agent running a raw force push or reading `secrets.env` or `~/.claude/.credentials.json` with the Read tool now gets a deny; route it through the operator or `spore-with-secrets`.
