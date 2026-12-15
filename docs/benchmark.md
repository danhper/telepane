# Benchmark

How long the echo of a keystroke takes through telepane, compared with a plain
byte stream, over simulated links. Run it with `scripts/bench.sh` (about 50
minutes; `--quick` for a short run). It needs `unshare` and `tc`, and uses a
private network namespace, so it changes nothing on the machine.

## What is compared

- **tp**: `telepane attach` in a pseudo-terminal, against a daemon.
- **ssh**: a byte-stream baseline that does what ssh plus `tmux attach` does,
  without the encryption: `tmux attach` in a pseudo-terminal on the remote end,
  its bytes copied over one TCP connection. Real ssh cannot be faster than this.

Both go through the same shaped loopback link, with the same pane size and the
same typing rhythm.

## Results

| profile | ping RTT ms | scenario | tp p50 | tp p95 | tp p99 | tp max | tp miss | tp catch-up ms | ssh p50 | ssh p95 | ssh p99 | ssh max | ssh miss | ssh catch-up ms |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| lan | 0.1 | quiet | 5 | 7 | 9 | 18 | 0 | - | 1 | 2 | 2 | 3 | 0 | - |
| lan | 0.1 | stream | 10 | 18 | 20 | 21 | 0 | - | 0 | 1 | 4 | 4 | 0 | - |
| lan | 0.1 | catch-up | - | - | - | - | - | 4 (max 8) | - | - | - | - | - | 0 (max 1) |
| good | 20.1 | quiet | 25 | 29 | 36 | 36 | 0 | - | 21 | 24 | 29 | 50 | 0 | - |
| good | 20.1 | stream | 30 | 41 | 43 | 50 | 0 | - | 21 | 29 | 46 | 46 | 0 | - |
| good | 20.1 | catch-up | - | - | - | - | - | 18 (max 21) | - | - | - | - | - | 11 (max 12) |
| typical | 48.9 | quiet | 55 | 64 | 115 | 457 | 0 | - | 52 | 61 | 105 | 303 | 0 | - |
| typical | 48.9 | stream | 68 | 95 | 122 | 128 | 0 | - | 60 | 368 | 460 | 520 | 0 | - |
| typical | 48.9 | catch-up | - | - | - | - | - | 36 (max 46) | - | - | - | - | - | 79 (max 119) |
| poor | 122.5 | quiet | 130 | 332 | 487 | 931 | 0 | - | 125 | 227 | 566 | 591 | 0 | - |
| poor | 122.5 | stream | 168 | 265 | 299 | 326 | 0 | - | 1406 | 2957 | >3000 | >3000 | 5 | - |
| poor | 122.5 | catch-up | - | - | - | - | - | 77 (max 115) | - | - | - | - | - | 3476 (max 5295) |
| poor-slow | 121.3 | quiet | 133 | 278 | 480 | 547 | 0 | - | 126 | 260 | 478 | 837 | 0 | - |
| poor-slow | 121.3 | stream | 187 | 360 | 496 | 618 | 0 | - | >3000 | >3000 | >3000 | >3000 | 97 | - |
| poor-slow | 121.3 | catch-up | - | - | - | - | - | 82 (max 256) | - | - | - | - | - | 2684 (max 3354) |
| slow | 63.2 | quiet | 67 | 70 | 72 | 72 | 0 | - | 65 | 66 | 67 | 68 | 0 | - |
| slow | 63.2 | stream | 92 | 110 | 115 | 117 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| slow | 63.2 | catch-up | - | - | - | - | - | 55 (max 69) | - | - | - | - | - | 6747 (max 7896) |

Latencies are in milliseconds, from writing the last byte of a 5-byte token to
the whole token showing in the bytes that come back. 100 samples per cell after
10 warm-up samples, one byte every 90 ms (±25%). A sample that takes more than
3000 ms is a miss; a percentile that falls on a miss is shown as `>3000`.
Measured on 2026-12-15, pane size 100x30.

Scenarios:

- **quiet**: nothing else happens on the remote screen.
- **stream**: the remote program repaints a large region at 500 kB/s, as a
  coding agent does while it streams.
- **catch-up**: the stream is stopped; the time until its final marker shows
  (median of 3 runs, slowest in brackets).

Link profiles (netem arguments, applied in each direction): `lan` none; `good`
delay 10ms; `typical` delay 25ms 5ms loss 0.5%; `poor` delay 60ms 15ms loss 2%;
`poor-slow` delay 60ms 15ms loss 2% rate 1mbit; `slow` delay 30ms rate 512kbit.
The ping column is the measured round trip.

## What the numbers say

- **Quiet screen:** telepane's median is 2 to 7 ms slower than the byte stream
  at every link quality (5 ms against 1 ms on `lan`). That is the cost of
  capturing a frame instead of forwarding bytes: about 2 ms of waiting for a
  burst to end and about 3 ms for the capture.
- **Streaming on a clean link:** telepane is slower here too (10 ms against 0 on
  `lan`, 30 against 21 on `good`), because it sends at most one frame every
  16 ms.
- **Streaming on a lossy or slow link:** the byte stream's echo is delayed by
  everything queued in front of it. Its median is 1.4 s on `poor`, and on the
  two rate-limited profiles nearly every sample misses the 3 s limit. telepane's
  median stays at 168 ms on `poor`, 187 ms on `poor-slow` and 92 ms on `slow`.
- **Catch-up:** after the stream stops, telepane shows the final screen in 55 to
  82 ms on the three bad links; the byte stream needs 2.7 to 6.7 s.
- **Loss on a quiet screen:** with 2% loss both paths have a long tail (95th
  percentile of 230 to 330 ms on a 122 ms round trip). Both run over TCP, and a
  lost packet stalls everything behind it. This is what a transport over QUIC
  would address.

## Limits

One run per cell. Both ends run on one machine. No Tailscale and no encryption
are involved. The catch-up measurement watches for one marker, not the whole
screen. The numbers predate the changes to window pinning and write deadlines,
which do not touch the frame path.
