#!/usr/bin/env bash
# Builds the sandbox for the demo on this machine and on a second one reached
# over SSH: clones of isess, scratch tmux servers and demo daemons.
#
#   demo/setup.sh [peer]        set up (default peer: yona)
#   demo/setup.sh --teardown [peer]
#
# Safety: everything runs on the tmux socket "tp-demo" with its own telepane
# config, runtime directory and loopback ports. The real tmux servers and
# telepane daemons are never contacted. The clones cannot push.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ACTION=up
if [[ "${1:-}" == --teardown ]]; then ACTION=down; shift; fi
PEER="${1:-yona}"
# The names shown in the video, in place of the real host names.
SELF_NAME=mac-laptop PEER_NAME=linux-desktop
REPO=https://github.com/danhper/isess
CACHE=.cache/telepane-demo # relative to $HOME, on both machines

# Runs on each machine, with the same steps: remote <host> <function> [args].
lib() {
    cat <<'LIB'
set -eu
D="$HOME/.cache/telepane-demo"
export PATH="$D/bin:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"
t() { env -u TMUX -u TMUX_PANE tmux -L tp-demo "$@"; }
down() {
    t kill-server 2>/dev/null || true
    if [ -f "$D/daemon.pid" ]; then kill "$(cat "$D/daemon.pid")" 2>/dev/null || true; fi
    # Only a directory this script made is removed.
    if [ -f "$HOME/demo/.telepane-demo" ]; then rm -rf "$HOME/demo"; fi
    rm -rf "$D"
}
prepare() { # prepare <repo url> <commit>
    if [ -e "$HOME/demo" ]; then echo "$HOME/demo exists already" >&2; exit 1; fi
    mkdir -p "$HOME/demo" "$D/bin" "$D/run"
    touch "$HOME/demo/.telepane-demo"
    git clone -q "$1" "$HOME/demo/isess"
    cd "$HOME/demo/isess"
    git checkout -q -B main "$2"
    git remote set-url --push origin no-push
    # Auto mode lets the agent work without stopping to ask, and personal hooks
    # stay out. Ignored by git, so it does not travel with the pane.
    mkdir -p .claude
    echo .claude/settings.local.json >> .git/info/exclude
    cat > .claude/settings.local.json <<'JSON'
{
  "model": "sonnet",
  "disableAllHooks": true,
  "permissions": {"defaultMode": "auto"}
}
JSON
    # The agent tries out isess: give it an empty index, not the real one.
    printf 'db_path = "%s/isess.db"
' "$D" > "$D/isess.toml"
    cat > "$D/config.toml" <<'TOML'
[listen]
addr = "127.0.0.1"
port = 29850
[tmux]
socket_name = "tp-demo"
[viewer]
clipboard = "tmux"
image_paste_keys = []
[notify]
command = ["true"]
TOML
}
server() { # server <label> <color> <session>: start the scratch tmux server
    cd "$HOME/demo/isess"
    export HOST_LABEL="$1" HOST_COLOR="$2"
    if [ "$(uname -s)" = Darwin ]; then
        # macOS has no host name namespaces: Go programs built in the demo get
        # the name from the environment instead (see overlay).
        overlay "$D/overlay" "$(go env GOROOT)"
        export DEMO_HOSTNAME="$4" GOFLAGS="-overlay=$D/overlay/overlay.json"
    fi
    export TELEPANE_CONFIG="$D/config.toml" TELEPANE_RUNTIME_DIR="$D/run"
    export TMUX_AGENTS_STATE_DIR="$D/agents" BASH_SILENCE_DEPRECATION_WARNING=1
    export ISESS_CONFIG="$D/isess.toml" IS_DEMO=1 DISABLE_AUTOUPDATER=1 CLAUDE_CONFIG_DIR="$HOME/.claude.personal"
    echo "PS1='\[\e]2;shell\a\e[1;38;5;111m\]\w\[\e[0m\] \$ '" > "$D/bashrc"
    export LANG=en_US.UTF-8 COLORTERM=truecolor
    for v in $(env | grep -oE '^(CLAUDECODE|CLAUDE_CODE_[A-Z_]*|CLAUDE_PID|AI_AGENT|CLAUDE_EFFORT|VIRTUAL_ENV)' || true); do unset "$v"; done
    python3 -c 'import json,os; json.dump(dict(os.environ), open(os.path.expanduser("~/.cache/telepane-demo/env.json"), "w"))'
    chmod 600 "$D/env.json"
    t -f "$D/tmux.conf" new-session -d -s "$3" -n shell -x 114 -y 28
}
trust() { # answer Claude Code's "trust this folder?" before the recording
    t new-window -d -n trust -c "$HOME/demo/isess" claude
    for _ in $(seq 60); do
        sleep 0.4
        screen="$(t capture-pane -p -t :trust)"
        if grep -q "Trust this folder" <<<"$screen"; then
            t send-keys -t :trust Down
            sleep 0.4
            t send-keys -t :trust Enter
            sleep 1
        elif grep -q "shift+tab to cycle" <<<"$screen"; then
            sleep 1
            t kill-window -t :trust
            return
        fi
    done
    echo "claude did not start" >&2
    exit 1
}
overlay() { # overlay <dir> <goroot>: make os.Hostname return $DEMO_HOSTNAME
    mkdir -p "$1"
    sed 's/return hostname()/if n := Getenv("DEMO_HOSTNAME"); n != "" { return n, nil }; return hostname()/' \
        "$2/src/os/sys.go" > "$1/sys.go"
    printf '{"Replace": {"%s": "%s"}}' "$2/src/os/sys.go" "$1/sys.go" > "$1/overlay.json"
}
daemon() { # daemon <own name> <peer>
    export DEMO_HOSTNAME="$1"
    TELEPANE_CONFIG="$D/config.toml" TELEPANE_RUNTIME_DIR="$D/run" \
        nohup "$D/bin/telepane" demo-daemon --peer "$2" >"$D/daemon.log" 2>&1 </dev/null &
    echo $! > "$D/daemon.pid"
}
LIB
}
here() { { lib; echo "$@"; } | bash; }
# On the Linux peer everything runs in a UTS namespace, where the host name
# really is $PEER_NAME for every program, without root.
there() {
    { lib; echo "$@"; } | ssh "$PEER" bwrap --dev-bind / / --unshare-uts --hostname "$PEER_NAME" bash
}

