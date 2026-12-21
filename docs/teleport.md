# Teleport Guide

`telepane teleport` moves what runs in a tmux pane to another machine by recreating it there in a new tmux window and printing the new pane ID (`duvel:%31`). Processes themselves are not migrated—only the state needed to continue your work travels.

## Basic Usage

```sh
telepane teleport --to duvel             # move the current pane to duvel
telepane teleport --to duvel orval:%12   # move a specific remote pane
telepane teleport --popup                # choose the target in a tmux popup
telepane teleport --pick                 # choose the target in the current terminal
```

When run on a local viewer pane (created by `open`, `attach`, or an earlier `teleport`), `telepane teleport` moves the remote pane being viewed and offers your local machine first—so the same shortcut sends panes out and pulls them back.

### Recommended tmux Keybinding

Set `teleport.default_host` in `~/.config/telepane/config.toml` and bind `--popup`:

```tmux
bind-key T run-shell -b "telepane teleport --popup"
```

The popup pre-selects your default host (press `Enter` to confirm, type or use arrow keys to pick another, `Esc` to cancel). It closes automatically on success and stays open on error so you can read the message. Combining `--to HOST` with `--popup` or `--pick` pre-selects `HOST`.

## Supported Programs

Only these foreground programs can be teleported (anything else—such as an editor, `ssh`, or a running build—is refused):

| Program | What travels | How it resumes on the target |
|---|---|---|
| **Idle shell** | Working directory and scrollback history | New shell in the same directory with scrollback replayed |
| **Claude Code** | Session `.jsonl` transcript | `claude --resume <id>` |
| **Codex** | Session rollout `.jsonl` | `codex resume -C <dir> <id>` |
| **Antigravity (`agy`)** | Snapshot of `conversations/<id>.db` (+ optional annotation) | `agy --resume <id>` |

Notes for coding agents:

- The agent must already be installed and logged in on the target machine.
- Custom config directories (`CLAUDE_CONFIG_DIR` for Claude Code, `CODEX_HOME` for Codex) are read from the running process's environment on both Linux and macOS, mapped to the target's home directory, and passed to the resumed process. When the default directory was used, the target uses its own daemon's variable if set, otherwise `~/.claude` or `~/.codex`.
- For Antigravity, `sqlite3` (or `python3`) is used to snapshot active WAL-mode databases cleanly.

## Git Repositories & Directories

- **Inside a git repository:** The target must have a clone at the same path relative to `$HOME` (or at `--dir`), with a clean working tree and no sparse checkout.
  - The clone is checked out to the same branch and commit, and receives all uncommitted modifications and untracked files.
  - The target clone must share history with the source pane, its branch of that name must not contain commits the source lacks, and any detached `HEAD` on the target must be reachable from a branch or tag.
  - `git` must be installed on the source machine and (for repositories) on the target.
- **Outside a git repository:** Only the matching directory needs to exist on the target. No files are copied.

## What Does Not Move

- Git-ignored files, submodule contents, unpushed Git LFS objects, and staging state (staged changes arrive unstaged)
- Files outside a git repository
- Background or suspended jobs, shell variables, and shell command history
- Agent side directories (such as Claude Code session folders or Antigravity `brain/` artifacts)
- CLI flags passed when the agent was originally started (such as a specific model or permission mode)

## Source Pane Behavior & Flags

By default:

- A **local pane** becomes a viewer of the new remote pane, staying in place on screen.
- A **remote pane** is killed and the new pane is opened locally.

Useful flags:

| Flag | Effect |
|---|---|
| `--to HOST` | Target machine (or pre-selection for `--pick` / `--popup`) |
| `--dir DIR` | Absolute directory on the target to use instead of the mapped path |
| `--session NAME` | Existing tmux session on the target to place the new window in |
| `--close` | Kill the old pane instead of turning a local pane into a viewer |
| `--keep` | Leave the old pane running (the two sessions will diverge) |
| `--force` | Move even if the agent is busy or background/suspended jobs exist, and skip the final pre-close check |
| `--replace-session` | Overwrite a diverged agent conversation of the same ID on the target (backs up the previous file to a `.bak` file) |
| `--no-history` | Do not transfer shell scrollback |
| `--no-open` | Do not open the newly created remote pane locally |

## Safety Guarantees & Troubleshooting

Nothing changes on either machine until both have confirmed they can complete the teleport.

- **Old uncommitted changes stay behind:** The source clone keeps its uncommitted changes, which become stale. Clean that clone before teleporting the pane back.
- **Busy agents & other processes:** Teleport refuses while an agent is actively running a turn or while other programs (background/suspended jobs) share the pane's terminal, because they would be lost. The `telepane teleport` command itself and an agent's own helper processes are excluded. Use `--force` to override.
- **Mid-flight changes:** Before closing or respawning the old pane, telepane checks it again. If something changed while transferring (for example, another program started or the agent continued), the old pane is left running alongside its copy and telepane reports this.
- **Diverged agent conversations:** If the target already holds a different conversation with the same ID, teleport refuses unless `--replace-session` is given. With `--replace-session`, the previous file is saved next to it as a `.bak` file and its path is printed.
- **Ignored/untracked collisions & work-tree verification:** Before modifying the target clone, telepane checks that no ignored or untracked file would be overwritten. After applying changes, it verifies the resulting work tree matches the source. If filters (clean/smudge, LFS), line endings, case-insensitive filesystems, or submodules cause a mismatch, teleport stops and preserves the source state at `refs/telepane/teleport/<id>` on the target—inspect `git status` there before retrying.
- **Agent startup timeout:** If the agent does not start in the new pane within 10 seconds, the old pane is left running, the command exits non-zero, and the manual resume command is printed.
- **Connection drops:** If the target refuses early, nothing changed. If the connection drops during the final import step, the target may or may not have created the pane; check the target before retrying.
- **Older daemons:** If a machine's daemon predates teleport support, telepane reports it—run `telepane update`.
