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
- **History**: the rows tmux keeps of what scrolled off the top of a pane.
- **Scrollback**: what the viewer's terminal keeps of what scrolled off its top.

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
| `internal/viewer` | Client side of attach: raw terminal, painting, input, reconnect, clipboard and image paste. |
| `internal/clipboard` | The local machine's clipboard through command-line tools, and tmux buffers. |
| `internal/rpcclient` | Calls the daemon's RPC methods. |
| `internal/tailnet` | Tailscale peer discovery and caller identity. |
| `internal/fleet` | Publishes this host's pane inventory, subscribes to peers, writes the local cache. |
| `internal/service` | systemd user unit and launchd agent install. |
| `internal/install` | Atomic replacement of an executable, platform and checksum checks, release archive extraction. |
| `internal/release` | Fetches telepane binaries from GitHub releases (gh or API) or builds them from source. |
| `internal/teleport/gitsync` | Moves the uncommitted state of a git work tree: snapshot, bundle, apply. Shells out to `git`. |
| `internal/teleport/program` | Finds what runs in the foreground of a pane, and finds, compares and installs Claude Code, Codex and Antigravity sessions. |
| `internal/teleport/history` | Captures a pane's scrollback as self-contained lines, and replays it into a terminal. |
| `internal/tmuxtest` | Test helper that starts an isolated tmux server. |

Dependency direction: `wire` and `config` are leaves. `tmuxctl` and `frame` depend
on `wire`. `server` depends on `tmuxctl`, `frame`, `wire`. `viewer` depends on
`frame`, `wire`. `clipboard` depends on `tmuxctl`; only `cli` uses it, and hands
it to `viewer` and `server` behind their own interfaces, so their tests never
touch a real clipboard. `gitsync` and `program` depend on nothing of ours; `history` depends on
`tmuxctl`. `server` uses the three for the teleport methods, and `cli` uses
`history` for the first process of a teleported pane. Nothing depends on `cli`
except `cmd/telepane`.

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
6. Rows that leave the top of the remote pane for its history travel with the
   frames, and the viewer puts them in its terminal's scrollback (see
   Scrollback).
7. If the connection drops, the viewer reconnects and gets one full frame, and
   the pane's history again. There is no other session state to resume.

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
   attached to the pane's session with the `ignore-size` flag. `%output` is a
   "pane changed" signal, and its payload is scanned only for bells and OSC 52
   (fact 13).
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

10. **History rows can be addressed from the oldest one.** `capture-pane -S`
    counts history rows back from the screen, so a row's number changes with
    every row that scrolls. But `-S` and `-E` expand formats when the command
    runs: `-S '#{e|-:N,#{history_size}}'` is row N counted from the oldest,
    whatever scrolled since the request was written.
11. **`#{history_size}` is not a counter.** It grows by one per row that scrolls
    off. When it reaches `#{history_limit}` (fixed when the pane is created)
    tmux drops the oldest tenth of the limit, at least one row, and goes on
    (`grid_collect_history`). ED 3, which `clear` sends, and `clear-history`
    set it to zero. A change of width reflows the history into another number
    of rows, and a change of height moves rows between history and screen.
    While the pane is on its alternate screen the history stays as it was and
    can still be read.
12. **A terminal keeps a row as scrollback when it scrolls off the top of the
    main screen**, and in no other way. A line feed in the last row does that
    in every terminal, also with autowrap off. The alternate screen has no
    scrollback. ED 3 drops the scrollback and leaves the screen alone. ED 2
    makes tmux (`scroll-on-clear`, on by default) move the rows in use to the
    history before it erases them; other terminals differ.
13. **`%output` carries the pane's raw bytes.** The payload is what the
    program wrote, before tmux parsed it: escape sequences tmux consumes
    itself (OSC 52, BEL, titles) are there. tmux writes each byte below 0x20
    and the backslash as `\ooo` (three octal digits) and every other byte as
    it is, UTF-8 included (`control_append_data`). One write of the program
    can be split over several `%output` lines, so a sequence can be cut
    anywhere. This holds whatever `set-clipboard` is; with it `on`, tmux also
    makes a buffer of an OSC 52 and sends `%paste-buffer-changed`, but that
    notification names no pane and also fires for buffers made at the desk,
    so telepane does not use it. Checked by running `printf` with OSC 52 (BEL
    and ST ended), BEL, a title and backslashes in a pane of a scratch 3.8a
    server and reading a control client's output, with `set-clipboard` off,
    on and external; `TestSignalsFromOutput` keeps it true.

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

## Scrollback

A program on a pane's main screen (a shell, an agent in its line-oriented mode)
relies on the terminal to keep what scrolls off. The viewer makes its own
terminal do that for the remote pane: the remote pane's history ends up in the
local terminal's scrollback. Scrolling, searching and copying are then the
local terminal's own, with no round trip, and keep working while the link is
down.

**Viewer.** A terminal only keeps what scrolls off its main screen, so the
viewer follows the pane: on the terminal's alternate screen while the pane is
on its own, on the main screen otherwise. Frames are still painted by absolute
addressing, which never scrolls. History rows are the only thing that scrolls:
the painter writes them to the top rows, a screen at a time, and sends line
feeds from the last row. When the pane merely scrolled, its old top rows are
the new history rows and are on the terminal already, so the line feeds are
all that is written, and the rows that moved up are not painted again. All of
it is inside the frame's synchronized update. History that arrives while the
pane is on its alternate screen is pushed through the main screen in the same
update. The first time the viewer takes the main screen it moves what the
terminal showed into the scrollback (ED 2 in tmux, else by scrolling a screen).

