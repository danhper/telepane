# Benchmark

How long the echo of a keystroke takes through telepane, compared with a plain
byte stream, over simulated links, and how often telepane sends a screen that
keeps changing. Run it with `scripts/bench.sh` (about an hour and a half, or
40 minutes with `--jobs 3`; `--quick` for a short run). It needs `unshare` and `tc`, and
uses a private network namespace, so it changes nothing on the machine.

## What is compared

- **tp**: `telepane attach` in a pseudo-terminal, against a daemon.
- **ssh** in the table refers to a byte-stream model of SSH + tmux.
  The benchmark runs `tmux attach` in a pseudo-terminal on the remote end
  and copies bytes in both directions over one unencrypted TCP connection.
  Actual SSH latency may differ because the benchmark runs no SSH client
  or server.

Both go through the same shaped loopback link, with the same pane size and the
same typing rhythm.

## Typing latency

| profile | ping RTT ms | scenario | tp p50 | tp p95 | tp p99 | tp max | tp miss | tp catch-up ms | ssh p50 | ssh p95 | ssh p99 | ssh max | ssh miss | ssh catch-up ms |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| lan | 0.1 | quiet | 4 | 7 | 8 | 15 | 0 | - | 1 | 2 | 2 | 2 | 0 | - |
| lan | 0.1 | stream | 6 | 11 | 12 | 18 | 0 | - | 0 | 2 | 5 | 5 | 0 | - |
| lan | 0.1 | scroll | 7 | 12 | 14 | 15 | 0 | - | 0 | 2 | 3 | 4 | 0 | - |
| lan | 0.1 | catch-up | - | - | - | - | - | 5 (max 9) | - | - | - | - | - | 0 (max 1) |
| good | 20.1 | quiet | 24 | 26 | 27 | 27 | 0 | - | 21 | 22 | 25 | 29 | 0 | - |
| good | 20.1 | stream | 27 | 33 | 34 | 40 | 0 | - | 20 | 22 | 23 | 24 | 0 | - |
| good | 20.1 | scroll | 28 | 34 | 36 | 37 | 0 | - | 20 | 21 | 23 | 24 | 0 | - |
| good | 20.1 | catch-up | - | - | - | - | - | 15 (max 22) | - | - | - | - | - | 10 (max 11) |
| thin | 16.2 | quiet | 20 | 22 | 25 | 31 | 0 | - | 18 | 19 | 21 | 23 | 0 | - |
| thin | 16.2 | stream | 44 | 59 | 64 | 69 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| thin | 16.2 | scroll | 44 | 64 | 70 | 70 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| thin | 16.2 | catch-up | - | - | - | - | - | 29 (max 32) | - | - | - | - | - | 12229 (max 14136) |
| typical | 49.0 | quiet | 54 | 61 | 65 | 69 | 0 | - | 51 | 59 | 316 | 321 | 0 | - |
| typical | 49.0 | stream | 68 | 85 | 106 | 107 | 0 | - | 57 | 372 | 461 | 535 | 0 | - |
| typical | 49.0 | scroll | 69 | 93 | 135 | 136 | 0 | - | 518 | 1227 | 1458 | 1827 | 0 | - |
| typical | 49.0 | catch-up | - | - | - | - | - | 37 (max 53) | - | - | - | - | - | 66 (max 189) |
| poor | 115.4 | quiet | 130 | 340 | 442 | 682 | 0 | - | 119 | 143 | 337 | 447 | 0 | - |
| poor | 115.4 | stream | 160 | 260 | 374 | 384 | 0 | - | >3000 | >3000 | >3000 | >3000 | 53 | - |
| poor | 115.4 | scroll | 163 | 256 | 287 | 326 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| poor | 115.4 | catch-up | - | - | - | - | - | 80 (max 247) | - | - | - | - | - | 1475 (max 2690) |
| poor-slow | 121.8 | quiet | 138 | 249 | 287 | 512 | 0 | - | 128 | 297 | 542 | 604 | 0 | - |
| poor-slow | 121.8 | stream | 173 | 285 | 339 | 649 | 0 | - | >3000 | >3000 | >3000 | >3000 | 99 | - |
| poor-slow | 121.8 | scroll | 175 | 332 | 388 | 512 | 0 | - | >3000 | >3000 | >3000 | >3000 | 97 | - |
| poor-slow | 121.8 | catch-up | - | - | - | - | - | 94 (max 103) | - | - | - | - | - | 3805 (max 3869) |
| slow | 63.2 | quiet | 67 | 70 | 71 | 78 | 0 | - | 64 | 66 | 67 | 67 | 0 | - |
| slow | 63.2 | stream | 93 | 109 | 111 | 112 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| slow | 63.2 | scroll | 93 | 111 | 114 | 117 | 0 | - | >3000 | >3000 | >3000 | >3000 | 100 | - |
| slow | 63.2 | catch-up | - | - | - | - | - | 67 (max 71) | - | - | - | - | - | 6676 (max 7179) |

Latencies are in milliseconds, from writing the last byte of a 5-byte token to
the whole token showing in the bytes that come back. 100 samples per cell after
10 warm-up samples, one byte every 90 ms (±25%). A sample that takes more than
3000 ms is a miss; a percentile that falls on a miss is shown as `>3000`.
Measured on 2026-12-16, pane size 100x30.

Scenarios:

