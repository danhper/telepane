# Protocol (version 1)

The Go types in `internal/wire` are the source of truth. This file explains how
they are used.

## Transport and framing

One TCP connection per logical session, on the tailnet. Default port 29808.

Each message is:

    type   1 byte
    length unsigned varint, payload bytes
    payload CBOR map with integer keys

A receiver skips messages whose type it does not know and ignores CBOR keys it
does not know. Maximum payload is 16 MiB.

The server-to-client direction may be compressed as one continuous zstd stream,
flushed after every message. Because the stream is continuous, rows that repeat
across frames (scrolling) cost almost nothing. The client-to-server direction is
never compressed.

## Handshake

    client -> server   Hello{proto, kind, host, version, compress, attach?}
    server -> client   HelloAck{proto, host, version, tmux_version, ok, error, compress, os, arch}

`kind` is `attach`, `fleet` or `rpc`. `attach` carries the pane, the viewer's
size, `read_only` and `scrollback`, the most history rows the viewer keeps (zero
for none). If `ok` is false the server closes after the ack. The ack's
`scrollback` says whether the server sends history; a server from before
scrollback existed leaves it out, and the viewer then behaves as if it had asked
for none. If the ack has `compress: true`, everything the server sends after the
ack is in the zstd stream. `os` and `arch` are the server's `runtime.GOOS` and `runtime.GOARCH` (HelloAck
keys 9 and 10; `Inventory` carries them as keys 9 and 10 too), left out by a
daemon from before they existed. A server refuses a `proto` it does not speak.

## Attach session

Client to server:

| Message | Meaning |
|---|---|
| `Resize{cols, rows}` | The viewer's terminal size, whenever it differs from the size in the `Hello` or last sent. |
| `Input{seq, data}` | Raw bytes typed at the viewer. `seq` starts at 1 and increases by one. |
| `Ack{frame}` | The viewer has painted every frame up to this id. |
| `Ping{t}` | Liveness and round-trip probe. The server echoes `t` in `Pong`. |

Server to client:

| Message | Meaning |
|---|---|
| `Frame` | Rows that changed since the previous frame, plus cursor, modes and size. `full: true` means every row is present and the viewer must drop its previous state. May carry history rows for the viewer's scrollback. |
| `Pong{t}` | Reply to `Ping`. |
| `Event{kind, ...}` | `exit` (pane or session gone, `text` says why), `notice` (text for the user), `bell`, `clipboard` (`data` is the content). |

`bell` and `clipboard` relay what the program in the pane asked of its
terminal: a BEL that rang (at most one per 500 ms), and an OSC 52 that sets a
clipboard, with `data` the decoded content (at most 1 MiB; queries and larger
payloads are not relayed). Read-only viewers receive them too.

Rules:

- Frame ids start at 1 and increase by one. The first frame after a handshake or
  after a change of `cols`/`rows` is full.
- A row in a frame is the bytes that reproduce it when written from column 0 of
  a blank row with default attributes. The viewer writes it, resets attributes,
  then clears to end of line.
- `Frame.input_seq` is the highest `Input.seq` the server had passed to tmux
  before it captured the frame.
- `Frame.cols`/`rows` are the remote pane's real size, which can differ from what
  the viewer asked for. The viewer pads or crops.
- TCP delivers in order, so the server diffs each frame against the last one it
  sent, not the last one acknowledged.

### Scrollback

When the viewer asked for scrollback, frames carry the rows that left the top
of the pane for its history:

- `Frame.history` holds rows in the format of a frame row, oldest first. They
  directly follow the last history row sent on this connection, and none of
  them was still on the screen the frame describes. The viewer appends them to
  its terminal's scrollback, then paints the frame.
- `Frame.history_reset` says that `history` does not continue what the viewer
  holds. The viewer drops its scrollback, then appends. The first frame of a
  connection always has it. It may come without rows: the history is empty.
- A frame that changes nothing on the screen is sent when there is history to
  carry. It has an id and is acknowledged like any other.
- The viewer shows a pane that is on its alternate screen (`modes.alt`) on the
  terminal's alternate screen, and any other pane on the main screen, where the
  scrollback is. Without scrollback it stays on the alternate screen.