both() { here "$1" & local a=$!; there "$2" & local b=$!; wait $a; wait $b; }

if [[ -f "$HOME/$CACHE/ssh.pid" ]]; then kill "$(cat "$HOME/$CACHE/ssh.pid")" 2>/dev/null || true; fi
both down down
[[ $ACTION == up ]] || exit 0

read -r PEER_OS PEER_ARCH < <(ssh "$PEER" 'echo "$(uname -s | tr A-Z a-z) $(uname -m | sed "s/x86_64/amd64/;s/aarch64/arm64/")"')
COMMIT="$(git ls-remote "$REPO" refs/heads/main | cut -f1)"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
build() { # build <os> <arch> <dir>
    mkdir -p "$3"
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -overlay "$STAGE/overlay/overlay.json" -o "$3/telepane" ./demo/daemon)
}
(eval "$(lib)"; overlay "$STAGE/overlay" "$(cd "$ROOT" && go env GOROOT)")
build "$(go env GOOS)" "$(go env GOARCH)" "$STAGE/self" & A=$!
build "$PEER_OS" "$PEER_ARCH" "$STAGE/peer" & B=$!
both "prepare $REPO $COMMIT" "prepare $REPO $COMMIT"
wait $A; wait $B
cp "$STAGE"/self/* "$HOME/$CACHE/bin/"
cp "$ROOT/demo/tmux.conf" "$HOME/$CACHE/"
scp -q "$STAGE"/peer/* "$PEER:$CACHE/bin/"
scp -q "$ROOT/demo/tmux.conf" "$PEER:$CACHE/"

both "server 'Mac Laptop' '#7aa2f7' laptop $SELF_NAME" "server 'Linux Desktop' '#9ece6a' desktop"
ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:29851:127.0.0.1:29850 \
    -R 127.0.0.1:29851:127.0.0.1:29850 "$PEER" >/dev/null 2>&1 </dev/null &
echo $! > "$HOME/$CACHE/ssh.pid"
both "daemon $SELF_NAME $PEER_NAME" "daemon $PEER_NAME $SELF_NAME"
both trust trust
echo "ready: tmux -L tp-demo attach (here and on $PEER)"
