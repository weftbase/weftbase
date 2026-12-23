#!/bin/sh
# must-run.sh PATTERN PACKAGE [go test flags]
#
# go test -run PATTERN -v on one package, failing when no test the
# pattern names passed. `go test` alone exits 0 on a pattern that matches
# nothing, so a gate built on -run goes silent when a test is renamed.
# A subtest pattern (Test/Sub) must match at the subtest's depth: the
# parent passing without it does not count. GO names the go command.
set -u
pattern=$1 pkg=$2
shift 2
out=$("${GO:-go}" test -v -run "$pattern" "$@" "$pkg" 2>&1)
status=$?
printf '%s\n' "$out"
[ "$status" -eq 0 ] || exit "$status"
depth=$(printf '%s' "$pattern" | tr -cd / | wc -c)
printf '%s\n' "$out" | awk -v depth="$depth" '
	$1 == "---" && $2 == "PASS:" && gsub("/", "/", $3) == depth { n++ }
	END { exit n == 0 }' || {
	echo "must-run: -run '$pattern' ran no passing test in $pkg" >&2
	exit 1
}
