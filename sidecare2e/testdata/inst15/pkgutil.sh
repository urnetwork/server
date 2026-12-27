#!/bin/sh
# pkgutil on a test's computer laid out as a Mac: a package's receipt is the list of the files it installed.
receipt=/var/db/receipts/${2:-none}.files
case "${1:-}" in
    --files|--forget) ;;
    *) echo "this computer's pkgutil has no $*" >&2; exit 64 ;;
esac
[ -f "$receipt" ] || { echo "No receipt for '${2:-}' found at '/'." >&2; exit 1; }
if [ "$1" = --files ]; then
    cat "$receipt"
else
    rm "$receipt" && echo "Forgot package '$2' on '/'."
fi
