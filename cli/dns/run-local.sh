#!/usr/bin/env bash

# Runs the dns API block against the local stack. Start ../../local/run-local.sh
# first and wait for 'Local environment is up': local-env.sh attests the
# launcher's endpoints, and without that attestation this WARP_ENV=local process
# refuses every PostgreSQL and Redis dial (test_env_dial_guard.go).
#
# The zone's edge role is no longer this binary's: dnsedge runs in connect's
# blocks, signing through each edge host's signer (owner decisions 808, 809).
# This binary releases no DNSKEY window until DNS-M5-19, so ../../local/run-local-dns.sh
# runs the API, the host's signer and an in-process edge on the launcher's alias
# with a local key set, and that edge answers.

export WARP_HOST="127.0.0.1"
export WARP_BLOCK="local"
export WARP_SERVICE="dns"
export WARP_VERSION="0.0.0-local"
export WARP_ENV="local"
export BRINGYOUR_POSTGRES_HOSTNAME="local-pg.bringyour.com"
export BRINGYOUR_REDIS_HOSTNAME="local-redis.bringyour.com"
source "$(dirname -- "${BASH_SOURCE[0]}")/../../local/local-env.sh" || exit 1
for arg in "$@"; do
    case "$arg" in
        --role=*|--role)
            echo "run-local.sh runs the API role alone; dnsedge runs in connect's blocks (../../local/run-local-dns.sh runs a local edge)" >&2
            exit 2 ;;
    esac
done
go run . --role=api "$@"
