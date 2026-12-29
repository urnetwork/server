#!/bin/bash
# The worker's main process, in one throwaway container with no network. It starts private stores on tmpfs, then runs
# /work/run.sh as the unprivileged worker. Everything worth keeping goes to /receipts, which outlives the processes:
# the driver copies it out after the container stops, however it stopped.
set -uo pipefail

SECONDS=0
mkdir -p /receipts/stores
chown worker:worker /receipts
chown -R worker:worker /work

# A case that bounds a program by a cgroup has the worker run in a unit's, delegated as systemd delegates a daemon's
# (needs.tsv). A group whose children have controllers holds no process of its own, so all of them move into the unit, and
# this comes first, while nothing here starts another.
if [[ -f /binaries/cgroup/unit ]]; then
    unit=/sys/fs/cgroup/$(< /binaries/cgroup/unit)
    mkdir -p "$unit/daemon" || exit 68
    # read whole before the first moves: the list shifts under a reader as its entries leave
    mapfile -t pids < /sys/fs/cgroup/cgroup.procs
    for pid in "${pids[@]}"; do
        echo "$pid" > "$unit/daemon/cgroup.procs" || exit 68
    done
    echo '+cpu +memory' > /sys/fs/cgroup/cgroup.subtree_control || exit 68
    chown worker:worker "$unit" "$unit"/cgroup.{procs,subtree_control,threads} "$unit/daemon/cgroup.procs" &&
        python3 -c 'import os, sys; os.setxattr(sys.argv[1], "user.delegate", b"1")' "$unit" || exit 68
fi

# The kernel lists its tunnel devices in every namespace. They are down, and only loopback may be up.
if [[ "$(ip -o link show up | awk -F': ' '{print $2}')" != lo || -n "$(ip route show; ip -6 route show)" ]]; then
    printf 'worker: expected a network namespace with loopback alone and no routes\n'
    ip -o link show up; ip route show; ip -6 route show
    exit 65
fi
cat /work/hosts > /etc/hosts

runner=
stopped=0
stop_runner() {
    stopped=1
    if [[ -n "$runner" ]]; then
        kill -TERM "$runner" 2>/dev/null || :
    fi
}
trap stop_runner HUP INT TERM

# An address beyond loopback, for a case with a second machine on the LAN (needs.tsv). No route leads off this machine.
for address in /binaries/lan-address/*; do
    if [[ -f "$address" ]]; then
        ip addr add "$(< "$address")/32" dev lo || exit 66
    fi
done

# A case that answers this computer's unlock is asked for the account's password, which is made for this campaign.
# Its shard holds such cases alone (needs.tsv, unlock.sh).
if [[ -f /binaries/unlock/password ]]; then
    bash /binaries/unlock/unlock.sh /binaries/unlock /receipts/unlock.log < /binaries/unlock/password || exit 69
fi

set -a
. /work/stores.env
set +a
mkdir -p /data/pg /data/redis /data/drives/drive{1..8}
chown postgres:postgres /data/pg
chmod 700 /data/pg
export PGDATA=/data/pg/data POSTGRES_INITDB_ARGS=--locale=en_US.UTF-8
cp /work/src/server/local/postgres/initdb/* /docker-entrypoint-initdb.d/
docker-entrypoint.sh postgres -p 55432 -c max_connections=1024 -c shared_buffers=256MB -c track_activity_query_size=16kB \
    -c listen_addresses=127.0.0.1 >/receipts/stores/postgres.log 2>&1 &
(cd /data/redis && exec /opt/redis/ld.so --library-path /opt/redis/lib /opt/redis/redis-server --port 56379 --bind 127.0.0.1 \
    --maxclients 32768 --save '' --appendonly no) >/receipts/stores/redis.log 2>&1 &
MINIO_STORAGE_CLASS_STANDARD=EC:4 MINIO_SCANNER_SPEED=slow MINIO_BROWSER=off \
    /opt/minio server '/data/drives/drive{1...8}' --address 127.0.0.1:59000 >/receipts/stores/minio.log 2>&1 &

ready=0
for (( attempt = 0; attempt < 480 && stopped == 0; attempt++ )); do
    if grep -q 'PostgreSQL init process complete' /receipts/stores/postgres.log && pg_isready -q -h 127.0.0.1 -p 55432 &&
        redis-cli -p 56379 ping 2>/dev/null | grep -q PONG &&
        curl -fsS -o /dev/null http://127.0.0.1:59000/minio/health/cluster 2>/dev/null; then
        ready=1
        break
    fi
    sleep 0.25
done
if (( stopped )); then
    exit 143
fi
if (( ! ready )); then
    printf 'worker: the private stores did not start\n'
    tail -n 20 /receipts/stores/*.log
    exit 91
fi

printf 'worker: the private stores were ready after %d seconds\n' "$SECONDS"

# A case that runs `ur tun` makes a tunnel device in this container's own network (needs.tsv).
rights=(--inh-caps=-all)
if [[ -f /binaries/tun/device ]]; then
    chmod 666 "$(< /binaries/tun/device)" || exit 67
    rights=(--inh-caps=-all,+net_admin --ambient-caps=-all,+net_admin)
fi

env -i PATH="$PATH" HOME=/home/worker LANG=C.UTF-8 setpriv --reuid=worker --regid=worker --init-groups "${rights[@]}" \
    bash /work/run.sh &
runner=$!
if (( stopped )); then
    stop_runner
fi
status=0
wait "$runner" || status=$?
# A trapped signal interrupts wait before the runner has written its receipts.
while kill -0 "$runner" 2>/dev/null; do
    wait "$runner"
    status=$?
done

{
    printf 'exit %d\n' "$status"
    printf 'worker processes left: %d\n' "$(pgrep -u worker | wc -l)"
    ps -u worker -o pid,etime,args | tail -n +2 | cut -c1-200
    df -h /data /work | tail -n 2
    awk '{printf "memory peak %.2f GB\n", $1 / 1073741824}' /sys/fs/cgroup/memory.peak 2>/dev/null
} | tee /receipts/worker.txt
exit "$status"
