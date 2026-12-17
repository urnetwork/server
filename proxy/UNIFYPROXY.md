# UNIFYPROXY: run the proxy on the edges, beside lb_alt (2026-11-30)

This plan moves the proxy service from crisp and fireside to the five edge hosts: edge-0, edge-1,
edge-3, edge-4 and edge-7. There it runs alongside connect's lb_alt fronts, and each process gets
far more memory than crisp and fireside can give it. The routers in front of the edges have to open
the proxy's ports, but most of them aren't managed by
`xops/main/ansible/run-routers.sh` yet. So the plan also brings every Main router under that
script.

It draws on read-only work on 2026-11-29 and 11-30:
- warp 5c77a27, server 8eeb5dbf8 and xops f15edf8;
- Main's services.yml;
- the edges' routing tables, CPUs and memory.

Nothing was changed in production.

Marks: **[M]** measured on Main (read-only); **[C]** read in code; **[I]** inferred. Times are
UTC. Paths are repo-relative (`warp/…`, `server/…`, `xops/…`).

## Summary

- **Approach: keep the proxy's warpctl units and run them behind one lb_alt interface on each edge
  [C].**
  - Each lb_alt interface's lb unit already maintains the routing the proxy needs. It runs the same
    code a transparent interface's unit runs.
  - The proxy's port forwarding (DNAT), connect's split and the packet marks don't overlap.
  - Neither the proxy nor lb_alt changes at runtime.
- **The work is in config generation [C].**
  - warpctl needs:
    - a per-host placement setting;
    - router config for the chosen interface;
    - DNS for each edge's proxy names;
    - one deploy-polling change.
  - The monitor has to accept a proxy host that has no transparent interface.
- **Memory: about 300 GB per edge [M].**
  - The edges have 755–1007 GB of RAM, with 572–903 GB available.
  - Ten blocks, each capped at 28 GiB with a 24 GiB Go limit, fit in 300 GB even if every block
    reaches its cap.
  - That needs a per-host `memory_limit` in warpctl (it is service-wide today), plus `go_memory_limit`
    entries in the existing `proxy_sizing.yml`.
- **Routers: all ten end up managed by run-routers.sh.**
  - Today only 5-a is converged.
  - 5-8 and 5-9 haven't had a first run.
  - edge-0's and edge-1's six routers are legacy: their interfaces have no router attachment yet.
    Their move to the addressing convention is already planned in `warp/warpctl/VYOS.md` §4 and
    declared in services.yml.
  - 5-1 has 190 changes held for review.
- **Order:**
  1. warpctl and monitor changes, released everywhere before any vault change uses them.
  2. The router in front of each edge.
  3. The proxy, one edge at a time, starting with edge-7.
  4. crisp and fireside retire last, if the owner agrees.

## 1. Goal

- Every edge runs the proxy's ten blocks, each with far more memory than crisp and fireside allow.
  How lb_alt fronts the edges doesn't change.
- New proxy clients go to the edges. crisp and fireside stop taking new clients and can retire as
  proxy hosts.
- Every router warpctl lists (`warpctl vyos hosts main`) is deployed from services.yml by
  run-routers.sh, and `run-routers.sh --check` reports no changes for any of them.

## 2. Today

### 2.1 The proxy [C][M]

- **Placement.**
  - The proxy is pinned to crisp and fireside (`hosts`), which run only grafana and the proxy
    (`host_services`).
  - Each host runs all ten blocks, g1–g10, for 20 processes in all.
  - Service settings:
    - `cores: 4`;
    - `memory_limit: 10GiB`;
    - a 6500 MiB Go limit in `env_vars`, per the comment above it;
    - `cap_net_admin`, so the proxy can mark its sockets.
- **Ports.**
  - Service port 80 serves status. 8080–8084 are the client ports (`server/proxy/server.go:182`).
  - `public_ports` names them: 8080 socks, 8081 http, 8082 https, 8083 api, 8084 wg.
  - Service port blocks are the same on every host (`warp/warpctl/config.go:3051`), so each block's
    external ports are the same everywhere too.
