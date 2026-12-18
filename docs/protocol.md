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

The viewer sends `Ping` every 2 s. If nothing arrives from the server for 6 s it
closes the connection and reconnects with backoff (100 ms doubling to 2 s). On
reconnect it sends a fresh `Hello` and receives a full frame, with a history
reset when it asked for scrollback. The server treats
a silent client the same way and tears the session down after 15 s.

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
