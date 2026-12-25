#!/usr/bin/env bash
# BOUNCE-1's stock mail server: TestE2eUserBounce1 with a real Postfix sending to the addresses it deletes
# (user_mail_burner_bounce_test.go). For the private test stack alone: everything runs in the network namespace of
# PRIVATE_NETWORK_PID, refused unless it holds loopback only and no route, so no mail and no question can leave it.
#
# Postfix (3.6 or later) asks a caching unbound on 127.0.0.1:53, as a mail server does, and unbound asks the test's own
# dns edge for the test's root and nothing else. Both run on settings of their own in a new directory, never the
# machine's, and end with the run. The test and the servers share files alone: the test writes edge (the root, the
# edge's address and its port) and send/<name> (a recipient), and this writes ready and Postfix's mail.log.
set -euo pipefail

if [[ $# != 3 || ! $1 =~ ^[1-9][0-9]+$ || $EUID == 0 ]]; then
    printf '%s\n' 'bounce1-private.sh PRIVATE_NETWORK_PID FIXTURE_ENV TEST_BINARY' >&2
    exit 64
fi
sidecare2e=$(cd -- "$(dirname -- "$0")" && pwd -P)
server=$(dirname -- "$sidecare2e")
namespace_pid=$1
fixture_env=$(realpath -e -- "$2")
test_binary=$(realpath -e -- "$3")
[[ -f "$fixture_env" && -f "$test_binary" && -x "$test_binary" ]]
receipt=$(mktemp -d "${TMPDIR:-/tmp}/bounce1-replay.XXXXXXXX")
sha256sum -- "$test_binary" > "$receipt/inputs.sha256"
mkdir -- "$receipt/share" "$receipt/share/send"
# Postfix's own users cross the directory to their queue
chmod 0711 "$receipt"
printf 'BOUNCE-1 logs in %s\n' "$receipt"

status=0
sudo -n nsenter --target "$namespace_pid" --net -- unshare --mount --propagation private bash -se -- \
    "$receipt" "$server" "$fixture_env" "$test_binary" "$(id -un)" <<'PRIVATE' > "$receipt/run.log" 2>&1 || status=$?
set -euo pipefail
receipt=$1
share="$receipt/share"
links=$(ip -o link show | awk -F': ' '{print $2}')
ipv4_routes=$(ip -4 route show)
ipv6_routes=$(ip -6 route show)
if [[ "$links" != lo || -n "$ipv4_routes" || -n "$ipv6_routes" ]]; then
    printf '%s\n' 'BOUNCE-1 requires a loopback-only network namespace with no routes' >&2
    exit 65
fi
for command in postfix postconf sendmail unbound; do
    command -v "$command" > /dev/null || { printf 'BOUNCE-1 requires %s\n' "$command" >&2; exit 69; }
done
printf 'postfix %s\n' "$(postconf -d -h mail_version)"

mta="$receipt/mta"
mkdir -- "$mta" "$mta/etc" "$mta/queue" "$mta/data"
chown -- postfix "$mta/data"
# made here, so the test may read what Postfix writes
install -m 0644 /dev/null "$share/mail.log"
printf 'nameserver 127.0.0.1\n' > "$mta/resolv.conf"
mount --bind "$mta/resolv.conf" /etc/resolv.conf

cat > "$mta/etc/main.cf" <<MAIN
compatibility_level = 3.6
queue_directory = $mta/queue
data_directory = $mta/data
maillog_file = $share/mail.log
maillog_file_prefixes = $share
inet_interfaces = loopback-only
myhostname = mta.sender.example
mydomain = sender.example
mydestination = \$myhostname
local_transport = discard
alias_maps =
alias_database =
smtp_tls_security_level = may
queue_run_delay = 30s
minimal_backoff_time = 30s
maximal_backoff_time = 30s
MAIN
cat > "$mta/etc/master.cf" <<'MASTER'
pickup    unix  n - n 60 1 pickup
cleanup   unix  n - n -  0 cleanup
qmgr      unix  n - n 30 1 qmgr
tlsmgr    unix  - - n 1000? 1 tlsmgr
rewrite   unix  - - n -  - trivial-rewrite
bounce    unix  - - n -  0 bounce
defer     unix  - - n -  0 bounce
trace     unix  - - n -  0 bounce
verify    unix  - - n -  1 verify
flush     unix  n - n 1000? 0 flush
proxymap  unix  - - n -  - proxymap
smtp      unix  - - n -  - smtp
error     unix  - - n -  - error
retry     unix  - - n -  - error
discard   unix  - - n -  - discard
anvil     unix  - - n -  1 anvil
scache    unix  - - n -  1 scache
postlog   unix-dgram n - n - 1 postlogd
MASTER

# waits for the test's edge, starts the two servers, then hands Postfix each message the test asks for
serve() {
    local root host port request recipient
    until [[ -f "$share/edge" ]]; do sleep 0.2; done
    read -r root host port < "$share/edge"
    cat > "$mta/unbound.conf" <<UNBOUND
server:
    interface: 127.0.0.1
    port: 53
    do-daemonize: no
    chroot: ""
    username: ""
    directory: "$mta"
    pidfile: ""
    use-syslog: no
    module-config: "iterator"
    access-control: 127.0.0.0/8 allow
    do-not-query-localhost: no
remote-control:
    control-enable: no
stub-zone:
    name: "$root"
    stub-addr: $host@$port
UNBOUND
    unbound -d -c "$mta/unbound.conf" &
    printf '%s\n' "$!" > "$mta/unbound.pid"
    postfix -c "$mta/etc" start
    touch -- "$share/ready"
    while :; do
        for request in "$share"/send/*; do
            [[ -f "$request" && "$request" != *.part ]] || continue
            read -r recipient < "$request"
            rm -- "$request"
            printf 'Subject: BOUNCE-1\n\nA message to an address that was deleted.\n' |
                sendmail -C "$mta/etc" -f postmaster@mta.sender.example -- "$recipient"
        done
        sleep 0.2
    done
}
serve &
serve_pid=$!
finish() {
    kill "$serve_pid" 2> /dev/null || true
    postfix -c "$mta/etc" stop 2> /dev/null || true
    if [[ -f "$mta/unbound.pid" ]]; then kill "$(< "$mta/unbound.pid")" 2> /dev/null || true; fi
}
trap finish EXIT

runuser -u "$5" -- bash -se -- "$2" "$3" "$4" "$share" <<'RUN'
set -eo pipefail
cd "$1"
source "$2"
source ./test-env.sh
export UR_BOUNCE1_DIR="$4" WARP_TEST_ENV_FAIL_FAST=1
cd sidecare2e
exec timeout 16m "$3" -test.v -test.parallel=1 -test.count=1 -test.timeout=930s -test.run '^TestE2eUserBounce1$'
RUN
PRIVATE
printf '%s\n' "$status" > "$receipt/launcher.exit"
if ((status != 0)); then exit "$status"; fi
sha256sum --quiet -c "$receipt/inputs.sha256"
awk '
    /^=== RUN[[:space:]]+TestE2eUserBounce1$/ { starts++ }
    /^--- PASS: TestE2eUserBounce1 \([0-9.]+s\)$/ { passes++ }
    /--- SKIP:/ { skips++ }
    /Mail to a deleted address bounced after / { bounces++ }
    END {
        printf "BOUNCE-1 RUN=%d PASS=%d SKIP=%d bounces=%d\n", starts, passes, skips, bounces
        exit !(starts == 1 && passes == 1 && skips == 0 && bounces == 2)
    }
' "$receipt/run.log" | tee "$receipt/verification.log"