- **Interfaces.**
  - crisp and fireside each have one transparent ("direct lb") interface, eno1np0.
  - For a transparent interface, warpctl generates `<service>-<iface>` units for every service on
    the host. They carry `--rttable`, `--dockernet`, `--transparent=true` and `--fwmark`
    (`warp/warpctl/config.go:3322`).
- **Listening and egress.**
  - A proxy block listens on its docker network address, at its allocated internal ports
    (`server/env.go:522`).
  - Its WireGuard path marks sockets with `WARP_FWMARK`, the interface's routing table number
    (`server/proxy/server.go:956`).
- **Ingress.**
  - warpctl's per-block chain forwards each allocated external port, on any local address, to the
    block's address and internal port (`warp/warpctl/run.go:1349`, `:2927`).
  - The router in front opens the external ports listed in `public_ports`. Router config does this
    only for transparent interfaces (`warp/warpctl/vyos.go:309`).
- **Clients.**
  - Whatever creates a proxy client picks a host at random from the `hosts` map in the vault's
    `proxy.yml` (host → block → service → port), then picks a block at random.
  - It hands out these endpoints (`server/model/network_client_proxy_model.go:703-790`):
    - `socks5h://<host>:<port>`;
    - `http://<host>:<port>`;
    - `https://<signed id>.<host>:<port>`;
    - `https://api.<host>:<port>`;
    - a WireGuard endpoint, `<host>:<port>`;
    - for a proxy without WireGuard, OpenVPN profiles for `<host>` and the block's OpenVPN port,
      UDP or TCP (OPENVPN.md).
  - WireGuard clients and OpenVPN profiles are stored by `(proxy_host, block)`.
  - Each process reads `proxy.yml` only once (`sync.OnceValue`,
    `server/model/network_client_proxy_model.go:78`).
- **Names and TLS.**
  - The top-level `expose_aliases` list `crisp.bringyour.com` and `*.crisp.bringyour.com`, and
    fireside's equivalents.
  - warpctl publishes those names with the host's lb interface addresses
    (`warp/warpctl/dns.go:605`).
  - The proxy terminates TLS per proxy, by SNI, with certificates from the vault (`server/tls.go`).
- **Memory.**
  - `memory_limit` is the container's cgroup cap, and it is service-wide.
  - warpctl sets `GOMEMLIMIT` to 90% of the cap unless `env_vars` set one
    (`warp/warpctl/run.go:2323`).
  - `block_overrides` carry only `cores` (`warp/services/services.go:817`).
  - Per host, the `go_memory_limit` entry in `proxy_sizing.yml` sets the runtime limit at process
    start. It applies only if it falls between 25% and 90% of the cap
    (`server/proxy/host_go_memory_limit.go`).
- **Monitor.**
  - The monitor reads the proxy hosts from services.yml and requires exactly one transparent
    interface on each (`server/monitor/config.go:573`).
  - The proxy-path signals watch that interface's routing table
    (`server/monitor/signal_proxy_path.go`; SIGNALS.md §14.5).
- **Hosts [M].**
  - crisp: 24 CPUs, 125 GB RAM, 40 GB available.
  - fireside: 24 CPUs, 93 GB RAM, 24 GB available.

### 2.2 The edges [C][M]

| Host | CPUs | RAM | Available | Load (1 min) | lb interfaces (dns_weight) | Routers |
|---|---|---|---|---|---|---|
| edge-0 | 96 | 1007 GB | 794 GB | 34 | eno2np1 (10), eno3np2 (10), eno4np3 (150) | 5-2, 5-3, 5-7 (legacy) |
| edge-1 | 72 | 755 GB | 572 GB | 32 | eno2np1 (150), eno3 (10), eno4 (10) | 5-6, 5-4, 5-5 (legacy) |
| edge-3 | 72 | 1007 GB | 803 GB | 33 | eno1np0 (50), eno2np1 (50) | 5-8 |
| edge-4 | 72 | 944 GB | 719 GB | 37 | eno3np2 (50), eno4np3 (50) | 5-8 |
| edge-7 | 72 | 1007 GB | 903 GB | 13 | eno2np1 (50), eno3np2 (50) | 5-a |

