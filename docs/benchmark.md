# Benchmark

How long the echo of a keystroke takes through telepane, compared with a plain
byte stream, over simulated links, and how often telepane sends a screen that
keeps changing. Run it with `scripts/bench.sh` (about an hour, or 25 minutes
with `--jobs 3`; `--quick` for a short run). It needs `unshare` and `tc`, and
uses a private network namespace, so it changes nothing on the machine.

## What is compared

- **tp**: `telepane attach` in a pseudo-terminal, against a daemon.
- **ssh**: a byte-stream baseline that does what ssh plus `tmux attach` does,
  without the encryption: `tmux attach` in a pseudo-terminal on the remote end,
  its bytes copied over one TCP connection. Real ssh cannot be faster than this.

Both go through the same shaped loopback link, with the same pane size and the
same typing rhythm.

## Typing latency

| profile | ping RTT ms | scenario | tp p50 | tp p95 | tp p99 | tp max | tp miss | tp catch-up ms | ssh p50 | ssh p95 | ssh p99 | ssh max | ssh miss | ssh catch-up ms |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| lan | 0.1 | quiet | 4 | 5 | 5 | 6 | 0 | - | 0 | 1 | 2 | 2 | 0 | - |
| lan | 0.1 | stream | 5 | 10 | 11 | 15 | 0 | - | 0 | 1 | 2 | 2 | 0 | - |
| lan | 0.1 | catch-up | - | - | - | - | - | 7 (max 8) | - | - | - | - | - | 0 (max 0) |
| good | 20.1 | quiet | 24 | 25 | 25 | 28 | 0 | - | 21 | 21 | 22 | 22 | 0 | - |
| good | 20.1 | stream | 28 | 32 | 33 | 33 | 0 | - | 20 | 21 | 22 | 28 | 0 | - |
| good | 20.1 | catch-up | - | - | - | - | - | 17 (max 20) | - | - | - | - | - | 10 (max 10) |
| thin | 16.2 | quiet | 19 | 21 | 22 | 24 | 0 | - | 18 | 19 | 19 | 19 | 0 | - |
| thin | 16.2 | stream | 46 | 63 | 73 | 76 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| thin | 16.2 | catch-up | - | - | - | - | - | 20 (max 41) | - | - | - | - | - | 12910 (max 14398) |
| typical | 51.1 | quiet | 54 | 90 | 105 | 113 | 0 | - | 51 | 58 | 75 | 99 | 0 | - |
| typical | 51.1 | stream | 67 | 85 | 105 | 109 | 0 | - | 60 | 447 | 523 | 523 | 0 | - |
| typical | 51.1 | catch-up | - | - | - | - | - | 40 (max 54) | - | - | - | - | - | 30 (max 192) |
| poor | 115.6 | quiet | 130 | 230 | 247 | 271 | 0 | - | 125 | 534 | 583 | 816 | 0 | - |
| poor | 115.6 | stream | 168 | 276 | 369 | 390 | 0 | - | >3000 | >3000 | >3000 | >3000 | 90 | - |
| poor | 115.6 | catch-up | - | - | - | - | - | 117 (max 142) | - | - | - | - | - | 1852 (max 2268) |
| poor-slow | 122.0 | quiet | 136 | 228 | 487 | 528 | 0 | - | 126 | 221 | 486 | 612 | 0 | - |
| poor-slow | 122.0 | stream | 178 | 348 | 452 | 534 | 0 | - | >3000 | >3000 | >3000 | >3000 | 97 | - |
| poor-slow | 122.0 | catch-up | - | - | - | - | - | 122 (max 149) | - | - | - | - | - | 2955 (max 4102) |
| slow | 63.2 | quiet | 67 | 68 | 70 | 71 | 0 | - | 64 | 65 | 66 | 68 | 0 | - |
| slow | 63.2 | stream | 94 | 109 | 114 | 116 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| slow | 63.2 | catch-up | - | - | - | - | - | 55 (max 70) | - | - | - | - | - | 5801 (max 6590) |

Latencies are in milliseconds, from writing the last byte of a 5-byte token to
the whole token showing in the bytes that come back. 100 samples per cell after
10 warm-up samples, one byte every 90 ms (±25%). A sample that takes more than
3000 ms is a miss; a percentile that falls on a miss is shown as `>3000`.
Measured on 2026-12-16, pane size 100x30.

Scenarios:

- **quiet**: nothing else happens on the remote screen.
- **stream**: the remote program repaints a large region at 500 kB/s, as a
  coding agent does while it streams.
- **catch-up**: the stream is stopped; the time until its final marker shows
  (median of 3 runs, slowest in brackets).