- A `Resize` from the viewer, also from a read-only one, makes the server start
  the history over with a reset, 250 ms after the last one: the viewer's
  terminal has rearranged its scrollback.
- The server sends at most the number of rows the viewer asked to keep (capped
  at 100000) after a reset, and resets rather than send more than that to catch
  up.

### Pacing (server)

The server keeps the newest state only:

- A capture is triggered by tmux reporting output for the pane, by input having
  been injected, by a size change, and by a slow fallback timer (1 s).
- After a trigger it waits 2 ms so that a burst becomes one frame.
- It sends at most one frame per `interval`, where `interval` is half the
  smoothed round trip, clamped to 8 ms .. 100 ms. A frame goes out at once when
  the previous one was sent longer ago than that, so the echo of a keystroke
  typed on a quiet screen is never held back. The interval runs from the end of
  one send to the start of the next capture, so the tmux server always gets at
  least that long between two captures, and a screen that never stops changing
  is sent about 100 times a second on a fast link. A capture occupies the tmux
  server's single thread for 0.6 ms (100x30 pane) to 1.8 ms (250x70) on a 2024
  desktop.
- It sends nothing while more than 4 frames are unacknowledged. When an ack
  arrives it captures the current state and sends that.
- A capture identical to the last sent frame sends nothing.
- If the pane reports synchronized output in progress, the capture is retried on
  the next output or after 20 ms, and taken regardless after 150 ms.
- History rides on frames under four more limits, so that it cannot delay the
  screen. At most 128 rows are read from tmux in one request, and one to four
  requests are made for a frame, more when the frame interval is long. A frame
  carries history only when the previous frame that did has been acknowledged.
  A frame carries no more history, in bytes on the wire, than the link is
  estimated to take in 20 ms, or in 60 ms when the last `Input` is more than
  2 s old. And history that does not fit one frame is not sent within 200 ms
  of the last `Input`. While history is left to send and the screen does not
  change, the acknowledgement of one such frame triggers the next.
- The estimate of the link: the server remembers the frame acknowledged
  fastest in the last 30 to 60 s and its size. A frame with history that is
  `w` bytes larger and was acknowledged `t` later counts as a rate of `w/t`
  when `t` is at least 5 ms, and the estimate is the highest of the last eight
  such rates. A frame that showed less than 5 ms doubles the budget for the
  next one. While history is being sent and no frame of at most 128 bytes was
  acknowledged for a second, the server sends a frame without rows and without
  history to measure against; a viewer treats it like any other frame.
- After a reset caused by the history itself (its rows were cleared, rewritten
  or overrun), the next one comes no sooner than a second later.

### Liveness and reconnect

The viewer sends `Ping` every 2 s. If typed input goes 200 ms without a frame
reporting its `InputSeq`, the viewer also sends a `Ping` to distinguish a silent
program (such as a password prompt) from a stalled link; when input or a `Ping`
remains unanswered for 500 ms it shows a waiting notice in the top-right corner
until a confirming frame or `Pong` arrives. If nothing arrives from the server
for 6 s it closes the connection and reconnects with backoff (100 ms doubling to
2 s). On reconnect it sends a fresh `Hello` and receives a full frame, with a
history reset when it asked for scrollback. The server treats a silent client
the same way and tears the session down after 15 s.

Input typed while the link is down is kept for at most 5 s and 4 kB and sent
after the reconnect; anything beyond that is dropped, so that old keystrokes do
not run long after they were typed. `Input.seq` restarts at 1 on every
connection. Input that was queued for the old connection but never written to
it goes back in front of the input typed since, in order, under the same limits;
only what was written is removed.

### Write timeouts

Every write has a deadline: 10 s on the daemon (after the `Hello`), 5 s in the
viewer, and 6 s in the fleet subscriber. A peer that stops reading while its TCP
keeps acknowledging would otherwise block the writer for ever. A write that
fails or times out may have sent part of a message, so the connection is dead
from then on and the session ends.

## Fleet session

The subscriber dials the publisher with `kind: fleet`. The publisher sends:

| Message | Meaning |
|---|---|
| `Inventory` | Complete list of panes on the publisher, plus `active_at` (key 8): the unix time, rounded down to 5 s, of the last input at a regular (non-control-mode) tmux client on the publisher, 0 and omitted when none is attached. Sent after the handshake and whenever it changes, at most every 200 ms. Because of the rounding, typing does not resend it more than once per 5 s. |
| `StateFile{channel, path, data, deleted, mod_time}` | One mirrored file changed or was removed. After the handshake every current file is sent once. |
| `Event{kind: synced}` | Sent once, after that initial batch. The subscriber then removes mirrored files it holds that were not in the batch. |

The subscriber sends `Ping` as above.

The subscriber does not trust the publisher's discipline. It refuses a
`StateFile` over 1 MiB (the publisher's own rule), keeps at most 2048 files and
64 MiB per host and channel and 64 channels per host, and logs the first time
a peer exceeds one of these. The valid files are not affected.

## RPC session

`kind: rpc`. The client sends `Request{id, method, params}` and reads
`Response{id, ok, error, result}`. `params` and `result` are CBOR.

| Method | Params | Result |
|---|---|---|
| `new-window` | `NewWindowParams{dir, name, command, session, env}` | `NewWindowResult{pane, window, session}` |
| `kill-pane` | `PaneRef{pane}` | none |
| `capture-pane` | `CapturePaneParams{pane, lines, ansi, history}` | `CapturePaneResult{rows}` (trailing blank rows dropped; `ansi` keeps escape sequences, `history` includes scrollback, last `lines` rows when `lines` > 0) |
| `put-image` | `PutImageParams{size, offset, data}` | `PutImageResult{path, clipboard}` on the last chunk, empty before |
| `teleport-inspect` | `TeleportInspectParams{pane, ignore_pid, force}` | `TeleportInspectResult{kind, dir, home, git, claude, root_shell}` |
| `teleport-prepare` | `TeleportPrepareParams{inspect, dir}` | `TeleportPrepareResult{dir, have}` |
| `teleport-export` | `TeleportInspectParams{pane, ignore_pid, force, have, no_history}` | `TeleportExportResult{id, inspect, blobs}` |
| `teleport-read` | `TeleportReadParams{id, name, offset}` | `TeleportReadResult{data, eof}` |
| `teleport-write` | `TeleportWriteParams{id, name, offset, data}` | `TeleportWriteResult{received}` |
| `teleport-import` | `TeleportImportParams{export, dir, session, force}` | `TeleportImportResult{pane, window, session, started, resume, backup}` |
| `teleport-finish` | `TeleportFinishParams{id, pane, viewer, viewer_addr, ignore_pid, force}` | none |

A connection may carry several requests, answered one at a time in order.

### put-image

A viewer uploads an image it is about to paste on an RPC connection of its
own, so that frames and keystrokes on the attach connection are not stuck
behind megabytes. The image (a PNG of at most 20 MiB) travels in chunks of at
most 4 MiB, in order, on that one connection:

- The chunk with `offset` 0 starts an upload of `size` bytes, dropping any
  unfinished one on the connection. Each next chunk has the same `size` and
  starts where the previous one ended. A chunk that does not fit is an error,
  and the upload is dropped.
- The chunk that completes the image is answered with `path`, where the host
  stored it (`<runtime>/paste/<sha256>.png`, mode 0600, the 20 newest kept), and
  `clipboard`, whether the host put it on its clipboard. Earlier chunks are
  answered with an empty result.
- An unfinished upload is dropped when its connection ends. Uploads in
  progress hold at most 64 MiB on a daemon, all connections together.

| `install-binary` | `InstallBinaryParams{upload, offset, data, size, sha256, version}` | `InstallBinaryResult{received, done, restarting}` |

### install-binary

Replaces the daemon's own executable, chunk by chunk. A binary is about 10 MB
(a release build, stripped), so it is split into chunks of 4 MiB
(`wire.InstallChunkSize`; the daemon accepts up to 8 MiB) rather than raising
the 16 MiB message limit. Each chunk is its own RPC call:

- The first call has `offset` 0 and carries `size` (at most 64 MiB), the
  `sha256` of the whole binary and the `version` being installed. The client
  chooses `upload`, an id of at most 64 bytes, and uses it for every chunk.
- Each next call has `offset` equal to what the daemon already holds
  (`received` in the last result). Any other offset, more data than `size`, or
  a different `upload` ends the upload and deletes what was received.
- The daemon keeps one upload at a time. A call that would start another gets
  an error. An upload that is silent for a minute is dropped.
- The data is written to a hidden file next to the daemon's executable, so that
  the final rename is atomic. The call that completes `size` bytes checks the
  sha256 and that the ELF or Mach-O header is for the daemon's own
  `os`/`arch`. If either fails nothing is installed and the error says why.
- Otherwise the previous binary is kept as `<binary>.old`, the new one is
  renamed over the executable (symlinks are resolved first), and the result has
  `done: true`.
- When the daemon runs under systemd (`INVOCATION_ID` is set) or launchd
  (`XPC_SERVICE_NAME` is the agent's label), the result has `restarting: true`:
  after the reply is written the daemon shuts down cleanly (pinned windows are
  restored) and exits with status 1, which `Restart=on-failure` and
  `KeepAlive` turn into a start of the new binary. Otherwise `restarting` is
  false and the user has to restart the daemon.

A daemon that does not know the method answers `unknown method "install-binary"`.
Callers reach the method only through the identity check that guards every
connection (same Tailscale user, or `peers.allow_users`), and such callers can
already start arbitrary commands with `new-window`, so it grants no privilege
that they lack. The size cap and the single upload bound the cost of a
misbehaving caller.

| `notify` | `NotifyParams{title, body, host, pane, key, route}` | `NotifyResult{status, host}` |

`notify` shows a desktop notification. `host` and `pane` name the pane it is
about (the daemon fills in its own name when `host` is empty); `key` makes a
repeat within 30 s a no-op. With `route` the receiving daemon picks the machine
to show it on (see Notifications in `architecture.md`) and calls that machine's
`notify` with `route` unset; without it the daemon shows the notification
itself. `status` is `delivered`, `suppressed` (the user is looking at the pane)
or `duplicate` (the key was used in the last 30 s); `host` is the machine that
handled it. The call fails when nothing could show the notification.

### Teleport

The seven `teleport-*` methods move what runs in a pane to another machine by
recreating it there; `docs/architecture.md` explains the design. The client
(`telepane teleport`) keeps one RPC connection to the source daemon, the one
that has the pane, and one to the target daemon, and makes these calls in
order. Each call is on one connection only, and the two daemons never talk to
each other: the client carries every byte.

| Step | To | Call |
|---|---|---|
| 1 | source | `teleport-inspect` |
| 2 | target | `teleport-prepare` with the inspect result |
| 3 | source | `teleport-export` with `have` from the prepare result |
| 4 | source, target | `teleport-read` then `teleport-write`, for every blob |
| 5 | target | `teleport-import` with the export result |
| 6 | source | `teleport-finish` |

What each call guarantees:

- **`teleport-inspect`** changes nothing. It works out what the pane runs
  (`kind`: `shell`, `claude`, `codex` or `agy`, `wire.TeleportKind*`), its
  directory `dir`, the source's `home`, the git work tree (`git`: `root`,
  `subdir`, `branch`, `head`; absent outside a work tree), the agent session
  (`claude`: `session`, `config_dir`, `config_set`, `busy`; `codex`: `session`,
  `config_dir`, `config_set`, `busy`, `rel_path`; or `agy`: `session`, `busy`)
  and `root_shell`, whether the pane's first process is a shell, which means
  that an agent in it was started from a prompt. It fails when the pane is gone
  or has exited, runs a program that is not a shell or supported agent, runs an
  agent that is `busy`, or has other programs on its terminal (the `Others` of
  `program.Detect`: background or suspended jobs, which would die with the
  pane), unless `force` is set. In a git work tree it also fails when HEAD has
  no commit yet, or a merge, cherry-pick, revert, rebase or bisect is in
  progress. `ignore_pid` is the process of the command that asks when it was
  typed in the pane itself. When that process is called `telepane` and is in
  the foreground process group, or one of its ancestors is (an agent runs its
  tools in a group of their own, so an agent ancestor also counts), the program
  of the pane is its parent, which is what ran before the command; but when an
  agent process is among its ancestors, the nearest one is the program, so a
  `telepane teleport` run by an agent's shell tool names the agent and not the
  shell the tool started. Who is not one of the other programs is in
  `architecture.md`.
- **`teleport-prepare`** checks that the target can take the pane, and changes
  nothing. `dir` is the directory named by the user; without it the target uses
  the inspect result's `dir` with the source's `home` replaced by its own, and
  the path unchanged when it is not under that home. The directory must exist
  unless a Git snapshot provides the missing `subdir` inside an existing
  work tree. A dirty target must match the source branch and commit. Import
  will also require an exact match of the work tree contents. For an
  agent the session id must be well formed and, when the source used a
  `CLAUDE_CONFIG_DIR`, the same path mapped to the target's home must exist.
  When the source used the default directory, the target uses the
  `CLAUDE_CONFIG_DIR` of its own daemon if that is an absolute path, and
  `~/.claude` otherwise. The
  result gives the directory the new pane will start in and, for a git pane,
  `have`: the commits at HEAD, `refs/heads/*` and `refs/remotes/*` of the
  target's repository, at most `wire.MaxTeleportHave` (4096). When the
  target returns `codex_open` (key 3), the client waits for the writer to
  release its lock and retries preparation for up to 75 seconds.
- **`teleport-export`** snapshots the pane into files in the source daemon's
  staging directory and lists them in `blobs` (`name`, `size`, and optional
  `rel_path` at key 3 for a Codex parent). It changes
  nothing the pane can see: not its index, work tree, HEAD, branches or
  scrollback. It repeats what `teleport-inspect` does, so `inspect` in its
  result is what the files were made from, and the client must use that one. The
  files get one random `id` of 32 lowercase hex digits. The snapshot fails if
  HEAD is no longer the commit that was inspected. The hidden ref
  `refs/telepane/teleport/<id>` that holds the snapshot while the bundle is
  made is deleted as soon as the bundle is written (or has failed), so
  uncommitted work is not kept in the repository after the export. The export
  also writes `meta.json` in the staging directory (see below). A blob over
  `wire.MaxTeleportBlob` (512 MiB) fails the export. Whatever the export made is
  removed when it fails.
- **`teleport-read`** returns at most `wire.TeleportChunk` (256 KiB) bytes of a
  blob from `offset`; `eof` says they reach the end of the file. Reading at or
  past the end gives no data and `eof`.
- **`teleport-write`** appends to a blob on the target, creating the staging
  directory for `id` if needed. `offset` must be what the target already holds:
  offset 0 starts the blob over, any other value that is not its current size
  is an error. A chunk is at most `2 * wire.TeleportChunk`, and a blob at most
  `wire.MaxTeleportBlob`. The result's `received` is the new size. The client
  sends a first chunk even when it is empty, because that creates the file.
  Each chunk written refreshes the age of the staging directory, so that a
  slow upload is not swept as abandoned.
- **`teleport-import`** recreates the pane on the target from the blobs written
  under the export's `id`, in this order:
  1. The checks of `teleport-prepare` are made again, since time has passed,
     and every blob listed in `export.blobs` must be on disk with its size.
     When `session` is set, that tmux session must exist. Anything wrong ends
     the call here. A dirty target compares the snapshot tree with a private
     index before installing transcripts. On a match it skips step 3 and
     preserves the original staging area.
  2. For an agent, the transcript is installed. It goes first because it is
     checked against what the target has, and a copy that stays behind when a
     later step fails does no harm.
  3. For a git pane, the work tree is changed last (see Work tree below).
  4. A tmux window is created (`session` as in `new-window`), the program is
     started in it, and its `pane` is the result.
  5. The blobs are removed, except the scrollback when the new pane's first
     process still has to read it.
  6. For an agent, the daemon waits up to 10 s for a stable foreground
     process and, when resuming, evidence that the requested session opened.
     `started` reports success and is always true for a shell. On failure
     the client keeps the original pane open. `resume` gives the command
     to run in the new pane. `start_error` (optional key 7) can report a
     specific problem such as a signed-out Claude Code session.

  `force` allows a transcript that differs from the source's to be replaced
  (the flag of the command is `--replace-session`; it does not mean what
  `--force` means for `teleport-inspect`). The replaced file is kept next to
  it as `<id>.jsonl.<UTC timestamp>.bak`, which Claude Code does not list, and
  `backup` is its path. Without `force` a different transcript refuses the
  import. Active writers block installation even with `force`. An exact
  prefix can advance without replacement permission. Claude's trailing
  shutdown accounting is ignored for this comparison. For agy the daemon
  compares SQLite steps. For a paginated Codex fork the target validates
  the parent chain and installs the required prefixes oldest first. A
  different parent always blocks import, even with `force`.

  **Work tree.** `gitsync.ApplyTo` runs in two phases. The first refuses with
  nothing changed on the target except objects the bundle added to the
  repository:
  - A checkout requires a clean work tree. Teleport rejects sparse checkout
    (`core.sparseCheckout` or skip-worktree entries) because `read-tree`
    silently skips paths outside the sparse set.
  - A detached HEAD on the target must be held by a branch, a remote branch or
    a tag, unless it already is the pane's commit, because checking out
    another commit would leave it unreferenced.
  - The target's HEAD has history in common with the pane's commit
    (`merge-base`).
  - A branch of the pane's name on the target has no commit that the pane's
    lacks (its tip is the pane's commit or an ancestor of it): the target does
    not move a branch to a place that loses commits.
  - The collision check: no file that the change creates exists already,
    unless the target's HEAD tracks it. git
    does not refuse to overwrite an ignored file, and a clean `status` does not
    show one, so the target looks for them itself. It walks every leading
    component of each new path, so an ignored file or a symlink where the
    snapshot needs a directory is a collision. What HEAD tracks is not, since
    the change replaces it: a tracked file that becomes a directory, or a
    tracked directory that becomes a file and holds nothing else.

  The second phase changes the work tree: `checkout` (with
  `--no-overwrite-ignore`), `read-tree -m -u` and `reset`, all with hooks
  disabled (`core.hooksPath=/dev/null`) so that a hook cannot change the tree
  between steps. It ends by checking that the tree of the work tree equals the
  snapshot's. Filters (clean/smudge, LFS), line-ending settings,
  case-insensitive file systems and submodules can make the result differ, and
  git would not say so. A failure in this phase leaves the work tree partly
  changed. The target then keeps the snapshot as `refs/telepane/teleport/<id>`
  and the error says so and names it, so that nothing the pane had is lost.
  On success, and on a refusal in the first phase, that ref is removed.
- **`teleport-finish`** ends a teleport on whichever daemon gets it: the daemon
  removes the staging directory for `id`. It is also what the client sends to
  the daemons when a step fails. On the source, with `pane` set, an exported
  agent process is first sent `SIGTERM` (with a brief wait, keeping
  `remain-on-exit` enabled temporarily when respawning) so it can flush state
  cleanly; then the old pane is killed, or with `viewer` as well it is respawned
  instead (`respawn-pane -k`) as the daemon's own `telepane attach -- <viewer>`,
  with `--addr <viewer_addr>` when that is set, and with `TELEPANE_CONFIG` and
  `TELEPANE_RUNTIME_DIR` copied from the daemon's environment when they are
  set, so that the viewer finds the same config and host cache. `viewer` is
  `HOST:PANE`, or `PANE` when `viewer_addr` is given. When respawning, the
  daemon tags the pane with `@telepane_target` and, for a single-pane window,
  also tags the window with `@telepane_target` and renames it to `<name>@<host>`.
  Without `pane` nothing happens to any pane. The client sends `teleport-finish`
  to the target only after a failure that is a refusal or a failed transfer:
  after a success the target may still hold the scrollback, which the new pane's
  first process reads and removes, and after a lost connection during
  `teleport-import` the daemon may still be at work.

  Minutes can pass between the export and the end, so before it kills or
  respawns `pane` the source checks that the pane still runs what was
  exported. `meta.json` must name this pane (else the export expired or was
  finished), and a fresh inspect of the pane, with `ignore_pid` and without
  `force`, must succeed and give the same kind, process ID, directory,
  session ID and transcript stamp (file size and modification time).
  For agy a change to the database or WAL stamp triggers a comparison of
  the live steps with the exported snapshot. An identical sequence allows
  finish after a checkpoint. The fresh inspect also fails when the agent has
  become busy or the pane has new other programs. When any of this differs the
  call fails, the pane keeps running next to its copy, and nothing is removed.
  `force` skips the check, but `meta.json` must still name the pane. The check
  is made only when `pane` is set.

**Blobs**

| `name` | Constant | Content |
|---|---|---|
| `bundle` | `wire.TeleportBundle` | A git bundle with the snapshot of the work tree. Absent when the target already has the snapshot. |
| `history` | `wire.TeleportHistory` | The scrollback of a shell, ready to be written to a terminal. Absent for an agent, when the user asked for none (`no_history`) and when there is none. |
| `transcript` | `wire.TeleportTranscript` | The agent's conversation file (Claude Code JSONL, Codex rollout JSONL, or Antigravity SQLite DB backup), snapshotted when the export is made so that all chunks are of one instant. Absent when the session has no conversation file yet. |
| `codex-base-<uuid>` | `wire.TeleportCodexBase` + UUID | Parent rollout bytes through the fork point. Each `history_base` supplies the parent UUID and exclusive byte offset. |
| `annotation` | `wire.TeleportAnnotation` | Optional metadata file alongside an agent conversation (such as Antigravity's `annotations/<id>.pbtxt`). |

Any other name is an error. The scrollback is cut to its newest 16 MiB.

**One daemon.** Source and target keep their files under the same id, so
they must be two daemons. The client compares the addresses its two
connections reached, not the names it was given, since two names can lead to
one daemon, and refuses when they are the same.

**Chunking.** A blob moves in chunks of at most `wire.TeleportChunk` (256 KiB),
small enough to cross a slow link within the 10 s a daemon gives each write
(a bundle is compressed already, so the stream's compression does not help). The client calls `teleport-read` at
offsets 0, n, 2n, ... and passes each chunk to `teleport-write` at the same
offset, until `eof`, and fails the teleport when the bytes it moved are not
the blob's `size`. Each call has the usual 30 s limit; `teleport-prepare`,
`teleport-export` and `teleport-import`, which run git over the work tree, get
10 minutes. After a successful inspect, prepare, export, read or write,
the receiving daemon adds those 10 minutes to its normal idle allowance
while the client waits for the other daemon. Partial image uploads keep
the ordinary idle limit.

**Ids.** An `id` is 32 lowercase hex digits and names a directory under the
daemon's runtime directory; anything else is rejected, so an id cannot name
another path. The source chooses it. The target takes the same one from the
first `teleport-write` of a blob. The same id names the git ref
`refs/telepane/teleport/<id>`: on the source only while the bundle is made,
on the target only while the work tree is changed, or for good after a partial
change.

**`have`.** The target says which commits it has, and the source makes the
bundle with `git bundle create` from the snapshot, leaving out everything
those commits reach. The bundle then holds the snapshot commit, which carries the
uncommitted changes, and the commits the target lacks, whatever the size of the
repository. It is not written at
all when the snapshot is already reachable, that is, when the work tree had no
changes and the target has the commit. Ids that the source does not have are
ignored; an id that is not 40 to 64 hex digits is an error. The target applies the
bundle with a fetch, so a commit that left the target between `prepare` and
`import` makes the import fail.

**Old daemons.** A daemon from before this feature answers `unknown method
"teleport-inspect"` (and the same for the others). The client turns that into
"telepane on HOST is too old to teleport: run 'telepane update'" when it comes
from `teleport-inspect` or `teleport-prepare`, the first call to each machine.
A target that knows the methods but not the `kind` of the export refuses
`teleport-import` and says to update telepane on it.

**Staging directory and expiry.** Files of a teleport are kept in
`<runtime>/teleport/<id>/`, mode 0700, files 0600. On the source the directory
also holds `meta.json` with the exported `pane`, `kind`, `dir`, foreground
`pid` and, for an agent, its `session` and transcript `stamp`.
`teleport-finish` compares these with the pane. A teleport
that is never finished is removed after one hour, counted from the last change
of its directory (each chunk written counts). The check runs when the next
teleport starts on that daemon (`teleport-export`, or a `teleport-write` at
offset 0), not on a timer; an expired id then answers `teleport-read` with "no
such teleport file".
