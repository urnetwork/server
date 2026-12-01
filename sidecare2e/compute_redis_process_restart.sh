#!/usr/bin/env bash
# Run on the host with a fresh private fixture and its expected owner prefix.
# After supervisor-ready, launch the selector in its loopback-only namespace.
# Publish a copy of supervisor-ready as runner-finished after the test exits.
set -euo pipefail
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }
[[ $# == 2 ]] || fail "pass the owned ledger fixture directory and owner prefix"
fixture=$1
owner=$2
[[ "$owner" =~ ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$ ]] || fail "invalid fixture owner prefix"
[[ "$fixture" == /* && -d "$fixture" && ! -L "$fixture" &&
   $(realpath -e -- "$fixture") == "$fixture" &&
   $(stat -c '%u:%a' -- "$fixture") == "$(id -u):700" ]] || fail "the fixture directory is not canonical and private"
redis_image=sha256:becdda6c7f4b3fb42e42fd7f120bbf5c54c4caaaf16f26da24e4563d2c1f0576
signal_dir="$fixture/redis-restart"
docker=(env -u DOCKER_HOST -u DOCKER_CONTEXT docker --host unix:///var/run/docker.sock)

cid_of() {
  local path=$1 cid
  [[ -f "$path" && ! -L "$path" && $(stat -c '%u' "$path") == "$(id -u)" ]] ||
    fail "container id file is outside the owned fixture"
  cid=$(< "$path")
  [[ "$cid" =~ ^[0-9a-f]{64}$ ]] || fail "invalid container id"
  printf '%s\n' "$cid"
}
anchor=$(cid_of "$fixture/anchor.cid")
coordinator=$(cid_of "$fixture/redis.cid")
[[ "$anchor" != "$coordinator" ]] || fail "anchor and coordinator are the same container"
inspect() {
  "${docker[@]}" inspect --type container --format "$1" "$2"
}
ownership='{{.Id}} {{index .Config.Labels "urnetwork.sidecar-integration"}} {{.Name}} {{.HostConfig.NetworkMode}}'
check_ports() {
  local ports
  ports=$(inspect '{{json .HostConfig.PortBindings}}' "$1")
  [[ "$ports" == null || "$ports" == '{}' ]] || fail "the fixture publishes ports"
}
check_base() {
  [[ $(inspect "$ownership" "$anchor") == "$anchor $owner /$owner-net none" &&
     $(inspect "$ownership" "$coordinator") == "$coordinator $owner /$owner-redis container:$anchor" &&
     $(inspect '{{.Image}}' "$coordinator") == "$redis_image" ]] ||
    fail "the anchor and coordinator do not match the owned fixture"
  check_ports "$anchor"
  check_ports "$coordinator"
}
namespace_of() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]] || fail "invalid container process id"
  sudo -n readlink "/proc/$1/ns/net"
}
redis_cli() {
  "${docker[@]}" exec "$redis" redis-cli -h 127.0.0.1 -p 56401 --raw "$@"
}
read_run_id() {
  local run
  run=$("${docker[@]}" exec "$1" redis-cli -h 127.0.0.1 -p "$2" --raw INFO server |
    awk -F: '$1 == "run_id" { sub(/\r$/, "", $2); print $2 }')
  [[ "$run" =~ ^[0-9a-f]{40}$ ]] || return 1
  printf '%s\n' "$run"
}
signal() {
  local path
  path=$(mktemp "$signal_dir/.host-signal-XXXXXXXX")
  printf '%s\n' "$2" > "$path"
  ln -T -- "$path" "$signal_dir/$1"
  rm -- "$path"
}
wait_signal() {
  local name=$1 end=$((SECONDS + $2)) path
  local expected_size=$(( ${#namespace} + 1 ))
  path="$signal_dir/$name"
  while [[ ! -e "$path" && ! -L "$path" ]]; do
    [[ "$name" == runner-finished || ! -e "$signal_dir/runner-finished" ]] ||
      fail "the test exited before $name"
    (( SECONDS < end )) || fail "timed out waiting for $name"
    sleep .05
  done
  [[ -f "$path" && ! -L "$path" && $(stat -c '%u:%a:%s' "$path") == "$(id -u):600:$expected_size" &&
     $(< "$path") == "$namespace" ]] || fail "unexpected $name signal"
}

check_base
anchor_pid=$(inspect '{{.State.Pid}}' "$anchor")
namespace=$(namespace_of "$anchor_pid")
[[ "$namespace" =~ ^net:\[[0-9]+\]$ && "$namespace" != "$(readlink /proc/self/ns/net)" ]] ||
  fail "the fixture does not have an independent network namespace"
ns=(sudo -n nsenter -t "$anchor_pid" -n --)
[[ $("${ns[@]}" ip -o link show | wc -l) == 1 &&
   $("${ns[@]}" ip -br link show lo | awk '{ print $1 }') == lo &&
   -z $("${ns[@]}" ip -4 route show) && -z $("${ns[@]}" ip -6 route show default) ]] ||
  fail "the fixture is not isolated to loopback"
coordinator_pid=$(inspect '{{.State.Pid}}' "$coordinator")
[[ $(namespace_of "$coordinator_pid") == "$namespace" ]] || fail "the coordinator is outside the namespace"
coordinator_run=$(read_run_id "$coordinator" 56379)
check_coordinator() {
  check_base
  [[ $(inspect '{{.State.Pid}}' "$anchor") == "$anchor_pid" &&
     $(inspect '{{.State.Pid}}' "$coordinator") == "$coordinator_pid" &&
     $(read_run_id "$coordinator" 56379) == "$coordinator_run" ]] ||
    fail "the fixture anchor or coordinator process changed"
}

mkdir -m 700 -- "$signal_dir"
config="$signal_dir/ledger-redis.conf"
cidfile="$signal_dir/ledger-redis.cid"
cat > "$config" <<'EOF'
port 56401
bind 127.0.0.1
protected-mode yes
save ""
appendonly no
dir /tmp
cluster-enabled yes
cluster-port 56411
cluster-config-file /tmp/ledger-cluster-nodes.conf
cluster-announce-ip 127.0.0.1
EOF
# Docker reads --mount as CSV. Quote the source field as one value.
mount_source="source=$config"
mount_source="${mount_source//\"/\"\"}"
mount="type=bind,\"$mount_source\",target=/opt/fixture-ledger-redis.conf,readonly"
check_ledger_container() {
  local settings='{{.Image}} {{.HostConfig.Privileged}} {{.HostConfig.RestartPolicy.Name}} {{len .HostConfig.Binds}} {{len .HostConfig.Mounts}}'
  local mount_settings='{{range .HostConfig.Mounts}}{{.Type}} {{.Source}} {{.Target}} {{.ReadOnly}}{{end}}'
  [[ "$redis" != "$anchor" && "$redis" != "$coordinator" &&
     $(inspect "$ownership" "$redis") == "$redis $owner /$owner-ledger-redis container:$anchor" &&
     $(inspect "$settings" "$redis") == "$redis_image false no 0 1" &&
     $(inspect "$mount_settings" "$redis") == "bind $config /opt/fixture-ledger-redis.conf true" ]] ||
    fail "the Redis instance is outside the owned ledger fixture"
  check_ports "$redis"
}
cleanup() {
  local code=$?
  if [[ -e "$cidfile" ]]; then
    redis=$(cid_of "$cidfile")
    check_ledger_container
    "${docker[@]}" rm --force --volumes "$redis" >/dev/null
    [[ -z $("${docker[@]}" ps -aq --no-trunc --filter "name=^/$owner-ledger-redis$") ]] ||
      fail "the owned ledger Redis container remains"
    printf 'Removed owned ledger Redis %s\n' "$redis"
  fi
  return "$code"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

"${docker[@]}" run -d --pull never --name "$owner-ledger-redis" --cidfile "$cidfile" \
  --label "urnetwork.sidecar-integration=$owner" --network "container:$anchor" --user "$(id -u):$(id -g)" --restart no \
  --mount "$mount" "$redis_image" /opt/fixture-ledger-redis.conf >/dev/null
redis=$(cid_of "$cidfile")
check_ledger_container

wait_ledger() {
  local mode=$1 run cluster end=$((SECONDS + 12))
  while (( SECONDS < end )); do
    if run=$(read_run_id "$redis" 56401 2>/dev/null); then
      if [[ "$mode" == process ]]; then
        printf '%s\n' "$run"
        return
      fi
      cluster=$(redis_cli CLUSTER INFO | tr -d '\r')
      if [[ "$cluster" == "cluster_state:ok"$'\n'* ]]; then
        printf '%s\n' "$run"
        return
      fi
    fi
    sleep .05
  done
  fail "ledger Redis did not become ready"
}
check_ledger_process() {
  local pid=$1
  [[ $(namespace_of "$pid") == "$namespace" &&
     $(redis_cli CONFIG GET bind) == $'bind\n127.0.0.1' &&
     $(redis_cli CONFIG GET cluster-port) == $'cluster-port\n56411' &&
     $(redis_cli CONFIG GET save) == save &&
     $(redis_cli CONFIG GET appendonly) == $'appendonly\nno' ]] ||
    fail "ledger Redis is outside the loopback namespace or persistence is enabled"
}

wait_ledger process >/dev/null
[[ $(redis_cli CLUSTER ADDSLOTSRANGE 0 16383) == OK ]] || fail "ledger Redis did not assign all slots"
old_run=$(wait_ledger cluster)
old_pid=$(inspect '{{.State.Pid}}' "$redis")
check_ledger_process "$old_pid"
signal supervisor-ready "$namespace"
wait_signal armed 300

check_coordinator
check_ledger_container
[[ $(inspect '{{.State.Pid}}' "$redis") == "$old_pid" && $(read_run_id "$redis" 56401) == "$old_run" ]] ||
  fail "the ledger process changed before restart"
check_ledger_process "$old_pid"
"${docker[@]}" stop --time 5 "$redis" >/dev/null
[[ $(inspect '{{.State.Running}} {{.State.Pid}}' "$redis") == 'false 0' ]] || fail "ledger Redis never stopped"
signal stopped "$namespace $old_pid $old_run"
wait_signal observed-down 20

check_coordinator
check_ledger_container
"${docker[@]}" start "$redis" >/dev/null
new_run=$(wait_ledger cluster)
new_pid=$(inspect '{{.State.Pid}}' "$redis")
check_ledger_container
check_ledger_process "$new_pid"
[[ "$new_pid" != "$old_pid" && "$new_run" != "$old_run" && $(redis_cli DBSIZE) == 0 ]] ||
  fail "ledger Redis did not restart empty as a new process"
signal ready "$namespace $new_pid $new_run"
printf 'Ledger Redis %s in %s restarted from PID %s run %s to PID %s run %s\n' \
  "$redis" "$namespace" "$old_pid" "$old_run" "$new_pid" "$new_run"
wait_signal runner-finished 180
check_coordinator
printf 'Coordinator Redis %s kept PID %s run %s\n' "$coordinator" "$coordinator_pid" "$coordinator_run"
