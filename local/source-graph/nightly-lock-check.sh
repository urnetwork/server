#!/usr/bin/env bash
# Every hand or hotfix build kit runs this first, with the running nightly's
# tag. The nightly builder builds each sibling's main head, not lock.yml, and
# tags each repository it versions v<release> on version commits whose subject
# is <release>. A kit that builds its siblings from a lock older than the
# running nightly rolls that nightly's sibling code back.
#
# usage: nightly-lock-check.sh v<release> [lock.yml] [siblings directory]
#
# The lock defaults to the one beside this script, and the siblings directory
# to the one that holds the server checkout. Each tagged sibling the lock pins
# must be at or past the head the nightly built: its tag's commit less the
# version commits. gVisor is not checked: the builder builds its go branch
# with no version commit or tag. Reads only what the repositories hold and
# never fetches. Exits 0 when no sibling is behind, 1 when one is, and 2 when
# it cannot tell.
set -u

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tag="${1:-}"
lock="${2:-$here/lock.yml}"
siblings="${3:-$here/../../..}"

if [[ ! "$tag" =~ ^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}-[0-9]+$ ]]; then
    echo "usage: $0 v<release> [lock.yml] [siblings directory]: '$tag' is not a builder release tag" >&2
    exit 2
fi
version="${tag#v}"
export GIT_NO_LAZY_FETCH=1 GIT_TERMINAL_PROMPT=0 GIT_OPTIONAL_LOCKS=0

pins="$(awk '/^ *path:/ {path = $2} /^ *ref:/ {print path, $2}' "$lock")" || exit 2
if [[ -z "$pins" ]]; then
    echo "$lock pins no siblings" >&2
    exit 2
fi

behind=0
unknown=0
while read -r path ref; do
    if [[ "$path" == gvisor ]]; then
        echo "gvisor ${ref:0:10}: not checked, the builder does not tag it"
        continue
    fi
    if [[ ! "$ref" =~ ^[0-9a-f]{40}$ ]]; then
        echo "the source lock pins $path at '$ref', not a complete commit" >&2
        unknown=1
        continue
    fi
    repository="$siblings/$path"
    commit="$(git -C "$repository" rev-parse --verify --quiet "refs/tags/$tag^{commit}" 2>/dev/null)"
    if [[ -z "$commit" ]]; then
        echo "$repository does not hold the builder's tag $tag; fetch its tags there, as this check never fetches" >&2
        unknown=1
        continue
    fi
    # the version commits' first parents back to the head the nightly built
    while [[ "$(git -C "$repository" log -1 --format=%s "$commit")" == "$version" ]]; do
        commit="$(git -C "$repository" rev-parse --verify --quiet "$commit^1")"
        if [[ -z "$commit" ]]; then
            echo "$repository: a version commit of $tag has no parent" >&2
            unknown=1
            continue 2
        fi
    done
    git -C "$repository" merge-base --is-ancestor "$commit" "$ref" 2>/dev/null
    case $? in
    0)
        echo "$path ${ref:0:10}: at or past ${commit:0:10}, the head $tag built"
        ;;
    1)
        echo "the source lock pins $path ${ref:0:10}, which lacks ${commit:0:10}, the $path head the nightly $tag built; bump local/source-graph/lock.yml to it or later" >&2
        behind=1
        ;;
    *)
        echo "$repository does not hold the locked $path commit $ref; fetch it there, as this check never fetches" >&2
        unknown=1
        ;;
    esac
done <<<"$pins"

if ((behind)); then
    exit 1
fi
if ((unknown)); then
    exit 2
fi
exit 0