Measured 2026-11-30 around 03:10Z. All five run cgroup v2, as crisp and fireside do.

- **lb_alt.** connect declares `lb_alt: true`, so every edge lb interface is lb_alt.
  - connect fronts tcp 80 and 443, and udp 443, 4053 and 53, on each interface
    (`warp/services/load.go:695`).
  - The split uses HMARK to mark new flows to the interface's address on those ports, with marks
    0x10000–0x10063 (`warp/warpctl/lbalt_split.go:873`, `warp/warpctl/lbalt_route_schema.go:80`).
- **Routing.** An lb_alt interface's lb unit is routing-only, like a transparent one, and runs the
  same routing reconcile (`warp/warpctl/run.go:1088`). For each interface it maintains:
  - a routing table;
  - rules for the interface's address, its docker subnet and its fwmark;
  - a default route;
  - masquerade out the interface.

  For example, edge-7 has `from <eno2np1's docker subnet> lookup warp100` and
  `fwmark 0x64 lookup warp100` [M].
- **The default route.** On the edges the main table's default route goes out the regional LAN,
  through 5-1 [M]. Traffic leaves by a public interface only if it comes from that interface's
  address or docker subnet, or carries its mark.
- **Source-port hashing.** `lb.lb_alt_port_hash_sources` lists the proxy hosts' source prefix. For
  those sources, connect's split hashes the proxy's device flows by source port as well as address
  (`warp/warpctl/lbalt_split.go:131`; LBALTOPT2.md R16).

### 2.3 Routers [C][M]

| Router | Class | In front of | State |
|---|---|---|---|
| 5-a | gateway_edge | edge-7 | Converged by run-routers.sh (2026-11-26, 0 changes) |
| 5-8 | edge | edge-3, edge-4 | No run-routers.sh run yet; edge-3 already uses the addressing convention [M] |
| 5-9 | edge | crisp, fireside | No run-routers.sh run yet; crisp already uses the addressing convention [M] |
| 5-2, 5-3, 5-7 | edge | edge-0's three interfaces | Legacy: the router holds the public IPv4 and translates it to the host |
| 5-6, 5-4, 5-5 | edge | edge-1's three interfaces | Legacy, as above |
| 5-1 | lan | the regional LAN under every edge | `--check` shows 190 changes, held for review |

- **What run-routers.sh does.** It renders a config for every router warpctl lists, and refuses to
  start if any of them fails to render. Then, for each router, it:
  1. backs up the boot config;
  2. captures the live config, reading concealed values unmasked when needed;
  3. renders a migration;
  4. applies it detached and compares the result again;
  5. installs the new boot config only after that comparison passes.
- **The legacy routers [M][C].**
  - edge-0's and edge-1's lb interfaces hold private addresses on their routers' bridges. Each
    router holds the interface's public IPv4 and translates it to the host. The hosts' IPv6 comes
    from the per-router /64s that predate the convention.
  - The move to the convention is already planned (`warp/warpctl/VYOS.md` §4, and §11 item 8):
    - services.yml already declares each legacy router's new WAN address;
    - each host takes over the public IPv4 its router holds today, so the IPv4 in DNS stays the
      same;
    - the upstream routes each router a /56, whose port /64s give the hosts new IPv6 addresses;
    - `warpctl vyos list-gateway-routes main` prints the route requests, and the old /64 routes to
      retire once the routers run the generated config.
  - Until then the interfaces have no `router`/`router_interface`, which the generator ignores
    (VYOS.md §3.3). A run against these routers today would converge them to a config with no
    hosts [I].
