#!/usr/bin/env bash
# Starts a PostgreSQL and a Redis for server tests alone, beside the local
# environment (../run-local.sh), which it neither needs nor touches. They have
# that environment's images, settings and initdb script, plus fsync=off and
# full_page_writes=off: tests write faster, and a crash of the machine can leave
# the database unreadable. Nothing worth keeping belongs in it.
#
# Usage: up.sh DIR    (down.sh DIR removes the pair and DIR)
#   DIR  an absolute path outside the server checkout, new or an empty
#        `mktemp -d`. It holds the pair's owner token and its private test
#        resources, made by the release gate's generator in the sn checkout
#        beside the server.
#
# Then WARP_TEST_ENV_THROWAWAY_SERVICES=DIR has test-env.sh run tests on it.
# Both images must be on the machine already; nothing is pulled.

set -o errexit -o nounset -o pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd -P)"
source "$script_dir/lib.sh"
server_dir="$(cd -- "$script_dir/../.." && pwd -P)"
sn_dir="$server_dir/../sn"
compose_file="$server_dir/local/docker-compose.yml"

die() {
    throwaway_error "$*"
    exit 1
}

# The image of a service of the local environment.
compose_image() {
    awk -v service="  $1:" '
        /^  [a-z]/ { inside = ($0 == service) }
        inside && /^    image: / { print $2 }' "$compose_file"
}

# The command of a service of the local environment, one argument a line.
compose_command() {
    awk -v service="  $1:" '
        /^  [a-z]/ { inside = ($0 == service) }
        /^    [a-z]/ { listed = (inside && $0 == "    command:") }
        listed && /^      - / {
            argument = substr($0, 9)
            if (argument ~ /^".*"$/) argument = substr(argument, 2, length(argument) - 2)
            print argument
        }' "$compose_file"
}

random_token() {
    od -An -N16 -tx1 /dev/urandom | tr -d ' \n'
}

# Runs one of the pair's containers: run_service SERVICE PORT PROGRAM DOCKER_ARGUMENT... -- EXTRA_ARGUMENT...
run_service() {
    local service="$1"
    local port="$2"
    local program="$3"
    local image
    local argument
    local docker_arguments=()
    local command_arguments=()
    shift 3
    image="$(compose_image "$service")"
    while [[ "$1" != -- ]]; do
        docker_arguments+=("$1")
        shift
    done
    shift
    while IFS= read -r argument; do
        command_arguments+=("$argument")
    done < <(compose_command "$service")
    [[ "${command_arguments[0]:-}" == "$program" ]] || die "no $program command for $service in $compose_file"
    docker run --detach --pull=never --restart=no \
        --name "urnetwork-throwaway-$owner-$service" \
        --label "$THROWAWAY_OWNER_LABEL=$owner" \
        --label "$THROWAWAY_SERVICE_LABEL=$service" \
        --publish "127.0.0.1::$port" \
        "${docker_arguments[@]}" "$image" "${command_arguments[@]}" "$@" >/dev/null
    throwaway_read_endpoint "$owner" "$service" "$port"
}

# Waits until a command in the service's container answers what is expected.
wait_service() {
    local service="$1"
    local expected="$2"
    local container="urnetwork-throwaway-$owner-$service"
    local deadline=$((SECONDS + 120))
    local answer
    shift 2
    until answer="$(docker exec "$container" "$@" 2>&1)" && [[ "$answer" == "$expected" ]]; do
        if (( SECONDS >= deadline )) || [[ "$(docker container inspect --format '{{.State.Running}}' "$container")" != true ]]; then
            docker logs --tail 40 "$container" >&2 || true
            die "$service did not get ready; its last answer: $answer"
        fi
        sleep 1
    done
}

