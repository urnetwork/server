# PERFVAR — userspace performance variation harness

## Status

Implemented single-host harness. Physical-device and multi-host validation
remain outside this userspace test tier.

The 2026-11-05 checkpoint includes the complete SDK-owned browsing fixture
dependencies and separates ordinary same-site workload completion from strict
midpoint mechanism qualification. Ordinary readiness counts distinct owned
remote providers independently of the local channel rows. The strict
six-provider and midpoint alternative-provider predicates remain separate.
All 100 HTML responses, 400 assets, 500 request observations, 99 overlaps,
four connections per origin, four live pages, payload extents and existing
timeouts remain required by their original workload oracles.

Before integration, the platform donor passed 17 Darwin normal and 17 race
roots; Linux was compile-only. The corrected browsing-purpose donor passed
30 normal and 30 race controls. These exact private-source results are not a
full-suite pass for this checkpoint. Fresh performance replay with the
corrected 100-page fixture, device 32/64 MiB MEMSTEADY qualification and the
complete six-suite correctness run remain pending. Historical latency
regressions stay recorded; the later page-ten fixture-contract rejection did
not establish a network stall. No new Go or runtime validation was performed
during checkpoint integration.

The harness runs in `server/connect/perfvar` on macOS inside `go test`. It
drives real application traffic through the Connect TUN boundary, provider
NAT, and each forced production carrier while applying deterministic userspace
network conditions. It requires no root access, network namespaces, Docker
networking, or `CAP_NET_ADMIN`.

The current implementation covers the four forced routes, seven workload shapes,
the initial, focused, static cell-edge, and dynamic cell-edge link profiles, a
mobile resource surrogate, one production extender per endpoint access path for exchange H1, bounded outage
recovery, live profile changes, direct-to-platform fallback and restoration,
address migration, one/three/five/nine-hop P2P streams, and two-edge exchange
routes with an independently conditioned internal link.

An opt-in rolling-upgrade H1 sweep also compares a current, delivery-sized app
with a current provider and with a legacy fixed-window provider. The legacy
arm omits receive-window, ACK-compression, and receiver-delay feedback while
the app keeps bounded active window sizing. This is a compatibility-performance
guard, not a claim that one source tree reproduces every historical provider
binary; see `RUN-MAIN.md` for its paired command and adjudication rule.

Measurements and conclusions belong in `MEASUREMENTS.md`. This document defines
what the harness actually measures, how to run it, and where its interpretation
must stop.

## Questions the harness can answer

1. How much useful throughput does each forced route preserve under controlled
   latency, loss, rate, queue, jitter, and MTU conditions?
2. What latency does interactive traffic experience while a route is busy?
3. How do P2P fast, P2P legacy, exchange H1, and exchange H3 compare under the
   same resolved profile?
4. Can fast P2P and exchange H3 preserve an exact inner TCP stream across a
   bounded outage?
5. How do smaller TUN buffers, smaller packet batches, and a paced application
   boundary affect the routes as a mobile-like resource surrogate?
6. How reliably do route setup and workloads complete at 500 ms and 1 s of
   application-user-to-`server/connect` round-trip latency?
7. How do throughput and wire cost compose across one, three, five, or nine P2P
   hops, and across two exchange edges with a separate internal profile?

It cannot answer physical radio, kernel VPN API, cross-host scheduling, real
NAT rebinding, or device thermal and battery behavior. Its transition results
cover controlled userspace address replacement and the production
network-change hooks; they are not measurements of every carrier or operating
system migration mechanism. Physical iOS and Android packet capture is the next
follow-up tier and is deliberately not part of this synthetic gate.

## Relationship to existing performance tools

PERFVAR complements the existing test systems.

- `stream_route_performance_test.go` measures comparable clean-path carrier
  capacity through a real server topology.
- `connect_multiclient_tcp_directional_perf_test.go` measures directional TCP
  traffic through the Connect TUN and provider path.
- Connect's WebRTC tests already use Pion `vnet` for focused carrier behavior.
- `server/connect/sim-latency` remains the large-fleet provider-selection and
  egress simulator. PERFVAR uses only a few clients so it can retain real
  packet-level protocols and full application paths.

## Interpretation boundary

These are userspace, same-host measurements. They provide repeatable evidence
about protocol behavior and relative route performance. They are not physical
Wi-Fi, cellular, iPhone, Pixel, or cross-host measurements.

| Area | What is modeled | Important limit |
|---|---|---|
| Exchange H1 and H3 | Real TLS/WebSocket or QUIC carrier over gVisor TUN access links | gVisor TCP is not the macOS or Ubuntu kernel TCP implementation |
| P2P fast and legacy | Real Pion ICE, DTLS, SRTP fast carrier, and SCTP DataChannel over `vnet`; a userspace wrapper conditions every physical UDP direction | The wrapper cannot reproduce radio, kernel, or cross-host behavior |
| Full application path | Real Connect TUN, route manager, contracts, Transfer, provider NAT, and host egress | All processes and clocks share one host |
| Mobile surrogate | Smaller buffers and batches plus application-boundary pacing | It does not model a radio, VPN platform API, battery, temperature, or mobile CPU |
| Outage and migration | Bidirectional blackhole/restoration, platform reconnect, P2P fallback/restore, and a controlled Pion address replacement | Real carrier NAT behavior and operating-system interface migration are not modeled |

Battery use, thermal throttling, radio scheduling, platform VPN API overhead,
hardware offload, and cross-machine CPU scaling require physical-device or
multi-host validation.

## Implemented topology

Every full-path workload enters through the application TUN and exits through
the provider NAT:

```text
application workload
  -> application TUN
  -> generated device client
       |-> exchange H1/H3 -> one server/connect edge + resident/exchange
       `-> P2P legacy/fast -------------------------------+
  -> provider client                                      |
  -> provider NAT <---------------------------------------+
  -> loopback workload server
