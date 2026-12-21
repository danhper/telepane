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
- Scrolling back is local. The remote pane's history is copied into your
  terminal's own scrollback, so your usual scrolling, search and copy work on
  it without a round trip.
- The remote tmux is the screen model, so what you see is what you would see at
  that machine. Any program that works in tmux works here.

Measured over simulated links, with a remote program streaming output: on a
lossy 120 ms link the echo of a keystroke takes a median of 160 ms through
telepane, while through a plain byte stream half the keystrokes take more than
3 s; on a 512 kbit/s link, 93 ms against more than 3 s. On a quiet screen telepane
costs a few milliseconds more than a byte stream. A screen that keeps changing
is sent about 100 times a second on a fast link and less often as the round
trip grows. See [`docs/benchmark.md`](docs/benchmark.md).

Status: early. It has end-to-end tests but little real-world use yet.

## Requirements

- tmux 3.8 or later on each machine whose panes you want to open.
- Tailscale on every machine, all signed in as the same user.
- Linux or macOS.

## Install

The repository is private, so releases are fetched with the
[`gh`](https://cli.github.com) CLI, logged in with access to it (`gh auth login`).
On every machine:

```sh
gh api repos/danhper/telepane/contents/scripts/install.sh --jq .content | base64 -d | sh
# or, from a checkout:  scripts/install.sh [v0.2.0]
telepane service install   # runs `telepane daemon` as a user service
telepane doctor            # checks tmux, Tailscale and the daemon
```

The script picks the build for the machine (macOS or Linux, arm64 or amd64),
checks it against the release's `checksums.txt`, and installs it to
`~/.local/bin/telepane`, keeping the previous binary as `telepane.old`.

To build from source instead (Go, no cgo): `just install`, or
`go install ./cmd/telepane`, then `telepane service install` as above.

## Update

Once the daemon runs on a machine, update it, and the others, from any of them:

```sh
telepane update                      # this machine, to the latest release
telepane update --hosts all          # and every other machine the daemon knows
telepane update --hosts duvel,mac2 --version v0.3.0
telepane update --dry-run --hosts all    # only show the plan
telepane update --from-build --hosts all # build this source tree and install it
```

It shows what it will do (host, platform, current and new version) and asks
before it does anything, unless `--yes` is given. This machine's binary is
replaced in place and its service restarted. Other machines receive the binary
through their daemon, which checks it is for its own platform and matches its
checksum, replaces its own binary and restarts itself through its service
manager; `telepane hosts` shows each machine's version and platform afterwards,
and `telepane doctor` warns when versions differ. A machine whose daemon
predates this feature, or that is offline, is reported and skipped: update it
once by hand (`scripts/install.sh`), after which `telepane update` can do it.

Without the `gh` CLI, `telepane update` uses the GitHub API with `GITHUB_TOKEN`
or `GH_TOKEN`. A daemon that was started by hand rather than by the service
manager installs the new binary but asks to be restarted by hand.

Releases are published by pushing a tag (`just release v0.2.0`, run by the
maintainer); the `release` workflow builds the four archives
(`just release-snapshot` builds them locally into `dist/`).

## Setup

The daemon listens on the machine's Tailscale address only, and accepts only
machines that belong to your Tailscale user.

Your tailnet access policy must allow TCP port 29808 between your devices. Many
policies do by default; some only allow SSH. A rule that allows it between a
user's own devices looks like this in the `acls` section:

```json
{"action": "accept", "src": ["autogroup:member"], "dst": ["autogroup:self:29808"]}
```

or like this in `grants`:

```json
{"src": ["autogroup:member"], "dst": ["autogroup:self"], "ip": ["tcp:29808"]}
```

`telepane doctor` reports peers that are online but cannot be reached.

## Use

```sh
telepane ls                          # panes here and on your other machines
telepane hosts                       # the machines, and whether they answer
telepane attach duvel:%12            # show a remote pane in this terminal
telepane open duvel:%12              # same, in its own local tmux window (or focus it)
telepane new --host duvel --dir /home/me/src/api -- claude
telepane new --popup                 # pick the host in a tmux popup (for a keybinding)
telepane kill duvel:%12
telepane teleport --to duvel         # type in a pane: move it to duvel
telepane teleport --popup            # pick the target in a tmux popup (for a keybinding)
telepane teleport --to duvel orval:%12   # move another pane
telepane capture --lines 5 duvel:%12   # print what a pane shows, as plain text
telepane notify --title "Claude" "needs your permission"   # show it where you are
```

`attach` takes over the terminal until the remote pane closes; closing the local
tmux window or pane detaches and leaves the remote program running. Outside
tmux, press `Enter ~ .` to detach (`~~` sends a literal `~`); in `--read-only`
mode press `q` or `Ctrl-C`, and while waiting for the first connection press
`Ctrl-C`. While you type in a viewer, the remote pane takes the size of your
terminal. If someone types at the remote machine, its window goes back to that
machine's size until you type again.

### Scrollback

What scrolls off the top of the remote pane goes into the scrollback of your
terminal, as it would for a local program: in tmux, the mouse wheel and copy
mode work on it as usual. When you attach, the history the pane already has is
fetched in the background, oldest lines first, so the lines just above the
screen arrive last.

- A full-screen program (an editor, an agent in full-screen mode) is shown on
  the terminal's alternate screen, which has no scrollback, here as on the
  remote.
- Your scrollback is replaced with the remote pane's history when the remote
  program clears its history (`clear` does), when you resize the terminal and
  when the connection is made again. If you ran `attach` in a terminal that
  already held output, that output is replaced too at that point.
- `viewer.scrollback` in the config, or `attach --scrollback LINES`, sets how
  many lines are kept (default 10000, never more than the `history-limit` of
  the tmux pane the viewer runs in). `0` turns it off: the viewer then stays on
  the alternate screen and never touches your scrollback.

### Teleport

`teleport` moves what runs in a pane to another machine by starting it again
there, in a new tmux window, and prints the new pane (`duvel:%31`). It does not
move processes: only what is needed to start the program again travels.

- It can move a shell that waits at its prompt, Claude Code, Codex, and
  Antigravity (`agy`). A pane that runs anything else (an editor, `ssh`, a
  build) is refused.
- A shell starts again in the same directory with its scrollback, which is
  replayed so that it scrolls into the new pane's history. Agents resume their
  conversation: Claude Code copies the session `.jsonl` and runs `claude
  --resume <id>`; Codex copies the rollout `.jsonl` and runs `codex resume -C
  <dir> <id>`; Antigravity snapshots `conversations/<id>.db` (and its optional
  annotation) and runs `agy --resume <id>`. The agent has to be installed and
  logged in on the target. A Codex fork also brings the portions of its
  parent threads that it needs. Later turns in those threads stay behind.
- In a git repository the target must have a clone at the same path, relative
  to the home directory (or at `--dir`), without sparse checkout. A clean
  clone is put on the same branch and commit and receives the
  uncommitted changes and the untracked files. The clone must share history
  with the pane's, its branch of that name must not have commits the pane
  lacks, and a detached HEAD there must be held by a branch or a tag. `git`
  has to be installed on the machine that has the pane and, for a repository,
  on the target. Outside a repository only the directory has to exist, and no
  file is copied. A subdirectory can be missing if the incoming Git snapshot
  supplies it.
- Before it changes the clone, the target checks that no ignored or untracked
  file is in the way of the files it will write, because git would overwrite
  such a file without asking. After the change it checks that the work tree
  equals what the pane had. If that fails (clean/smudge filters or LFS, line
  ending settings, a case-insensitive file system and submodules can all make
  files differ) the command stops and says so. The pane's state is then kept
  in the clone as the commit `refs/telepane/teleport/<id>`, which the message
  names. Look at `git status` there before trying again.
- Not moved: files that git ignores, what was staged (it arrives unstaged),
  the contents of submodules, LFS objects that were never pushed, background
  jobs, shell variables and the shell's command history, and anything outside
  a git repository. Agent side directories such as Claude Code's session
  folders and Antigravity's `brain/` artifacts stay behind. Agents start with
  the target's defaults for options such as model and permission mode.
- A pane of this machine becomes a viewer of the new pane, so it stays where it
  is on screen. A pane of another machine is killed and the new one is opened
  here. `--close` kills the old pane in both cases; `--keep` leaves it running.
  With `--keep` the same session runs on two machines and the two diverge.
- The source checkout keeps its edits. A return trip can reuse a dirty
  checkout when its branch, commit and non-ignored work tree match the
  incoming snapshot exactly. Teleport leaves its staging area intact. If
  either copy has different edits, commit or stash the target's work first.
- When several Codex threads share a directory, give them distinct names
  so their terminal titles identify them. If Codex still holds the thread
  after a recent move, teleport waits up to 75 seconds for it to close.
  It never stops the shared Codex server.
- A pane is refused while its agent is working, so that the turn in progress is
  not lost, and while other programs run in it: background or suspended jobs,
  which would die with it. `--force` moves it anyway and loses them. The
  program you typed `telepane teleport` in does not count, nor an agent's own
  helper processes.
- If the target already has a conversation with the same id that differs from
  the pane's, the command refuses. `--replace-session` replaces it, and the
  old file stays next to it with a timestamp and `.bak` suffix. The command
  prints the backup path. Close any active copy on the target first.
  `--replace-session` never replaces a conflicting parent of a Codex fork.
- The pane is checked again before the old one is closed or turned into a
  viewer. If it changed while it was being moved (another program started,
  the agent went on), it is left running next to its copy and the command says
  so. `--force` skips this check.
- Teleport waits up to 10 seconds for the foreground agent to open the
  requested conversation. If it cannot confirm the resume, or Claude Code
  shows its signed-out status, the original stays open. Check the new pane
  for a trust or login prompt. The command exits non-zero and prints the
  pane and instructions for continuing there.
- When the target refuses, nothing was moved and the pane runs where it was.
  When the connection to the target is lost during the last step, the target
  may or may not have recreated the pane: the command says so, so look there
  before trying again.

Nothing changes on either machine until both have said they can take the pane.
`--no-history` leaves the scrollback behind. `--session` picks the tmux session
on the target and must exist. A machine whose daemon is older than this feature
is reported; run `telepane update`.

For a tmux shortcut that defaults to one machine while letting you pick another,
set `teleport.default_host` in the config and bind `--popup`:

```tmux
bind-key T run-shell -b "telepane teleport --popup"
```

The popup lists your hosts with the default pre-selected (press Enter to move
there, or type/use arrow keys to pick another, Esc to cancel), closes on
success, and stays open on failure so you can read the error. `--pick` runs the
same chooser directly in the current terminal, and `--to HOST` pre-selects a
host when combined with `--popup` or `--pick`. Invoking `teleport` on a local
viewer pane moves the remote pane it shows, offering this machine first so the
same shortcut can bring a pane back.

When the pane's agent used a non-default configuration directory
(`CLAUDE_CONFIG_DIR` for Claude Code, `CODEX_HOME` for Codex), telepane reads
the process's environment (on both Linux and macOS), maps the path to the
target's home directory, and starts the agent with the same variable set. When
the agent used the default directory, the target puts the conversation in its
own daemon's variable if set, else `~/.claude` / `~/.codex`. For Antigravity,
`sqlite3` (or `python3`) is used to snapshot active WAL-mode databases cleanly.

### Clipboard and bell

What a remote program copies (with OSC 52, as editors, shells and agent TUIs
do) lands on this machine's clipboard, and its bells ring here. With the
default `viewer.clipboard = "auto"`:

- inside tmux, the copy becomes a tmux buffer, and tmux passes it on to your
  terminal as its `set-clipboard` option says;
- the system clipboard is set too when there is a tool for it (`pbcopy` on
  macOS; `wl-copy` under Wayland, `xclip` or `xsel` under X11);
- outside tmux with no such tool (an ssh session), the viewer sends the copy to
  your terminal as an OSC 52.

`"tmux"` uses the tmux buffer only, `"osc52"` the terminal only, and `"off"`
nothing. The remote tmux's own `set-clipboard` does not matter. A read-only
viewer gets copies too: they are your own data. Copies over 1 MiB are dropped,
and bells are limited to two a second.

### Pasting images

Agent TUIs (Claude Code, Codex, opencode) paste an image with Ctrl+V by
reading the clipboard of the machine they run on, which is not the one your
image is on. In a viewer, Ctrl+V first looks at this machine's clipboard. If it
holds an image (PNG, or TIFF converted on macOS), the image is uploaded to the
remote host, stored under `<runtime>/paste/<sha256>.png` (the 20 newest are
kept) and put on the remote clipboard, and then Ctrl+V is sent: the agent finds
the image where it looks. Keys typed meanwhile wait and keep their order. With
no image, Ctrl+V goes through at once.

When the remote host has no clipboard the daemon can reach (a headless server,
or a Linux daemon without a Wayland or X11 display), the viewer types the
image's path instead of Ctrl+V, as a bracketed paste when the program asked for
one; Claude Code and Codex attach an image given by path. An upload that takes
longer than 5 s gives up and sends Ctrl+V alone; images over 20 MiB are not
sent. `viewer.image_paste_keys` sets the keys (`["ctrl+v"]` by default; `[]`
turns this off).

### Notifications

`notify` is for hooks that run in a pane (an agent's "needs your permission"):
the notification is shown on the machine you used last, once, and not while you
are looking at that pane. `--pane %ID` (default `$TMUX_PANE`) says which pane it
is about, `--key K` drops repeats within 30 s, `--local` skips the routing. It
exits non-zero when the local daemon cannot be reached, so a hook can fall back
to its own notifier.

## Configuration

`~/.config/telepane/config.toml` is optional. Everything has a default.

```toml
[listen]
port = 29808

[tmux]
# socket_name = "work"       # serve another tmux server than the default

[peers]
discover = true              # find your machines through Tailscale
hosts = []                   # extra machines, "name" or "name:port"
allow_users = []             # other Tailscale logins allowed to connect
allow_tags = []              # Tailscale tags (e.g. ["tag:dev"]) allowed to connect

[inventory]
options = ["@pane_role"]     # tmux user options to publish with each pane

[[mirror]]                   # small state files to copy to your other machines
name = "tmux-agents"
path = "/run/user/1000/tmux-agents"
include = ["*/panes/*.json", "*/activity/*.jsonl"]

[viewer]
scrollback = 10000           # lines of a remote pane's history kept locally; 0: none
clipboard = "auto"           # where remote copies go: auto, tmux, osc52, off
image_paste_keys = ["ctrl+v"] # keys that paste an image from this machine; [] : off

[notify]
route = "active"             # "active": the machine you used last; "local"; "all"
away_after = "10m"           # nobody used any machine for this long: show it where it was raised
# command = ["my-notifier", "{title}", "{body}"]   # instead of osascript / notify-send

[teleport]
# default_host = "duvel"     # default target for `telepane teleport` and first choice in --pick / --popup
```

`telepane config` prints what is in effect. Restart the service after a change:
`telepane service restart`.

## For other tools

The daemon writes what it knows under its runtime directory
(`$XDG_RUNTIME_DIR/telepane`, else the user cache directory:
`~/Library/Caches/telepane` on macOS, `~/.cache/telepane` on Linux; set
`TELEPANE_RUNTIME_DIR` to choose another):

- `hosts/<host>.json`: that machine's panes and whether it is reachable.
- `mirror/<host>/<name>/...`: the files that machine mirrors.

Both are replaced atomically and can be watched for changes.

## How it works

See [`docs/architecture.md`](docs/architecture.md) and
[`docs/protocol.md`](docs/protocol.md).

## Development

```sh
just check      # format check, vet, tests, build
just test-race  # tests with the race detector
just lint       # golangci-lint
```

Tests start their own tmux servers on private sockets and never touch yours.
Read [`AGENTS.md`](AGENTS.md) before contributing.
