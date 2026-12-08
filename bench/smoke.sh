#!/bin/sh
# smoke.sh checks a goplz binary end to end on a small module: it must
# report a type error, and answer hover and definition across packages.
#
# Usage: bench/smoke.sh /path/to/goplz
set -eu

[ $# = 1 ] || { echo "usage: bench/smoke.sh GOPLZ" >&2; exit 2; }
GOPLZ=$1
BENCH=$(cd "$(dirname "$0")" && pwd)
T=$(mktemp -d)
trap 'stop; rm -rf "$T"' EXIT INT TERM

# A private daemon, stopped at the end.
mkdir -m 700 "$T/run"
export XDG_RUNTIME_DIR="$T/run" XDG_CACHE_HOME="$T/cache" GOPLZ WS="$T/ws" OUT="$T"
stop() {
	for sock in "$XDG_RUNTIME_DIR"/goplz-*/lsp-*.sock; do
		[ -S "$sock" ] || continue
		# The daemon runs as: goplz -daemon SOCKET
		pid=$(ps -eo pid=,args= | awk -v s="$sock" '$3 == "-daemon" && $4 == s { print $1 }')
		if [ -n "$pid" ]; then kill "$pid"; fi
	done
}

mkdir -p "$WS/greet"
cat > "$WS/go.mod" <<'EOF'
module example.com/demo

go 1.24
EOF
cat > "$WS/greet/greet.go" <<'EOF'
package greet

// Hello returns a greeting for name.
func Hello(name string) string {
	return "hello, " + name
}
EOF
cat > "$WS/main.go" <<'EOF'
package main

import (
	"fmt"

	"example.com/demo/greet"
)

func main() {
	fmt.Println(greet.Hello("world"))
	var n int = "x"
	_ = n
}
EOF

(cd "$BENCH" && go build -o "$T/lspbench" .)
"$T/lspbench" run -plan "$BENCH/plans/smoke.json" -out "$T/smoke.jsonl"

fail=0
check() {
	if grep -q -- "$2" "$3"; then echo "ok: $1"; else echo "FAIL: $1"; fail=1; fi
}
check "a diagnostic for the type error" 'cannot use' "$T/smoke-diags.json"
check "hover shows the doc comment" 'Hello returns a greeting for name' "$T/smoke-results.jsonl"
check "definition is in greet/greet.go" 'greet/greet.go' "$T/smoke-results.jsonl"
if grep '"ev":"q"' "$T/smoke.jsonl" | grep -q '"err"'; then echo "FAIL: a request failed"; fail=1; fi
if [ $fail != 0 ]; then
	cat "$T/smoke.jsonl"
	exit 1
fi