```

The ordinary exchange fixture runs one real `ConnectHandler`, `Resident`, and
`Exchange` on one gVisor-backed edge. The split fixture runs two independently
addressed handlers and exchanges, pins the device and provider to different
edges, and conditions the production internal exchange TCP connection as a
separate link. Both endpoint access links remain independently observable.

The P2P fixture first uses the platform for signaling and promotion. After the
selected endpoint route is verified, a route controller suppresses the target
logical destination and every live endpoint `StreamId` alias on the platform
writer. On a multihop endpoint, `P2pRouteState.PeerId` names the adjacent
physical peer rather than the final application destination. The authenticated
`StreamId` alias is what lets the final-destination writer select that endpoint
route. The platform transport stays alive for `ControlId` traffic, receive traffic,
and unrelated destinations. Suppression remains fail-closed if the selected P2P
route disconnects; only explicit test teardown restores platform payload
routing. The measured writer therefore has exactly one endpoint P2P payload
route, which may carry a stream across several physical hops. Peer-addressed
SDP/ICE uses the suppressed peer writer too, so keeping `ControlId` reachable
does not preserve peer renegotiation after the last P2P route is withdrawn.
[The deterministic peer-signaling test](p2p_forced_signal_route_test.go)
compares real encrypted Transfer delivery and acknowledgments with ordinary H1:
forced signals and concurrent application traffic expire unwritten after P2P
withdrawal, while ordinary H1 still delivers the signals. This proves the
forced-harness recovery limitation, not the identity of the initial lost
DATA/SACK in a failed SCTP transfer. This setup does not measure promotion itself.

The P2P topology filter accepts `one-hop`, `three-hop`, `five-hop`, and
`nine-hop`. Extended paths use one independently shaped Pion network per
adjacency, reject non-adjacent application traffic, suppress the matching
platform payload aliases only after end-to-end stream readiness, and require
workload-bound counters at every physical hop. `split-exchange` is accepted for
H1 and H3 and requires an explicit internal exchange profile.

## High-latency topology semantics

The single-region profiles model latency between the application user and
`server/connect`, as requested:

- `single-region-500ms-rtt` adds a constant 250 ms in each direction on the
  application user's access path.
- `single-region-1000ms-rtt` adds a constant 500 ms in each direction on the
  application user's access path.
- The provider is treated as colocated with `server/connect` and receives the
  `clean-lan` access profile: 1 ms each way.
- An exchange calibration therefore has approximately 502 ms or 1,002 ms of
  composed end-to-end RTT, not two regional RTTs.
- A direct P2P route uses the selected 500 ms or 1 s profile on its direct
  application-to-provider `vnet` path.

The explicit `dual-region-500ms-rtt` and `dual-region-1000ms-rtt` profiles keep
the symmetric stress case. For exchange, both endpoint access paths receive the
named user-to-connect RTT, so their end-to-end delay is the sum of both access
paths. For direct P2P, the selected profile still describes the single direct
P2P link.

The scenario JSON makes this distinction visible with separate
`application_access_and_p2p_profile` and `provider_access_profile` fields. The
profile hash includes both.

Extreme RTT is also a completion/reliability test. Route-readiness and workload
timeouts are emitted as failed repetitions instead of disappearing from the
result set. A successful transfer alone must not be used to hide incomplete
repetitions.

## Extender semantics

`CONNECT_PERFVAR_EXTENDERS=1` is implemented only for `exchange-h1`, because
the production extender carries TCP/TLS H1 rather than H3 UDP. It means one
production extender on each endpoint's access path, not one extender total:

```text
application client -> extender -> server/connect
provider client    -> extender -> server/connect
```

The result field is therefore named `extender_count_per_user_path`.

For each access path, its base latency and processing delay are divided across
the client-to-extender and extender-to-edge segments. Adding the extender does
not multiply the configured end-to-end latency. A 500 ms application access
profile remains 500 ms round trip through the extender, and a 1 s profile
remains 1 s.

Rate, queue, loss, and MTU settings are currently applied to both extender
segments. Unlike delay, those effects can compose across the two segments. The
plain-HTTP test API uses a direct control link because the production extender
is TLS-only; the forced H1 data carrier uses the extender path.

Counts greater than one, serial extender chains, P2P through extenders, and H3
through extenders are not implemented. Unsupported route/extender combinations
are removed during scenario resolution; filters that leave no supported
scenario fail explicitly.

## Production protocols and test seams

The harness keeps the production protocols above narrow, optional network
injection seams. Nil settings retain production behavior.

Implemented Connect seams are:

- `PlatformTransportSettings.H3PacketConnFactory` for the client-side H3 UDP
  endpoint;
- `WebRtcSettings.Network` for native Pion socket enumeration and routing;
- the existing H1 `DialContextSettings`, including TLS over an injected
  `DialContext`;
- `ApiMultiClientGeneratorSettings.PlatformTransportSettingsGenerator`,
  `PlatformTransportMode`, and the nonblocking `PlatformTransportCreated`
  observer;
- exact `ClientStrategySettings.ExtenderConfigs` for a hermetic production
  extender path;
- `ExtenderSettings.Listen`, `DialContext`, and `ErrorHandler` for the two
  simulated extender segments and attributable failures;
- `ExchangeSettings.DialContext` for outbound internal exchange connections;
- the existing `NewConnectHandlerWithPacketConns` and
  `NewExchangeWithListeners` server constructors.

The full route and extender integration tests prove that the injected objects
carry traffic. Focused Connect and server tests pin the added seams' nil
defaults, settings immutability, successful and failed close ownership, and
host-network fallback. No package-level simulator flag is used, and every
added setting is inert when unset.

## Network model

### gVisor access and calibration links

Exchange access paths and untunneled calibration workloads use two production
gVisor TUN stacks joined by a custom directional packet scheduler. H3 UDP and
H1 TCP therefore see impairment below QUIC or TCP. H1 loss exercises gVisor TCP
retransmission and congestion control; it is not simulated by dropping bytes
from an already reliable stream.

Each direction owns one goroutine, a bounded nonblocking ingress queue, a token
bucket, a release-time heap, one reusable timer, a seeded random source, and
counters. Admission copies accepted bytes. A full receiver queue drops and
counts the packet rather than blocking a production receive callback.

The scheduler currently applies these operations:

1. reject or silently drop an oversized packet;
2. enforce packet and byte queue bounds on the serialization backlog, the
   packets waiting for or under token-bucket serialization. A packet whose
   serialization has completed is on the wire: it crosses the unbounded
   propagation delay line and no longer holds queue space;
3. apply a live blackhole or the selected seeded loss model;
4. calculate token-bucket serialization and burst allowance;
5. add base delay, processing delay, and bounded uniform jitter while
   preserving FIFO release order on that directional link;
6. delay selected packets for reordering and optionally schedule a duplicate;
7. deliver through a nonblocking TUN handoff or count receiver overflow.

Supported loss modes are none, seeded independent loss, deterministic every-N
loss, and seeded two-state burst loss. MTU modes are silent drop and a
synchronous packet-too-large error. Profile updates are serialized and expose
their actual application time.

The simulator unit tests pin seeds, loss vectors, token-bucket pacing, hard
queue bounds, delay and jitter bounds, duplication, reordering, MTU modes,
dynamic update boundaries, close/drain behavior, receiver isolation, and batch
equivalence.

### P2P `vnet` adapter

P2P uses Pion `vnet` so the real ICE, DTLS, SRTP, SCTP, and DataChannel stacks
remain above the simulated network. Each endpoint's UDP surface is wrapped by
the same directional scheduler used by the gVisor links. The wrapper implements
independent forward and reverse rate, burst, byte and packet queue bounds, base
delay, processing delay, seeded jitter, loss, duplication, reordering, MTU
behavior, and live outages. Pion's router delay, jitter, and queue are disabled,
so all configured impairment and its attribution live in the wrapper.

One `vnet` implementation limit requires an explicit ownership guard:

- Pion gives each `vnet` UDP socket a fixed 1,024-datagram read channel that
  silently drops overflow. The adapter exposes 1,023 tracked receive credits
  per physical direction and reserves the 1,024th physical queue slot for the
  one stale frame that can pass final router validation immediately before its
  destination closes. This shared bound covers all sockets in a direction, so
  it can apply backpressure earlier than independent per-socket queues would;
- each receive-credit lookup key is the destination socket plus, for connected
  UDP, its connected source. Exact and wildcard destination registrations use
  the same canonical endpoint keys. Missing destinations and wrong connected
  sources are rejected before `vnet` can silently discard a datagram and strand
  a credit;
- the scheduler owns and charges the original payload plus the modeled 28-byte
  IPv4/UDP outer overhead. A private 16-byte magic-and-generation frame occupies
  bytes already reserved inside that 28-byte overhead before the payload enters
  `vnet`; it adds no simulated link bytes and does not change MTU accounting;
- after scheduler impairment, the sender reserves the matching socket
  generation, creates the private frame, and marks that write router-pending.
  The direct router and every physical stream-hop router revalidate the framed
  generation, destination, and connected source at their final acceptance
  filter. A stale generation is rejected there. If close and rebind instead
  race the later Pion filter-to-NIC handoff, the receiver consumes the stale or
  malformed frame and continues reading until it finds its current generation.
  Current-generation reads strip the private header and release exactly one
  reservation;
- P2P calibration uses the same resolved profile but the gVisor
  simulator, not the same `vnet` implementation.

Route-wide measurement and post-workload fixed points join every directional
scheduler, then every router-pending write, and require a stable receive-credit
generation. Measurement snapshots also wait for both pending acquisitions and
router-pending writes to reach zero. They do not wait forever for Pion to
consume optional ICE or DTLS control datagrams already in a UDP socket. A
stable unread backlog is a valid baseline only when credit ownership is exact
and the admitted, read, canceled, outstanding, tracked-reservation,
stale-generation, and router-pending values remain unchanged across the
scheduler join. Any read, admission, cancellation, stale drop, router
completion, or replacement that crosses the candidate boundary changes that
generation and retries the complete source-to-carrier fixed point. Strict
carrier teardown still drains every credit to zero.

Snapshots record admitted, read, canceled, outstanding, blocked-acquire,
invalid-release, stale-generation, tracked-reservation, router-pending, and
high-water counts. Stable snapshot comparison includes stale-generation and
router-pending state; workload validation rejects any stale-generation delta or
nonzero router-pending ownership. A real `vnet` regression holds the receiver,
submits 1,024 unique datagrams, proves 1,023 are tracked while the 1,024th is
backpressured, and then verifies every identity after releasing the reader. A
separate close-and-rebind regression places one stale post-gate frame in the
reserved physical slot and verifies all 1,024 current-generation identities.
The direct and generalized stream tests deterministically pause before final
router revalidation and prove old generations cannot cross a same-tuple rebind.
Socket migration retains the same pools. Packet-size and outstanding-packet
high-water marks are lifetime diagnostics in live snapshots. After the
premeasurement fixed point, the harness atomically swaps fresh per-link and
per-packet-size epochs and a fresh receive-credit maximum epoch. Link and
packet-size interval maxima describe only work after the boundary. A
receive-credit epoch starts at the stable outstanding baseline, so
`MaximumOutstandingPackets` is the maximum absolute depth and may include an
inherited unread control backlog. Monotonic credit counters subtract the
baseline and remain workload-local; an unchanged backlog produces zero
outstanding delta. Larger setup maxima remain available in lifetime diagnostics.

Schema-3 run records carry distinct deterministic application/direct,
provider, and internal-link trace seeds. The route is excluded from trace
derivation, so compared carriers in one repetition begin with the same
route-excluded seed family. Each route performs different setup traffic before
the measured workload, however, and that traffic advances its scheduler's
random stream and every-N packet sequence. Workload behavior is reproducible
for the same route and source state, but current cross-route comparisons are not
packet-for-packet common-random-number pairs. P2P jitter and reordering remain
deterministic because the wrapper, not Pion's global router random source, owns
both. A future measurement-epoch scheduler reset could align post-setup random
decisions if stricter paired stochastic comparisons become necessary.

The clean profile uses a 32 MiB directional scheduler queue so its default
measured burst is non-limiting. This is separate from Pion's fixed per-socket
read channel, which is protected by the shared 1,023-credit pools and one
reserved physical queue slot per direction. Impaired queue profiles remain
deliberately bounded and attributable.

The current P2P fast carrier emits datagrams larger than a 1,280-byte outer
path. The ordinary P2P MTU correctness gate uses 1,500 bytes. The opt-in
`mtu-blackhole-1280` diagnostic expects the transfer to fail and requires the
failure to be attributable to oversized P2P datagrams. This remains a known
transport limitation, not a passing 1,280-byte P2P result.

## Network profiles

Profiles are synthetic starting points, not claims about every Wi-Fi or mobile
network. A profile contains the complete forward and reverse link settings,
inner and outer MTU, seed, and a source note. Results serialize the resolved
profiles and hash both endpoint profiles.

On client-edge links, forward means client to edge and reverse means edge to
client. The P2P fixture places the provider on `vnet`'s left side and the
application on its right side. Construction translates that link-local
orientation so scenario forward/reverse and direct calibration consistently
mean device upload/download.

### Initial profiles

| Profile | Forward/reverse rate | RTT per selected profile | Jitter | Loss | Queue intent |
|---|---:|---:|---:|---:|---|
| `clean-lan` | 1,000/1,000 Mbit/s | 2 ms | 0 ms | none | 32 MiB non-limiting clean control |
| `wifi-good` | 500/100 Mbit/s | 20 ms | 3 ms | 0.05% independent | about 50 ms at link rate |
| `lte` | 50/10 Mbit/s | 60 ms | 10 ms | 0.5% independent | about 100 ms at link rate |
| `mobile-poor` | 10/2 Mbit/s | 120 ms | 25 ms | two-state burst loss | about 200 ms at link rate |
| `wan` | 300/100 Mbit/s | 100 ms | 5 ms | 0.1% independent | about 100 ms at link rate |
| `single-region-500ms-rtt` | 100/100 Mbit/s | 500 ms application access | 0 ms | none | one RTT bandwidth-delay product |
| `single-region-1000ms-rtt` | 100/100 Mbit/s | 1,000 ms application access | 0 ms | none | one RTT bandwidth-delay product |
| `dual-region-500ms-rtt` | 100/100 Mbit/s | 500 ms on each endpoint access | 0 ms | none | one RTT bandwidth-delay product per access path |
| `dual-region-1000ms-rtt` | 100/100 Mbit/s | 1,000 ms on each endpoint access | 0 ms | none | one RTT bandwidth-delay product per access path |

### Composite cell-edge profiles

These profiles combine the low-rate, high-RTT, jitter, loss, queue, and MTU
axes that define the low-bar product scenario. Rates are written as
download/upload; in the resolved link, forward is device upload and reverse is
device download. Only the application device receives this impairment for an
exchange route. Provider access remains `clean-lan`, so the result does not
accidentally compound two cellular links. Direct P2P uses the one selected
device-to-provider profile.

| Profile | Down/up rate | RTT | Jitter | Loss | Queue | Outer/inner MTU |
|---|---:|---:|---:|---:|---:|---:|
| `cell-edge-5m-down-1m-up` | 5/1 Mbit/s | 120 ms | 25 ms | 0.5% independent | 100 ms | 1,400/1,320 |
| `cell-edge-1m-down-250k-up` | 1/0.25 Mbit/s | 300 ms | 100 ms | about 2% two-state burst | 500 ms | 1,280/1,200 |
| `cell-edge-256k-down-64k-up` | 256/64 kbit/s | 800 ms | 300 ms | about 5% two-state burst | 2,000 ms | 1,280/1,200 |

Each token bucket starts with one outer packet of burst credit. This prevents
the simulator's ordinary 64 KiB startup allowance from bypassing eight seconds
of a 64 kbit/s uplink before shaping begins. These are deterministic
engineering stress points, not claims about a carrier or signal-bar reading.

The physical profile's `inner_mtu` remains the path limit used by direct
calibration and the simulated access link. A full VPN workload separately
advertises `application_mtu = min(connect.DefaultMtu, profile.inner_mtu)` on
the application TUN. Schema 12 serializes that value into the scenario identity.
With the production 1,280-byte tunnel MTU, `cell-edge-5m-down-1m-up` therefore
advertises the product MTU, while the two cell edges with a 1,280-byte outer
MTU remain bounded by their 1,200-byte inner MTU.
The real inner-QUIC workload pins its Initial UDP payload at the QUIC minimum of
1,200 bytes. The production MTU carries that 1,228-byte IPv4 packet whole.
Where the application MTU is smaller, as on those two cell edges, it must cross
the production IPv4 fragment path rather than shrinking QUIC below its
protocol floor: the application side fragments,
Connect performs bounded complete-datagram inspection at the device and
provider security boundaries while Transfer carries the original ordered
fragments, and provider replies are fragmented back to the application.
Fragmented TCP is rejected before SMTP/CFAA routing rather than inspected from
a partial header. A handshake timeout is a correctness failure, not permission
to raise the advertised tunnel MTU. This path uses gVisor in the same-host
harness; whether physical iOS and Android kernels fragment the same IPv4 send
or surface message-too-large to the application must be established separately
on real devices.

### Dynamic cell-edge profiles

Three selectable profiles start at `cell-edge-5m-down-1m-up` and replay a
time-based device trace after the measured TCP connection is established. The
same schedule runs in direct calibration and through H1, H3, P2P legacy, or P2P
fast. Exchange provider access stays `clean-lan`; one-hop P2P updates both its
device control access and established direct data carrier.

| Profile | Measured-start schedule |
|---|---|
| `cell-edge-rate-collapse-recover` | 0.5 s: 256/64 kbit/s; 2.5 s: 1/0.25 Mbit/s; 4 s: 5/1 Mbit/s; outer MTU remains 1,400 |
| `cell-edge-outage-1s-recover` | 0.75 s: bidirectional blackhole; 1.75 s: restore, for an exact one-second outage |
| `cell-edge-mtu-reduction-recover` | 0.75 s: outer MTU 1,280 with expected MTU drops; 1.75 s: restore outer MTU 1,400; the advertised inner MTU does not change |

These schedules support one-hop `tcp` and `tcp-warmed` with no extender. Their
default measured payload is 2 MiB. Explicit smaller payloads are rejected when
the direct path could finish before the final event. Every result records each
event's requested offset, first/last acknowledged application offset, and exact
link names; an incomplete schedule is a workload failure, not a static sample.

### Focused profiles

Focused profiles start from `clean-lan` and change one primary axis:

- RTT: `rtt-0ms`, `rtt-10ms`, `rtt-25ms`, `rtt-50ms`, `rtt-100ms`, and
  `rtt-150ms`;
- independent loss: `loss-0bp`, `loss-1bp`, `loss-10bp`, `loss-50bp`,
  `loss-100bp`, and `loss-200bp`, where one basis point is 0.01%;
- jitter: `jitter-0ms`, `jitter-1ms`, `jitter-5ms`, and `jitter-25ms`;
- reorder: `reorder-0bp`, `reorder-10bp`, `reorder-100bp`, and
  `reorder-500bp`, where one basis point is 0.01%;
- rate: `rate-10mbps`, `rate-50mbps`, `rate-100mbps`, `rate-300mbps`,
  `rate-1000mbps`, and `rate-2500mbps`;
- outer MTU: `mtu-1280`, `mtu-1400`, and `mtu-1500`; these lower the inner
  MTU when needed to retain an 80-byte tunnel allowance;
- expected-failure MTU diagnostic: `mtu-blackhole-1280`, which leaves the
  clean inner MTU unchanged;
- queues: `queue-shallow`, `queue-one-bdp`, and `queue-deep`, with 5 ms,
  50 ms, and 500 ms queue targets at a 50 ms RTT;
- direction: `direction-asymmetric`, with 500 Mbit/s forward and 50 Mbit/s
  reverse capacity.

The harness intentionally selects a curated matrix rather than a full
Cartesian product.

The current authoritative route restrictions are:

| Axis | Routes used for comparisons |
|---|---|
| Three, five, or nine P2P hops | fast P2P only |
| Split exchange | exchange H1 and H3 only |
| Production extenders | one-hop exchange H1 only |
| Reorder and jitter | All routes; every physical direction uses the seeded wrapper scheduler. Jitter alone remains FIFO; only the reorder axis creates release inversions. |
| Queue | All routes; scheduler drops and P2P receive-credit admission are attributed separately |
| Rate | All routes |
| Direction asymmetry | P2P for a directional claim; applying it to both exchange access links creates the same end-to-end bottleneck in both directions |
| Outer MTU | Static `mtu-*` profiles lower the inner MTU and are correctness-gated on H3 and fast P2P; `mtu-blackhole-1280` deliberately retains the clean inner MTU to test missing dynamic path-MTU adaptation |
| Dynamic cell edge | One-hop TCP/TCP-warmed, no extender; all four routes and direct calibration |
| Mixed direct-lane profiles and schedules | The two mixed routes for the pinned-provider campaign; the static direct-lane profiles also resolve on every other route as ordinary focused profiles |

### Mixed P2P and exchange routes

`p2p-fast+exchange-h1` and `p2p-legacy+exchange-h1` reproduce the
pinned-provider condition of connect/FLIGHTGATEFIX.md: the one-hop P2P carrier
is promoted exactly as the forced P2P routes promote it, but the platform
payload route is never suppressed. Both writers keep two active routes and the
weighted selector stripes one ordered sequence across the direct lane and the
exchange H1 route. The P2P data plane is pinned to the named lane. Route
verification requires the requested P2P lane to have carried payload in both
directions and no fast-path fallback; platform payload is expected, not a
violation.

A mixed scenario has two independently conditioned paths:

- the scenario profile conditions the direct P2P link alone;
- `device_access_profile` (serialized and hashed) conditions the device's
  exchange access path: the fixed `mixed-relay-access` profile, a clean
  200 ms round trip against the 20 ms direct lane, rate-bounded to
  20 Mbit/s only for the two schedule profiles below;
- provider access stays `clean-lan`.

Direct calibration runs on the relay path (device access plus provider
access), so `tunneled_underlay_efficiency` compares the striped tunnel with the
carrier it must never fall below. The default payload is 8 MiB (2 MiB per
flow for `tcp-parallel`), 48 MiB for the schedule profiles, so a collapsed
transfer reaches its directional deadline inside the run timeout and is
recorded as a workload failure with its progress windows.

Direct-lane profiles (usable on any route; on a mixed route they touch only
the direct link):

| Profile | Direct lane | Relay access |
|---|---|---|
| `mixed-direct-loss-100bp` | 20 ms RTT, 1% independent loss | clean, 200 ms |
| `mixed-direct-loss-300bp` | 20 ms RTT, 3% independent loss | clean, 200 ms |
| `mixed-direct-burst-loss` | 20 ms RTT, two-state burst loss | clean, 200 ms |
| `mixed-direct-blackhole-3s-9s` | 20 Mbit/s, 20 ms; at 3 s the data plane is blackholed with STUN exempt so ICE consent survives; restored at 9 s | 20 Mbit/s, 200 ms |
| `mixed-relay-queue-inflation-3s` | 20 Mbit/s, 20 ms, clean | 20 Mbit/s, 200 ms; at 3 s the access queue inflates from 100 ms to 2 s |

Live events carry an optional scope: `p2p_only` changes the direct P2P link
alone and `access_only` the device access path alone; unscoped events keep the
historical meaning. In direct calibration of a mixed route a direct-only event
replays the unchanged relay profile so the schedule still records every
boundary. `blackhole_except_stun` on a link profile requires `blackhole` and
is meaningful only on P2P links, whose packets carry the modeled 28-byte outer
header before the UDP payload.

Every run also samples the test process's Go runtime once a second while the
tunneled workload runs: heap plus stack in use (p95 and maximum), heap in use
and `Sys` maxima, the samples above the 24 MiB MEMSTEADY ceiling, and the
message-pool retained, capacity and outstanding counts at the end. Under
`CONNECT_PERFVAR_RESOURCE=mobile-surrogate` these are the campaign's memory
guardrails: a candidate whose heap+stack p95 rises above the control, or with
any sample above 24 MiB where the control had none, is a REGRESSION for that
item even when its throughput improved. The physical Android MEMSTEADY block
remains the device-side gate.

Every measured TCP payload workload samples delivered application bytes
(client reads on download, server reads on upload) every 250 ms. The run
record carries the samples and 5 s throughput windows; a window under
5 Mbit/s is a dead window, the report's collapse signature. Aggregates carry
the dead-window count, the number of runs with a dead window, the window
count, and the worst window. Runs that fail at their deadline keep their
windows.

## Workloads

Every measured workload has an untunneled calibration through a paired gVisor
TUN path and a tunneled variant through the selected production route.

| Filter | Full-path behavior | Supported directions |
|---|---|---|
| `tcp` | One exact deterministic TCP stream with byte count and SHA-256 verification | upload, download |
| `tcp-warmed` | One TCP connection first carries one route-local bandwidth-delay product, crosses a fresh exact measurement boundary, then carries the measured payload | upload, download |
| `tcp-parallel` | Four independent exact TCP streams sharing one established route | upload, download |
| `quic` | Real inner QUIC stream with exact content verification | upload |
| `udp` | Sequence-numbered fixed-rate datagrams with delivery, duplicate, reorder, corruption, and same-clock latency accounting | upload, download |
| `latency-under-load` | UDP echo latency before, during, and after a concurrent TCP bulk transfer | upload, download |
| `web` | Three fresh HTTP responses: 16 KiB, 512 KiB, and 16 KiB, with first-byte and completion timing | download |

The default payload is 32 MiB. Without an explicit byte-count filter, it becomes
20 MiB for `lte` and `mobile-poor`. The cell-edge defaults are 1 MiB, 256 KiB,
and 64 KiB from fastest to slowest so a correctness run remains bounded while
still crossing several uplink bandwidth-delay products. Dynamic cell-edge
profiles use 2 MiB so direct traffic remains active through the final event.
The two single-region
profiles use 64 KiB for cold `tcp`; `tcp-warmed` keeps the 32 MiB measured
payload so its steady-state sample spans many bandwidth-delay products.
Parallel TCP uses four flows and divides the selected payload across them, with
a 64 KiB minimum per flow. UDP normally defaults to one second at 5 Mbit/s with
1,000-byte datagrams. Cell-edge UDP defaults to 75% of the selected directional
link rate, leaving room for Transfer and carrier overhead; explicit overload
experiments should set their offered load in the scenario code.

The warmed workload derives one bandwidth-delay product from the route's
directional bottleneck and complete physical path. It sends those warmup bytes
on the same TCP connection before the timed payload and rejects a scenario if
warmup plus payload would exceed the explicit 256 MiB opening-contract bound.

Payload size affects TCP, parallel TCP, inner QUIC, and latency-under-load. The
web and UDP shapes have their own fixed scenario settings.

Workload records include useful bytes, duration, setup time where measured,
decimal MB/s and Gbit/s, latency distributions, UDP accounting, content hash,
allocation and garbage-collection deltas where implemented, acknowledged live
profile events where selected, and calibration link snapshots.

## Mobile resource surrogate

`CONNECT_PERFVAR_RESOURCE=mobile-surrogate` changes explicit application/TUN
limits:

- channel capacity: 256 packets;
- TCP send and receive buffer default: 256 KiB;
- TCP send and receive auto-tuning maximum: 2 MiB;
- UDP send and receive buffers: 128 KiB;
- application boundary batch: eight packets;
- one application-boundary delay per nonempty read batch: 100 microseconds.

The application bridge preserves each read batch through one consuming
five-tuple-group send. Run records report its batch count, packet count, and
maximum observed batch size at the same carrier boundary as the workload.
They also report cumulative observed application-delay time and time blocked
inside the consuming group send, separating scheduler delay from downstream
backpressure.

The initial TCP buffer remains deliberately small, but its maximum must be
larger. Pinning both values to 256 KiB disables gVisor's normal send/receive
auto-tuning and creates a synthetic bandwidth-delay-product ceiling. A
controlled 32 MiB H1 sweep measured 41.04 Mbit/s at the fixed 256 KiB bound,
226.83 Mbit/s at 512 KiB, 372.01 Mbit/s at 1 MiB, 402.28 Mbit/s at 2 MiB, and
416.15 Mbit/s at 4 MiB. The 2 MiB bound captures nearly all of the measured
gain while retaining a finite per-connection limit. It also matches the
process-budget-scaled maximum used by a 32 MiB SDK process.

`default` uses a 4,096-packet channel and batches up to 64 packets while leaving
the production TCP and UDP buffer defaults intact.

The harness records `GOMAXPROCS`. Isolated helper processes validate both
resource profiles at `GOMAXPROCS=1` and `GOMAXPROCS=2`, so changing the runtime
scheduler setting cannot contaminate the parent test process. This is still a
scheduler surrogate, not an endpoint-specific CPU quota or a physical mobile
device. Suspend/resume and explicit operating-system memory ceilings are not
modeled.

## Filters and commands

The DB-backed route fixtures use the standard local server test environment:

```sh
export WARP_ENV=local
export WARP_SERVICE=test
export WARP_DOMAIN=bringyour.com
export WARP_BLOCK=test
export WARP_VERSION=0.0.0
export BRINGYOUR_POSTGRES_HOSTNAME=local-pg.bringyour.com
export BRINGYOUR_REDIS_HOSTNAME=local-redis.bringyour.com
export GOMAXPROCS=10
```

Correctness commands must not inherit an opt-in measurement, expected-failure
probe, or isolated resource-helper selection from an earlier shell:

```sh
unset CONNECT_PERFVAR_MEASURE CONNECT_PERFVAR_FAILURE_PROBE
unset CONNECT_PERFVAR_RESOURCE_HELPER CONNECT_PERFVAR_RESOURCE_HELPER_NAME
```

The canonical complete correctness gate runs the whole package and keeps every
DB-backed fixture serial:

```sh
go test -p=1 ./connect/perfvar -parallel=1 -count=1 -timeout=0
```

The single opt-in measurement entry point is:

```sh
CONNECT_PERFVAR_MEASURE=1 \
go test ./connect/perfvar -run '^TestPerformanceVariations$' \
  -count=1 -timeout=0 -v