- **5-1's held migration** would:
  - renumber the LAN's IPv6: the router address, the advertised prefix and the name server;
  - replace its DHCP shared networks with static mappings;
  - rework NAT and the inbound rules;
  - move ssh login to the fleet key.

  Every host's resolver config names the LAN's current IPv6 router address.
- **Known tooling limit.** On EdgeOS v3.0.1, a commit from a script session can't create or
  reference firewall groups. A failed commit still applies the other subsystems. This was found on
  5-a on 2026-11-24. All ten routers run v3.0.1 (services.yml), and the generated configs use
  firewall groups, so each router's first convergence will probably hit this [I].

## 3. Design: the proxy beside lb_alt

### 3.1 What stays the same

- **The proxy binary and its units.**
  - On an edge a proxy block gets the same arguments it gets on crisp: `--rttable` and `--fwmark`
    for the interface's table, and `--dockernet` for its docker network. connect's lb_alt blocks
    bind that same docker network.
  - `--transparent` would be false there, which changes nothing: only lb units read it
    (`warp/warpctl/lbalt_worker.go:528`).
- **lb_alt.**
  - The interface's lb unit keeps doing what it does today.
  - connect's port tracking and conntrack cleanup look only at connect's own ports
    (`warp/warpctl/lbalt_ports.go`).
  - connect's split takes only lb_alt's ports.

### 3.2 Why the rules coexist [C]

- **Routing.** The proxy needs its interface's table, source rules and fwmark rule. The lb_alt unit
  already maintains all three.
- **Port forwarding.**
  - The proxy's per-block chains match only its own allocated external ports.
  - Ports are allocated uniquely per env, and the allocation never includes 80, 443, 4053 or 53.
    Those are the only ports the split takes.
- **Marks.** HMARK writes 0x10000–0x10063. Routing marks are the table numbers, 100–120, and the
  proxy's WireGuard mark is one of those.
- **Chain names.**
  - The proxy's chains are `WARP-MAIN-PROXY-G<n>`.
  - The split's chains are `WARP-MAIN-LBA-<iface>` and `WARP-MAIN-LBT-<iface>`.
  - warp refuses any service named like the split's chains (`warp/services/load.go:534`).

### 3.3 Placement: one interface per edge

warpctl can't place a service this way today:
- **Plain units.** On a host with fronts, a service gets plain units
  (`warp/warpctl/config.go:3376`). Plain proxy units would bind the services network, which has no
  source rule. Replies to clients, and the proxy's own traffic, would leave through 5-1.
- **A transparent interface.** On such a host it would give every service per-interface units in
  addition to its plain ones (`warp/warpctl/config.go:3322`). It would also need a spare public NIC.
  edge-3, edge-4 and edge-7 have none; edge-0 and edge-1 each have an unused NIC cabled to a router
  port (services.yml notes).
- **Making the lb_alt interface transparent** isn't allowed (`warp/services/load.go:568`).

The proposed setting (names to settle in review):

```yaml
proxy:
    hosts:
        - crisp.bringyour.com
        - fireside.bringyour.com
        - by-us-fmt-5-edge-7.bringyour.com
    memory_limit: 10GiB
    # per-host settings that replace the service's own
    host_overrides:
        by-us-fmt-5-edge-7.bringyour.com:
            # the lb interface the service's units sit behind, beside its front
            interface: eno2np1
            memory_limit: 28GiB
```

- **Units.**
  - On a host with an `interface` override, warpctl generates `<service>-<iface>` units for that
    service only. They get the same arguments a transparent interface's units get.
  - The service is left out of the host's plain units.
  - Every other unit on the host stays byte for byte the same.
- **One interface per block on each host.**
  - Units find their containers by the prefix `<env>-<service>-<block>-<version>-`
    (`warp/warpctl/run.go:614`).
  - Port blocks and chain names are per block (`warp/warpctl/run.go:1306`).
  - So on any one host, a block can sit behind only one interface.
