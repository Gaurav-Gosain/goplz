#!/bin/sh
# run.sh measures goplz and gopls on a pinned checkout of golang.org/x/tools
# and prints the numbers that the README quotes.
#
# Usage: bench/run.sh WORKDIR
#
# WORKDIR holds the checkouts, the binaries, the caches and the logs. It must
# not exist or be empty. Environment:
#   GOPLZ          goplz binary (default: built from this checkout)
#   GOPLS          gopls binary (default: gopls $GOPLS_VERSION, installed in WORKDIR)
#   GOPLS_VERSION  default v0.24.0
#   TOOLS_TAG      the x/tools tag to measure on, default v0.53.0
#   SERVERS        the servers to measure, default "gopls goplz"
#
# Linux only: the memory steps read /proc and use ss(8).
set -eu

[ $# = 1 ] || { echo "usage: bench/run.sh WORKDIR" >&2; exit 2; }
BENCH=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1"
WORK=$(cd "$1" && pwd)
[ -z "$(ls -A "$WORK")" ] || { echo "run.sh: $WORK is not empty" >&2; exit 2; }
GOPLS_VERSION=${GOPLS_VERSION:-v0.24.0}
TOOLS_TAG=${TOOLS_TAG:-v0.53.0}
SERVERS=${SERVERS:-gopls goplz}
case " $SERVERS " in *" gopls "*) gopls=1 ;; *) gopls=0 ;; esac
case " $SERVERS " in *" goplz "*) goplz=1 ;; *) goplz=0 ;; esac
mkdir -p "$WORK/bin" "$WORK/out" "$WORK/run" "$WORK/cache"
chmod 700 "$WORK/run"

# Private runtime and cache directories: the goplz daemon, its sockets and
# its index, and the gopls file cache, all start empty.
export XDG_RUNTIME_DIR="$WORK/run" XDG_CACHE_HOME="$WORK/cache" GOPLSCACHE="$WORK/cache/gopls"
# goplz puts its socket in /tmp, shared with other daemons, when this path is too long.
sock="$XDG_RUNTIME_DIR/goplz-$(id -u)/lsp-0123456789abcdef.sock"
if [ ${#sock} -gt 103 ]; then
	echo "run.sh: WORKDIR is too long for a private daemon socket. Use a shorter path." >&2
	exit 2
fi
export WS="$WORK/tools" WS2="$WORK/tools2" OUT="$WORK/out"

(cd "$BENCH" && go build -o "$WORK/bin/lspbench" .)
if [ -z "${GOPLZ:-}" ]; then
	(cd "$BENCH/.." && go build -trimpath -o "$WORK/bin/goplz" ./cmd/goplz)
	GOPLZ="$WORK/bin/goplz"
fi
if [ $gopls = 1 ] && [ -z "${GOPLS:-}" ]; then
	GOBIN="$WORK/bin" go install "golang.org/x/tools/gopls@$GOPLS_VERSION"
	GOPLS="$WORK/bin/gopls"
fi
export GOPLZ GOPLS="${GOPLS:-}"

# Two checkouts of the same tag: the second stands for another worktree.
git clone -q --depth 1 --branch "$TOOLS_TAG" https://go.googlesource.com/tools "$WS"
git clone -q --depth 1 --branch "$TOOLS_TAG" https://go.googlesource.com/tools "$WS2"
(cd "$WS" && go mod download)

# daemons prints the pids of the goplz daemons of this run.
daemons() {
	pgrep -f -- "-daemon $XDG_RUNTIME_DIR/" || true
}

# keep_logs copies the daemon logs to $OUT/NAME-daemon.log and records the
# daemons that run. One plan must use one daemon.
keep_logs() {
	for log in "$XDG_RUNTIME_DIR"/goplz-*/lsp-*.log; do
		if [ -f "$log" ]; then cat "$log" >> "$OUT/$1-daemon.log"; fi
	done
	pids=$(daemons)
	echo "$1: daemons $(echo "$pids" | tr '\n' ' ')" | tee -a "$OUT/daemons.txt"
}

# stop_daemons stops every goplz daemon of this run and fails if one stays.
stop_daemons() {
	pids=$(daemons)
	[ -n "$pids" ] || return 0
	# shellcheck disable=SC2086 # one argument per pid
	kill $pids 2>/dev/null || true
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		alive=
		for p in $pids; do
			if kill -0 "$p" 2>/dev/null; then alive="$alive $p"; fi
		done
		[ -n "$alive" ] || return 0
		sleep 1
	done
	echo "run.sh: goplz daemon$alive did not stop 10 s after SIGTERM" >&2
	exit 3
}

bench() {
	"$WORK/bin/lspbench" run -plan "$BENCH/plans/$1.json" -out "$OUT/$2.jsonl" 2>>"$OUT/$2.stderr"
}

# Each server runs its plan twice. The first run fills the caches; the
# numbers come from the second run.
if [ $gopls = 1 ]; then
	bench gopls gopls-cold
	bench gopls gopls
	bench gopls-first gopls-first
fi
if [ $goplz = 1 ]; then
	bench goplz goplz-cold
	keep_logs goplz-cold
	stop_daemons
	rm -f "$XDG_RUNTIME_DIR"/goplz-*/lsp-*.log
	bench goplz goplz
	keep_logs goplz
	stop_daemons
	rm -f "$XDG_RUNTIME_DIR"/goplz-*/lsp-*.log
	bench goplz-first goplz-first
	keep_logs goplz-first
	stop_daemons
fi

echo "date: $(date -u +%Y-%m-%d)"
echo "machine: $(grep -m 1 'model name' /proc/cpuinfo | cut -d: -f2 | sed 's/^ *//'), $(grep -c ^processor /proc/cpuinfo) threads ($(nproc) usable), $(awk '/MemTotal/ {printf "%.0f GB", $2/1048576}' /proc/meminfo), $(uname -sr)"
echo "go: $(go version)"
if [ $gopls = 1 ]; then echo "gopls: $("$GOPLS" version | head -n 1)"; fi
if [ $goplz = 1 ]; then echo "goplz: $("$GOPLZ" version), $(wc -c < "$GOPLZ" | tr -d ' ') bytes"; fi
echo "workspace: golang.org/x/tools $TOOLS_TAG, $(find "$WS" -name '*.go' -not -path "$WS/gopls/*" | wc -l) Go files in the module"
echo
for f in gopls gopls-first goplz goplz-first; do
	if [ -f "$OUT/$f.jsonl" ]; then "$WORK/bin/lspbench" report "$OUT/$f.jsonl"; fi
done
if [ $gopls = 1 ] && [ $goplz = 1 ]; then
	# Different answers are a result, not a failed run.
	"$WORK/bin/lspbench" compare "$OUT/gopls-results.jsonl" "$OUT/goplz-results.jsonl" || true
fi
