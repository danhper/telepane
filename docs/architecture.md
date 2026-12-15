# Architecture

telepane opens a tmux pane that runs on another machine inside a local terminal,
and keeps a list of the panes on all your machines. Machines reach each other
over Tailscale. tmux stays the thing that owns sessions on every machine.

## Terms

- **Host**: a machine running `telepane daemon` next to a tmux server.
- **Pane**: a tmux pane on a host, named by its tmux pane id (`%12`).
- **Viewer**: `telepane attach host:%12`, a process in a local terminal (usually a
  local tmux pane) that shows one remote pane and forwards input to it.
- **Frame**: the full visible state of a pane at one instant: one byte string per
  row, plus cursor and input modes.

## Why tmux is the screen model

The remote tmux already holds an exact model of every pane. The daemon asks tmux
for the pane's current rows (`capture-pane -e`) instead of running its own
terminal emulator. What the viewer shows is therefore what you would see sitting
at that machine, and there is no second emulator to keep correct.

The server always sends the **latest** state. It never queues old output: when
the link can take more, it captures the pane again and sends the difference from
the last frame it sent. A burst of output on the remote cannot delay keystrokes.

## Packages

| Package | Role |
|---|---|
| `cmd/telepane` | Entry point. |
| `internal/cli` | Cobra commands. Each command lives in its own file and calls `register` from `init`. |
| `internal/config` | Config file, defaults, runtime and config paths. |
| `internal/wire` | Protocol messages and framing. See `protocol.md`. |
| `internal/tmuxctl` | Talks to tmux: one-shot commands, control-mode client, capture, input, sizing. |
| `internal/frame` | Frame diffing and painting a frame onto a terminal. No tmux, no network. |
| `internal/server` | Daemon side: listener, attach sessions, pin registry, RPC. |
| `internal/viewer` | Client side of attach: raw terminal, painting, input, reconnect. |
| `internal/tailnet` | Tailscale peer discovery and caller identity. |
| `internal/fleet` | Publishes this host's pane inventory, subscribes to peers, writes the local cache. |
| `internal/service` | systemd user unit and launchd agent install. |
| `internal/tmuxtest` | Test helper that starts an isolated tmux server. |

Dependency direction: `wire` and `config` are leaves. `tmuxctl` and `frame` depend
on `wire`. `server` depends on `tmuxctl`, `frame`, `wire`. `viewer` depends on
`frame`, `wire`. Nothing depends on `cli` except `cmd/telepane`.

## Attach, end to end

1. The viewer connects to the remote daemon over TCP on the tailnet and sends
   `Hello{kind: attach, pane, cols, rows}`.
2. The daemon checks the caller (see Security), starts a control-mode client
   attached to the session that contains the pane, and sizes the pane (see
   Sizing).
3. Whenever tmux reports output for the pane, the daemon captures a frame, diffs
   it against the last frame it sent, and sends the changed rows.
4. The viewer paints changed rows by absolute cursor addressing inside a
   synchronized-output bracket, mirrors the remote pane's input modes onto its
   own terminal, and acknowledges the frame.
5. The viewer reads raw bytes from its terminal and sends them as `Input`. The
   daemon injects them with `send-keys -H`, after leaving any mode the pane is
   in (see Input).
6. If the connection drops, the viewer reconnects and gets one full frame. There
   is no other session state to resume.

## tmux facts the design relies on

All of these were checked against tmux 3.8a, by experiment and in its source.
telepane requires tmux 3.8 or later on a host. The viewer side needs no tmux.

0. **Control mode replies.** A reply block is `%begin t n flags` ... `%end t n
   flags`. Flags 1 marks a reply to a command this client sent; flags 0 marks
   blocks from tmux's own queue (the attach command, hooks). After the first
   failing command in a `cmd ; cmd` request tmux drops the rest and sends no
   block for them. `display-message -p -t %gone` does not fail for a missing
   pane; it prints empty values.
1. **Output notifications are per session.** A control-mode client only receives
   `%output` for panes in windows linked to the session it is attached to
   (`control_write_output`). So each attach session runs its own control client,
   attached to the pane's session with the `ignore-size` flag. `%output` is used
   only as a "pane changed" signal; its payload is not interpreted.
2. **Never stall tmux.** If every attached client is a control client that cannot
   take more output, tmux stops reading from the pane and the program in it
   blocks (`server_client_check_pane_buffer`). Therefore: the control client's
   stdout must be drained continuously by a goroutine that never blocks on
   anything else, and `refresh-client -A '%pane:off'` must never be used.