- **Validation.**
  - The override's key must be one of the service's `hosts`.
  - `interface` must be one of that host's non-transparent lb interfaces.
  - The service must not be the lb_alt service.
  - A host-pinned service with `public_ports`, placed on a host with fronts, must name an
    `interface`. That stops the broken plain-unit placement from happening by accident.
- **Choosing the interface.**
  - Pick by link capacity. A `dns_weight` of 10 marks a 1G link behind an EdgeRouter 4
    (`warp/services/services.go`, `LbBlock.DnsWeight`).
  - So on edge-0 the proxy belongs on eno4np3, and on edge-1 on eno2np1 (both weight 150).
  - edge-3, edge-4 and edge-7 have equal weights.

### 3.4 Memory: about 300 GB per edge

- **The cgroup cap.** Set a per-host `memory_limit` in `host_overrides`, rendered as the unit's
  `--memory-limit`. crisp and fireside keep 10 GiB.
- **The Go limit.** Set a per-host Go limit in the vault's `proxy_sizing.yml`, which the proxy
  already reads at start:

  ```yaml
  go_memory_limit:
      by-us-fmt-5-edge-7.bringyour.com: 24576MiB
  ```

- **Starting point.**
  - Ten blocks capped at 28 GiB come to 280 GiB (about 300 GB), even if every block reaches its cap.
  - A 24 GiB Go limit is 86% of the cap, inside the 25–90% window.
  - Today a process holds about 3.8 GB of Go memory. It was projected to reach at most 6.3 GB at the
    old device peak (per the comments in services.yml). So the Go limit should never be what drives
    garbage collection. P90SPEED.md §4.2 shows what running at the limit cost.
- **Blocks.**
  - Blocks are per service, and every host runs every block.
  - Keep ten blocks while crisp and fireside still run the proxy. Revisit the count after they
    retire.
- **CPU.**
  - A proxy process uses about 0.25 cores, with 0.4 projected at peak.
  - So ten blocks add about 3–4 cores to an edge already running a load of 13–37 on 72–96 CPUs.
  - Keep `cores: 4`.

### 3.5 Ingress: routers, names and certificates

- **Routers.**
  - Extend router config generation so that a `host_overrides` interface opens the service's
    `public_ports`, as a transparent interface does today (`warp/warpctl/vyos.go:309`).
  - The router in front must be managed by run-routers.sh (section 4).
- **Names.** For each edge, add `<edge>.bringyour.com` and `*.<edge>.bringyour.com` to
  `expose_aliases`, as for crisp. Two warpctl changes:
  - **Resolve to the proxy's interface only.** Today a host's expose aliases resolve to all of its
    lb interface addresses (`warp/warpctl/dns.go:605`). For a host with an `interface` override they
    should resolve to that interface alone. Otherwise a client can arrive on another interface while
    the proxy's replies leave by its own.
  - **Cover the wildcard in `--host`.** `warpctl dns sync main --host=<edge>` selects names that
    start with `<edge>.`, but not the `*.<edge>.` wildcard (`warp/warpctl/dns.go:143`). Add it.
- **Certificates.**
  - Every front, nginx and lb_alt alike, serves every top-level expose alias
    (`ServicesConfig.Hostnames`). So an alias's certificate must be on every edge before the alias
    is added; without it, the front's config does not render.
  - `warpctl certs issue main --names=...` issues just the new names into
    `vault/all/tls.pending/<date>/`. The next vault deploy merges them into the hosts' `tls`.
  - The proxy loads them from the vault (`server/tls.go`).
- **proxy.yml.**
  - Add the edge to `hosts`, with each block's ports. Do this last: it's what sends new clients to
    the edge.
  - Hosts are chosen uniformly at random, with no weighting. So edge-7, alongside crisp and fireside,
    takes about a third of new clients.

### 3.6 Deploy, monitor, acceptance

- **Deploy polling.** Deploy polls a service through the lb if any of its hosts has a front
  (`warp/warpctl/main.go:846`). The proxy has always skipped that polling. Keep skipping it for
  services placed with `interface`.
