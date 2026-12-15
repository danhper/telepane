# telepane

Open tmux panes that run on your other machines as if they were local.

telepane shows one remote tmux pane inside a local terminal and forwards your
keystrokes to it. It also keeps a list of the panes on all your machines, so a
sidebar or a picker can show every session and where it runs. Machines reach
each other over [Tailscale](https://tailscale.com).

It is built for terminal programs that redraw a lot, such as coding agents, on
links that are not perfect:

- The remote side always sends the newest screen and never a backlog, so a burst
  of output cannot delay what you type.
- A dropped connection resumes with one screen's worth of data.
- The remote tmux is the screen model, so what you see is what you would see at
  that machine. Any program that works in tmux works here.

Status: early development. See [`docs/architecture.md`](docs/architecture.md)
and [`docs/protocol.md`](docs/protocol.md).

## Requirements

- tmux 3.8 or later on each machine whose panes you want to open.
- Tailscale on every machine.
- Linux or macOS.

## Development

```sh
just check      # format check, vet, tests, build
just test-race  # tests with the race detector
just lint       # golangci-lint
```

Tests start their own tmux servers on private sockets and never touch yours.
Read [`AGENTS.md`](AGENTS.md) before contributing.