[[ $# -eq 1 && "$1" == /* ]] || die "usage: up.sh DIR, an absolute path"
directory="$1"
[[ -d "$sn_dir/scripts/server-fixture" ]] || die "the test resource generator is missing: $sn_dir/scripts/server-fixture"
command -v go >/dev/null 2>&1 || die "go not found on PATH"
throwaway_require_local_docker
for service in postgres redis; do
    image="$(compose_image "$service")"
    [[ "$image" == "$service":* ]] || die "no single $service image in $compose_file: $image"
    docker image inspect "$image" >/dev/null 2>&1 || die "the image $image is not on this machine, and this script pulls none"
done

umask 077
if [[ -e "$directory" || -L "$directory" ]]; then
    [[ -d "$directory" && ! -L "$directory" && -O "$directory" && -z "$(ls -A -- "$directory")" ]] ||
        die "'$directory' is not an empty directory of yours; down.sh removes a pair"
else
    mkdir -- "$directory"
fi
directory="$(cd -- "$directory" && pwd -P)"

random_token >"$directory/owner"
throwaway_read_owner "$directory"
owner="$THROWAWAY_OWNER"
# From here a failure or an interrupt removes what was started.
trap 'throwaway_error "removing the unfinished pair"; throwaway_remove "$directory" "$owner"' EXIT
trap 'exit 130' HUP INT TERM

# The image runs the script as its postgres user, which a private checkout's
# modes would keep out.
mkdir -- "$directory/initdb"
cp -- "$server_dir/local/postgres/initdb/"*.sh "$directory/initdb/"
chmod 755 "$directory/initdb" "$directory/initdb/"*.sh

# A password of the pair's own, so that its clients are refused by every other
# PostgreSQL, whatever port they reach.
password="$(random_token)"
printf '%s\n' LANG=en_US.UTF-8 POSTGRES_INITDB_ARGS=--locale=en_US.UTF-8 \
    POSTGRES_USER=postgres "POSTGRES_PASSWORD=$(random_token)" POSTGRES_DB=postgres \
    APP_DB_USER=bringyour "APP_DB_PASSWORD=$password" APP_DB_NAME=bringyour >"$directory/postgres.env"

volume="urnetwork-throwaway-$owner-pgdata"
docker volume create --label "$THROWAWAY_OWNER_LABEL=$owner" "$volume" >/dev/null
run_service postgres 5432 postgres \
    --env-file "$directory/postgres.env" \
    --mount "type=volume,src=$volume,dst=/var/lib/postgresql" \
    --mount "type=bind,src=$directory/initdb,dst=/docker-entrypoint-initdb.d,readonly" \
    -- -c fsync=off -c full_page_writes=off
postgres_endpoint="$THROWAWAY_ENDPOINT"
run_service redis 6379 redis-server \
    --tmpfs /data:rw --ulimit nofile=65536:65536 \
    --sysctl net.core.somaxconn=65535 --sysctl net.ipv4.tcp_max_syn_backlog=65535 --
redis_endpoint="$THROWAWAY_ENDPOINT"

# The server listens on TCP only once initdb and its script are done.
wait_service postgres "off off" sh -c \
    'psql -h 127.0.0.1 -U "$APP_DB_USER" -d "$APP_DB_NAME" -Atqc "SELECT current_setting('\''fsync'\''), current_setting('\''full_page_writes'\'')" -F " "'
wait_service redis PONG redis-cli ping

fixture_root="$(cd -- "$sn_dir" && go run ./scripts/server-fixture --suite --parent "$directory" --server "$server_dir" \
    --postgres-authority "$postgres_endpoint" --redis-authority "$redis_endpoint" --path-only)"
[[ "$fixture_root" == "$directory"/server-fixture-* && -d "$fixture_root" ]] || die "unexpected test resources: $fixture_root"
printf 'authority: "%s"\nuser: bringyour\npassword: "%s"\ndb: bringyour\n' "$postgres_endpoint" "$password" \
    >"$fixture_root/vault/pg.yml"
cp -- "$fixture_root/vault/pg.yml" "$fixture_root/vault/pg_maintenance.yml"

trap - EXIT
printf 'up: PostgreSQL on %s and Redis on %s\n' "$postgres_endpoint" "$redis_endpoint"
printf 'test on it:  WARP_TEST_ENV_THROWAWAY_SERVICES=%q ./test.sh -run TestName\n' "$directory"
printf 'remove it:   %q %q\n' "$script_dir/down.sh" "$directory"
