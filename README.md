# telepane

Open and move tmux panes across your machines over [Tailscale](https://tailscale.com), as if they were local.

telepane renders a remote tmux pane directly inside your local terminal, keeps a live inventory of panes across all your machines, and lets you move shells or coding agents from one machine to another without losing context.

![A Claude Code session with uncommitted changes moves from a MacBook to a Linux desktop, keeps working while the laptop is closed, and is reopened from the laptop next to a local shell](https://github.com/user-attachments/assets/ff0c68de-eba9-47e0-b59d-1947cdf32e3b)

<details>
<summary>Watch in HD (MP4)</summary>

https://github.com/user-attachments/assets/7be8740f-7145-4d55-98f2-d7c60cebffbe

</details>

## Why telepane?

Built for terminal workflows that redraw heavily—especially coding agents like Claude Code, Codex, and Antigravity—even over slow or lossy connections:

- **No output backlog:** The remote daemon always sends the latest screen state, never a queued byte stream. A burst of output cannot lag your keystrokes.
- **Instant recovery:** Dropped connections resume with a single screen frame.
- **Local scrollback:** Remote pane history streams into your local terminal's scrollback, so scrolling, searching, and copying happen locally with zero round trip.
- **True tmux fidelity:** The remote tmux server is the screen model—no second terminal emulator to get out of sync. Anything that works in tmux works here.
- **Session teleporting:** Move an active shell or coding agent (plus its uncommitted git changes) to another machine with a single command or tmux shortcut.

### How it compares

- **vs. SSH or Eternal Terminal + tmux:** No nested tmux sessions—remote panes live side by side with local ones in your local tmux using a single prefix, native splits, local scrollback, clipboard, and image paste. Because telepane sends screen diffs instead of a queued byte stream, bursts of output don't stall your typing.
- **vs. Mosh:** Uses remote tmux as the screen model rather than a second terminal emulator, keeps full local scrollback, relays OSC 52 clipboard and image paste, lets you mix panes from multiple machines in one window, and can teleport live sessions between hosts.

### Typing latency under load

We measured median keystroke echo latency over simulated links. To model SSH + tmux, the [benchmark](docs/benchmark.md) streams `tmux attach` output over plain TCP without running SSH or encrypting the traffic. A result of `>3,000 ms` means at least half the samples exceeded the three-second timeout.

| Link & workload | telepane | tmux over plain TCP |
|---|---|---|
| Quiet screen (LAN) | 4 ms | 1 ms |
| Scrolling output (49 ms RTT, 0.5% loss) | 69 ms | 518 ms |
| Streaming output (63 ms RTT, 512 kbit/s) | 93 ms | >3,000 ms |
| Streaming output (115 ms RTT, 2% loss) | 160 ms | >3,000 ms |

## Quick Start

### Requirements

- **tmux 3.8+** on each host whose panes you want to open (viewers don't need tmux at all). telepane relies on `pane_private_modes` and `synchronized_output_flag` added in 3.8. If your Linux distro ships an older tmux, you can install a newer build alongside it and set `tmux.binary` in `config.toml`.
- **Tailscale** on every machine, signed in as the same user, with TCP port `29808` allowed between your devices (see [Tailscale access policy](#tailscale-access-policy-if-needed))
- **Linux or macOS**

### Setup with your agent

Paste this prompt into your coding agent (Claude Code, Codex, Antigravity, etc.) on each machine you want to connect:

```text
Install and set up telepane (https://github.com/danhper/telepane) on this machine following its README: check that tmux 3.8+ and Tailscale are available, install telepane, set up the daemon with `telepane service install`, and run `telepane doctor` to verify everything works. If you run into missing requirements or Tailscale ACL issues, tell me what needs fixing.
```

### Manual setup

#### 1. Install

Install on every machine you want to connect:

**Prebuilt binary:**

```sh
curl -fsSL https://raw.githubusercontent.com/danhper/telepane/main/scripts/install.sh | sh
```

Or download a binary directly from [GitHub Releases](https://github.com/danhper/telepane/releases).

**From source** (Go, `CGO_ENABLED=0`):

```sh
go install github.com/danhper/telepane/cmd/telepane@latest
# or from a local checkout:
just install
```

#### 2. Start the daemon

```sh
telepane service install   # runs `telepane daemon` as a user service
telepane doctor            # checks tmux, Tailscale, and peer connectivity
```

### Tailscale access policy (if needed)

The daemon listens only on your Tailscale IP (TCP port `29808`) and accepts only machines belonging to your Tailscale user. Many tailnets allow this by default; if `telepane doctor` reports unreachable peers, allow TCP `29808` between your own devices in your tailnet policy.

In `acls`:

```json
{"action": "accept", "src": ["autogroup:member"], "dst": ["autogroup:self:29808"]}
```

Or in `grants`:

```json
{"src": ["autogroup:member"], "dst": ["autogroup:self"], "ip": ["tcp:29808"]}
```

## Usage

```sh
# List machines and panes across your tailnet
telepane hosts
telepane ls

# Open a remote pane locally
telepane open duvel:%12                          # open in a local tmux window (or focus it)
telepane attach duvel:%12                        # attach directly in the current terminal

# Create a new remote window and open it here
telepane new --host duvel --dir /home/me/api -- claude
telepane new --popup                             # pick a host in a tmux popup

# Move a pane (shell or coding agent) to another machine
telepane teleport --to duvel                     # move the current pane to duvel
telepane teleport --popup                        # pick a target in a tmux popup
telepane teleport --to duvel orval:%12           # move a specific remote pane

# Other utilities
telepane capture --lines 20 duvel:%12            # print recent lines as plain text
telepane notify --title "Claude" "Needs input"   # send an alert to your active machine
telepane kill duvel:%12
```

**Detaching:** Closing the local tmux window or pane detaches and leaves the remote program running. Outside tmux, press `Enter ~ .` (`~~` sends a literal `~`), or `q` / `Ctrl-C` in `--read-only` mode.

**Recommended tmux keybindings** (`~/.tmux.conf`):

```tmux
bind-key N run-shell -b "telepane new --popup"
bind-key T run-shell -b "telepane teleport --popup"
bind-key X if-shell -F '#{@telepane_target}' kill-pane   # detach a telepane viewer without confirmation
```

**Shell completions** (completes remote `HOST:%PANE` targets with session/title descriptions and known hosts):

```sh
source <(telepane completion zsh)        # or bash
telepane completion fish | source
```

## Key Features

### Viewing & Scrollback

While you type in a viewer, the remote pane resizes to match your terminal. If someone types directly at the remote machine, the window returns to that machine's size until you type in the viewer again.

History that scrolls off the remote pane streams into your local terminal's scrollback (default 10,000 lines; set `viewer.scrollback = 0` or `--scrollback 0` to disable), while full-screen apps stay on the alternate screen.

### Teleporting Panes & Coding Agents

`telepane teleport` recreates a pane on another machine—ideal for moving work between a laptop and a workstation:

- **Supported programs:** Idle shells, **Claude Code**, **Codex**, and **Antigravity (`agy`)**.
- **State transfer:** Shells keep their directory and scrollback. Coding agents copy their conversation and resume it automatically on the target.
- **Git work trees:** Inside a git repo, telepane checks out the same branch/commit in the target's clean clone and transfers uncommitted changes and untracked files.
- **In-place handoff:** Teleporting a local pane turns it into a viewer of the new remote pane. Running `teleport` on a viewer pane moves that remote pane (offering your local machine first, so one keybinding sends panes away and brings them back).
- **Safe by default:** Refuses to move a busy agent, background jobs, or onto a dirty git clone—nothing changes on either machine until both are ready.

See [`docs/teleport.md`](docs/teleport.md) for git requirements, flags (`--keep`, `--close`, `--force`, `--replace-session`), and edge cases.

### Clipboard, Image Paste & Notifications

- **Clipboard & bell:** Text copied remotely via OSC 52 automatically lands on your local clipboard and tmux buffer; remote bells ring locally.
- **Image paste (`Ctrl+V`):** Pressing `Ctrl+V` in a viewer uploads an image from your local clipboard to the remote machine and puts it on the remote clipboard (or pastes its remote file path on headless servers), so pasting screenshots into remote agent TUIs just works.
- **Active-machine notifications:** `telepane notify` is built for agent hooks. It routes desktop alerts to the machine you used most recently, suppresses them if you are already looking at that pane, and deduplicates repeats.

See [`docs/configuration.md`](docs/configuration.md) for clipboard modes, image paste limits, and notification routing.

### Fleet Updates

Update telepane on this machine—or across your entire tailnet—from anywhere:

```sh
telepane update               # update this machine to the latest release
telepane update --hosts all   # update every reachable machine in your fleet
```

`telepane update` previews the plan, verifies checksums, replaces binaries atomically, and restarts background services automatically.

## Security

- **Tailscale only:** The daemon binds exclusively to the machine's Tailscale IP (TCP `29808`); all traffic is encrypted by Tailscale (WireGuard).
- **Caller verified before parsing:** Before reading any protocol message, the daemon queries `tailscale whois` for the connecting IP and accepts only devices owned by your Tailscale user (plus any logins or tags explicitly listed in `peers.allow_users` / `peers.allow_tags`).
- **Mutual verification:** Daemons run the same `tailscale whois` check on peers they dial before trusting any mirrored pane inventory or state files.
- **Bounded surface:** Connection counts, per-IP limits, and concurrent identity lookups are capped, and `telepane update` verifies SHA-256 checksums and target OS/arch before replacing binaries. See [`docs/architecture.md#security`](docs/architecture.md#security) for details.

## Configuration

Configuration lives at `~/.config/telepane/config.toml` and is completely optional—every setting has a sensible default.

```toml
[teleport]
# default_host = "duvel"      # default target for `telepane teleport`

[viewer]
scrollback = 10000            # local scrollback lines (0 disables)
clipboard = "auto"            # auto, tmux, osc52, off
image_paste_keys = ["ctrl+v"] # keys that trigger remote image paste ([] disables)

[notify]
route = "active"              # active, local, all
away_after = "10m"            # fall back to local host when idle this long

[peers]
discover = true               # auto-discover your Tailscale machines
allow_tags = []               # optional Tailscale tags, e.g. ["tag:dev"]
```

Run `telepane config` to inspect the active configuration, and `telepane service restart` after editing. See [`docs/configuration.md`](docs/configuration.md) for the full schema, file mirroring, and runtime cache files for building sidebars or pickers.

## Documentation

- [`docs/teleport.md`](docs/teleport.md) — Teleport behavior, git sync rules, flags, and troubleshooting
- [`docs/configuration.md`](docs/configuration.md) — Full `config.toml` reference, viewer & notification details, runtime files, and fleet updates
- [`docs/benchmark.md`](docs/benchmark.md) — Latency, frame-rate, and scrollback benchmarks
- [`docs/architecture.md`](docs/architecture.md) — System design and tmux internals
- [`docs/protocol.md`](docs/protocol.md) — Wire protocol specification

## Development

```sh
just check      # format check, vet, tests, build
just test-race  # tests with the race detector
just lint       # golangci-lint
```

Tests run isolated tmux servers on private sockets and never touch your running tmux server. Read [`AGENTS.md`](AGENTS.md) before contributing.

## License

[MIT](LICENSE)