```

The static low-bar baseline selects all three composite device profiles
explicitly. Their bounded payload defaults apply when
`CONNECT_PERFVAR_BYTE_COUNT` is absent:

```sh
CONNECT_PERFVAR_MEASURE=1 \
CONNECT_PERFVAR_PROFILE=cell-edge-5m-down-1m-up,cell-edge-1m-down-250k-up,cell-edge-256k-down-64k-up \
CONNECT_PERFVAR_WORKLOAD=tcp,udp,latency-under-load \
CONNECT_PERFVAR_RESOURCE=mobile-surrogate \
go test ./connect/perfvar -run '^TestPerformanceVariations$' \
  -count=1 -timeout=0 -v
```

This command is a measurement campaign, not part of the ordinary correctness
gate. Record all five traces, including failures and invalid calibrations, in
`MEASUREMENTS.md` before drawing a transport comparison.

The dynamic low-bar campaign isolates capacity, outage, and MTU transitions.
The profiles enforce one-hop TCP/TCP-warmed semantics and their 2 MiB payload
default when `CONNECT_PERFVAR_BYTE_COUNT` is absent:

```sh
CONNECT_PERFVAR_MEASURE=1 \
CONNECT_PERFVAR_PROFILE=cell-edge-rate-collapse-recover,cell-edge-outage-1s-recover,cell-edge-mtu-reduction-recover \
CONNECT_PERFVAR_WORKLOAD=tcp,tcp-warmed \
CONNECT_PERFVAR_TOPOLOGY=one-hop \
CONNECT_PERFVAR_EXTENDERS=0 \
CONNECT_PERFVAR_RESOURCE=mobile-surrogate \
go test ./connect/perfvar -run '^TestPerformanceVariations$' \
  -count=1 -timeout=0 -v