- **Monitor.**
  - Accept a proxy host whose proxy interface comes from `host_overrides`
    (`server/monitor/config.go:573`), so the policy-route and lb-unit probes watch that interface.
  - Review the proxy signals whose comments assume 24-CPU hosts
    (`server/monitor/signal_proxy_host_cpu.go`).
- **Acceptance.** Before adding an edge to `proxy.yml`, run the proxy acceptance runner
  (`server/proxy/acceptance`) against its endpoints: SOCKS, HTTP CONNECT and WireGuard on one
  temporary proxy, OpenVPN over UDP and TCP on another.

### 3.7 The proxy's flows into connect

- From an edge, the proxy's device flows reach connect from the edge's own addresses. Some go out
  its interface to other edges; others go locally to its own connect, which the split also handles.
- Measure their source addresses on the first edge and add them to `lb.lb_alt_port_hash_sources`.
- Otherwise every flow from a given address hashes to the same connect block (LBALTOPT2.md R16).
- Measured 2026-12-02: a flow to the edge's own lb address is sourced from that address; one to
  another edge in the same public subnet, from the edge's own public address; and any other, from
  the LAN router's public address. Every one is in the list but the addresses of edge-0's and
  edge-1's low-weight interfaces.
- Since 2026-12-02 the proxy prefers its own edge (`connect/MOVE.md` §13.1).

### 3.8 Alternatives considered

- **A. Bind the proxy to every lb interface, as connect does (`--lbaltnets`).** This needs no new
  hardware. But it moves the proxy onto runtime machinery that only connect uses today: sockets on
  several bridges, port tracking and conntrack cleanup.
- **B. Add a transparent interface to each edge.** This needs a NIC, addresses and a router port per
  edge, plus the same unit-generation change. Only edge-0 and edge-1 have a spare NIC cabled today.
- **C, this plan,** changes neither runtime and only adds units.

## 4. Routers: everything under run-routers.sh

### 4.1 End state

- All ten routers are converged: `run-routers.sh --check` reports 0 changes and 0 unverified values
  for each.
- Every router takes the fleet key, so runs need no operator.
- Every edge interface names its router and router port. No legacy attachments remain.
- Router changes come only from services.yml, through run-routers.sh.

### 4.2 Prerequisites

1. **Firewall groups.**
   - Fix run-routers.sh for EdgeOS v3.0.1 script sessions before any migration that adds or changes
     firewall groups, or rules that use them.
   - First try the `COMMIT_SESSION_ID` lead. Otherwise apply through an interactive session: a dry
     run, a check against the unmasked dump, then the commit.
   - Testing it needs a real commit on 5-a (an unused test group, then its removal), which needs the
     owner's OK.
2. **Firmware.** All ten routers run EdgeOS v3.0.1 (services.yml), so item 1 applies to every one.
   Confirm with `show version` on each router's first run.
3. **First runs.**
   - A router that doesn't hold the fleet key yet needs an operator at the prompt for its first run.
     The generated config then installs the key.
   - Keep an out-of-band path (UISP or console) to each router until its first convergence is done.
   - run-routers.sh keeps the previous boot config until the new one is verified, so a reboot
     recovers.
4. **Every run.**
   - Run `--check` first. Read the change count and every delete, and require 0 unverified values.
   - Delete the private diagnostics a failed run leaves behind; they hold rendered configs.

### 4.3 Order

1. **5-a.** Already converged. Re-run `--check` with the warpctl from section 3, then apply it when
   edge-7's proxy ports open.
2. **5-8** (edge-3, edge-4). Its first convergence: review the `--check`, then apply. This is needed
   before edge-3 and edge-4 take the proxy.
