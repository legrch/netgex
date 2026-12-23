#!/bin/sh
# Runs a command with NETGEX_TEST_DATABASE_URL naming a PostgreSQL of its own, in a
# container that is removed when the command ends. An address that is set already is used
# as it is.
#
# Usage: scripts/with-postgres.sh COMMAND [ARGUMENT]...
set -eu

if [ -n "${NETGEX_TEST_DATABASE_URL:-}" ]; then
	exec "$@"
fi

container=$(docker run --detach --rm --publish 127.0.0.1::5432 \
	--env POSTGRES_HOST_AUTH_METHOD=trust postgres:17-alpine)
trap 'docker stop --time 1 "$container" >/dev/null' EXIT
trap 'exit 1' HUP INT TERM

# The server that prepares the database listens on a socket only, so an answer over TCP
# is one of the server that stays
tries=0
until docker exec "$container" pg_isready --quiet --host 127.0.0.1 --username postgres; do
	tries=$((tries + 1))
	if [ "$tries" -gt 60 ]; then
		echo "PostgreSQL did not start:" >&2
		docker logs "$container" >&2
		exit 1
	fi
	sleep 0.5
done

address=$(docker port "$container" 5432/tcp)
case $address in
*[!0-9.:]* | 127.0.0.1: | "") # without a port the tests would take any server they find
	echo "PostgreSQL has no address: '$address'" >&2
	exit 1
	;;
esac
NETGEX_TEST_DATABASE_URL="postgres://postgres@$address/postgres?sslmode=disable" "$@"