```

The focused H3 lane-selection gate holds the seed, profile, mobile resource
surrogate, product 1,280-byte inner MTU (`connect.DefaultMtu`), and exact
64 KiB upload constant. Production H3 permits one complete DATAGRAM fragment
per message; the fragmented test raises the limit explicitly and is never a
production-settings assertion:

```sh
go test ./connect/perfvar \
  -run '^(TestH3LowBarFullTcp(ProductionHybridTrack|FragmentedPacketTrack|SingleDatagramMtuTrack|OneDatagramHybridTrack|LegacyStreamTrack)|TestH1LowBarFullTcpStreamTrack)$' \
  -count=1 -timeout=10m -v
```

Run each candidate in five fresh processes for a measurement comparison. The
ordinary multi-test command above is a correctness and lane-classification
gate; it is not a cold-process distribution. Current measured values and the
historical comparison boundary are recorded in `MEASUREMENTS.md`.

The production-hybrid recovery line distinguishes timeout, selective-gap,
tail, cumulative, and exact-carrier-change writes for both DeviceLocal and the
provider. Lane classification is based on the route that accepted each exact
Transfer frame: a hybrid stream write must not consume DATAGRAM flight, while
withdrawal of that accepting route must produce a carrier-change recovery
without waiting for the nested eight-second stream interval. Focused Connect
tests separately prove that adding a sibling while the original route remains
active does not generate a duplicate.

Available controls are comma-separated sets unless stated otherwise:

```text
CONNECT_PERFVAR_MEASURE=1
CONNECT_PERFVAR_ROUTE=p2p-fast|p2p-legacy|exchange-h1|exchange-h3|exchange-auto|p2p-fast+exchange-h1|p2p-legacy+exchange-h1
CONNECT_PERFVAR_PROFILE=<one or more exact profile names>
CONNECT_PERFVAR_WORKLOAD=tcp|tcp-warmed|tcp-parallel|quic|udp|latency-under-load|web
CONNECT_PERFVAR_DIRECTION=upload|download
CONNECT_PERFVAR_TOPOLOGY=one-hop|three-hop|five-hop|nine-hop|split-exchange
CONNECT_PERFVAR_INTERNAL_PROFILE=<exact profile name for split-exchange>
CONNECT_PERFVAR_EXTENDERS=0|1
CONNECT_PERFVAR_RESOURCE=default|mobile-surrogate
CONNECT_PERFVAR_SEED=<decimal integer>
CONNECT_PERFVAR_RUN_COUNT=<positive decimal integer>
CONNECT_PERFVAR_BYTE_COUNT=<positive decimal byte count>
CONNECT_PERFVAR_LOGICAL_LANES=0|1|4|8
CONNECT_PERFVAR_FEATURE=defer-timeout-resend|fast-path-size-aware
```

Defaults are all four routes, `clean-lan`, `tcp`, both directions, `one-hop`, no
extenders, default resources, no features, seed `20260810`, five fresh
repetitions, and a 32 MiB payload subject to the profile-specific reductions
described above. `CONNECT_PERFVAR_FEATURE` explicitly selects production
settings under measurement (connect/FLIGHTGATEFIX.md §13.5 and §13.6):
`defer-timeout-resend` sets
`SendBufferSettings.DeferTimeoutResendWhileCumulativeProgress` and
`fast-path-size-aware` sets
`P2pTransportSettings.FastPathSizeAwareAdmission` on both endpoint Clients. An
empty selection leaves every existing scenario identity unchanged; a non-empty
one is part of the identity and of the profile hash.
Connect revisions `332c0e30` and `69a006b3` already default
`DeferTimeoutResendWhileCumulativeProgress` to true. For a comparison against
the 2026-10-02 runner, leave `CONNECT_PERFVAR_FEATURE` empty on both arms;
explicitly selecting `defer-timeout-resend` creates a different scenario
identity.
Logical Transfer data lanes default to `0` (disabled). A nonzero selection is
applied to both full-TUN endpoints but not to direct underlay calibration, and
is recorded in the scenario identity. Use `1` to isolate the cost of sequence
negotiation from fan-out, then compare `4` and `8` for cross-flow isolation.

Unknown values fail. Unsupported workload/direction pairs are skipped. An
extender selection retains only exchange H1. If the filters leave no supported
scenario, scenario resolution fails instead of silently substituting another
one. Dynamic cell-edge names are valid only for the application profile; they
are rejected as `CONNECT_PERFVAR_INTERNAL_PROFILE` values because no schedule
is applied to an internal exchange link.

Performance measurements reject the race detector. The complete non-DB
correctness and ownership tier runs under `-race` with `-short`:

```sh
go test -race -p=1 ./connect/perfvar -short -parallel=1 \
  -count=1 -timeout=30m
