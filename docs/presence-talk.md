# Presence: talk to a coordinator

`spore presence serve` is a small web page for speaking or typing to a coordinator on this host and hearing the answer. It is off until you switch it on, listens on loopback only, and has no service unit: you start it by hand and stop it with Ctrl-C.

## Enable it

Run these from a shell on the host, as the same user your coordinators run as (a sandboxed agent pane cannot read the settings and says so):

```
spore presence serve --init
spore presence serve
```

`--init` writes `~/.config/spore/presence/talk.toml` (directory 0700, file 0600) with `enabled = true` and a random 256-bit token. It never overwrites the file; delete it to get a new token. `serve` refuses the file if group or others can read it.

```toml
enabled = true
token = "<64 hex characters>"
# listen = "127.0.0.1:8377"   # loopback only; any other address is refused
# hosts = ["talk.example"]    # extra names a proxy serves the page under
```

Without the file, or with `enabled = false`, `serve` prints how to enable it and exits 0. The file is read at start, so restart `serve` after a change. If you set `XDG_CONFIG_HOME`, the file moves there, and the sandbox floor, which hides `~/.config/spore`, no longer keeps agents from the token: add the new directory to your own deny rules.

## Use it from a laptop

Forward the port over SSH and open the page on the laptop:

```
ssh -N -L 8377:127.0.0.1:8377 <host>
```

Then open `http://localhost:8377/` and log in with the token from the settings file. Browsers treat localhost as a secure context, so the microphone works without HTTPS.

Pick a project, type or hold "Hold to talk" and speak, check the text, then press Send. Nothing is sent on its own. "Read replies aloud" uses the browser's speech synthesis. The project list holds every coordinator that has an inbox on this host, running or not.

## Use it from a phone

A phone needs HTTPS in front of the page: without it the browser gives no microphone, and the port is not reachable anyway. Set up a proxy that only your own devices can reach, for example a private-network proxy, point it at `127.0.0.1:8377`, and add the name it serves to `hosts`. The proxy must pass the original `Host` header through, port included (with nginx, `proxy_set_header Host $http_host;`): a request whose `Origin` does not match its `Host` is refused. spore does not set this up, and the page is not meant for the public internet.

Where the phone's browser has no speech recognition, the text box still works, so use the keyboard's dictation.

## Speech recognition and privacy

The hold-to-talk button uses the browser's own speech recognition. Some browsers send the audio to their vendor's servers to recognize it. If that is not acceptable, type, or use a dictation feature you trust.

## Delivery states

A message goes to the coordinator's inbox like any other. The inbox drains only when the coordinator ends a turn.

| State | Meaning |
| --- | --- |
| Waiting in the inbox | The envelope is still in the inbox. |
| Picked up from the inbox | It left the inbox. This does not prove the coordinator read it. |
| Answered | A reply arrived. |

After 2 minutes without a reply the page adds that the coordinator may be busy or waiting at a question menu (it does not read the inbox then). An idle Claude Code session also stops waking after about 9 wakes in a row with nothing typed in its pane, and a message claimed past that point counts as picked up without having been seen. The fleet's reconcile pass types a wake line into such a pane once a message has waited 90 seconds (`docs/alerts.md`, "Wake limit"). If the coordinator stays quiet, look at its terminal: the pass does not run for a project the fleet does not reconcile, and never types over a menu or typed text.

## Authority

A talk message is not operator approval. Each one tells the coordinator that it is a question or a work request only, to refuse merges, pushes, releases, deletions, and secret or permission changes on its strength, and to ask you to confirm those in the terminal. The source `presence-talk` proves nothing: any local process can write to an inbox. The token protects the page, not the inbox.

The session cookie is not tied to a port, because browsers share cookies across the ports of a host name. Another web server on `localhost` that you visit in the same browser receives `spore_talk`, and if it can reach the talk port it can use it to send messages and read the history. Do not visit a local server you do not trust in the browser you are logged in with; restarting `serve` ends every session.

The same holds for replies. The conversation lives in spore's state dir, which sandboxed agents can write (that is how a reply gets there), so any agent on the host can read it, add a reply or edit it. Do not treat a reply on the page as proof of who wrote it, and do not put secrets in a message.

## Replying (the coordinator's side)

```
spore presence reply --to <id> "<text>"
spore presence reply --to <id> < answer.txt
```

It needs no token and no settings, and works in a sandboxed pane. An unknown id is refused. A reply holds at most 8000 bytes and a message gets at most 20 replies. `serve` and the coordinator must agree on the state dir, so set `XDG_STATE_HOME` for both or neither.

## Where conversation text is stored, and how to delete it

| Where | What |
| --- | --- |
| `~/.local/state/spore/presence/talk/messages/<id>/` | Each message and its replies. The page shows the newest 50 per project. Nothing expires. |
| `~/.local/state/spore/coordinator/<project>/inbox/` | The delivered envelopes, under `read/` once handled. |
| The coordinator's agent transcript | Both sides, as part of the session, wherever the agent keeps its transcripts. |

`serve` writes no message through a symlink inside spore's state dir: if a directory on the way has been replaced by one, sending fails and the reason is printed where `serve` runs.

Delete the history with `rm -r ~/.local/state/spore/presence/talk`. Remove the envelopes with `grep -l '"source":"presence-talk"' ~/.local/state/spore/coordinator/*/inbox/read/*.json | xargs -r rm`. Transcripts follow the agent's own retention settings. With `XDG_STATE_HOME` set, the paths start there instead.

## Limits

Sessions live in memory for up to 7 days, so restarting `serve` logs every browser out. Per minute the server takes 10 login attempts, 20 messages and 600 requests in total, counted for all clients together, so a local process that floods the port can lock you out until it stops. Requests a browser marks as made by another web page are refused without being counted. A message holds at most 4000 bytes.
