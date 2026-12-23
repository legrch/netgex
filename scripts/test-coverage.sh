#!/bin/sh
# Runs all the tests, and fails when they cover a smaller share of the statements of the
# library than required. Test helpers, with the code generated for them, and examples do
# not count. It writes nothing but the report it is asked for.
#
# Usage: scripts/test-coverage.sh MINIMUM [REPORT.html]
set -eu

profile=$(mktemp)
trap 'rm -f "$profile"' EXIT
trap 'exit 1' HUP INT TERM

go test -race -coverpkg=./... -coverprofile="$profile" ./...
if [ $# -gt 1 ]; then go tool cover -html="$profile" -o "$2"; fi

awk -v minimum="$1" '
	NR == 1 || /\/(examples|internal\/testkit)\// { next }
	# With -coverpkg a block has one line for every package that was tested.
	{ size[$1] = $2; if ($3 > 0) hit[$1] = 1 }
	END {
		for (block in size) { total += size[block]; if (block in hit) covered += size[block] }
		if (total == 0) { print "no statements in the coverage profile"; exit 1 }
		share = 100 * covered / total
		printf "coverage: %.1f%% of %d statements, at least %s%% needed\n", share, total, minimum
		if (share < minimum) exit 1
	}
' "$profile"