Link profiles (netem arguments, applied in each direction): `lan` none; `good`
delay 10ms; `thin` delay 5ms rate 256kbit; `typical` delay 25ms 5ms loss 0.5%;
`poor` delay 60ms 15ms loss 2%; `poor-slow` delay 60ms 15ms loss 2% rate 1mbit;
`slow` delay 30ms rate 512kbit. The ping column is the measured round trip.

## Frame rate

| profile | ping RTT ms | load repaints/s | viewer paints/s | tmux CPU % | tmux CPU % without viewer | daemon CPU % | link kbit/s |
|---|---|---|---|---|---|---|---|
| lan | 0.1 | 343 | 103 | 15.6 | 6.7 | 5.7 | 332 |
| good | 20.1 | 343 | 85 | 13.8 | 6.0 | 4.9 | 250 |
| thin | 16.2 | 343 | 57 | 12.3 | 6.7 | 4.3 | 196 |
| typical | 51.1 | 343 | 36 | 11.6 | 6.7 | 4.0 | 123 |
| poor | 115.6 | 343 | 15 | 9.0 | 6.0 | 2.6 | 53 |
| poor-slow | 122.0 | 343 | 14 | 9.2 | 7.0 | 2.5 | 56 |
| slow | 63.2 | 343 | 27 | 10.0 | 7.0 | 3.1 | 94 |

The remote program repaints the whole pane 343 times a second (2 MB/s), faster
than telepane sends frames, and the viewer's paints are counted for 10 s. CPU is
a share of one core: the remote tmux server with the viewer attached, the same
server and load with no viewer, and the telepane daemon. Link traffic is both
directions, with TCP/IP headers.

## What the numbers say

- **Quiet screen:** telepane's median is 1 to 10 ms slower than the byte stream
  at every link quality (4 ms against under 1 ms on `lan`). That is the cost of
  capturing a frame instead of forwarding bytes: 2 ms of waiting for a burst to
  end, the capture, and painting it.
- **Streaming on a clean link:** telepane is slower here too (5 ms against 0 on
  `lan`, 28 against 20 on `good`), because the echo waits for the next frame and
  frames are at least 8 ms apart.
- **Streaming on a lossy or slow link:** the byte stream's echo is delayed by
  everything queued in front of it. On `typical` its 95th percentile is 447 ms,
  and on `thin`, `poor`, `poor-slow` and `slow` nearly every sample misses the
  3 s limit. telepane's median stays at 46 ms on `thin`, 168 ms on `poor`,
  178 ms on `poor-slow` and 94 ms on `slow`.
- **Catch-up:** after the stream stops, telepane shows the final screen in 20 to
  122 ms on those four links; the byte stream needs 1.9 to 12.9 s.
- **Loss on a quiet screen:** with 2% loss both paths have a long tail (95th
  percentile of 220 to 530 ms on a 120 ms round trip). Both run over TCP, and a
  lost packet stalls everything behind it. This is what a transport over QUIC
  would address.
- **Frame rate follows the round trip:** about 100 frames a second on `lan`, 85
  at a 20 ms round trip, 36 at 51 ms and 14 at 120 ms, since the gap between
  frames is half the round trip and at least 8 ms.
- **A narrow link slows the frames down by itself:** the round trip of `thin`
  is short enough for 100 frames a second, which would take 330 kbit/s, and the
  link carries 256. telepane settles at 57 frames a second, because frames that
  queue raise the round trip it measures, and typing stays at a 46 ms median.
- **What a viewer costs the remote machine:** the tmux server spends 6 to 7% of
  a core parsing this load with nobody watching. A viewer adds 9% at 103 frames
  a second and 2 to 3% at 14; the daemon uses 3 to 6%.

## Over a real link

Measured with `bench probe` between a Linux desktop and a Mac over Tailscale on
2026-12-15: a direct connection with a 15 ms round trip and no loss in ping,
through the installed daemons, 100x30 pane. Streaming rows are 300 samples per
direction; quiet rows are 120.

| pane on | screen | frames/s | p50 | p90 | p95 | p99 |
|---|---|---|---|---|---|---|
| Mac | quiet | - | 19 | 24 | 26 | 37 |
| Linux | quiet | - | 19 | 26 | 36 | 87 |
| Mac | stream | 80 | 22 | 34 | 44 | 78 |
| Linux | stream | 82 | 22 | 33 | 49 | 69 |

The same runs alternated with a build that kept frames 16 ms apart gave 52
frames a second and streaming latencies of 27 to 28 ms (median), 58 to 99 ms
(95th percentile) and 109 to 123 ms (99th).

## Limits

One run per cell. The profiles ran three at a time, on a machine with 12 cores.
Both ends of the simulated links run on one machine, with no Tailscale and no
encryption. The catch-up measurement watches for one marker, not the whole
screen. A frame is counted when the viewer writes it; what a terminal then
displays depends on that terminal. The real link was measured on one evening
between one pair of machines.