3. **Capture one row per command.** Within one `capture-pane -e` command the SGR
   state carries from one row to the next, so rows are not self-contained. A
   frame is captured as one `capture-pane -p -e -N -t %P -S y -E y` per row, all
   in a single control-mode request (`cmd ; cmd ; ...`), plus one
   `display-message -p` for cursor and modes. tmux runs the whole request without
   returning to its event loop, so the frame is consistent. This costs 0.6 ms
   for a 100x30 pane and 1.8 ms for 250x70 on a 2024 desktop (`BenchmarkCapture`
   in `internal/tmuxctl`). Each row then starts from default attributes.
4. **Rows are faithful.** `capture-pane -e` keeps 24-bit colour, underline styles
   and colours, strikethrough and OSC 8 hyperlinks. Cells past the last used cell
   are not emitted, and a TAB stays a literal TAB, so the painter clears a row
   before writing it. One tmux bug is repaired on capture: overline (SGR 53) is
   printed as `5:3`, which terminals read as blink.
5. **Input is byte-transparent.** `send-keys -t %P -H <hex>...` writes exactly
   those bytes to the pane, including escape sequences, NUL and UTF-8, also when
   the pane has extended keys on. 4096 bytes per command works; telepane sends
   chunks of at most 512, at most ten per request line.
8. **A stuck server blocks its clients' stdin.** A `tmux -C` client reads its
   stdin only as fast as the server takes commands, and hands its stdin and
   stdout to the server, which keeps duplicates. If the server stops, writes to
   the pipe block once it is full (64 KiB), and killing the client neither
   unblocks them nor ends its stdout. So requests are written by one writer
   goroutine, `Run` waits only for the reply (bounded by its context), and a
   client that leaves 1 MiB of requests unread is aborted by closing our ends of
   both pipes. One-shot commands get the same treatment (`WaitDelay`).
9. **`copy-mode -q`** leaves copy mode and every other mode (tree, view), and
   does nothing when the pane is in none.
6. **Modes are readable.** `#{pane_private_modes}` lists the DEC private modes the
   program has set (1, 6, 7, 12, 25, 1000, 1002, 1003, 1004, 1005, 1006, 2004,
   2026, 2031). `#{pane_key_mode}` is `VT10x`, `Ext 1` or `Ext 2`. Also
   `#{keypad_flag}`, `#{alternate_on}`, `#{cursor_x}`, `#{cursor_y}`,
   `#{cursor_flag}`, `#{cursor_shape}`, `#{cursor_blinking}`,
   `#{synchronized_output_flag}`.
7. **Synchronized output marks frame boundaries.** While
   `#{synchronized_output_flag}` is 1 the program is mid-redraw; skip that capture
   and wait for the next output (with a timeout so a stuck flag cannot freeze the
   viewer).

## Sizing

The viewer's terminal size decides the size of the remote pane while it is the
most recent place the user typed.

- A control-mode client's own size is ignored whenever a regular client is
  attached and was the last to type (`window-size latest`), and control clients
  never become "latest". So sizing does not go through the control client.
- To size pane P to `cols x rows`: if P's window has other panes, zoom P
  (`resize-pane -Z`); then `resize-window -t @W -x cols -y rows`. This sets
  `window-size manual` on that window.
- To release: `set-option -wu -t @W window-size` (tmux recomputes the automatic
  size at once), unzoom if telepane zoomed, then `select-layout` with the layout
  string saved before pinning. Without the saved layout the other panes come back
  with different sizes.
- The saved state is also stored in the window option `@telepane_pin` so a daemon
  that restarts can release windows a dead daemon left pinned.

### The pin registry

Leaving a window zoomed and manually sized is the worst thing telepane can do
to a host, so pins are not owned by attach sessions. One registry per daemon
(`server.Pins`) owns every pin; a session only holds its pane through it.

- **No control client involved.** Pins and restores are one-shot tmux
  commands, so a window is put back even when the session's control client is
  gone (detached on the host, its session destroyed, killed by the service
  manager). A pin is one invocation that writes `@telepane_pin` together with
  the zoom and resize; a restore is one invocation too, so a pin that tmux runs
  late cannot land in the middle of a restore.
- **Level-triggered.** Sessions change what is wanted (engage, input, resize,
  leave) and the registry drives tmux towards it. A window is restored to the
  state saved before its first pin only when no holder wants it any more.
- **Errors never drop a pin.** A pin that fails or times out counts as
  possibly applied, and the window is restored right away with a fresh
  context. A restore that fails is retried by the janitor with backoff. The
  janitor also releases any window that carries this daemon's owner in
  `@telepane_pin` but that no holder wants (a pin that ran after its timeout);
  it looks for those every 30 s while it holds nothing.
