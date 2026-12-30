# Configuration & Reference

Everything in `~/.config/telepane/config.toml` is optional and has a default. Run `telepane config` to print the active settings, and `telepane service restart` after making changes.

You can override the config path with `TELEPANE_CONFIG`.

## Complete `config.toml`

```toml
[listen]
port = 29808
# addr = ""                  # empty: bind to this machine's Tailscale IP

[tmux]
# binary = "tmux"            # path to tmux binary
# socket_name = "work"       # serve a named tmux server instead of the default
# socket_path = ""           # serve a tmux server at an explicit socket path

[peers]
discover = true              # discover your machines via Tailscale
hosts = []                   # extra machines: "name" or "name:port"
allow_users = []             # additional Tailscale logins allowed to connect
allow_tags = []              # Tailscale ACL tags allowed, e.g. ["tag:dev"]

[inventory]
options = ["@pane_role"]     # tmux user options to publish with each pane

[[mirror]]                   # small state files mirrored to all peers
name = "tmux-agents"
path = "/run/user/1000/tmux-agents"
include = ["*/panes/*.json", "*/activity/*.jsonl"]

[viewer]
scrollback = 10000           # lines of remote history kept locally (0 disables)
clipboard = "auto"           # where remote copies go: auto, tmux, osc52, off
image_paste_keys = ["ctrl+v"] # keys that paste a local image remotely ([] disables)
predict = "adaptive"         # speculative local echo: adaptive, always, never

[notify]
route = "active"             # "active" (last-used host), "local", or "all"
away_after = "10m"           # fall back to originating host after this idle time
# command = ["my-notifier", "{title}", "{body}"]  # overrides osascript / notify-send

[teleport]
# default_host = "duvel"     # default target and first choice in --pick / --popup
```

## Viewer Behavior

### Scrollback

- What scrolls off the top of the remote pane enters your local terminal's scrollback, so mouse wheel scrolling, tmux copy mode, search, and copy work locally without a round trip.
- On attach, existing pane history is fetched in the background, oldest lines first, so lines closest to the screen arrive last.
- Full-screen programs (editors, full-screen TUIs) render on the terminal's alternate screen with no scrollback, matching the remote.
- Local scrollback is replaced with the remote pane's history when the remote program clears history (e.g. `clear`), on terminal resize, or on reconnect. Any prior output in the terminal where you ran `telepane attach` is replaced at that point too.
- `viewer.scrollback` (or `attach --scrollback LINES`, default `10000`, max `100000`) caps how many lines are kept; inside tmux it never exceeds the local pane's `history-limit`. Setting `0` disables scrollback and keeps the viewer on the alternate screen.

### Clipboard and Bell

Remote copies sent via OSC 52 land on your local clipboard and remote bells ring locally. The remote tmux's own `set-clipboard` setting does not matter, and `--read-only` viewers receive copies too.

Modes for `viewer.clipboard`:

- `"auto"` *(default)*: inside tmux, sets a tmux buffer (which tmux forwards according to its `set-clipboard` option) and also sets the system clipboard when a tool is available (`pbcopy` on macOS; `wl-copy` on Wayland; `xclip` or `xsel` on X11). Outside tmux with no clipboard tool (e.g. over SSH), sends OSC 52 to your terminal.
- `"tmux"`: local tmux buffer only.
- `"osc52"`: terminal OSC 52 only.
- `"off"`: disabled.

Limits: copies larger than 1 MiB are dropped; bells are rate-limited to 2 per second.

### Pasting Images

Agent TUIs (Claude Code, Codex, opencode, etc.) read the clipboard on the machine where they run when you press `Ctrl+V`. In a viewer:

1. Pressing a key in `viewer.image_paste_keys` (default `["ctrl+v"]`) checks your local clipboard for an image (PNG, or TIFF converted on macOS).
2. If an image is present, telepane uploads it to `<runtime>/paste/<sha256>.png` on the remote host (keeping the 20 newest), places it on the remote clipboard, and then sends `Ctrl+V`. Keys typed during upload wait and stay in order.
3. If the remote host has no reachable clipboard (for example a headless server or Linux daemon without Wayland/X11), telepane types the remote image path instead—using bracketed paste if enabled—which agents like Claude Code and Codex attach automatically.
4. If no image is on your clipboard, `Ctrl+V` passes through immediately.

