#!/usr/bin/env bash
# Login shell for the spore operator user.
#
# Three landing modes:
#   spore-attach              Attach to the coordinator if one is
#                             alive; pick one when there are
#                             several. If there is none,
#                             fall back to a default pilot session
#                             (so the SSH does not bounce) and print
#                             how to start it. This is the primary
#                             operator path; the local handover
#                             "coord" window relies on it.
#   spore-attach coord        Same as the no-arg form (explicit).
#   spore-attach coord <project>
#                             Attach to spore/<project>/coordinator.
#                             An unknown project prints the list.
#   spore-attach pilot [name] Create / attach to a private pilot
#                             session at spore/pilot/<name> (defaults
#                             to "default"). Pilots that share a key
#                             share a session by name; pilots that
#                             want their own pane pass distinct names.
#
# Wire each pilot up via a per-key forced-command in
# /home/spore/.ssh/authorized_keys, e.g.
#   command="/usr/local/bin/spore-attach pilot andrei",no-port-forwarding,no-X11-forwarding ssh-ed25519 AAAA... andrei@laptop
#
# The coordinator session is owned by `spore fleet reconcile`; this
# script never spawns it. With several coordinators a login on a TTY
# offers a numbered pick (empty answer: pilot shell); without one it
# prints the attach commands and exits 1. From any pilot pane peek at
# the coordinator:
#   tmux attach -d -t spore/<project>/coordinator   # take over
#   tmux attach -r -t spore/<project>/coordinator   # read-only
#
# Detach (Ctrl-b d) ends the SSH session. To do anything privileged,
# SSH in as root instead.
#
# Non-attach commands fall through to bash: when the `-c` string does
# not start with spore-attach, it runs as `bash -lc "<string>"`. This
# serves editor keys with no `command=` (VS Code Remote-SSH installs
# and runs its server this way). Forced-command keys never reach the
# fall-through: sshd always hands the forced string, not the client's.
#
# A login with no command and no TTY falls through too: it runs as
# `bash -l` reading stdin. VS Code Remote-SSH (local-server mode) runs
# `ssh -T <host>` and pipes its install script in this way. A no-command
# login with a TTY keeps the coord landing, except in a VS Code
# integrated terminal (`TERM_PROGRAM=vscode`): that one runs `bash -l`
# on the TTY, so the terminal opens without a coordinator pick.
# `spore-attach coord` still attaches there.
#
# Leading bash login-shell flags (`-i`, `-l`, `--login`, combined like
# `-il`) are dropped before either rule applies. VS Code Remote-SSH
# resolves the user environment with `$SHELL -i -l -c "<cmd>"`.
set -e

while [ "$#" -gt 0 ]; do
    case "$1" in
        --login|-[il]|-[il][il]) shift ;;
        *) break ;;
    esac
done

# sshd invokes the login shell as `<shell> -c "<command-string>"`,
# both for forced commands and for client-supplied ones.
if [ "${1:-}" = "-c" ]; then
    cmd="${2:-}"
    first="${cmd#"${cmd%%[![:space:]]*}"}"
    first="${first%%[[:space:]]*}"
    case "${first##*/}" in
        spore-attach|spore-attach.sh)
            # word-split the attach string on purpose
            # shellcheck disable=SC2086
            set -- $cmd
            shift   # drop the leading script path
            ;;
        *)
            # $BASH is the interpreter running this script; it survives
            # a minimal sshd PATH on NixOS.
            exec "${BASH:-bash}" -lc "$cmd"
            ;;
    esac
elif [ "$#" -eq 0 ] && { [ ! -t 0 ] || [ "${TERM_PROGRAM:-}" = vscode ]; }; then
    exec "${BASH:-bash}" -l
fi

mode="${1:-coord}"

attach_pilot() {
    name="${1:-default}"
    # Pass `bash -l` as the session command; the spore user's login
    # shell is this script, and tmux would otherwise recurse into it.
    exec tmux new-session -A -s "spore/pilot/${name}" bash -l
}

# The trailing colon makes tmux read the whole target as a session
# name: a bare "=name" with a dot in it parses as window.pane. Returns
# only when the session cannot be targeted (gone, or a colon in it).
attach_exact() {
    tmux has-session -t "=$1:" 2>/dev/null || return 1
    exec tmux attach -t "=$1:"
}

# Session names are data: compare them as strings, never evaluate them.
choose_coordinator() {
    local name i answer try project
    if [ ! -t 0 ] || [ ! -t 1 ]; then
        echo "spore-attach: coordinator sessions; attach with:" >&2
        for name in "${coordinators[@]}"; do
            printf '  %s\n' "$name" >&2
            project=${name#spore/}
            project=${project%/coordinator}
            if [ "spore/$project/coordinator" = "$name" ]; then
                printf '    spore-attach coord %q\n' "$project" >&2
            else
                printf '    tmux attach -t %q\n' "=$name:" >&2
            fi
        done
        exit 1
    fi
    echo "spore-attach: coordinator sessions:" >&2
    i=0
    for name in "${coordinators[@]}"; do
        i=$((i + 1))
        printf '  %d) %s\n' "$i" "$name" >&2
    done
    for try in 1 2 3; do
        printf 'spore-attach: number to attach (empty for a pilot shell): ' >&2
        read -r answer || break
        [ -n "$answer" ] || break
        i=0
        for name in "${coordinators[@]}"; do
            i=$((i + 1))
            # A string match: bash arithmetic on input can run code.
            if [ "$answer" = "$i" ]; then
                attach_exact "$name" || true
            fi
        done
        printf 'spore-attach: cannot attach with that answer (try %d of 3)\n' "$try" >&2
    done
    echo "spore-attach: opening a pilot shell." >&2
    attach_pilot default
}

case "$mode" in
    coord)
        sessions=$(tmux ls -F '#{session_name}' 2>/dev/null | grep '/coordinator$' || true)
        n=$(printf '%s' "$sessions" | grep -c . || true)
        coordinators=()
        if [ -n "$sessions" ]; then
            mapfile -t coordinators <<<"$sessions"
        fi
        project="${2:-}"
        if [ -n "$project" ]; then
            for name in "${coordinators[@]}"; do
                if [ "$name" = "spore/$project/coordinator" ]; then
                    attach_exact "$name" || true
                fi
            done
            printf 'spore-attach: cannot attach to a coordinator for project %s\n' "$project" >&2
        fi
        case "$n" in
            0)
                cat >&2 <<'EOF'
spore-attach: no coordinator session running on this host.
spore-attach: dropping into a default pilot session so you can recover.
spore-attach: if Claude or Codex is not logged in yet, run its login command here first.
spore-attach: to start the coordinator, from inside the pane run:
spore-attach:   spore fleet enable && spore fleet reconcile
EOF
                attach_pilot default
                ;;
            1)
                if [ -z "$project" ]; then
                    exec tmux attach -t "$sessions"
                fi
                choose_coordinator
                ;;
            *)
                choose_coordinator
                ;;
        esac
        ;;
    pilot)
        attach_pilot "${2:-default}"
        ;;
    *)
        echo "spore-attach: unknown mode: $mode" >&2
        echo "usage: spore-attach [coord [<project>] | pilot [<name>]]" >&2
        exit 2
        ;;
esac