- **quiet**: nothing else happens on the remote screen.
- **stream**: the remote program repaints a large region at 500 kB/s, as a
  coding agent does while it streams.
- **scroll**: the remote program stays on the main screen and 200 new lines a
  second scroll through it, as the output of a build does, or of an agent in
  its line-oriented mode. Here telepane also copies every line that leaves the
  top into the local terminal's scrollback; in the other scenarios the program
  is on the alternate screen, where nothing ever does.
- **catch-up**: the stream is stopped; the time until its final marker shows
  (median of 3 runs, slowest in brackets).

Link profiles (netem arguments, applied in each direction): `lan` none; `good`
delay 10ms; `thin` delay 5ms rate 256kbit; `typical` delay 25ms 5ms loss 0.5%;
`poor` delay 60ms 15ms loss 2%; `poor-slow` delay 60ms 15ms loss 2% rate 1mbit;
`slow` delay 30ms rate 512kbit. The ping column is the measured round trip.

## Frame rate

| profile | ping RTT ms | load repaints/s | viewer paints/s | tmux CPU % | tmux CPU % without viewer | daemon CPU % | link kbit/s |
|---|---|---|---|---|---|---|---|
| lan | 0.1 | 343 | 101 | 17.4 | 7.0 | 6.7 | 330 |
| good | 20.1 | 343 | 84 | 15.3 | 7.0 | 5.9 | 262 |
| thin | 16.2 | 343 | 57 | 13.3 | 6.7 | 4.7 | 194 |
| typical | 49.0 | 343 | 36 | 11.6 | 7.0 | 4.1 | 132 |
| poor | 115.4 | 343 | 15 | 10.1 | 6.7 | 3.1 | 54 |
| poor-slow | 121.8 | 343 | 15 | 10.0 | 6.7 | 3.1 | 54 |
| slow | 63.2 | 343 | 27 | 10.9 | 7.0 | 3.6 | 92 |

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
- **Streaming on a clean link:** telepane is slower here too (6 ms against 0 on
  `lan`, 27 against 20 on `good`), because the echo waits for the next frame and
  frames are at least 8 ms apart.
- **Streaming on a lossy or slow link:** the byte stream's echo is delayed by
  everything queued in front of it. On `typical` its 95th percentile is 372 ms,
  and on `thin`, `poor-slow` and `slow` nearly every sample misses the 3 s
  limit, as half of them do on `poor`. telepane's median stays at 44 ms on
  `thin`, 160 ms on `poor`, 173 ms on `poor-slow` and 93 ms on `slow`.
- **Scrolling output costs what a repainting screen costs:** telepane's
  latencies in the scroll scenario are those of the stream scenario, within a
  few milliseconds, on every link. Keeping the scrollback adds nothing that
  shows. The byte stream does worse here than when streaming: its median is
  518 ms on `typical`, and every sample misses on `poor`.
- **Catch-up:** after the stream stops, telepane shows the final screen in 29 to
  94 ms on `thin`, `poor`, `poor-slow` and `slow`; the byte stream needs 1.5 to
  12.2 s.
- **Loss on a quiet screen:** with 2% loss both paths have a long tail (95th
  percentile of 140 to 340 ms on a 120 ms round trip, and single samples of
  half a second and more). Both run over TCP, and a lost packet stalls
  everything behind it. This is what a transport over QUIC would address.
- **Frame rate follows the round trip:** about 100 frames a second on `lan`, 84
  at a 20 ms round trip, 36 at 49 ms and 15 at 120 ms, since the gap between
  frames is half the round trip and at least 8 ms.
- **A narrow link slows the frames down by itself:** the round trip of `thin`
  is short enough for 100 frames a second, which would take 330 kbit/s, and the
  link carries 256. telepane settles at 57 frames a second, because frames that
  queue raise the round trip it measures, and typing stays at a 44 ms median.
- **What a viewer costs the remote machine:** the tmux server spends 7% of a
  core parsing this load with nobody watching. A viewer adds 10% at 101 frames
  a second and 3% at 15; the daemon uses 3 to 7%.

## Fetching a history

When a viewer attaches, the history the pane already has is sent in the
background, oldest lines first (see "Scrollback" in `architecture.md`). Two
things were measured with the benchmark's programs, one run each:

How long 10 000 lines take to arrive with nobody typing, in seconds. The lines
are coloured `git log -p` output, about 150 kB on the wire:

| lan | good | typical | thin | poor | slow | poor-slow |
|---|---|---|---|---|---|---|
| 1.2 | 2.5 | 3.0 | 7.6 | 4.2 | 6.7 | 9.6 |

What that costs someone who types meanwhile: median typing latency in ms while
a history of 40 000 lines is being fetched, against the same pane and typing
with scrollback turned off. 25 samples each.

| | thin | typical | slow | poor-slow |
|---|---|---|---|---|
| fetching | 22 | 57 | 83 | 186 |
| scrollback off | 21 | 62 | 77 | 176 |

A backlog is only sent in the pauses of typing, which is why the two rows are
the same within what 25 samples can tell.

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
The history measurements used the benchmark's programs by hand and are not
part of `scripts/bench.sh`; the real link was measured before scrollback
existed.
Both ends of the simulated links run on one machine, with no Tailscale and no
encryption. The catch-up measurement watches for one marker, not the whole
screen. A frame is counted when the viewer writes it; what a terminal then
displays depends on that terminal. The real link was measured on one evening
between one pair of machines.
