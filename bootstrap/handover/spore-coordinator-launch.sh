#!/usr/bin/env bash
# spore-coordinator-launch: default SPORE_COORDINATOR_AGENT for spore
# coordinators on an infected NixOS box. Spore exec's this in the
# project root with SPORE_COORDINATOR_ROLE pointing at the resolved
# role file (may not exist).
#
# We launch the selected interactive agent, seeding (shared-role +
# project-role) as the first user message. Each part is optional;
# missing parts are skipped and a missing pair yields an unseeded
# agent. If the agent exits immediately because first login is still
# needed, the coordinator pane stays alive with a clear shell.
#
# Role resolution:
#   $SPORE_COORDINATOR_ROLE_SHARED (default
#     "${XDG_CONFIG_HOME:-$HOME/.config}/spore/coordinator-role.md")
#     - host-wide content shared across every project; lets the
#     operator factor common respawn / wrap-up / operating-regime
#     boilerplate out of per-project role files.
#   $SPORE_COORDINATOR_ROLE - project-specific delta set by the
#     kernel to <project>/bootstrap/coordinator/role.md, or to the
#     configured override; unset means that default path.
# When both are readable and non-empty they are concatenated with a
# blank line between them.
# A project with no role.md gets the role bundled in the spore binary
# (`spore coordinator role-brief`). Any other role file that is missing,
# unreadable or blank is reported on stderr and not replaced.
#
# Override knobs:
#   SPORE_COORDINATOR_PROVIDER     claude or codex (default: claude)
#   SPORE_COORDINATOR_MODEL        model to pass to the selected CLI
#   SPORE_COORDINATOR_EFFORT       effort: claude --effort when set;
#                                  codex model_reasoning_effort
#                                  (default: high)
#   SPORE_COORDINATOR_ROLE_SHARED  override shared role path; point at
#                                  a non-existent file to disable.
#   SPORE_COORDINATOR_SESSION      codex: key for the thread record the
#                                  inbox sidecar reads (default: the
#                                  pane's tmux session name).
set -euo pipefail

# Ensure the nix-managed claude / codex / spore win over any
# /usr/local/bin/ shadow on infected hosts.
export PATH="/run/current-system/sw/bin:${PATH}"

provider="${SPORE_COORDINATOR_PROVIDER:-claude}"
model="${SPORE_COORDINATOR_MODEL:-}"
effort="${SPORE_COORDINATOR_EFFORT:-}"
root="${SPORE_PROJECT_ROOT:-$PWD}"
role="${SPORE_COORDINATOR_ROLE:-$root/bootstrap/coordinator/role.md}"
if [[ "$role" != /* ]]; then
  role="$root/$role"
fi
shared="${SPORE_COORDINATOR_ROLE_SHARED:-${XDG_CONFIG_HOME:-$HOME/.config}/spore/coordinator-role.md}"

payload=""
if [[ -r "$shared" && -s "$shared" ]]; then
  payload+=$(cat "$shared")
  payload+=$'\n\n'
fi
role_body=""
if [[ -f "$role" && -r "$role" ]]; then
  role_body=$(cat "$role") || role_body=""
fi
# A dangling symlink or a directory that cannot be searched on the way to
# a role means broken, not absent.
broken=""
for part in "$role" "${role%/role.md}" "${role%/coordinator/role.md}"; do
  if [[ -L "$part" && ! -e "$part" ]]; then
    broken="$part is a dangling symlink"
  elif [[ -d "$part" && ! -x "$part" ]]; then
    broken="$part cannot be searched"
  fi
done
if [[ "$role_body" =~ [^[:space:]] ]]; then
  payload+=$role_body
elif [[ -n "$broken" ]]; then
  echo "spore-coordinator-launch: $broken; starting without a project role" >&2
elif [[ "$role" == */bootstrap/coordinator/role.md && "${role%/bootstrap/coordinator/role.md}" -ef "$root" &&
  ! -e "$role" && ! -L "$role" ]]; then
  if bundled=$(spore coordinator role-brief 2>/dev/null) && [[ -n "$bundled" ]]; then
    echo "spore-coordinator-launch: no $role; using the coordinator role bundled in spore" >&2
    payload+=$bundled
  else
    echo "spore-coordinator-launch: no $role and spore cannot print its bundled role; starting without a project role" >&2
  fi
else
  echo "spore-coordinator-launch: role file $role is missing, unreadable or blank; starting without it" >&2