**Daemon.** The session keeps, per viewer, the index (from the oldest row, see
fact 10) of the first history row the viewer lacks, and the content of the last
eight rows it sent. Because the size of the history says little (fact 11), every
read first reads those eight rows again:

- They are where they were: the rows after them are new and are sent.
- They are not: tmux may have dropped old rows. They are looked for one, two,
  ... ten drops further up, and the index moves there.
- They are nowhere, or the viewer is further behind than it keeps: the history
  was cleared, rewritten or overrun. The next frame tells the viewer to drop
  its scrollback (ED 3) and sends the tail of the history again.

So losing track costs bytes and does not leave the scrollback wrong. A change
of the pane's size, or of the viewer's terminal, always takes the last path,
once the size has been still for 250 ms: the remote history was reflowed, and
the local terminal rearranged its own scrollback in ways the daemon cannot see.
So does a new connection.

Starting over begins at the oldest row the viewer keeps, with one exception:
when the history is within a tenth of its limit, the oldest tenth is skipped.
Those are the rows tmux drops next, and the eight rows just sent would go with
them. A program that prints into a full history faster than the link carries
history moves the rows away again and again; the viewer is then started over
at most once a second, and gets the complete tail when the output calms down.

A full history returns to the same size whenever tmux dropped rows and as many
new ones arrived, so the size cannot even say that nothing happened. Every
screen capture therefore also reads the last row sent, in the same request.

**Consistency with the screen.** A frame only carries history rows that had
left the screen when the frame was captured, so scrollback and screen never
overlap and, once caught up, have no gap.

**Pacing.** History must not cost what it is there to protect, the echo of a
keystroke. Rows travel inside frames, so they are subject to the frame pacing,
and four more limits apply:

- One request reads at most 128 rows, which takes the tmux server 3 to 4 ms
  (`BenchmarkHistory`). A frame takes one request's worth, and up to four when
  frames are far apart because the round trip is long.
- Only one frame that carries history is unacknowledged at a time, so history
  never queues ahead of more than one screen update.
- A frame carries no more history than the link takes in about 20 ms, or 60 ms
  once the viewer has not typed for two seconds. See below for how the daemon
  knows what the link takes.
- While the viewer is typing (a keystroke in the last 200 ms), history that
  does not fit one frame stays back. A backlog is therefore sent in the pauses
  of typing; the few rows a command just printed still go at once.

*What the link takes.* The pacer keeps the frame that was acknowledged fastest
in the last 30 to 60 s, the reference, with its size on the wire. A frame with
history that is `w` bytes larger and was acknowledged `t` later went through at
`w/t` or faster, and the best of the last eight such frames is the estimate.
Jitter and lost packets only make `t` longer, so the estimate errs on the low
side on a bad link. Three details keep it honest:

- A frame is compared with the reference as it was before the frame's own
  acknowledgement, never with itself.
- While only history crosses the link, every frame is large. The session then
  sends a frame that carries nothing, about 40 bytes, once a second, so that
  the reference is the link's own round trip.
- A `t` under 5 ms is no measurement: the frame was not held up in a way that
  can be told from the round trip, and the next one may carry twice as much.
  That is how the budget grows on a fast link. A reference that was itself
  held up makes later frames look faster than they were; when three frames in
  a row then take more than 40 ms and half the estimated rate, the estimates
  they disprove are dropped.

Sizes are those on the wire. How well rows compress is not known before they
are read, so the daemon reads what an earlier ratio suggests, compresses the
batch on its own, and gives back the rows that would go over the budget.

The history a pane already has when the viewer attaches is sent the same way,
oldest row first, with frames that change nothing on the screen; the screen is
live meanwhile. Over the simulated links of the benchmark, 10 000 rows of
coloured text (about 150 kB on the wire) arrive in 1.2 s without shaping, 3 s
at a 60 ms round trip, 4 s at 120 ms with 2% loss, and 7 to 10 s on the links
limited to 256 kbit/s, 512 kbit/s and 1 Mbit/s, with nobody typing.

**What is not exact.**

- Rows are painted one by one, so the terminal does not know which of them are
  one wrapped line. A line that wrapped on the remote is copied from the local
  scrollback with a line break in it, as it already is from the screen.
- While the remote pane has another size than the viewer (it yielded to the
  desk, or the viewer is read-only), the viewer shows part of the pane, and the
  rows above that part are neither on its screen nor yet in its scrollback.
- Between a reset and the end of the transfer that follows it, the scrollback
  holds only the oldest part of the history.
- Rows that all look the same prove nothing when they are read again. Where
  the last eight rows sent are identical to eight rows a drop of old rows
  moved into their place, rows can be skipped without a reset.

## Input

Each input request starts with `copy-mode -q -t %P`. While a pane is in a mode
(copy mode, tree mode), `send-keys` feeds the mode's key table instead of the
program: the viewer's keys would vanish or run copy-mode commands it cannot
see, since frames show the program's screen. Doing it in the same request as
the keys, rather than from the mode reported by the last capture, leaves no gap
in which a mode entered since is missed. The input queue of a session is
bounded (1 MiB); when it is full the session stops reading from the viewer, so a
fast sender is slowed down instead of growing the daemon.