Limits: images over 20 MiB are ignored; uploads taking longer than 5 seconds time out and send `Ctrl+V` alone. Set `viewer.image_paste_keys = []` to disable.

### Local Echo Prediction

On high-latency or lossy links, the viewer can speculatively echo printable characters, Backspace, and Left/Right arrow edits on the cursor row before the remote pane's frame returns, using `Frame.InputSeq` to verify and replace predictions as authoritative frames arrive.

Modes for `viewer.predict` (or `attach --predict MODE`):

- `"adaptive"` *(default)*: stays hidden until the remote program confirms two character echoes (so password prompts and vim normal mode are never echoed), then displays predictions when echo latency exceeds 30 ms or an unconfirmed keystroke stalls for 50 ms. Predictions unconfirmed for 100 ms are underlined until confirmed.
- `"always"`: displays editable key predictions immediately (underlining after 100 ms).
- `"never"`: disables speculative local echo.

Prediction automatically pauses when the remote cursor is hidden, inside bracketed pastes, on control/escape keys, and at TUI box-drawing borders.

## Notifications

`telepane notify` is designed for hooks running inside a pane (such as an agent asking for permission):

```sh
telepane notify --title "Claude" "Needs your permission"
```

- **Routing:** With `notify.route = "active"` (default), the alert appears once on the machine you most recently interacted with, unless all machines have been idle longer than `notify.away_after` (`10m`), in which case it shows on the originating host.
- **Suppression:** If you are actively looking at the source pane (directly or through a viewer), the notification is suppressed.
- **Flags:** `--pane %ID` (defaults to `$TMUX_PANE`) identifies the source pane; `--key K` drops duplicates within 30 seconds; `--local` skips routing and displays locally.
- **Fallback:** Exits non-zero if the local daemon cannot be reached, so hook scripts can fall back to another notifier.
- **Custom notifier:** Set `notify.command` (e.g. `["my-notifier", "{title}", "{body}"]`) to override the built-in `osascript` / `notify-send`. The environment also receives `TELEPANE_TITLE`, `TELEPANE_BODY`, `TELEPANE_HOST`, and `TELEPANE_PANE`.

## Fleet Updates

```sh
telepane update                           # update this machine to the latest release
telepane update --hosts all               # update this machine and all known peers
telepane update --hosts duvel,mac2 --version v0.3.0
telepane update --dry-run --hosts all     # preview the update plan without changing anything
telepane update --from-build --hosts all  # cross-compile this source tree and deploy it
```

- Shows the plan (host, platform, current and target version) and prompts before proceeding unless `--yes` is passed.
- Binaries are verified against `checksums.txt`, written atomically (keeping the prior binary as `telepane.old`), and restarted via systemd/launchd. Daemons started manually install the binary and ask to be restarted.
- Downloads releases from GitHub directly (using the `gh` CLI, `GITHUB_TOKEN`, or `GH_TOKEN` when available).
- Offline hosts or daemons predating remote updates are reported and skipped (update an old daemon once via `scripts/install.sh` and future `telepane update` calls will manage it).
- `telepane hosts` shows each machine's version and platform, and `telepane doctor` warns when versions differ.

## Runtime Files (For Sidebars, Pickers & Integrations)

The daemon writes fleet state under its runtime directory:

- `$TELEPANE_RUNTIME_DIR` if set
- Else `$XDG_RUNTIME_DIR/telepane`
- Else the user cache directory (`~/Library/Caches/telepane` on macOS, `~/.cache/telepane` on Linux)

Files written there:

- `hosts/<host>.json` — panes on that host, reachability, version, and last activity timestamp
- `mirror/<host>/<name>/...` — files mirrored via `[[mirror]]`

All files are replaced atomically and can be watched with filesystem notifications.
