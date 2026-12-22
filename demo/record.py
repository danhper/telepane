#!/usr/bin/env python3
"""Films the demo: two real terminals, one clock.

    demo/setup.sh yona && demo/record.py yona take.json

The laptop is this machine's scratch tmux server; the desktop is the peer's,
shown through SSH as if sitting in front of it. All typing goes through the
laptop's terminal. Claude Code really runs, so every take differs. The output
holds the bytes both terminals received and the moments render.mjs needs.
"""
import fcntl
import json
import os
import pty
import re
import signal
import struct
import subprocess
import sys
import termios
import threading
import time

COLS, ROWS = 114, 29
HOME = os.path.expanduser("~")
CACHE = f"{HOME}/.cache/telepane-demo"
PEER, OUT = sys.argv[1], sys.argv[2]
PEER_NAME = "linux-desktop"  # as in setup.sh
SSH = ["ssh", "-o", "ControlMaster=auto", "-o", f"ControlPath={CACHE}/cm", "-o", "ControlPersist=60", PEER]
ENV = {k: v for k, v in os.environ.items() if k not in ("TMUX", "TMUX_PANE")}
ENV.update(TERM="xterm-256color", COLORTERM="truecolor")

START = time.time()
marks = []


def mark(name, **extra):
    marks.append({"t": round(time.time() - START, 3), "name": name, **extra})
    print(f"{marks[-1]['t']:8.2f} {name} {extra or ''}", flush=True)


class Screen:
    """A terminal whose output is recorded. It can host several programs in turn."""

    def __init__(self):
        self.events, self.fd, self.thread = [], None, None

    def run(self, argv):
        pid, fd = pty.fork()
        if pid == 0:
            os.execvpe(argv[0], argv, ENV)
        fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))
        os.kill(pid, signal.SIGWINCH)
        self.fd, self.pid = fd, pid
        self.thread = threading.Thread(target=self._pump, args=(fd,), daemon=True)
        self.thread.start()

    def _pump(self, fd):
        import codecs
        dec = codecs.getincrementaldecoder("utf-8")("replace")
        while True:
            try:
                data = os.read(fd, 65536)
            except OSError:
                return
            if not data:
                return
            self.events.append([round(time.time() - START, 4), dec.decode(data)])

    def keys(self, s):
        os.write(self.fd, s.encode())

    def type(self, text, enter=True):
        for ch in text:
            self.keys(ch)
            time.sleep(0.032)
        if enter:
            time.sleep(0.35)
            self.keys("\r")


def tmux(*args, peer=False):
    cmd = ["tmux", "-L", "tp-demo", *args]
    if peer:
        cmd = [*SSH, " ".join("'" + a.replace("'", "'\\''") + "'" for a in cmd)]
    return subprocess.run(cmd, env=ENV, capture_output=True, text=True).stdout


def wait(what, cond, timeout=240, every=0.25):
    end = time.time() + timeout
    while time.time() < end:
        r = cond()
        if r:
            return r
        time.sleep(every)
    json.dump({"cols": COLS, "rows": ROWS, "marks": marks, "laptop": laptop.events, "desktop": desktop.events}, open(OUT + ".failed", "w"))
    raise SystemExit(f"timed out waiting for {what}\n--- laptop\n{tmux('capture-pane', '-p')}\n--- desktop\n"
                     + tmux("capture-pane", "-p", peer=True))


def working(peer, target):
    """Claude Code's footer says so while a turn runs."""
    return "esc to interrupt" in tmux("capture-pane", "-p", "-t", target, peer=peer)


def idle(peer, target):
    return not working(peer, target) and (time.sleep(0.8) or not working(peer, target))


def turn(peer, target):
    wait("the turn to start", lambda: working(peer, target), 30, 0.15)
    wait("the turn to end", lambda: idle(peer, target))


laptop, desktop = Screen(), Screen()
laptop.run(["tmux", "-L", "tp-demo", "attach"])
desktop.run([*SSH[:-1], "-t", PEER, "TERM=xterm-256color tmux -L tp-demo attach"])
time.sleep(2)
desktop.type("git status -sb")
time.sleep(1.5)

mark("start")
laptop.type("claude")
wait("claude", lambda: "shift+tab to cycle" in tmux("capture-pane", "-p"))
time.sleep(1)
mark("prompt1")
laptop.type("Add a --count flag to `isess list` that prints only the number of sessions. Just make sure it builds, no tests yet.")
mark("prompt1-sent")
turn(False, ":0")
mark("edited")
time.sleep(4)