## Clipboard and bell

Programs copy with OSC 52 and ring with BEL. In a remote pane both only reach
the remote tmux, which is not where the user is. The session's control client
already receives the pane's raw output (fact 13), so the reader goroutine
streams each `%output` payload of the session's pane, as it reads it, through
an unescaper and a small scanner. The scanner knows just enough of the escape
sequence grammar to tell a BEL that rings from one that ends an OSC or APC
(inside DCS, SOS and PM a BEL is data), and an OSC 52 from any other string. It
keeps at most the base64 of 1 MiB of an OSC 52 and skips a larger one whole.
Queries (`?`) are ignored, and a bell less than 500 ms after the last one
reported is not reported. Found signals go into a channel of four; when it is
full they are dropped, so the reader never waits (fact 2). The session turns
them into `Event{bell}` and `Event{clipboard}`, for read-only viewers too.

The viewer writes BEL to its terminal on `bell`. On `clipboard` it hands the
text to a copier goroutine with a one-slot, latest-wins queue, so the paint
loop never waits for a clipboard tool. By default (`viewer.clipboard =
"auto"`) the copier puts the text in a buffer of the tmux the viewer runs in
(`load-buffer -w -`, which also hands it to the outer terminal as the user's
`set-clipboard` says) and on the system clipboard when a tool for it exists;
outside tmux with no tool the viewer writes an OSC 52 to its terminal itself.

## Image paste

Agent TUIs paste an image by reading the clipboard of the machine they run
on. For a viewer that is the wrong machine, so the viewer moves the image
first:

1. Input containing a paste key (`viewer.image_paste_keys`, default Ctrl+V,
   matched in its legacy, CSI u and modifyOtherKeys encodings, and not inside
   a bracketed paste) is split there: what precedes the key is sent, the key
   and everything typed after it are held, in order.
2. A goroutine reads the local clipboard for an image (macOS: one `osascript`
   JXA call, about 60 ms, that returns the pasteboard's PNG, or its TIFF
   converted, and is told the last change count so that an unchanged
   pasteboard is not read again; Linux: `wl-paste --list-types` or `xclip -t
   TARGETS`, then the PNG). No image: the key goes at once.
3. An image not uploaded before is sent with `put-image` on a separate RPC
   connection (see protocol.md). The daemon stores it and tries its own
   clipboard (macOS: JXA; Linux: `wl-copy`, else `xclip`, with a Wayland or X11
   display from its environment or found among the sockets in
   `$XDG_RUNTIME_DIR` and `/tmp/.X11-unix`).
4. If the image is on the remote clipboard, the held key is sent and the agent
   reads the image itself. Otherwise the viewer sends the image's path instead
   of the key, as a bracketed paste when the pane has mode 2004; agents attach
   an image given by path. Then the held input follows.
5. A paste that is not done after 5 s sends the key alone and shows a notice.
   Images over 20 MiB are not sent.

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

## Updates

Machines can run different versions, and an old daemon answers "unknown
method" to new requests, so there is one command that updates the fleet:
`telepane update`. Binaries come from GitHub releases of the private repository
(built by `.github/workflows/release.yml` on a `v*` tag: four archives and a
`checksums.txt`), through the `gh` CLI or the REST API (`internal/release`), or
from a local cross-compile with `--from-build`. The checksum is verified before
anything is installed.

`internal/install` replaces an executable atomically: write a hidden file next
to it, fsync, keep the old one as `<binary>.old` (a hard link, so there is no
moment without a binary), rename over it. The local machine does this itself and
restarts its service through `internal/service`. Other machines are updated
through their daemons with the chunked `install-binary` request
(`docs/protocol.md`); the daemon checks the checksum and the platform and, when
it runs under systemd or launchd, exits with status 1 after replying so that
`Restart=on-failure` or `KeepAlive` starts the new binary. Each daemon's version
and platform reach the other daemons in the handshake and the inventory, are
stored in the host cache, and feed `telepane hosts`, the plan of
`telepane update` and the version check of `telepane doctor`. A daemon that
does not report a platform is too old to be updated remotely.

## Notifications

Agents raise notifications ("needs your permission") on the machine they run
on, which is often not the one you are sitting at. `telepane notify` sends the
notification to the local daemon, which shows it on the machine you used last.