```

The DB-backed end-to-end fast-P2P MTU fixtures remain in the complete serial
correctness tier. The short race tier retains their deterministic timeout,
geometry, and ownership kernels without turning simulated-network wall time
under race instrumentation into a transport result.

Run the canonical production destination/stream-alias gate from the server
repository before a schema-13 campaign:

```sh
(
  cd ../connect
  go test -race . -count=1 -timeout=30m \
    -run '^(Test(SendSequenceContractUsesFinalDestinationWithStreamAlias|ReceiveAckUsesDestinationOnlyRoute|VerifiedReceiveContractAliasSurvivesSequenceAndStreamGenerations|IntermediaryStreamSequenceMatchesAdjacentDestinationsBothDirections)|TestP2pStreamProbe(ReadyAcrossOneThreeFiveAndNineHops|IncompleteMiddleHopIsNeverApplicationEligible|MultipleDestinationAliasesShareReadyTransport))$'
)
```

The focused serial DB gate consumes those semantics through real one-hop and
multihop P2P fixtures:

```sh
go test -p=1 ./connect/perfvar -parallel=1 -count=1 -timeout=0 -v \
  -run '^(TestFullTunConstructionRollbackClosesReady(OneHop|ThreeHop)P2pRoute|TestProductionStreamP2pExtendedTopology|TestFullTunP2pFast(OneHop|ThreeHop|FiveHop|NineHop)TopologyCorrectness|TestFullTunP2pFastThreeHopExtendedApplicationWorkloadsCorrectness)$'
```

The schema-13 campaign blockers are also an explicit serial DB gate:

```sh
go test -p=1 ./connect/perfvar -parallel=1 -count=1 -timeout=0 -v \
  -run '^(TestPerfvarCorrectnessFixtureJoinsPremeasurementPackPublication|TestPerfvarSingleRegion(500ms|1000ms)EveryRouteCorrectness|TestPerfvarEveryRoute(ApplicationWorkloadDirections|MobileSurrogate|WarmedTCPDirections)Correctness|TestPerfvarExtremeProfileRoutesCorrectness|TestPerfvarRegionalWarmedTCPThirtyTwoMiBCorrectness)$'
```

These focused commands diagnose the production alias and campaign contracts;
they do not replace the canonical complete correctness gate above.

The known P2P 1,280-byte MTU limitation has a separate, intentionally
failure-oriented diagnostic:

```sh
CONNECT_PERFVAR_FAILURE_PROBE=1 \
go test ./connect/perfvar -run '^TestFullTunP2pFastMtuBlackholeDetection$' \
  -count=1 -timeout=5m -v
```

## Measurement lifecycle

Each repetition is fresh and performs:

1. derivation and recording of distinct deterministic per-segment trace seeds;
2. untunneled calibration with the resolved end-to-end profile;
3. construction of a real server, exchange, device, provider, TUN, NAT, and
   selected carrier;
4. exact route-readiness traffic and P2P promotion when applicable;
5. an exact fixed-point boundary joining application and provider source
   publishers, live flow entries, send-Pack publication, every directional
   scheduler, and every P2P receive-admission generation while baselining only
   an unchanged unread Pion control backlog;
6. connection/NAT setup or an explicit warmup, followed by a second exact
   boundary, fresh route-local maximum epochs, and a workload-local carrier
   snapshot;
7. one timed, verified application workload;
8. an exact post-workload fixed-point join in the same
   source-to-Pack-to-carrier order and workload-local carrier, simulator,
   process, allocation, and timing snapshots;
9. ordered teardown, strict P2P receive-credit drain, and bounded
   handler/exchange idle checks.

For `latency-under-load`, the nested bulk helper crosses its exact quiescent
carrier-snapshot boundary and publishes its start hook before loaded probes are
admitted. Probes therefore cannot keep that pre-load boundary perpetually busy.
Every early-error path cancels and joins the nested bulk transfer before it
returns.

Pack failure diagnostics retain raw recoverable and provider-datagram counts.
An owned UDP admission refusal can belong to both categories; an explicit
monotonic overlap counter makes the allowed probe-scope gate their union,
not their sum. Outside that scope only the existing recovery allowance applies.
Invalid overlap/backward counters and unrecovered unclassified failures remain
fatal. Probe attempt/success/failure counts and percentile sample rules are
unchanged.

Construction is transactional. Every acquisition boundary can inject a
failure, and rollback synchronously closes the exact partial graph while
continuing after independent cleanup errors. Transport callbacks publish route
events to an unbounded test-only queue and return without taking controller
locks; setup and measurement use ordered fences, and teardown first stops
callback producers, then joins the controller. Generated, provider, and
intermediary clients use `Client.CloseAndWait`, which closes admission and
joins stream, transfer, contract, encryption, and control workers before pool
reconciliation.

Execution is run-major rather than scenario-major. Compared routes stay
adjacent for one trace, and their first position rotates deterministically on
successive repetitions. This prevents every H1 sample, for example, from
always running on a colder host than every H3 or P2P sample.

The route-ready probe is outside the workload timer. Setup duration remains a
separate result. Each run has a topology-, workload-, RTT-, rate-, flow-, and
payload-aware outer context with a 12-minute floor and a 45-minute ceiling.
Workload deadlines scale with modeled RTT, bottleneck rate, and aggregate bytes
sharing that bottleneck.

The calibration profile is composed from the application and provider access
segments for exchange. For P2P it uses the direct profile oriented from the
application user's perspective.

Composing a declared loss-free segment preserves the other segment's exact
loss model and parameters, including burst state transitions and every-N
packet loss. Only two lossy segments use the stationary independent-loss
approximation. Previously, even clean provider access changed cell-edge burst
loss into independent loss; measurements made before that correction are not
interchangeable with corrected calibration. Freeze and rebuild both arms for
a new comparison; retain earlier calibration-invalid records as failures.

Direct latency-under-load bulk timing ends when the receiver consumes the
payload, before mandatory probe-reader and sender/server joins. Cleanup time
is not transferred-byte time and must not reduce the calibration goodput;
the full-TUN bulk helper likewise fixes its result before probe cleanup.
Earlier direct measurements included those joins, so a timing-fix comparison
also requires both arms to be rebuilt and rerun from the same frozen source.

A run is calibration-valid only when untunneled goodput is at least 10% above
tunneled goodput. A correct but calibration-limited run keeps its measurements
and receives an `invalid_reason`; it must not support a route-throughput claim.
This 10% rule identifies obvious simulator ceilings but is weaker than the
original aspirational two-times headroom target.

### Optional separated shaped-link gates (schema 17)

`CONNECT_PERFVAR_GATE_PROTOCOL=shaped-link-v1` is an explicit instrument
change. It retains the schema-16 calibration flag, `invalid_reason`, filtered
legacy aggregate, all workload bytes, and every attempted run. The new
`invalid_kind: "headroom-limited"` means only that a correct tunnel came within
10% of direct goodput. Queue refusal, corruption, missing ownership, missing
samples, failed setup, and failed payloads cannot receive that classification.
Historical invalid runs remain invalid; changing a label on an old record
cannot create a shaped-link observation. Shaped-link records were schema 15
under link model version 1 and are schema 17 under version 2.

Every opted-in measurement process runs an independent fixed open-loop fixture
before and after its complete matrix. It submits exactly 8,192 packets in
32-packet bursts for each of three packet sizes: 64, 1,200 and 1,500 bytes. The
64-byte cell shapes at 6.4 Mbit/s; the other two shape at 100 Mbit/s. Offered
rate is twice the shaping rate, with a two-millisecond propagation delay and
32-packet token burst. Demand never depends on the candidate's measured
goodput. All cells use the same real `directionalLink` scheduler, verify
payload/order and token/release arithmetic, and require exact drain with zero
drops. Maximum generator lateness and release lateness are each 20 ms,
release-lateness p99 is at most 5 ms, and completion must be no earlier than
the declared serialization envelope and no more than 30 ms later. These
tolerances and all demand inputs are hashed and frozen before A/A measurement.

`[perfvar-capacity]` records must bracket the matrix in the same process. Both
receipts and every workload record bind to the executable SHA-256, exact
capacity-plan hash, Go/toolchain, CPU/GOMAXPROCS, and Server/Connect source
metadata. A late generator, a missing postcheck, changed source, missing cell,
reversed boundary, or false `valid` field fails the process. The consumer
recomputes all gates from raw counts and times. A standalone capacity run is
an instrument A/A diagnostic, never a substitute for workload coverage:

```sh
GOMAXPROCS=8 CONNECT_PERFVAR_CAPACITY_ONLY=1 \
go test ./connect/perfvar -run '^TestPerfvarShapedLinkCapacityMeasurement$' \
  -count=1 -timeout=1m -v