mark("teleport-key")
laptop.keys("\x02")
time.sleep(0.12)
laptop.keys("T")
wait("the picker", lambda: any(PEER_NAME in e[1] for e in laptop.events if e[0] > marks[-1]["t"]), 10, 0.05)
mark("picker")
time.sleep(1.8)
mark("teleport-enter")
laptop.keys("\r")
pane = wait("the teleported pane", lambda: re.search(r"(%\d+) 1 ", tmux(
    "list-panes", "-a", "-F", "#{pane_id} #{window_index} #{pane_current_command}", peer=True)), 40, 0.1).group(1)
mark("pane-created", pane=pane)
tmux("select-window", "-t", pane, peer=True)
wait("claude on the desktop", lambda: "shift+tab to cycle" in tmux("capture-pane", "-p", "-t", pane, peer=True), 40, 0.1)
mark("resumed")
wait("the viewer", lambda: tmux("display-message", "-p", "#{pane_current_command}").strip() == "telepane"
     and "shift+tab to cycle" in tmux("capture-pane", "-p"), 40, 0.1)
mark("viewer")
time.sleep(4)

mark("prompt2")
laptop.type("Which machine are you on now? Check with uname, then write a test for --count and run the whole suite.")
mark("prompt2-sent")
wait("the second turn", lambda: working(True, pane), 30, 0.1)
wait("uname", lambda: re.search(r"Linux", tmux("capture-pane", "-p", "-t", pane, peer=True)), 90, 0.1)
mark("uname")
time.sleep(3)

assert working(True, pane), "the turn ended before the laptop could close"
mark("lid-close")
tmux("kill-server")
wait("the turn to end", lambda: idle(True, pane))
# Claude Code may follow a turn with a survey ("Not now" is 2): keep it out.
for _ in range(6):
    time.sleep(0.5)
    if "Teach auto mode" in tmux("capture-pane", "-p", "-t", pane, peer=True):
        tmux("send-keys", "-t", pane, "2", peer=True)
        time.sleep(1)
        break
mark("finished")
time.sleep(4)

mark("lid-open")
env = dict(ENV)
env.update(json.load(open(f"{CACHE}/env.json")))
subprocess.run(["tmux", "-L", "tp-demo", "-f", f"{CACHE}/tmux.conf", "new-session", "-d", "-s", "laptop", "-n", "shell",
                "-x", str(COLS), "-y", str(ROWS - 1), "-c", f"{HOME}/demo/isess"], env=env, check=True)
laptop.events.append([round(time.time() - START, 4), "\x1bc"])
laptop.run(["tmux", "-L", "tp-demo", "attach"])
time.sleep(1.5)
mark("ls")
laptop.type("telepane ls")
time.sleep(3)
laptop.keys("\x0c")  # the listing would wrap in the narrower pane
time.sleep(0.6)
mark("split")
laptop.keys("\x02")
time.sleep(0.12)
laptop.keys("%")
time.sleep(1.2)
mark("attach")
laptop.type(f"telepane attach {PEER_NAME}:{pane}")
wait("the remote pane in the split", lambda: "shift+tab" in tmux("capture-pane", "-p", "-t", ":0.1"), 20, 0.05)
mark("attached")
time.sleep(3)
# One command on each side of the split.
mark("local")
laptop.keys("\x02")
time.sleep(0.12)
laptop.keys("\x1b[D")
time.sleep(0.7)
laptop.type("uname -sm")
time.sleep(1.5)
mark("remote")
laptop.keys("\x02")
time.sleep(0.12)
laptop.keys("\x1b[C")
time.sleep(0.7)
laptop.type("! uname -sm")
wait("the remote uname", lambda: re.search(r"Linux x86_64", tmux("capture-pane", "-p", "-t", ":0.1")), 20, 0.05)
mark("remote-done")
time.sleep(5)
mark("end")

json.dump({"cols": COLS, "rows": ROWS, "marks": marks, "laptop": laptop.events, "desktop": desktop.events},
          open(OUT, "w"), ensure_ascii=False)
print("wrote", OUT)
for name in {PEER, os.uname().nodename.split(".")[0]}:
    if any(name.lower() in e[1].lower() for e in laptop.events + desktop.events):
        print(f"warning: the real host name {name} is visible in this take")
