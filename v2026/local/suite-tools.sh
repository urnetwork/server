#!/usr/bin/env bash
# Checks the programs that tests of the server suite start and fail without.
# test.sh runs it before the first test of a whole run, because the tests that
# need them come hours into one. It names everything that is missing at once and
# sets nothing: which psql the tests use is the caller's choice.
#
# Listed is what a machine that builds the server can lack. The basic utilities,
# Docker, NGINX and promtool are checked elsewhere (tests/run-all.sh,
# grafana/promtool.sh). See tests/RUN-ALL.md for how to get them.
#
# Usage: suite-tools.sh    (exit 69 when something is missing)

set -o nounset -o pipefail

missing=()

need() {
    command -v "$1" >/dev/null 2>&1 || missing+=("$1, for $2")
}

need rg "./monitor"
need shasum "./monitor"
need python3 "./monitor"
need timeout "./monitor"
need jq "./connect/sim-latency"
need perl "./connect/sim-latency"
case "$(uname -s)" in
    Linux)
        need flock "./connect/sim-latency"
        ;;
    Darwin)
        need gstat "the root package"
        need gsha256sum "the root package"
        ;;
esac

psql="${MONITOR_PG_TAIL_REAL_PSQL:-}"
if [[ "$psql" != /* || ! -f "$psql" || ! -x "$psql" ]]; then
    missing+=("a native psql, for ./monitor: MONITOR_PG_TAIL_REAL_PSQL must be the absolute path of one, and is '$psql'")
elif ! psql_version="$("$psql" --version 2>&1)" || [[ "$psql_version" != "psql (PostgreSQL) "* ]]; then
    missing+=("a native psql, for ./monitor: $psql --version answers '$psql_version'")
fi

[[ "${#missing[@]}" -gt 0 ]] || exit 0
echo "test.sh: refusing to start: tests of the suite fail without these programs:" >&2
printf '  %s\n' "${missing[@]}" >&2
exit 69