```

The fixture certifies raw scheduler service and fidelity for the bounded
one-hop cell-edge profiles with access rates at most 5 Mbit/s, including their
declared dynamic phases. It does not certify a 1-Gbit/s clean-LAN protocol
ceiling, gVisor or Pion CPU capacity, physical radio service, or device memory.
The added fixture also changes allocator/scheduler history, which is another
reason fresh A/A and compatible source baselines are mandatory.

With passing capacity receipts and complete correctness/ownership evidence,
the additional `shaped_link` aggregate includes all five nested runs. The
version-2 comparator qualifies latency/setup, stall counts, wire efficiency,
and host memory separately from throughput. Goodput, duration, and the
tunnel/direct efficiency ratio still require the legacy 10% headroom on
every nested run. Outside the bounded shaped-link scope, every metric still
requires that headroom. The consumer independently recomputes legacy and
full-denominator aggregates and checks both against the emitted values.

The comparison unit remains a fresh process, with six complete processes per
arm and five nested repetitions. If any paired process cannot qualify a
metric, that entire metric cohort stays unqualified; the comparator never
selects a favorable subset. It reports planned, observed, correct, and
qualified nested-run counts plus every exclusion reason. Other qualified
metrics can expose regressions. `PARTIAL_METRIC_COVERAGE` preserves their
statistics, but cannot issue a passing full-PERF receipt or promote a baseline.
Even a statistically improved latency result does not promote unqualified
throughput. Schema 16 remains the default until the new instrument's frozen
A/A study and baseline are recorded in `tests/PERFVAR-MEASUREMENTS.md`.

Unqualified metrics remain in the predeclared Holm family, equivalent to
unavailable p-values of one. Their removal cannot make another metric's
significance easier. With six paired processes, the two-sided exact
randomization p-value cannot be below `2/64 = 0.03125`; Holm adjustment across
the full matrix therefore cannot establish an improvement at alpha 0.05.
The existing harmful-shift confidence-interval guard still blocks a material
negative shift. This protocol preserves the agreed sample count and method;
a larger, separately preregistered study is needed to establish improvements.
An A/A capacity result or `INDISTINGUISHABLE` verdict is not proof of adequate
power or automatic baseline promotion.

### UDP provider-return admission diagnostic (2026-09-30)

The retained `p2p-legacy` / `cell-edge-5m-down-1m-up` download diagnostic
offered 468 datagrams in each of two repetitions. Its exact provider-return
prefixes rejected 93 and 80 packets, with zero provider return-queue drops.
The bounded Pack samples identify `pack-admission`, no ACK, zero timeout,
and no enclosing-owner recovery. These are provider **source admission**
failures, not Pion receive-credit or modeled-link receiver drops. The Pack
sample prefix is not token-correlated with individual return items; it must
not be represented as such. Both runs remain incorrect under the unchanged
all-source-admitted gate.

`connect/TestProviderUdpReturnAdmissionIdentifiesFullCarrierFallback`
independently tests the actual provider singleton-batch, direct-write and
fallback owners with an explicit physical-write barrier. A ready carrier
admits all 468 offers directly. With service stopped, 212 direct admissions
and 32 queued admissions precede 224 typed refusals; each refusal follows an
attempted zero-wait direct write to the full carrier. Every admitted identity
drains exactly once after release, and the source immediately recovers. The
four route slots, 32 Pack slots, 256-KiB compact queue and shared reservation
remain unchanged. This proves the capacity/refusal mechanism, not the exact
historical SCTP service trace or that all available byte allowance is used.

The existing detached real-SCTP cell-edge ledger also exposes refusal and
retained-memory lower bounds above its fixed association allowance. Its clean
warmup omits historical ICE/DTLS/control draws, so it is a discriminator, not
a replacement PERFVAR result. Neither larger buffers, blocking shared UDP
workers, nor bypassing logical-group ownership is justified by these results.
That diagnostic did not change production policy or correctness/memory gates.

The subsequent UDP socket-return implementation reserves bounded ownership
from the existing parent before consuming a datagram. Exhausted
credit pauses/rearms the exact socket registration; one prepaid read owner per
flow remains recoverable through zero-wait Pack refusal. Established client
UDP sends and actual provider UDP socket returns now both default to NoAck,
following the matched-policy study below. Explicit ACK mode retains delivery
past ordinary ACK timeout. Legacy public provider callbacks and ICMP retain
their existing policy; this is not qualification of an all-IP-return invariant.

Queued cancellation is joined before the original read owner is released.
Once a reliable send item has been materialized, provider/flow teardown cannot
withdraw that flight or its charge; it detaches and the later ACK/error
retires it. Public borrowed batch observers use the existing bounded receive
dispatcher, so an observer cannot block the shared socket reader. A full
observer queue leaves the same prepaid read owner pending, without increasing
queue capacity. Each detached ACK capsule charges 2 KiB from the unchanged
parent allowance, including its bounded attribution/evidence graph; the
deterministic known-structure-plus-runtime envelope is 1,504 bytes on the local
64-bit build. This is an accounting envelope, not whole-process measurement.
Kernel receive buffering remains finite: socket/OS loss is a
separate observation, never an excuse for a software Pack-admission drop.

Deterministic coverage is in `connect/ip_datagram_return_read_test.go`,
`ip_provider_datagram_{ack,return,fanout}_test.go`, and
`transfer_prepared_{memory,handoff}_test.go`. It includes no consumption before
credit, descriptor-generation safety, fair rearm, cancellation before/after
materialization and physical write, late ACK after provider close, receiver
injection withholding ACK, exact credit release, and public callback ownership.
The historical opt-in research-contract test is not a GREEN qualification of
this narrower socket-only policy.

The matched-policy study below informs this policy choice. The immutable old
NoAck control retains its diagnostic history, but cannot establish an ACK-policy
speedup because it used a different provider ownership mechanism. Compare
source admission, delivery/service and loss, raw throughput/latency, wire and
recovery work, kernel drops, and memory endpoints/peaks in the full denominator.
The existing calibration, correctness, and absolute memory gates stay in force.
Focused normal/race passes alone do not establish performance or memory
non-regression, and the previous absolute memory failure is not excused by a
relative improvement.

### Matched UDP ACK-policy study

`CONNECT_PERFVAR_FEATURE=udp-transfer-ack` selects ACK-required delivery for
both established client UDP sends and actual provider UDP socket returns.
`udp-transfer-noack` selects NoAck at both of those same boundaries. The flags
are mutually exclusive and apply per fixture; a missing endpoint setting is
an error. The ACK arm overrides direct-route and legacy UDP-collapse demotion.
The NoAck arm retains the same prepaid socket-read owner and bounded local
admission retry as the ACK arm. An accepted NoAck write is not peer-ACK evidence.
Borrowed public provider callbacks, ICMP, initial provider-race control sends,
and opening-contract reliability are outside the established-UDP policy switch.

The source-identical arms replay identical impairment traces, while their
scenario hashes and recorded features stay distinct. The focused matrix is
`p2p-fast,p2p-legacy` ×
`clean-lan,cell-edge-5m-down-1m-up,cell-edge-1m-down-250k-up` ×
`upload,download`, with `udp`, one hop, default resources and the unchanged
payload, offered rate, seed, deadline and memory allowances. Freeze six paired
fresh processes per arm before execution, alternate ACK/NoAck order by pair,
and retain five nested repetitions per cell: 60 runs per process, 360 per arm.
Repetitions are nested observations, not independent processes. No old
asymmetric result may be pooled into either arm. Canonical runner receipts
continue to require their full no-feature matrices; this focused study is a
separate diagnostic cohort and cannot replace a full campaign.

Each process uses the ordinary `TestPerformanceVariations` entry point with
`CONNECT_PERFVAR_MEASURE=1`, `CONNECT_PERFVAR_RUN_COUNT=5`,
`CONNECT_PERFVAR_WORKLOAD=udp`, `CONNECT_PERFVAR_TOPOLOGY=one-hop`,
`CONNECT_PERFVAR_ROUTE=p2p-fast,p2p-legacy`, both directions and the three
profiles above. Set exactly one policy feature and record the effective
`GOMAXPROCS=8`, source/tool hashes, process identity and arm order. The
coordinator schedules CPU-exclusive performance processes.

The prerequisite selectors are `TestUdpTransferMatchedWirePolicy`,
`TestProviderDatagram*`, `TestDatagramAdmissionObservation*`,
`TestPerfvarUdpTransferPolicy*`, `TestNoAckSendTrackerExactOwnerRecoveryOnly`,
and `TestFullTunMatchedUdpTransferPolicies`, with normal and race coverage.
The held-writer test proves that one refused input is retained and later
delivered once, rather than treating arbitrary retries as successful delivery.
Optional NoAck observations defer only synchronous admission refusal until
that exact owner completes; overflow and accepted route-write errors remain
failures. Packet loss on the modeled link stays separate from software loss.

Compare delivered/offered datagrams, corruption/duplicates/reordering,
software admission and receive drops, modeled underlay drops, Transfer resend
and ACK work, useful throughput, p95 latency, wire cost, and Go memory
endpoints/peaks. The ordinary provider-source gate requires every measured
socket return to be accounted for; a shortfall may be OS/socket loss but must
remain a failure with its observed boundary. The userspace harness cannot
infer per-socket kernel-drop counts from a process-global host counter: report
that limitation explicitly and collect platform-native socket-drop evidence
where available. Keep all existing absolute correctness/memory gates.

The completed diagnostic cohort and immutable evidence hashes are recorded in
[`tests/PERFVAR-MEASUREMENTS.md`](../../../tests/PERFVAR-MEASUREMENTS.md)
under record `udp-matched-policy-20260930-01`. All 720 runs were correct and
valid under the UDP gates, with 360 matching trace pairs and no software,
source-NAT or unexpected modeled drops. Across matched observations, the
NoAck/ACK median useful-goodput ratio was `0.99994`, wire-byte ratio `0.91369`,
and peak heap-plus-stack ratio `0.94989`; the lowest cell median goodput ratio
was `0.99366`, with a lowest independent-process cell median of `0.95634`.
These are descriptive userspace measurements, not a statistical
equivalence or physical-device qualification. The p95 latency ratio `0.87428`
is for delivered datagrams only and excludes lost datagrams. The P2P legacy
cell-edge-1m upload cell had a `1.048` median p95 ratio, so this does not claim
improved latency in every cell.

NoAck delivered `115,409 / 115,620` datagrams; ACK delivered all `115,620`.
The `211` missing NoAck datagrams (`0.1825%` of all offers) occurred only on
shaped profiles: P2P fast lost 55 download/13 upload at cell-edge-1m and
112 download/13 upload at cell-edge-5m; P2P legacy lost 1 download/17 upload
at cell-edge-5m. Clean-LAN lost none. Socket/OS drops were not independently
measured. Transfer recovery resend/probe writes fell from `5,955` to `42`, and
compact recovery ACK observations from `30,992` to `618`. These carrier
counters include setup/contract/control work, not only application UDP ACKs.

Given the requested best-effort, bandwidth-limited UDP behavior, these results
support symmetric established-UDP NoAck as the default. It preserves the
bounded local admission owner while avoiding Transfer retransmission and
head-of-line retention for ordinary datagrams. It accepts the demonstrated
delivery loss instead of claiming reliability equivalent to ACK mode. Both
endpoint settings remain selectable for the ACK control. Initial provider
selection, contract opening, TCP, ICMP and public callback policies keep their
explicit scopes above. Full PERF, absolute mobile memory gates and physical
device acceptance still require their own retained-source qualification;
this cohort did not promote a baseline.

## Result format

Schema version 16 emits one compact JSON record per run and one aggregate JSON
record per scenario. Every line begins with `[perfvar]` so records can be
extracted from `go test -v` output.

Schema 10 added bounded H3 hybrid-stream queue occupancy, lifetime maxima,
wait count/duration, and oversize-refusal counters. Schema 11 adds
`recovery_write_error_count` to each Client recovery lifetime endpoint and
interval delta. A recovery attempt is counted when Transfer tries route
admission; a recovery write error is counted separately when that admission
fails. This distinction prevents a frame accepted by a bounded carrier queue
but not yet physically written at measurement completion from being
misclassified as a successful wire retry. Schema 12 records the resolved
`application_mtu` independently from the physical profile and adds
generation-safe device/provider direct-carrier affinity observations.

Schema 14 adds `carrier.app_tcp` and `carrier.provider_congestion_drops`, read
only at the existing frozen workload boundaries. App TCP reports gVisor inner
endpoint sent/received segments, retransmits, timeouts, fast retransmits, and
slow-start retransmits across all app connections, including loaded probes.
It does not observe the host egress peer's TCP retransmits or H1 outer TCP.
Provider congestion reports interval ingress NAT, return queue, and return send
drop packet/byte counts. Both observations expose availability and endpoint
generation changes; unrelated endpoint lifetimes are never subtracted. These
fields are diagnostics and do not change gates or boundary readiness. The new
instrument schema requires a fresh A/A study under `RUN-MAIN.md`.

Schema 16 adopts link model version 2, which bounds each directional queue by
its serialization backlog alone; schemas 14 and 15 used version 1, which also
charged packets in the propagation delay line against the queue. The opt-in
shaped-link record moves from schema 15 to 17 with it. The combined profile
hash and the diagnostic TCP and DoH recovery identities also include the link
model version, so results from the two models never share a schema or a
compatibility key; trace seeds are unchanged. Link snapshots keep `queued_*`
as link ownership, which includes the delay line, and add `buffered_*`
serialization-backlog occupancy with lifetime and interval maxima. The first
schema-16 results require a fresh A/A study.

A run record includes:

- record, schema, and run-schedule versions, run index, scenario hash, and
  combined profile hash;
- the per-run trace version, identity hash, and application/direct, provider,
  and internal-link seeds;
- the complete resolved scenario, including application and provider profiles,
  the separately resolved application TUN MTU, and any exact dynamic schedule;
- Go, OS, architecture, CPU, `GOMAXPROCS`, race mode, server revision and dirty
  state, Connect revision and dirty state, content hashes of both complete dirty
  worktrees, and the `userspace-same-host` label;
- untunneled and tunneled workload results, including acknowledged schedule
  offsets and link scope when a dynamic profile is selected. Loaded-latency
  probes use a fixed offered rate with explicit attempt, success, and failure
  counts so timeouts cannot silently reduce demand;
- route setup duration, tunneled/underlay efficiency, and useful/wire
  efficiency;
- directional simulator snapshots and P2P fast/legacy carrier counters;
- interval-scoped device and provider remote packet/byte totals, with an exact
  per-transport partition for H1, H3, H3Dns, H3DnsPump, P2P, and unknown. The
  top-level totals remain the aggregate; local and blocked packets do not enter
  a carrier and therefore have no transport row;
- interval-scoped H1, H3, H3Dns, and H3DnsPump carrier-to-route queue drops,
  plus H1 reliable-control refusal, for both device and provider platform
  transports. Any such refusal invalidates a throughput sample;
- generation-safe device/provider direct-carrier affinity, including preferred
  and reply-affinity H1/H3 writes, preferred-route backpressure, policy
  activation and route changes, and selector-local H1-timeout failover;
- interval-scoped H3 lane counters for device and provider, separating
  DATAGRAM messages/fragments/bytes from reliable-stream messages/bytes and
  retaining malformed, checksum, reassembly, and send-error attribution. H3
  hybrid-stream records also include current and lifetime-maximum queued
  messages/bytes, wait count/duration, and oversize refusal count;
- interval-scoped Pack/byte and ACK receive-handoff drops for the device,
  provider, and stream-P2P intermediary Clients, with explicit generation-change
  flags and both raw lifetime endpoints instead of subtracting unrelated
  lifetime counters;
- interval-scoped Transfer timeout, carrier-change, selective-gap, tail,
  cumulative, contract, explicit NoAck admission bypass, flow-reserve
  selection/use, and unreliable-flight recovery for the same Clients, with
  generation-change flags and raw lifetime endpoints for maxima. Recovery
  route-admission errors are separate from recovery attempts;
- application-bridge batch count, packet count, and maximum batch size;
- correctness, failure stage, failure reason, calibration-invalid reason, and
  process-wide goroutine point samples taken immediately before and after the
  run's synchronous lifecycle boundaries. These samples are diagnostic only;
  they are not a quiet-time guess or proof of leak freedom.

Failure stages include `calibration`, `route-readiness`,
`measurement-boundary`, `workload`, and `verification`. These failures produce
records and later repetitions still run. Invalid filters and failures that
prevent scenario identity or test-environment construction remain fatal.

The aggregate includes total, correct, failed, and invalid run counts;
individual correctness and validity vectors; median, p95, and worst goodput and
duration; median setup, latency, loaded latency, efficiency, and wire
efficiency. Failed and calibration-invalid runs are excluded from numeric
throughput aggregation but remain in completion and validity counts. Every
comparison must still inspect `individual_run_valid` and `invalid_run_count`.

After emitting every selected scenario, the test reports an error if any
repetition was incorrect. This preserves all diagnostic records without making
partial completion appear successful.

## Correctness coverage

Ordinary tests currently provide:

- deterministic simulator replay, loss, rate, queue, delay, duplication,
  reorder, MTU, update, close, receiver isolation, and batch gates;
- lock-free Client receive-handoff counter baselines, interval subtraction,
  generation-change handling, and fixed-point crossing detection;
- lock-free platform-carrier receive refusal baselines across replacement
  generations, interval subtraction, and measurement invalidation;
- clean route-level delivery for exchange H1, exchange H3, exchange Auto, P2P
  legacy, and P2P fast;
- exact bidirectional full-TUN TCP for all four forced routes and exchange Auto;
- route-local bandwidth-delay-product warmup on the same TCP connection,
  followed by a fresh source-to-carrier boundary and exact measured payload;
- warmed TCP in both directions on all four carriers, plus representative
  32 MiB measured phases after 500 ms and 1 s route-local BDP warmups. The H3
  500 ms upload and P2P-fast 1 s download gates pass with exact payloads; the
  latter retains a 256-KiB P2P carrier queue and a separate 256-KiB Client
  ReceiveSequence handoff bound rather than converting high RTT into unbounded
  memory;
- exact bidirectional TCP on all four carriers with 500 ms and 1 s of
  application-user-to-`server/connect` round-trip latency;
- clean full-TUN parallel TCP, UDP in both directions, inner QUIC, web, and
  latency-under-load; inner QUIC uses a 1,200-byte Initial across the
  1,100-byte application MTU and therefore covers IPv4 fragmentation and
  reassembly in both tunnel directions, with complete UDP policy inspection at
  device and provider boundaries and original-fragment delivery through
  Transfer. Retained gVisor ID-zero fragment groups receive distinct nonzero
  wire identities before parallel H3 routing, and an interleaving regression
  proves both datagrams reassemble independently;
- upload and download latency-under-load use disjoint 64-bit idle, loaded, and
  post-load probe sequence ranges, so a long low-rate or race-instrumented
  loaded phase cannot overlap the post-load namespace. The ordinary correctness
  gate retains 2 MiB per loaded direction; its race tier uses 256 KiB per
  direction to exercise the same protocol/lifecycle path without turning a
  correctness check into a five-minute throughput limit;
- P2P fast under the LTE loss model and exchange H3 under seeded independent
  loss;
- exchange H3 at a 1,280-byte outer MTU and P2P fast at a 1,500-byte outer MTU;
- exact inner TCP recovery across a 300 ms bidirectional outage for P2P fast
  and exchange H3;
- exact low-bar full-TUN TCP through production one-DATAGRAM/stream H3,
  explicit fragmented H3, legacy stream H3, and H1 controls, including
  per-lane classification and DATAGRAM integrity accounting;
- clean, 500 ms, and 1 s production extender carrier paths plus a clean
  full-TUN exchange H1 extender path;
- exact full-TUN TCP in both directions over one-, three-, five-, and nine-hop
  fast-P2P topologies, with per-hop carrier attribution and non-adjacent route
  rejection;
- exact full-TUN TCP in both directions over split H1 and H3 exchange
  topologies, with two real server edges and internal-link attribution;
- warmed TCP and inner QUIC over three-hop fast P2P, and inner QUIC over split
  H3 exchange;
- a scheduled rate/delay/jitter/loss change and restoration during one live
  exchange H3 TCP stream;
- campaign-selectable device-only rate-collapse, one-second-outage, and live
  outer-MTU traces shared by direct calibration and all one-hop carriers, with
  exact event-boundary/link observations and incomplete-trace rejection;
- platform network-change reconnect, P2P-to-platform fallback and restoration,
  and controlled P2P address migration through production hooks;
- isolated `GOMAXPROCS` sweeps and repeated goroutine, heap, and checked-out
  message-pool reconciliation for both resource profiles;
- deterministic scenario filters, hashes, high-latency access scope, and
  failure-aware aggregates, including dirty-worktree content hashing;
- exact application and provider flow-marker lifecycles, send-Pack publication,
  carrier and receive-credit fixed points, route-local maximum epochs,
  final-destination suppression through an adjacent peer's authenticated stream
  alias, generated platform-transport ownership, and deterministic cross-reset
  and stale-generation regressions;
- destination-plus-connected-source receive admission, 1,023-credit
  backpressure below Pion's 1,024-datagram queue, no-cost generation framing,
  final direct and per-hop stream router revalidation, the post-gate receiver
  fallback, and router-pending/stale-generation snapshot boundaries;
- P2P carrier-to-route and Client ReceiveSequence handoffs that both preserve
  the zero-wait admission rule while separating 256-message count headroom from
  hard 256-KiB retained-byte ceilings; the queue-derived Transfer flight leaves
  one P2P carrier slot and 16 KiB outside its 255-message / 240-KiB destination
  data flight;
- every partial-construction acquisition and ready H1, H3, direct-P2P, and
  three-hop rollback, including cleanup-error continuation;
- nonblocking route callbacks, exact FIFO publication across a linked-queue
  gap, unbounded burst retention, close/admission ordering, route-state overlap
  refcounts, and observer close/wakeup behavior; and
- blackhole cancellation and held terminal-receipt barriers for TCP, QUIC,
  loaded latency, and both UDP directions.

UDP loss is a measured outcome, but corruption and invalid sequence accounting
are correctness failures. Forced P2P requires its selected fast or legacy
counters and zero fallback. Forced exchange requires zero P2P payload. Teardown
waits for the real handler, exchange, simulator, and route workers.

## Remaining interpretation limits

The following boundaries are intentionally outside this single-host harness
and must not be inferred from its results:

1. Two or more serial extenders and extender support for routes other than
   exchange H1.
2. Real carrier NAT rebinding, operating-system interface replacement,
   suspend/resume, and platform VPN API behavior. The implemented migration
   case replaces a Pion userspace address and invokes the production
   network-change hook.
3. Endpoint-specific CPU quotas, physical memory pressure, battery use,
   thermal throttling, radio scheduling, and hardware offload. The isolated
   `GOMAXPROCS` cases are scheduler surrogates only.
4. Cross-process and cross-host throughput. Split exchange uses two logical
   production edges, but every process, clock, and network scheduler still
   shares one macOS host.
5. A physical-device, real-radio, or multi-host validation tier. Real iOS and
   Android capture—including application-visible behavior for a 1,200-byte
   QUIC Initial over the 1,100-byte VPN route—is the explicit next follow-up.

Two measured boundary conditions also require care:

- The P2P fast path does not currently adapt when an unannounced 1,280-byte
  outer MTU is imposed while retaining the clean 1,440-byte inner MTU; use the
  opt-in `mtu-blackhole-1280` diagnostic. A statically configured 1,280-byte
  path lowers the inner MTU and has a separate correctness gate.
- Extreme 500 ms and 1 s access profiles can expose route-readiness or workload
  timeouts. Completion ratio is part of the result and must be reported beside
  throughput from successful repetitions.

## Implementation map

```text
server/connect/perfvar/
  PERFVAR.md                    implemented scope and interpretation
  profile_test.go               profiles, validation, and hashes
  profile_schedule_test.go      dynamic profiles, replay, scope, and observations
  link_test.go                  directional scheduler and counters
  network_test.go               gVisor TUN network and Pion vnet composition
  p2p_link_net_test.go          Pion UDP scheduler and receive admission
  p2p_link_net_surface_test.go  real Pion socket-to-scheduler seam
  p2p_link_net_benchmark_test.go focused scheduler/credit benchmarks
  p2p_route_state_trace_test.go exact nonblocking P2P route lifecycle trace
  workload_test.go              route-neutral calibration workloads
  route_test.go                 server carriers and production extender
  topology_test.go              complete TUN, route, NAT, and provider path
  extended_topology_test.go     multihop P2P and split exchange fixtures
  topology_workload_test.go     full-path workload variants
  campaign_correctness_test.go  all-route/profile/workload correctness gates
  campaign_warmed_correctness_test.go long BDP-warmed correctness gates
  full_tun_construction_test.go transactional rollback and fixed-point checks
  platform_route_direct_test.go platform suppression route tests
  platform_transport_owner_test.go generated transport/client ownership
  bridge_send_tracker_test.go   exact application-source lifecycle
  provider_return_tracker_test.go exact provider-source lifecycle
  send_pack_lifecycle_tracker_test.go exact Pack publication lifecycle
  measurement_boundary_test.go  source-to-Pack-to-carrier fixed point
  events_test.go                loss, MTU, and outage integration
  resource_validation_test.go   scheduler and lifecycle reconciliation
  scenario_test.go              filters, metadata, schema, and aggregation
  performance_test.go           opt-in measured matrix
  h3_full_tun_lowbar_test.go     focused H3 lane and same-profile H1 controls
  flight_gate_mixed_test.go     mixed-route, direct-lane profile, scoped event, and window tests
  flightgate/                   pinned-provider campaign driver and readout (Go, shell entry)
  simulator_test.go             deterministic simulator validation
  race_enabled_test.go          race-build result marker
  race_disabled_test.go         ordinary-build result marker
  MEASUREMENTS.md               measured baselines and analysis
