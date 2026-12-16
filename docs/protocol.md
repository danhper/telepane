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
    server -> client   HelloAck{proto, host, version, tmux_version, ok, error, compress}

`kind` is `attach`, `fleet` or `rpc`. If `ok` is false the server closes after
the ack. If the ack has `compress: true`, everything the server sends after the
ack is in the zstd stream. A server refuses a `proto` it does not speak.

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
| `Frame` | Rows that changed since the previous frame, plus cursor, modes and size. `full: true` means every row is present and the viewer must drop its previous state. |
| `Pong{t}` | Reply to `Ping`. |
| `Event{kind, ...}` | `exit` (pane or session gone, `text` says why), `notice` (text for the user), `bell`, `clipboard` (`data` is the content). |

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

### Liveness and reconnect

The viewer sends `Ping` every 2 s. If nothing arrives from the server for 6 s it
closes the connection and reconnects with backoff (100 ms doubling to 2 s). On
reconnect it sends a fresh `Hello` and receives a full frame. The server treats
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
| `Inventory` | Complete list of panes on the publisher. Sent after the handshake and whenever it changes, at most every 200 ms. |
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
| `capture-pane` | `CapturePaneParams{pane, lines}` | `CapturePaneResult{rows}` (visible text, trailing blank rows dropped, last `lines` rows when `lines` > 0) |
