#!/bin/sh
# codesign on a test's computer laid out as a Mac: a bundle verifies for URnetwork's Developer ID team while it holds
# the files it was signed with, which /usr/lib/computer/signed lists, no more and no fewer.
if [ "$#" != 4 ] || [ "$1 $2" != "--verify --strict" ] ||
    [ "$3" != '-R=anchor apple generic and certificate leaf[subject.OU] = "6BGU69Q742"' ]; then
    echo "this computer's codesign has no $*" >&2
    exit 64
fi
cd "$4" || exit 1
find . -type f -exec sha256sum {} + | LC_ALL=C sort -k 2 | cmp -s - /usr/lib/computer/signed ||
    { echo "$4: a sealed resource is missing or invalid" >&2; exit 1; }
