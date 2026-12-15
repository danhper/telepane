#!/bin/bash
# Latency benchmark: telepane against a byte-stream baseline (what ssh + tmux
# attach does) over simulated bad links. Every link profile runs in its own
# private network namespace (unshare -Urn), with netem on its loopback device,
# so nothing outside it is affected. Needs unshare, tc, ip, ping and tmux.
#
#   scripts/bench.sh [--quick] [--out FILE] [--profiles a,b,c] [--samples N] [--jobs N]
#
# --quick runs two profiles with few samples. --jobs runs that many profiles at
# a time, each in its own namespace; use it only with cores to spare, since the
# measured paths share the machine. The table goes to stdout and to --out
# (default bench-results.md in the working directory; do not commit it).
set -u
cd "$(dirname "$0")/.." || exit 1

all=lan,good,thin,typical,poor,poor-slow,slow
quick=0; out=bench-results.md; profiles=$all; samples=100; warmup=10; reps=3; jobs=1
while [ $# -gt 0 ]; do
  case "$1" in
    --quick) quick=1 ;;
    --out) out="$2"; shift ;;
    --profiles) profiles="$2"; shift ;;
    --samples) samples="$2"; shift ;;
    --jobs) jobs="$2"; shift ;;
    *) echo "unknown argument $1" >&2; exit 2 ;;
  esac
  shift
done
if [ "$quick" = 1 ]; then
  [ "$profiles" = "$all" ] && profiles=lan,poor-slow
  samples=15; warmup=4; reps=1
fi

for tool in unshare tc ip ping tmux go; do
  command -v "$tool" >/dev/null || { echo "bench: $tool not found; skipping the benchmark" >&2; exit 0; }
done
if ! unshare -Urn sh -c 'ip link set lo up && tc qdisc add dev lo root netem delay 1ms' 2>/dev/null; then
  echo "bench: cannot create a network namespace with netem here (unshare -Urn, tc); skipping the benchmark" >&2
  exit 0
fi

work=$(mktemp -d /tmp/tpbench.XXXXXX)
cleanup() {
  for s in "$work"/*/tp.s "$work"/*/bl.s; do
    [ -S "$s" ] && env -u TMUX -u TMUX_PANE tmux -S "$s" kill-server 2>/dev/null
  done
  rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

export CGO_ENABLED=0
go build -o "$work/telepane" ./cmd/telepane || exit 1
go build -o "$work/bench" ./internal/bench/cmd/bench || exit 1
go build -o "$work/benchload" ./internal/bench/cmd/benchload || exit 1

# run_profile runs one link profile in its own network namespace.
run_profile() {
  p=$1
  netem=$("$work/bench" netem "$p") || return 1
  mkdir -p "$work/$p"
  # A 1500 byte MTU, as on a real link; loopback's 64 kB packets would make the
  # rate limits and queue limits meaningless.
  shape="ip link set lo up && ip link set lo mtu 1500"
  [ -n "$netem" ] && shape="$shape && tc qdisc add dev lo root netem $netem"
  echo "== profile $p (netem: ${netem:-none})" >&2
  if ! unshare -Urn sh -c "$shape && exec \"$work/bench\" run -profile $p -telepane \"$work/telepane\" -load \"$work/benchload\" -dir \"$work/$p\" -json \"$work/$p.json\" -samples $samples -warmup $warmup -reps $reps" ; then
    echo "bench: profile $p failed" >&2
    return 1
  fi
}
export -f run_profile
export work samples warmup reps

start=$(date +%s)
# xargs exits with 123 when any profile failed.
printf '%s\n' ${profiles//,/ } | xargs -P "$jobs" -I{} bash -c 'run_profile {}' || exit 1
files=()
for p in ${profiles//,/ }; do
  files+=("$work/$p.json")
done
"$work/bench" report -out "$out" "${files[@]}"
echo "bench: took $(( $(date +%s) - start )) s" >&2
