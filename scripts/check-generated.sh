#!/bin/sh
# Fails when the generated code is not what its sources give, and changes nothing.
#
# Usage: scripts/check-generated.sh DIRECTORY COMMAND [ARGUMENT]...
# where COMMAND, run in DIRECTORY, generates into the directory given after --output
set -eu

cd "$1"
shift

fresh=$(mktemp -d)
trap 'rm -rf "$fresh"' EXIT
trap 'exit 1' HUP INT TERM

"$@" --output "$fresh"

# The files there are, and the files there should be
present=$(grep -rl --include='*.go' '^// Code generated ' . | sort)
expected=$(cd "$fresh" && find . -name '*.go' | sort)
if [ "$present" != "$expected" ]; then
	printf 'generated files in %s:\n%s\nexpected:\n%s\n' "$PWD" "$present" "$expected" >&2
	exit 1
fi
for file in $expected; do
	diff -u "$file" "$fresh/$file" || { echo "run 'task proto'" >&2; exit 1; }
done