- **Activity.** Each daemon polls `list-clients` next to its pane polling and
  takes the latest `#{client_activity}` of the regular clients (control-mode
  clients, such as the daemons' own, are skipped). It is published as
  `Inventory.active_at`, rounded down to 5 s and republished only when the
  rounded value changes, so typing does not resend the inventory. A host with
  no attached client has 0. Subscribers keep it in the host cache file, so a
  daemon can pick a host without asking anyone.
- **Routing.** With `notify.route = "active"` (default) the daemon that gets the
  request picks the online host, itself included, with the latest `active_at`;
  itself on a tie. If every host was last used longer ago than
  `notify.away_after` (10 min), the user is away and it shows the notification
  itself. It calls the chosen host's `notify` (2 s per call); if that fails it
  tries the next most recently used host and ends with itself, so a
  notification is shown exactly once and is not lost to a dead peer. `"local"`
  never routes; `"all"` shows it on every online host.
- **Suppression.** The host that is to show a notification first looks, with
  one `list-clients` call, for a client used in the last 30 s whose current pane
  is the source pane (when the source is this host) or a window whose
  `@telepane_target` is `host:%pane`, that is a telepane viewer of it. You are
  already looking at it, so nothing is shown and no other host is tried.
- **Dedup.** A key seen in the last 30 s is dropped, so a hook that fires
  twice, or on two paths, shows one notification.
- **Why this way.** The activity needs no new connection or message: it rides
  on the inventory every host already sends. The decision is made by the first
  daemon rather than by the sender, so that hooks stay a single command that
  works with only the local daemon running, and falls back to showing it there.

## Teleport

`telepane teleport` moves what runs in a pane to another machine. The wire
protocol is in `protocol.md`; this is the design and the reasons for it.

**Recreate, do not migrate.** A running process cannot be moved between
machines: its memory, open files, sockets and terminal stay behind. What can be
moved is what a program keeps outside itself. A shell at its prompt is its
directory and what the screen showed. Claude Code is its conversation, which
it writes to a file, and the files it works on. So teleport starts the program
again on the target from those, and then closes the old pane or turns it into a
viewer.

**Who does what.** The client (`internal/cli/teleport.go`) is the only party
that talks to both daemons; the daemons never connect to each other, so the
client is the one that carries every byte. It asks the source and the target whether they can do it, and only then asks
for files and changes anything. Every step that can fail for a reason the user
can fix (a program that cannot be moved, a missing clone, a dirty tree, a busy
agent) is in `inspect` or `prepare`, which change nothing.

**Viewer panes and interactive selection.** Both `attach` and `teleport-finish`
(when respawning a pane as a viewer) record `@telepane_target` as a pane option
(`set-option -p`), and `open` records it on the window. When `teleport` is given
a local pane id (or runs on the active pane), it checks that pane option first —
falling back to the window option only when the window holds one pane so a local
split is not mistaken for a viewer — and teleports the remote pane it shows.
`--pick` (also supported by `telepane new`) runs a raw-terminal host chooser
over the fleet cache; `--popup` launches `--pick` in a `tmux display-popup -EE
-k` via `run-shell -b -C` so the caller returns immediately without occupying
the pane's foreground and the popup closes automatically on success or
cancellation while staying open on error.

### What runs in the pane

`program.List` runs `ps -ww -o pid= -o ppid= -o pgid= -o tpgid= -o args= -t
<tty>` for the pane's tty (`#{pane_tty}`). Each column has its own `-o`: the
BSD `ps` takes everything after the first `=` of one `-o` as that column's
header. `-ww` keeps long command lines whole. Only options that the Linux and
the BSD `ps` both accept are used, so one invocation works on both.

`program.Detect` takes the terminal's foreground process group (`tpgid`, read
from the pane's first process) and its leader as the program. If the leader
has exited, the oldest process left in the group stands in. Only the foreground
decides the kind: a shell with a command running is that command, which is
refused. A command line
is a shell when its first word is `sh`, `bash`, `zsh`, `fish`, `dash`, `ksh`,
`mksh`, `tcsh`, `csh`, `nu`, `elvish` or `xonsh` (a leading `-` of a login
shell is dropped); Claude Code when it is `claude` or `node`/`bun` with
`claude` or `/@anthropic-ai/claude-code/`; Codex when it is `codex` or
`node`/`bun` with `codex` or `/@openai/codex/`; and Antigravity when it is
`antigravity` or `agy`.

**The ignore-pid rule.** `telepane teleport` is typed in the pane it moves, so
at the time of the request the foreground is `telepane` itself. The client sends
its own pid as `ignore_pid`. When that process is called `telepane` and it, or
one of its ancestors, is in the foreground group, or one of its ancestors is
`claude`, its parent is the program. (An agent runs its tools in a process
group of their own, so the group condition is waived for them.) When a `claude`
is among the ancestors, the nearest one is the program instead of the parent:
a `telepane teleport` run from the shell tool of an agent names the agent and
not the shell that the tool started. Any other `telepane` in the foreground is
refused as an unsupported program.

A shell is only the pane's program when nothing but shells is above it. When
the shell in the foreground is not the pane's first process and one of its
ancestors on the terminal is neither a shell nor an agent, that ancestor is
the program, and it is refused by name: the shell of an editor's `:!` or
`:shell`, or the one under `sudo -s`, would otherwise pass for an idle shell
and the editor would be killed with the pane.

**Other programs.** `Detect` also reports `Others`: the base names (sorted,
without duplicates) of every other process on the pane's terminal. They are
background and suspended jobs, and they would die with the pane without being
moved, so `inspect` refuses unless `--force`, and says what they are. Not
counted are the program itself and its ancestors (the shell that started an
agent, the pane's first process); the descendants of an agent, since it keeps
its own helpers and tools; and, when the command was typed in the pane, its
process group and its descendants, since that is the command that is moving
the pane.

`RootShell` records that the pane's first process (`#{pane_pid}`) is a shell.
It means that an agent in the pane was started from a prompt (see below).

### Claude Code sessions

Claude Code keeps `<config>/sessions/<pid>.json` for each running process, with
`sessionId`, `cwd` and `status`, and its conversation in
`<config>/projects/<slug>/<sessionId>.jsonl`. `program.FindClaudeSession` reads
the first to find the second.

- `<config>` is `CLAUDE_CONFIG_DIR` in the process's environment, else
  `~/.claude`. The environment is read from `/proc/<pid>/environ` on Linux and
  `kern.procargs2` on macOS. Where it cannot be read (or lacks the variable),
  telepane falls back to the daemon's `CLAUDE_CONFIG_DIR` and, if no session
  file is found in `~/.claude`, checks sibling `~/.claude*` directories (such
  as `~/.claude.personal`) for `sessions/<pid>.json`. A relative directory is
  refused.
- `<slug>` is the `cwd` with every character outside `A-Za-z0-9` replaced by
  `-`, per UTF-16 code unit because Claude Code is JavaScript: a character
  outside the BMP becomes two dashes. The transcript is looked up there
  first. If it is not there (the `cwd` is unknown, or changed since the
  transcript was created), every project directory is searched. One match
  is used. Several are an error that lists them: taking none would start a
  new conversation on the target and then close the pane that has the real
  one.
- `status` of `busy` means the agent is working on a turn. The export is refused
  then unless `--force`, because the turn in progress would be lost. The same
  check runs again before the old pane is closed (see Failure). Without the
  sessions file the agent is taken to be idle.
- With no usable sessions file the id is taken from `--resume`, `-r` or
  `--session-id` in the command line. Otherwise the pane is refused.
- The session may have no transcript yet (nothing was said). It is then
  started again without `--resume`, as a new conversation.

The pane's directory for an agent is the `cwd` of the session and not
`#{pane_current_path}`: the transcript is named by the directory the session
started in.

**Installing.** The transcript goes to `<config>/projects/<slug of the target
directory>/<id>.jsonl`, written to a temporary file next to it and renamed, mode
0600. A file that is already there is compared byte by byte: identical, it is
left alone; a prefix of the incoming one (the session went away and came back
with more turns), it is replaced; anything else has diverged, and the import
refuses unless `--replace-session`. Refusing is the default because replacing
it would destroy a conversation that exists only on the target. With the flag
the file that was there is not destroyed: it is hard-linked (or renamed) to
`<id>.jsonl.<UTC timestamp>.bak` before the new one is renamed over it, so the
name is never missing. Claude Code does not list `.bak` files. The import
result's `backup` names it and the client prints it. The `cwd` fields inside
the transcript are not rewritten when the directory differs: resuming it from a
different directory continued the conversation (checked with Claude Code
2.1.345, `claude -p --resume <id>` in the new directory).

A live Claude process with this session ID blocks installation even with
`--replace-session`. On shutdown Claude can append a `cost-state` record
after the export. Resumed sessions can repeat cached metadata between two
such records. When the byte comparison fails, telepane checks the last
64 KiB for this specific suffix. Every record in it must be complete and
name the same session. An extra user or assistant message, an unknown record
or any earlier difference still counts as divergence.

The configuration directory on the target is the source's mapped to the
target's home when the source had `CLAUDE_CONFIG_DIR` set (and it must exist).
When the source used the default, it is the target daemon's own
`CLAUDE_CONFIG_DIR` if that is set to an absolute path, since the daemon is
what a new pane inherits from, else `~/.claude`. Whenever the directory is not
the default one, the new pane is started with the variable set.

### Codex sessions

Codex stores each rollout under `$CODEX_HOME/sessions/YYYY/MM/DD/`, usually
in `~/.codex`. A foreground npm launcher can have a native child that
owns the session files. Telepane follows that child and reads the original
argument vector so a directory containing spaces stays one argument.

`FindCodexSession` first looks for an open rollout or writer lock in the
process. For shared sessions it reads the app server PID from the numeric
or JSON `app-server-daemon/daemon.pid` file. The daemon can hold several
rollouts in one directory. A unique match between the pane title and the
latest thread name in `session_index.jsonl` helps distinguish them, even
after `/new` changes the thread underneath a running `codex resume`.
An explicit resume ID, the parent of a fork, and the working directory
provide further evidence. A fork argument identifies the parent and cannot
select the parent as the thread to move. Telepane refuses ambiguous cases.
A standalone `--no-daemon` process never borrows a shared writer.
Remote and cloud sessions and non-interactive commands such as `codex exec`
are refused before looking up a local writer. An unrelated local thread
could otherwise be the sole match for the same directory.

The latest `turn_context.cwd` can supersede the original `session_meta.cwd`
after a move. An explicit `-C` takes precedence. The latest turn boundary
(`task_started`, `task_complete` or `turn_aborted`) determines busy state.

A paginated fork can store only new turns in its rollout. Its `history_base`
names a parent thread and an exclusive byte offset. Telepane follows those
references, sends just the required prefixes and validates each link on
both machines. A longer local parent with the same prefix is already
sufficient. A conflicting parent always blocks the import.

The target installs the rollout at its existing location or the original
relative path and runs `codex resume -C <target_dir> <id>`. The app server
can hold the writer lock for a minute after the TUI disconnects. The
client retries preparation for up to 75 seconds before exporting. Import
checks the lock again before replacing a file.

### Antigravity (`agy`) sessions

Antigravity CLI stores each conversation as a WAL-mode SQLite database at `~/.gemini/antigravity-cli/conversations/<id>.db`, an optional title file at `annotations/<id>.pbtxt`, active presence locks at `presence/<id>.lock`, and summary/status rows in `conversation_summaries.db`.

- `program.FindAgySession` finds `<id>` from the process's open `presence/<id>.lock` (else open `conversations/<id>.db`), falling back to `--resume`/`-r`/`--conversation` in its arguments, and reads `status`, `not_fully_idle` and the first existing `workspace_uris` directory from `conversation_summaries.db` (read-only), falling back to tmux's `#{pane_current_path}` when none exists locally.
- On export, `ExportAgyDB` takes a consistent SQLite backup (via `sqlite3 .backup` or `python3` stdlib `sqlite3`) and converts the snapshot to `DELETE` journal mode so it travels as a single self-contained blob (`transcript`) without leaving `-wal`/`-shm` sidecars. `AgyStamp` tracks both `.db` and `.db-wal`. When a stamp changes, finish compares the live steps, including the WAL, against the snapshot. A checkpoint can change both files without changing a turn. Any changed step or failed comparison keeps the source open.
- An active presence lock blocks import. A leftover lock file has no effect once the writer exits.
- On import, `InstallAgyConversation` compares `steps` rows via SQLite (leaving identical conversations alone, replacing prefix continuations cleanly for round-trips, and refusing diverged ones unless `--replace-session` with a `.bak` backup), rewrites workspace URIs in `trajectory_metadata_blob` to the target directory so Antigravity runs commands in the target workspace, removes stale `-wal`/`-shm` files before renaming the database into place, installs the optional `annotation` blob, and starts `agy --resume <id>`. Before `teleport-finish` kills or respawns an agent pane, it sends `SIGTERM` to the agent process and waits briefly so it can flush state and locks cleanly.

### The work tree

`gitsync` makes the target's work tree look like the source's without
touching the source's.

**Snapshot.** On the source, without changing its index, work tree, HEAD or
branches: copy the index to a temporary file (or `read-tree HEAD` when there is
none) and use it as `GIT_INDEX_FILE`, so that the staging below leaves the
user's staging area alone; `add -A` puts every changed, deleted and untracked
file, ignored ones left out, into that private index; `write-tree` gives the
tree. Two details keep that tree honest. The copy of the index gets the
original's modification time: git trusts an entry whose file is older than the
index and reads again one that is not, and a fresh copy is newer than every
file, so an edit of the same size made in the second the index was written
would be left out. And entries that are ignored and not in HEAD (a file staged
with `add -f`) are taken out of the private index: ignored files do not
travel, and on the target such a file would end up untracked and ignored,
where the verification cannot see it. When the tree is HEAD's, the snapshot is HEAD. Otherwise `commit-tree`
makes a commit with HEAD as its only parent, by the author `telepane`. It is
kept alive by the hidden ref `refs/telepane/teleport/<id>` only while the
bundle is made, and the ref is deleted as soon as the bundle is written, or
has failed. After that the snapshot lives in the bundle alone, so the
source's repository does not keep uncommitted work for good, and nothing has
to be cleaned up if the client never comes back. `Snapshot` is given the HEAD
that `inspect` saw and fails if HEAD is another commit by then, since the
snapshot's parent and the `head` that travels must be the same commit.

**Bundle.** The target lists the tips of its repository: HEAD, `refs/heads/*`
and `refs/remotes/*` (`have`). The source makes a git bundle of the snapshot
ref with `^<commit>` for each of those it knows, so the bundle holds only what
the target does not. When that is nothing, no bundle is made. The ids go to git
on standard input, since there can be thousands.

**Apply.** `ApplyTo` runs on the target in two phases. On a return trip
the target can already hold the original edits. A dirty target requires
the same branch and commit, then a private index must produce the exact
snapshot tree. This path exits before checkout or reset, preserving local
staging. When the pane's subdirectory is absent, the work tree root must
exist and `git cat-file` must identify the subdirectory as a tree in the
incoming snapshot before any checkout.

The first phase refuses with nothing changed, except objects that the bundle
added to the repository (unreferenced, and the private ref is deleted):

1. The ids are well formed, the branch name is a plain branch name (not an
   option, not `@{-1}`), the directory is the top level of a work tree, no
   operation (merge, rebase, ...) is in progress, and the work tree is clean
   or eligible for the comparison above.
2. It is not a sparse checkout, by config or by skip-worktree entries:
   `read-tree` would skip the paths outside the sparse set, and the result
   would differ without a word.
3. The bundle is fetched into the private ref. HEAD and the snapshot are
   commits that exist, and the snapshot is HEAD or a direct child of it.
4. The target's HEAD and the pane's commit have history in common
   (`merge-base`). Otherwise the two are not the same repository.
5. A detached HEAD on the target, unless it already is the pane's commit, is
   held by a branch, a remote branch or a tag (`for-each-ref --contains`).
   Checking out the pane's commit would leave it unreferenced.
6. If the branch exists on the target, its tip must be the pane's commit or
   an ancestor of it: the target never moves a branch to a place that loses
   commits. A branch that is ahead or has diverged is refused.
7. The collision check.

The second phase changes the work tree: `checkout -B <branch> <head>` (`-b
--no-track` when the branch does not exist, `--detach` when the source was
detached, nothing when it is already there) with `--no-overwrite-ignore`; then
`read-tree -m -u <head> <snapshot>`, which makes the work tree and the index
the snapshot's, deleting what the snapshot deleted; and `reset -q`, which sets
the index back to HEAD, so that the changes are unstaged as they are when a
user has just edited the files, and what was new is untracked. All three run
with `core.hooksPath=/dev/null`: a `post-checkout` hook could change the tree
between the steps, and the result is then checked against the snapshot.

**Verification.** Git does not report everything that makes a work tree differ
from a tree. Clean and smudge filters and LFS, line-ending settings
(`core.autocrlf`, attributes), a case-insensitive file system (two paths that
differ in case) and submodules can all leave files that are not the
snapshot's. So the target stages its work tree into a private index, as the
source did, and compares the tree it gets with the snapshot's. When they
differ the error lists up to ten differing paths and these causes.

**Partial failure.** A failure in the second phase (a checkout that git
refuses, `read-tree` failing, a failed verification) returns a `PartialError`.
The work tree may then be on the new branch or have some of the changes, and
the private ref is kept: `refs/telepane/teleport/<id>` on the target is the
only copy of what the pane had in its work tree. The message names the ref, so
that the user can look at it with `git status` and `git diff <ref>`. Nothing
removes it later. A failure in the first phase deletes the ref.

**Collision check.** The work tree is clean, so a file that exists where the
apply will create one is ignored by git, and git would overwrite it without a
word (a file that the target's ignore rules cover, for instance;
`checkout` gets `--no-overwrite-ignore` as a second guard). A clean `status` does not show ignored files, so git alone cannot be relied
on to refuse. So the check lists the files added between the target's HEAD and
the source's HEAD, and between the source's HEAD and the snapshot
(`diff-tree --diff-filter=A`), and refuses if any exists on disk and is not
tracked by the target's HEAD. For each it walks every component of the path:
an ignored file or a symlink where the snapshot needs a directory is a
collision as well. What the target's HEAD tracks is git's to replace, so it is
never a collision: a tracked file that becomes a directory, a tracked file
that the pane's commit deletes and the snapshot adds again, and a tracked
directory that becomes a file, unless that directory also holds something
untracked or ignored. The name on disk is compared with what HEAD tracks as
the directory listing spells it, so that a rename that only changes case is
not refused on a file system that ignores case (this part has not been run on
such a file system).

**Not moved.** Ignored files do not travel: they are mostly build output and
caches, and there is no way to tell which of them the target should have.
Submodule contents and LFS objects that were never pushed do not either. A
bare repository, an unborn HEAD and a repository in the middle of an operation
(merge, cherry-pick, revert, rebase, bisect) are refused, on either machine.
The target's work tree must be at the same `subdir` as the pane's.

### Scrollback

tmux has no command that loads rows into a pane's history: rows get there only
by scrolling off the top of the pane's main screen (fact 12). So the history
travels as the bytes of a terminal session and is written to the new pane's
terminal before the program starts. The pane's first process is `telepane
teleport-run --history FILE [-- COMMAND...]` (hidden command), which writes
the file to its terminal, deletes it, and executes the program in its place.
`history.Capture` and `history.Replay` are the two ends.

**Capture** is one tmux invocation: `display-message` for the cursor row and
the size of the history, and `capture-pane -p -e -J -S - -E <end>`, so that
the counts and the rows are of one instant.

- `-J` joins the rows of a line that wrapped, and keeps the blanks a program
  wrote at its end. Written into a pane of another width, the line wraps
  again there. Without it a long line would be cut in rows of the source's
  width.
- Capture stops above the cursor row: the row of the prompt is the new shell's
  to draw. On the alternate screen only the history is captured.
- With `-e`, tmux prints only changes of attributes, so a row's colours depend
  on the rows before it. Fact 3 says so for the rows of one command, and tmux
  3.8a does keep the state across the lines of the output. The oldest lines are
  dropped when the history is over the limit, so `normalize` makes each line
  stand alone: it begins by setting the attributes in force, which it follows
  with a small SGR parser, and ends by clearing them. Truncating at any line
  is then safe.
- Blank cells at the end of a line are dropped when they cannot be seen: no
  background, reverse, underline, strikethrough or overline, and no open
  hyperlink. A program such as zsh writes a row of spaces before every prompt;
  replayed into a narrower pane they would wrap into blank rows.
- The result is at most 16 MiB; the oldest lines are dropped to fit.

**Replay** writes a reset, the lines, a line feed if the last one lacks it,
and another reset. The lines that do not fit on the screen scroll into the
history (fact 12), and the rest stay on the screen, above the prompt of the
new shell. If the file cannot be read, the pane starts without scrollback and
says so.

Only shells get a scrollback: an agent draws its conversation again when it
resumes. `--no-history` leaves it out.

### Starting the program

For a shell, the new window is a default tmux window, or with a scrollback the
window runs `teleport-run --history`, which ends in `$SHELL` as a login shell
(`/bin/sh` when unset).

For Claude Code, the command is `claude --resume <id>` (`claude` when there is
no transcript), and there are two ways to run it, chosen by `RootShell`:

- **Started from a prompt** (`RootShell`): the new window has the user's shell,
  and the command is typed into it with `send-keys -l` and Enter. The tty keeps
  keystrokes until the shell reads, so it works before the prompt exists. A
  shell finds `claude` as the user's shell does, with the PATH their startup
  files build, and when the agent exits there is a shell, as on the source.
- **Started as the pane's own command** (otherwise): `teleport-run -- claude
  --resume <id>` executes it directly. When it is not in `PATH`, which in a
  pane started by the daemon lacks what a shell's startup files add, the
  places agents install themselves are tried: `~/.local/bin`, `~/.claude/local`,
  `~/bin`, `/opt/homebrew/bin`, `/usr/local/bin`. When it cannot start, the
  pane says what to run by hand and becomes a shell, so that it does not close
  before the user reads the reason.

`CLAUDE_CONFIG_DIR` is set in the new window when the source had it set, or
when the target's daemon has its own and the source used the default. The
command is `claude --resume <id>` and nothing else: the options the agent
was started with on the source (a model, a permission mode) are not carried.

The daemon polls for a stable foreground agent for up to 10 seconds.
For a resume it also checks the session ID in Claude's live process record,
the open rollout in Codex or its app server, or agy's open presence lock
or database. A background process, launcher or blocked trust prompt cannot
confirm a resume. A signed-out Claude footer also leaves the original
running. The client reports the new pane and how to continue there.

### Paths between homes

A path under the source's home is the same path under the target's home, so
`/home/me/src/api` on one machine is `/Users/me/src/api` on another. A path not
under it is used as it is. `--dir` replaces the mapping for the pane's
directory (not for the configuration directory). The target resolves symlinks
in the directory it starts in, since the program will report that path as its
own, and the transcript's slug is made from it.

### Failure

Order of what changes things on the target, and what a failure leaves:

1. `prepare`: nothing.
2. Writing the blobs: files in the staging directory, which the client removes
   on a failure and the daemon after an hour otherwise. Each chunk written
   refreshes the directory's age, so that a slow upload is not swept.
3. Import, checks (the blobs, `--session` named a session that exists, the
   checks of `prepare` again): nothing. The tmux session is checked here so
   that a typo does not come after the work tree changed.
4. Import, transcript: the transcript is on the target. A transcript that
   differed and was replaced with `--replace-session` is not restored if a
   later step fails; the old one is in its `.bak` file.
5. Import, work tree: first-phase refusals leave it as it was, except for
   objects that the bundle added. A failure in the second phase is a
   `PartialError`: the work tree may be on the new branch or half changed, the
   target keeps `refs/telepane/teleport/<id>`, and the message says so.
6. Import, window: when the tmux window cannot be created, the work tree and
   the transcript are already the source's, although the client reports that
   the pane was left as it is.
7. Import, agent: the window exists but the agent did not start in 10 s. The
   client leaves the old pane running and prints how to resume.
8. Finish on the source: the daemon checks that the pane is still what was
   exported, sends `SIGTERM` to an agent process to let it flush state cleanly,
   and then kills the pane or turns it into a viewer (tagging the pane with
   `@telepane_target` and, for a single-pane window, tagging and renaming the
   window to `<name>@<host>` like `telepane open`).

**What the client does.** When the target's import answers
with an error, the target has given up: the client drops the files on both
sides and says that the pane was not moved and still runs where it was. A lost connection during the import is different,
because the daemon may be going on with it: the client drops only the
source's files, leaves the target's alone, and says that the target may or may
not have recreated the pane. The old pane is left as it is in both cases.

**Checking the pane before closing it.** Minutes can pass between the export
and the end: a large repository, a slow link. What the user or the agent starts
in the pane in that time, an editor, another turn of the agent, exists
nowhere else. So the export records in `meta.json` the pane, the kind of
program, the pid of its owner, its directory and, for an agent, the session
ID and a stamp of the transcript
(size and modification time). `finish` refuses to kill or respawn a pane unless
`meta.json` names it and a fresh inspect of it, as for the export, succeeds
with the same identity and conversation. For agy, matching SQLite steps
can confirm an unchanged conversation after a checkpoint. The fresh inspect also fails for an agent
that is busy again and for other programs started since. When it refuses, the
pane keeps running next to its copy and the client says that the pane now also
runs on the target. `--force` skips the comparison, but `meta.json` must
still name the pane. With `--keep` there is no pane to close and no check.

On the source nothing visible changes before `finish`, and no ref is left in
its repository after the export. A crash of the client between import and
finish leaves both panes, which is safe; the staging directory on the source
goes after an hour, when the next teleport starts there.

### Limits

- Shells, Claude Code, Codex and Antigravity are supported. Only shells
  get scrollback.
- Agent conversations travel with their required Codex history or agy
  annotations. Side directories, credentials and launch options such as
  the chosen model or permission mode stay on the source.
- Ignored files, the staging area (it arrives unstaged), the contents of
  submodules, LFS objects that were never pushed, background jobs, shell
  variables and the shell's command history do not travel. Outside a git
  repository nothing in the directory is copied.
- Both checkouts keep their edits. Moving back requires a clean target or an
  exact match of branch, HEAD and work tree contents.
- With `--keep`, the same session runs on two machines and the conversations
  diverge.
- The target needs an existing clone without sparse checkout. Teleport
  never clones a repository or stashes edits.
- A bundle or a transcript over 512 MiB is refused. A scrollback over 16 MiB
  is cut to its newest lines.

## Milestones

1. Contracts, tmux control client, frame diff and painter, fleet inventory, CLI
   and service scaffolding.
2. Attach end to end over TCP for one pane: frames, input, modes, sizing,
   reconnect. End-to-end tests and a latency benchmark over a simulated bad link.
3. Scrollback sync for programs that use the main screen (done), clipboard and
   bell (done), notification routing, image paste (done), `new --host`, `open`.
4. tmux-agents integration: host badge and remote rows in the sidebar.
5. If the benchmark calls for it: QUIC transport, local echo prediction.