```

Production injection seams remain in the Connect and server packages that own
them. The server `connect` parent does not import this child package, and the
simulator is absent from production hot paths unless an explicit test setting
is supplied.

## Completion assessment

| Original phase | Current state |
|---|---|
| Freeze clean controls and identify results | Implemented |
| Simulator core and deterministic validation | Implemented for gVisor links; Pion adapter limitations documented |
| H3 and P2P network injection | Implemented |
| H1 and exchange integration | Implemented for one edge and two-edge split H1/H3 |
| Full TCP, QUIC, UDP, web, parallel, and loaded-latency workloads | Implemented |
| Path events and extended topologies | Implemented for selectable device-only rate/outage/MTU traces, live profile change, reconnect, fallback/restore, controlled migration, multihop P2P, and split exchange |
| Resource surrogate and baseline campaign | Mobile surrogate, isolated scheduler sweep, and lifecycle reconciliation implemented; physical devices remain external |

The harness is complete for its userspace single-host scope: it compares all
four forced routes, extended P2P and exchange topologies, controlled path
events, and explicit resource surrogates. Physical-device and multi-host work
is a separate validation tier, not an omitted code path in this harness.

The canonical current-source gate passed on 2026-08-19 with
`go test -p=1 ./connect/perfvar -parallel=1 -count=1 -timeout=0` in
1,522.654 seconds. This result validates the synthetic tier only; physical iOS
and Android radio capture remains the next follow-up.
