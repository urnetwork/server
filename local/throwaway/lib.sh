# Shared helpers of the throwaway test services. Sourced by up.sh, down.sh and
# the server's test-env.sh and test.sh, so it sets no shell option and names
# everything throwaway_*. Bash 3.2 compatible (macOS).
#
# A pair is one PostgreSQL container with its volume and one Redis container.
# up.sh writes a random owner token to the pair's directory and puts it on each
# of the three as a label. Every lookup goes by that label, never by a port or
# a name, so nothing else on the machine can be taken for a member of the pair.

THROWAWAY_OWNER_LABEL=urnetwork.throwaway.owner
THROWAWAY_SERVICE_LABEL=urnetwork.throwaway.service

throwaway_error() {
    printf 'throwaway test services: %s\n' "$*" >&2
}

# The containers publish on 127.0.0.1 of the machine that runs them. Under a
# remote Docker the same address and port here would be some other service.
throwaway_require_local_docker() {
    local endpoint
    if ! command -v docker >/dev/null 2>&1; then
        throwaway_error "docker not found on PATH"
        return 1
    fi
    if ! endpoint="$(docker context inspect --format '{{.Endpoints.docker.Host}}')" || [[ "$endpoint" != unix://* ]]; then
        throwaway_error "Docker must run on this machine; its endpoint is '$endpoint'"
        return 1
    fi
    if ! docker info >/dev/null 2>&1; then
        throwaway_error "the Docker daemon is not running or is not accessible"
        return 1
    fi
}

# Sets THROWAWAY_OWNER to the token of the pair in the directory.
throwaway_read_owner() {
    local directory="$1"
    THROWAWAY_OWNER=""
    if [[ "$directory" != /* || ! -d "$directory" || -L "$directory" || ! -O "$directory" ||
          ! -f "$directory/owner" || -L "$directory/owner" || ! -O "$directory/owner" ]]; then
        throwaway_error "'$directory' is not the absolute path of a pair's directory (local/throwaway/up.sh)"
        return 1
    fi
    THROWAWAY_OWNER="$(< "$directory/owner")"
    if [[ ! "$THROWAWAY_OWNER" =~ ^[0-9a-f]{32}$ ]]; then
        throwaway_error "'$directory/owner' holds no owner token"
        return 1
    fi
}

# Sets THROWAWAY_ENDPOINT to where Docker publishes the owner's running
# service. The port comes from Docker each time: a recorded one could since
# have gone to another service.
throwaway_read_endpoint() {
    local owner="$1"
    local service="$2"
    local port="$3"
    local container_id
    local state
    local running_on_loopback='^true (127\.0\.0\.1:[1-9][0-9]{0,4})$'
    THROWAWAY_ENDPOINT=""
    container_id="$(docker container ls --all --no-trunc --quiet \
        --filter "label=$THROWAWAY_OWNER_LABEL=$owner" \
        --filter "label=$THROWAWAY_SERVICE_LABEL=$service")" || return 1
    if [[ ! "$container_id" =~ ^[0-9a-f]{64}$ ]]; then
        throwaway_error "the pair has no $service container"
        return 1
    fi
    state="$(docker container inspect --format \
        "{{.State.Running}}{{range (index .NetworkSettings.Ports \"$port/tcp\")}} {{.HostIp}}:{{.HostPort}}{{end}}" \
        "$container_id")" || return 1
    if [[ ! "$state" =~ $running_on_loopback ]]; then
        throwaway_error "the pair's $service container is not running on one 127.0.0.1 port: $state"
        return 1
    fi
    THROWAWAY_ENDPOINT="${BASH_REMATCH[1]}"
}

# Sets THROWAWAY_ADMIN_URL to the pair's PostgreSQL as its administrator, who
# creates roles and databases. The password in it is the one up.sh left in the
# directory's private postgres.env: export the URL to the one command that needs
# it, and put it on no command line.
throwaway_read_admin_url() {
    local directory="$1"
    local password
    THROWAWAY_ADMIN_URL=""
    throwaway_read_owner "$directory" || return $?
    password="$(sed -n 's/^POSTGRES_PASSWORD=//p' "$directory/postgres.env")" || return 1
    if [[ ! "$password" =~ ^[0-9a-f]{32}$ ]]; then
        throwaway_error "'$directory/postgres.env' holds no administrator password"
        return 1
    fi
    throwaway_read_endpoint "$THROWAWAY_OWNER" postgres 5432 || return $?
    THROWAWAY_ADMIN_URL="postgres://postgres:$password@$THROWAWAY_ENDPOINT/postgres?sslmode=disable"
}

# Removes the owner's containers and volume, then what up.sh wrote to the
# directory, and the directory. While Docker still has a part of the pair the
# owner token stays, so that down.sh can run again.
throwaway_remove() {
    local directory="$1"
    local owner="$2"
    local id
    local remaining
    for id in $(docker container ls --all --no-trunc --quiet --filter "label=$THROWAWAY_OWNER_LABEL=$owner"); do
        docker container rm --force --volumes "$id" >/dev/null || return 1
    done
    for id in $(docker volume ls --quiet --filter "label=$THROWAWAY_OWNER_LABEL=$owner"); do
        docker volume rm "$id" >/dev/null || return 1
    done
    remaining="$(docker container ls --all --quiet --filter "label=$THROWAWAY_OWNER_LABEL=$owner" &&
        docker volume ls --quiet --filter "label=$THROWAWAY_OWNER_LABEL=$owner")" || return 1
    if [[ -n "$remaining" ]]; then
        throwaway_error "Docker still lists parts of the pair: $remaining"
        return 1
    fi
    rm -rf -- "${directory:?}/initdb" "${directory:?}"/server-fixture-* || return 1
    rm -f -- "$directory/postgres.env" "$directory/owner" || return 1
    rmdir -- "$directory"
}
