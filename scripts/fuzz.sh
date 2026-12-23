#!/bin/sh
# Fuzzes one target. Go passes when there is no such target, and says only the name of the
# file with an input that fails; this fails and shows the input. The file stays in the
# testdata of the package, to be committed with the fix.
#
# Usage: scripts/fuzz.sh PACKAGE TARGET TIME
set -eu

targets=$(go test -list "^$2\$" "$1")
if ! printf '%s\n' "$targets" | grep -qx "$2"; then
	echo "there is no $2 in $1" >&2
	exit 1
fi

go test -run '^$' -fuzz "^$2\$" -fuzztime "$3" "$1" && exit
status=$?
if [ -d "$1/testdata/fuzz/$2" ]; then
	git ls-files --others -- "$1/testdata/fuzz/$2" | while read -r input; do
		echo "$input:"
		cat "$input"
	done
fi
exit "$status"
