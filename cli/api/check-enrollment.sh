#!/bin/sh
# check-enrollment.sh <program>...: ends with an error unless every api program
# was built as enrollment.mk says, with the tag sidecar_stage2 for open and
# without it for closed. It reads the file and the programs, so neither a
# variable on make's command line nor a program built earlier passes for them.
set -eu
want=$(sed -nE 's/^API_ENROLLMENT := (open|closed)$/\1/p' "$(dirname "$0")/enrollment.mk")
case "$want" in
open | closed) ;;
*) echo "check-enrollment.sh: enrollment.mk needs one line \"API_ENROLLMENT := open\" or \"closed\"" >&2; exit 1 ;;
esac
[ $# -gt 0 ] || { echo "check-enrollment.sh: no program named" >&2; exit 1; }
for program in "$@"; do
	settings=$(go version -m "$program" | grep -E '^[[:space:]]+build[[:space:]]') || {
		echo "check-enrollment.sh: $program does not say how it was built" >&2
		exit 1
	}
	built=closed
	if printf '%s\n' "$settings" | grep -Eq '[[:space:]]-tags=([^[:space:]]*,)?sidecar_stage2(,|$)'; then
		built=open
	fi
	if [ "$built" != "$want" ]; then
		echo "check-enrollment.sh: $program was built with enrollment $built, but enrollment.mk says $want" >&2
		exit 1
	fi
done
