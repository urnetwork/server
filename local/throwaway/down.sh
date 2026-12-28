#!/usr/bin/env bash
# Removes a pair that up.sh started: its two containers, its volume with the
# data, and its directory. Nothing without the pair's owner label is touched.
#
# Usage: down.sh DIR
#
# If DIR is lost, for example to macOS's cleaning of old temporary files, list
# what is left of every pair with
#   docker ps --all --filter label=urnetwork.throwaway.owner
#   docker volume ls --filter label=urnetwork.throwaway.owner

set -o errexit -o nounset -o pipefail

source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

if [[ $# -ne 1 ]]; then
    throwaway_error "usage: down.sh DIR"
    exit 1
fi
throwaway_read_owner "$1"
throwaway_require_local_docker
throwaway_remove "$1" "$THROWAWAY_OWNER"
printf 'down: %s\n' "$1"
