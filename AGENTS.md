# Working in this repository

Read `docs/architecture.md` and `docs/protocol.md` before changing code.

## Never touch the real tmux server

The developer's machine runs a tmux server with live work in it. Killing or
reconfiguring it destroys that work.

- In tests, get a tmux server only from `tmuxtest.Start(t)`. It runs on its own
  socket and is killed at the end of the test.
- Never run a bare `tmux ...` command that changes anything (`kill-server`,
  `kill-session`, `resize-window`, `send-keys`, `set-option`, ...). When trying
  something by hand, use your own socket: `env -u TMUX -u TMUX_PANE tmux -L
  tp-scratch-<random> -f /dev/null ...`, and kill that server when done.
- Never run `telepane daemon` or `telepane attach` against the default tmux
  server while developing. Pass a test socket.
- `tmuxctl.Target` panics in test binaries when it has no explicit socket. Do not
  work around that guard.

## Conventions

- Go, `CGO_ENABLED=0`, pure-Go dependencies only. Linux and macOS.
- `just check` (format check, vet, tests, build) must pass before a commit. Also
  run `just lint` and `just test-race`.
- Each cobra command is its own file in `internal/cli` and registers itself with
  `register` in `init`. Do not edit `root.go` to add a command.
- Tests must not use the network beyond loopback, and must not depend on
  Tailscale being installed. Hide Tailscale behind an interface and fake it.
- Tests that need tmux skip when tmux is missing or older than 3.8, unless
  `TELEPANE_REQUIRE_TMUX=1`, in which case they fail. CI sets it.
- Keep goroutines owned: every goroutine has a clear way to stop, and tests wait
  for them. Run the race detector.
- Commit messages: imperative subject line, no prefix (`Add frame painter`).
- Doc comments on exported identifiers. Comments explain why, not what.
