#!/bin/bash
# Lets ur ask the person of a throwaway container for their password, as it does on a computer:
#
#   unlock.sh FOLDER LOG < PASSWORD
#
# as root, once, before the tests' own user starts. The account `worker` gets the password, which is made for one run;
# ur's root helper goes where the packages put it; and since the image has neither a system bus nor polkit,
# Sidecar's stand-ins for both and for polkit's terminal agent run (sidecartest/computer's SystemBus). FOLDER holds
# ur-unlock and unlockstand, and network.ur.unlock.policy and network.ur.Unlock1.service of Sidecar's cli/ur-unlock. LOG
# takes what the stand-ins say: who was asked what and whether it passed, never a password.
#
# It changes an account, so it refuses a machine that is no container, and one that has a real bus or polkit.
set -euo pipefail

folder=$1 log=$2
if [[ $EUID != 0 || ! -f /.dockerenv ]]; then
    printf 'unlock.sh: only as root in a container\n' >&2
    exit 64
fi
for real in /run/dbus/system_bus_socket /usr/bin/pkttyagent /usr/bin/pkcheck; do
    if [[ -e $real ]]; then
        printf 'unlock.sh: %s is here already\n' "$real" >&2
        exit 65
    fi
done
IFS= read -r password || [[ -n "$password" ]]
printf 'worker:%s\n' "$password" | chpasswd

umask 022
install -D -m 755 "$folder/ur-unlock" /usr/lib/urnetwork/ur-unlock
install -D -m 755 "$folder/unlockstand" /usr/bin/pkttyagent
install -D -m 755 "$folder/unlockstand" /usr/lib/urnetwork/unlockstand
install -D -m 644 "$folder/network.ur.unlock.policy" /usr/share/polkit-1/actions/network.ur.unlock.policy
install -D -m 644 "$folder/network.ur.Unlock1.service" /usr/share/dbus-1/system-services/network.ur.Unlock1.service
install -d -m 755 /run/dbus
env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin /usr/lib/urnetwork/unlockstand serve </dev/null >"$log" 2>&1 &
for (( attempt = 0; attempt < 100; attempt++ )); do
    if [[ -S /run/dbus/system_bus_socket ]]; then
        exit 0
    fi
    sleep 0.1
done
printf 'unlock.sh: the bus did not start\n' >&2
exit 66