3. **edge-0's and edge-1's routers (5-2 to 5-7),** following the plan in VYOS.md §4.
   - The owner chose (2026-11-30) not to wait for the upstream to route each router's /56
     (`warpctl vyos list-gateway-routes main` prints the requests). Behind each migrated router,
     IPv6 stays down until its /56 routes, and DNS publishes no AAAA for it meanwhile.
   - One router at a time:
     1. Drain its interface from the lb set (DNS weight 0).
     2. In services.yml, give the interface its `router` and `router_interface`, and drop its `ipv6`
        until the /56 routes.
     3. Cut over the host and the router together:
        - The interface's netplan, `xops/main/ansible/host_files/<host>/netplan/0-by.yaml`, moves
          from `dhcp4: true` (a private address on the router's bridge) to the public IPv4 the
          router holds today. It gets a default route via the block's gateway at metric 100, as
          edge-3's file has. The management interface is untouched.
        - run-routers.sh moves the router to its declared WAN address. From then on it only
          proxy-arps and routes for the host.
     4. Republish the host with `dns sync --host`. The IPv4 stays the same, and the interface's AAAA
        sets are deleted: `--host` deletes a host's AAAA sets wherever the derivation keeps the A.
     5. Confirm that the lb unit's routing and lb_alt's split follow the interface's new addresses.
     6. Restore the weight.
   - Once a router's /56 routes, give the interface back its `ipv6` (its SLAAC address in the port
     /64) and republish with `--host`.
   - Once all six run the generated config, the upstream retires the old /64 routes.
   - 5-5's spare ports carry the WAN attachments without an address. The protected-path guard now
     ignores such a port, since it cannot carry the management path.
4. **5-9** (crisp, fireside). After the proxy has left them, or earlier if the owner prefers. crisp
   and fireside keep running grafana.
5. **5-1, last.** It carries the LAN under every edge and the data hosts.
   1. Roll a resolver config (`xops/main/ansible/host_files/<host>/resolved/resolved.conf`) to
      every host that names both the new and the current LAN IPv6 resolver. Trim the old address
      after 5-1 converges (owner, 2026-11-30). LAN IPv6 is down until the LAN router's /56 routes,
      which the owner accepted.
   2. Refresh `lan_hosts` with `--update-settings`, and review it.
   3. Confirm that the inbound rules the migration removes are unused.
   4. Converge it in a window with out-of-band access.

## 5. Rollout

0. **Decisions** (section 8).
1. **Code.**
   - **warp:** `host_overrides` (`interface`, `memory_limit`, `cores`), unit generation,
     validation, router config, the two DNS changes, and deploy polling.
   - **server:** monitor derivation and signals.
   - **Tests** (section 6).
   - **Release order.** Release warpctl and install it on every host before any vault change uses
     the new keys.
     - Running lb_alt connect supervisors re-read services.yml at every container start, with the
       warpctl they started with.
     - warp's YAML decoding ignores unknown keys (it doesn't use `KnownFields`), so old parsers
       should skip `host_overrides`. Confirm against the running versions before the vault push.
2. **Routers** (section 4): at least the one in front of the next edge.
3. **The first edge, edge-7.** 5-a is already managed.
   1. **Vault.** Add edge-7 to the proxy's `hosts`. Add its `host_overrides`, its `go_memory_limit`,
      its `expose_aliases` and its certificates.
   2. **Units.** Generate units and run the edge playbook for edge-7. Then check:
      - the ten `proxy-<iface>` units are active and listening on the bridge address;
      - the DNAT chains are in place;
      - `ip route get` from the bridge address picks the interface's table;
      - the WireGuard path carries the interface's mark.
   3. **Router.** Run run-routers.sh for 5-a to open the proxy's ports.
   4. **DNS.** Publish with `--host`.
   5. **Acceptance.** Run the acceptance runner against edge-7.
   6. **proxy.yml.** Add edge-7. This takes effect as the processes that read it restart.
   7. **Watch:**
      - hosted-proxy setup time at p90 (P90SPEED.md §10);
      - heap and GC;
      - mint refusals;
      - connect block balance (R16);
      - edge-7's CPU.
