# Demo

The demo [GIF](https://github.com/user-attachments/assets/ff0c68de-eba9-47e0-b59d-1947cdf32e3b) and [video](https://github.com/user-attachments/assets/7be8740f-7145-4d55-98f2-d7c60cebffbe) show two real machines. Claude Code edits a clone of
[isess](https://github.com/danhper/isess), is teleported from one to the other,
keeps working while the first is gone, and is reopened from it in a split next
to a local shell.

```sh
demo/setup.sh yona                       # sandbox here and on the SSH host yona
demo/record.py yona take.json            # films both terminals (about 2 minutes)
demo/setup.sh --teardown yona
cd demo/render && npm install && npx playwright install chromium
node render.mjs ../../take.json ../demo.mp4
node render.mjs ../../take.json - --at 13,26 still.png   # stills, to check an edit
cd .. && ffmpeg -y -i demo.mp4 -vf "fps=12,scale=1200:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=96:stats_mode=diff[p];[b][p]paletteuse=dither=none:diff_mode=rectangle" demo.gif
```

The rendered files are not committed. Upload new ones as GitHub attachments (drop
them into an issue or pull request comment box) and update the links here and in
the main README.

Both machines need tmux 3.8+, git, Go and a logged-in `claude`; the Linux
one also needs `bwrap`.

The video says "Mac Laptop" and "Linux Desktop" instead of the real host names:
on Linux the sandbox runs in a UTS namespace with its own host name, and on
macOS `os.Hostname` is overridden at build time. record.py warns when a real
name still shows up in a take.

What is real: the machines, the agent, every byte in both terminals, and the
teleport time in the caption, which is never sped up. What is staged: a script
does the typing, waits are sped up (marked `▶▶`) or cut, and "closing the
laptop" kills its tmux server. The sandbox uses its own tmux socket, config and
clones, and its daemons talk over an SSH forward on loopback, so the real tmux
servers and telepane daemons are not touched. Captions, speeds and camera moves
are in `render/plan.mjs`.
