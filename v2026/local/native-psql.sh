#!/usr/bin/env bash
# Copies the native psql out of the local environment's PostgreSQL image, for
# the tests of ./monitor that need a real client on this host and take its path
# from MONITOR_PG_TAIL_REAL_PSQL. The client then has the version of the server
# the tests run on. Linux only: on macOS name the machine's own native client.
#
# Usage: native-psql.sh DIR
#   DIR  an absolute path, new or an empty directory of yours. It gets psql and
#        lib/libpq.so.5, the one library a host without PostgreSQL lacks. Remove
#        it like any other directory.
#
# The image must be on the machine already; nothing is pulled, and the container
# the files are copied from is never started. The two exports it prints belong
# in the shell that starts the suite.

set -o errexit -o nounset -o pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd -P)"

die() {
    printf 'native psql: %s\n' "$*" >&2
    exit 1
}

[[ $# -eq 1 && "$1" == /* ]] || die "usage: native-psql.sh DIR, an absolute path"
directory="$1"
[[ "$(uname -s)" == Linux ]] || die "the image's psql runs only on Linux; set MONITOR_PG_TAIL_REAL_PSQL to this machine's native psql"
image="$(sed -n 's/^    image: \(postgres:.*\)$/\1/p' "$script_dir/docker-compose.yml")"
[[ "$image" =~ ^postgres:[^[:space:]]+$ ]] || die "no single postgres image in $script_dir/docker-compose.yml: $image"
major="$(docker image inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$image" | sed -n 's/^PG_MAJOR=//p')" ||
    die "the image $image is not available, and this script pulls none"
[[ "$major" =~ ^[0-9]+$ ]] || die "the image $image names no PG_MAJOR"

umask 077
if [[ -e "$directory" || -L "$directory" ]]; then
    [[ -d "$directory" && ! -L "$directory" && -O "$directory" && -z "$(ls -A -- "$directory")" ]] ||
        die "'$directory' is not an empty directory of yours"
else
    mkdir -- "$directory"
fi
directory="$(cd -- "$directory" && pwd -P)"

container="$(docker create --pull=never "$image")"
# The volume is the one the image declares for its data.
trap 'docker rm --volumes "$container" >/dev/null' EXIT
trap 'exit 130' HUP INT TERM
mkdir -- "$directory/lib"
docker cp -L "$container:/usr/lib/postgresql/$major/bin/psql" "$directory/psql"
docker cp -L "$container:/usr/lib/$(uname -m)-linux-gnu/libpq.so.5" "$directory/lib/libpq.so.5"

version="$(LD_LIBRARY_PATH="$directory/lib" "$directory/psql" --version 2>&1)" && [[ "$version" == "psql (PostgreSQL) $major."* ]] ||
    die "the image's psql does not run on this host, so install the distribution's postgresql-client: $version"
printf '%s\n' "$version" >&2
printf 'export MONITOR_PG_TAIL_REAL_PSQL=%q\n' "$directory/psql"
printf 'export LD_LIBRARY_PATH=%q\n' "$directory/lib"