- **Backoff.** After a failed pin the holder waits (1 s, doubling to 30 s)
  before its input may try again, so a pin that keeps failing does not zoom and
  restore the window on every key.
- **Moved panes.** The janitor looks every second at which window each held
  pane is in. If a pinned pane moved (`break-pane`, `join-pane`), its old
  window is restored and its new one pinned.
- **Shutdown.** The registry is closed after the sessions: it restores every
  window it still has. `SweepPins` at the next start remains the last line of
  defence. The systemd unit uses `KillMode=mixed` so that a stop signals the
  daemon alone first and it can do this before its children are killed;
  launchd already signals only the job's process and kills the rest of its
  process group after it exits.

**Several holders of one window** (two viewers of one pane, a viewer that
reconnected before its old session timed out, viewers of two panes of one
window): the window is pinned for one holder at a time, the engaged holder that
most recently attached or typed. Its pane is zoomed if needed and the window
takes its size; the others show their pane at whatever size it has. Input from
another holder takes the window (at that holder's size); a resize from a holder
that does not have the window only records the size. A holder that leaves never
undoes another's pin; when the one with the window leaves, the window goes to
the next most recent engaged holder, and with none left it is restored.

**Yielding to the desk.** When a regular client attached to any session the
window is linked into (grouped sessions included) types after the last viewer
input in that window, every holder of the window is disengaged and the window
restored. The viewer then shows the pane at whatever size it has, cropped or
padded. A resize only records the wanted size; the next viewer input pins the
window again.

## Input

Each input request starts with `copy-mode -q -t %P`. While a pane is in a mode
(copy mode, tree mode), `send-keys` feeds the mode's key table instead of the
program: the viewer's keys would vanish or run copy-mode commands it cannot
see, since frames show the program's screen. Doing it in the same request as
the keys, rather than from the mode reported by the last capture, leaves no gap
in which a mode entered since is missed. The input queue of a session is
bounded (1 MiB); when it is full the session stops reading from the viewer, so a
fast sender is slowed down instead of growing the daemon.

## Fleet

Each daemon polls `tmux list-panes -a` (cheap, no control client, so it does not
count as an attached client) and publishes an `Inventory` to subscribers. It
subscribes to every peer and writes what it receives under the runtime dir
(`$TELEPANE_RUNTIME_DIR`, else `$XDG_RUNTIME_DIR/telepane`, else the user cache
directory: `~/Library/Caches/telepane` on macOS, `~/.cache/telepane` on Linux;
never the temp dir, whose location depends on `TMPDIR` and so differs between a
launchd service and an ssh session). Discovery covers the user's own nodes,
except phones, tablets and TVs (iOS, Android, tvOS), which cannot run a daemon:

    <runtime>/hosts/<host>.json          latest inventory and link status
    <runtime>/mirror/<host>/<name>/...   files mirrored from that host

Other tools read these files and watch them for changes. `telepane ls` reads them
too. The mirror carries small state files of other tools (for example the
per-pane JSON that tmux-agents hooks write) without telepane knowing their
format.

## Security

The daemon listens on the host's tailnet address only. For every connection it
asks Tailscale who the caller is and accepts only nodes owned by the same
Tailscale user (or users listed in the config). Tailscale provides encryption.
A listener on loopback with identity checks off exists for tests only and
refuses non-loopback addresses.

Strangers on the tailnet cannot make the daemon do unbounded work: it keeps at
most 256 connections open, 16 per remote address and 8 waiting for an identity
lookup, and closes the others without a word. Identity lookups are cached per
address for 5 s, failures included, so a burst from one address costs one
`tailscale whois`.

Peers the daemon dials get the same check. After connecting, and before
trusting anything the peer sends, it asks Tailscale who owns the address that
answered and refuses a peer that is not this user's (or allowed by the
config). The refusal shows in the host's `error` field. Loopback peers and runs
without a tailnet are not checked.

The tailnet access policy must also let the daemons reach each other on TCP
port 29808. `telepane doctor` dials every online peer and says whether the
connection was refused (no daemon), timed out (probably the policy) or the
handshake was rejected.

## Milestones

1. Contracts, tmux control client, frame diff and painter, fleet inventory, CLI
   and service scaffolding.
2. Attach end to end over TCP for one pane: frames, input, modes, sizing,
   reconnect. End-to-end tests and a latency benchmark over a simulated bad link.
3. Scrollback sync for programs that use the main screen, clipboard, notification
   routing, image paste, `new --host`, `open`.
4. tmux-agents integration: host badge and remote rows in the sidebar.
5. If the benchmark calls for it: QUIC transport, local echo prediction.