4. **edge-3 and edge-4** after 5-8, then **edge-0 and edge-1** after their routers.
5. **crisp and fireside** (the owner's call).
   1. Remove them from `proxy.yml`.
   2. Let existing clients end.
   3. Remove the proxy from their placement.
   4. Converge 5-9.

## 6. Tests

- **warp unit tests,** on a host with two lb_alt fronts and a proxy `interface` override:
  - `proxy-<iface>` units appear only on the named interface, with the transparent-style arguments
    and the per-host memory limit;
  - every other unit is identical to today's;
  - each validation error fires;
  - router config opens `public_ports` on the named interface;
  - the host's expose aliases resolve to that interface;
  - `--host` selects the wildcard;
  - deploy skips lb polling for the service.
- **server tests:** monitor derivation for an edge proxy host, and the proxy signals with per-host
  CPU counts.
- **Live checks** for each edge, as in step 3 of section 5, plus `run-routers.sh --check` at 0
  changes after each router step.

## 7. Risks and rollback

- **Rollback, per edge.**
  1. Remove the edge from `proxy.yml`. It gets no new clients once the readers restart.
  2. Remove its `host_overrides` and `hosts` entries, and run the edge playbook.
  3. Close its router ports with run-routers.sh.
  4. Confirm whether the playbook removes units of a service no longer placed on the host.
- **A vault the running warpctl can't parse** breaks lb_alt connect's next container start.
  Sequence the release as in step 1 of section 5.
- **A partial router commit** (section 4.2). Converge only after the firewall-group fix, or after
  confirming the migration touches no groups.
- **5-1's reach.** Every edge and the data hosts sit behind it. Converge it last, in a window.
- **Asymmetric replies,** if an edge's proxy names resolve to interfaces other than the proxy's.
  The DNS change in section 3.5 prevents this.
- **Edge capacity.** The proxy shares CPU with connect. The memory caps leave most of each edge's
  free memory untouched.

## 8. Decisions (owner, 2026-11-30)

1. **Approach:** approach C, implemented: the proxy beside lb_alt, on one interface per edge.
2. **Interfaces:** edge-0 eno4np3 and edge-1 eno2np1, their high-capacity links; edge-3 eno1np0,
   edge-4 eno3np2, edge-7 eno2np1.
3. **Edge sizing:** a 28 GiB cap and a 24 GiB Go limit per block, ten blocks.
4. **crisp and fireside:** they retire as proxy hosts once the edges are stable. They keep grafana.
5. **Routers:**
   - 5-8, then 5-9, converge first, each in a coordinator window.
   - 5-1 and the legacy routers do not wait for the upstream's /56 routes. Their IPv6 is down until
     the routes arrive, and route53's AAAA sets stay accurate meanwhile.
6. **The 5-a test commit:** done; it proved the firewall-group fix.
7. **Edge names:** `<edge>.bringyour.com` and `*.<edge>.bringyour.com`, whose wildcard carries the
   signed proxy id. No ur.network names.
8. **edge-7's connect supervisors:** they restart onto the new warpctl, one at a time, before the
   proxy is placed there.
9. **5-1 resolvers:** both addresses during the move, then trim.
10. **5-5:** the guard ignores live WAN-attached ports that have no address.

## 9. Not in scope

- Changes to lb_alt, connect or the proxy binary.
- The gateways upstream of the routers.
- The unrelated changes pending in `warpctl dns plan main`. This plan publishes one host at a time
  with `--host`.

## 10. Open items

- Whether the edge playbook removes units of a service no longer placed on a host.
- What happens to existing WireGuard clients (`proxy_client` rows keyed by `proxy_host` and `block`)
  when their host leaves `proxy.yml` (`server/model/network_client_hosted_proxy_reap.go`).
- Whether the lb unit's routing and lb_alt's split follow an interface's new addresses without a
  restart. The routing reconcile only adds what is missing (`warp/warpctl/run.go:1088`), so the old
  address's rules stay until something removes them.
- The source addresses of the proxy's flows into connect on the first edge.
