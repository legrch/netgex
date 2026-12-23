#!/bin/sh
# Runs a command with other versions of the dependencies than go.mod has, which is left
# alone.
#
# Usage: scripts/with-modules.sh 'MODULE@VERSION...' COMMAND [ARGUMENT]...
set -eu

modules=$1
shift
if [ -z "$modules" ]; then
	echo "no modules are given" >&2
	exit 1
fi

directory=$(mktemp -d)
trap 'rm -rf "$directory"' EXIT
trap 'exit 1' HUP INT TERM
cp go.mod go.sum "$directory"
export GOFLAGS="${GOFLAGS:-} -modfile=$directory/go.mod"

# shellcheck disable=SC2086 # a list of modules
go get $modules
go mod tidy
"$@"
