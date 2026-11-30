#!/usr/bin/env bash

# Runs the search signer's block against the local stack. Start ../../local/run-local.sh
# first and wait for 'Local environment is up': local-env.sh attests the launcher's
# endpoints, and without that attestation this WARP_ENV=local process refuses
# every Postgres and Redis dial (test_env_dial_guard.go).
#
# The block reads its own vault files from the local vault: searchsigner-keys.yml,
# searchsigner-server.yml (the listener's certificate, key and the broker's CA) and
# searchsigner-base.yml, and, where the local vault holds them, pg-searchsigner.yml and
# redis-searchsigner.yml, its own database and Redis, which server's pools read in place
# of pg.yml and redis.yml. It serves /status on --port and stays not ready, saying why in
# its log, until this binary links MG-S1 (the sidecar_pending tag, which local-env.sh's
# GOFLAGS sets) and its database is at MG-S1's head:
#
#     WARP_SERVICE=searchsigner go run ../../sidecarctl searchsigner migrate local
#
# The signer refuses a Redis that keeps snapshots or an append-only file, and signs
# nothing unless config/local/searchsigner.yml sets signing_enabled (D-CPHASE-9) and a
# verified compute policy's search line names its keys, which no block wires yet.

export WARP_HOST="127.0.0.1"
export WARP_BLOCK="local"
export WARP_SERVICE="searchsigner"
export WARP_VERSION="0.0.0-local"
export WARP_ENV="local"
export BRINGYOUR_POSTGRES_HOSTNAME="local-pg.bringyour.com"
export BRINGYOUR_REDIS_HOSTNAME="local-redis.bringyour.com"
source "$(dirname -- "${BASH_SOURCE[0]}")/../../local/local-env.sh" || exit 1
go run . "$@"