fi

prompt=()
if [[ -n "$payload" ]]; then
  prompt=("$payload")
fi

case "$provider" in
  claude)
    # Re-render the sandbox settings from the current spore.toml: a
    # respawn-pane keeps the session env from session creation. Keep the
    # inherited value when spore cannot render (missing, too old, no
    # spore.toml).
    if command -v spore >/dev/null 2>&1 &&
      sb=$(spore sandbox pane-settings --project "$root" 2>/dev/null); then
      SPORE_SANDBOX_SETTINGS="$sb"
    fi
    args=(--dangerously-skip-permissions)
    if [[ -n "${SPORE_SANDBOX_SETTINGS:-}" ]]; then
      args+=(--settings "$SPORE_SANDBOX_SETTINGS")
    fi
    if [[ -n "$model" ]]; then
      args+=(--model "$model")
    fi
    if [[ -n "$effort" ]]; then
      args+=(--effort "$effort")
    fi
    claude "${args[@]}" "${prompt[@]}" || exec /usr/local/bin/spore-greet-coordinator
    ;;
  codex)
    # Keep the fallback flag in sync with codexpolicy.ProjectDocFallbackConfig.
    args=(--dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust --no-alt-screen --disable apps
      -c 'project_doc_fallback_filenames=["CLAUDE.md"]')
    if [[ -n "$model" ]]; then
      args+=(-m "$model")
    fi
    args+=(-c "model_reasoning_effort=\"${effort:-high}\"")
    # Codex hooks cannot wake an idle thread; `codex queue` can, but
    # only through the per-CODEX_HOME app-server daemon the TUI attaches
    # to. Each coordinator session gets its own CODEX_HOME (own daemon,
    # rollouts, queue) so parallel coordinators never share one, and
    # the daemon is restarted from this pane's env. User config stays
    # in ~/.codex and is symlinked in; Codex writes through the links.
    # The sidecar delivers inbox envelopes to the thread the
    # SessionStart hook records under this session's key.
    if [[ -z "${SPORE_COORDINATOR_SESSION:-}" && -n "${TMUX:-}" ]]; then
      tmux_target=()
      if [[ -n "${TMUX_PANE:-}" ]]; then
        tmux_target=(-t "$TMUX_PANE")
      fi
      SPORE_COORDINATOR_SESSION=$(tmux display-message -p "${tmux_target[@]}" '#S' 2>/dev/null || true)
    fi
    export SPORE_COORDINATOR_SESSION="${SPORE_COORDINATOR_SESSION:-}"
    if [[ -n "${SPORE_TASK_INBOX:-}" && -n "$SPORE_COORDINATOR_SESSION" ]]; then
      user_home="${CODEX_HOME:-$HOME/.codex}"
      export CODEX_HOME="$(dirname "$SPORE_TASK_INBOX")/codex-home/${SPORE_COORDINATOR_SESSION//\//_}"
      mkdir -p "$CODEX_HOME"
      for f in auth.json config.toml hooks.json AGENTS.md; do
        if [[ -e "$user_home/$f" && ! -e "$CODEX_HOME/$f" ]]; then
          ln -sfn "$user_home/$f" "$CODEX_HOME/$f"
        fi
      done
      codex app-server daemon stop >/dev/null 2>&1 || true
    fi
    codex app-server daemon start >/dev/null 2>&1 ||
      echo "spore-coordinator-launch: codex app-server daemon start failed; inbox wake disabled" >&2
    sidecar=""
    if [[ -n "${SPORE_TASK_INBOX:-}" && -n "$SPORE_COORDINATOR_SESSION" ]]; then
      mkdir -p "$SPORE_TASK_INBOX"
      spore hooks watch-inbox --codex --pid $$ \
        </dev/null >/dev/null 2>>"$(dirname "$SPORE_TASK_INBOX")/codex-watch-inbox.log" &
      sidecar=$!
    fi
    rc=0
    codex "${args[@]}" "${prompt[@]}" || rc=$?
    if [[ -n "$sidecar" ]]; then
      kill "$sidecar" 2>/dev/null || true
    fi
    if (( rc != 0 )); then
      exec /usr/local/bin/spore-greet-coordinator
    fi
    ;;
  *)
    echo "spore-coordinator-launch: unsupported SPORE_COORDINATOR_PROVIDER=$provider" >&2
    exec /usr/local/bin/spore-greet-coordinator
    ;;
esac
