#!/bin/sh
# Fails when the tests of the library cover a smaller share of its statements than
# required. Mocks, generated code, test helpers and examples do not count.
#
# Usage: scripts/check-coverage.sh PROFILE MINIMUM
set -eu

awk -v minimum="$2" '
	NR == 1 || /\/(mocks|examples|internal\/testapi|internal\/e2e)\// { next }
	# With -coverpkg a block has one line for every package that was tested.
	{ size[$1] = $2; if ($3 > 0) hit[$1] = 1 }
	END {
		for (block in size) { total += size[block]; if (block in hit) covered += size[block] }
		if (total == 0) { print "no statements in the coverage profile"; exit 1 }
		share = 100 * covered / total
		printf "coverage: %.1f%% of %d statements, at least %s%% needed\n", share, total, minimum
		if (share < minimum) exit 1
	}
' "$1"
