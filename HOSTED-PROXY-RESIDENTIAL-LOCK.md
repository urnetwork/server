# HOSTED-PROXY-RESIDENTIAL-LOCK: residential-only exits for Pro hosted proxies (2026-11-30)

The owner, 2026-11-30: "can we add a residential only lock for pro users?"

The trigger was a Pro customer who runs browser automation through a hosted HTTPS proxy. Their first proxy exited on a US hosting ASN and a later one on a cable ISP, and the target site rate-limited their sign-ins. They asked for:
- an exit on a consumer ISP in the eastern US;
- the same IP for the whole browser session;
- a proxy that fails, rather than moves, when that exit goes offline;
- whether a unique exit is reserved to their network.

Two earlier feature requests asked for the same residential-only option.

This document explains why a hosted proxy can exit on a hosting ASN today, records what exists, and designs and builds the lock.

**Conventions:**
- A statement with a `file` reference or a measurement is a fact about server `38d05e328` (origin/main) or Main on 2026-11-30.
- Measurements are read-only Main queries through `support db query` (17:05–17:15Z) and Mimir.
- **Design** marks the proposal. §9 lists what was built on the branch.
- No provider IP appears here.

## 1. Why a hosted proxy can exit on a hosting ASN today

**A hosted proxy is a full client device with windows** (HOSTED-PROXY-UNIQUE-EXIT.md §1):
- a Pro device has a quality window of 6 exits and a speed window of 1–2 (`connect/ip_remote_multi_client.go`);
- a free device has 2 + 1 (`proxy/proxy_device.go`, `defaultFreeProxyDevice*WindowSize`);
- flows spread over the window's exits, and exits rotate on their lifetime, so one browser session can leave through several IPs.

**Only native Quality members need a consumer-ISP classification.**
- `subscriber_quality_policy_version: 2` is on in Main's `provider.yml`. A native Quality member needs every live connection to be an ARIN-verified subscriber without risk (`model/provider_subscriber_eligibility.go`).
- Speed and Online members need only the common exclusions.
- A Quality request short of its count borrows Speed natives, then Online providers: "a Quality request can use independently eligible Speed or Online supply without turning an unknown subscriber classification into Quality" (`arindbctl/ARINDB.md`, "Boundary with FP2 and fallback behavior"; `model/network_client_location_model.go`, `FindProviders2`).
- The speed window draws in Speed rank mode, so it never needs the classification.

**The classification is of the connection address, not the exit.**
- `controller/network_client_location_controller.go` classifies the address the provider connects from.
- "A probed egress location does not replace the classification of that connection address" (ARINDB.md, "Runtime loading and connection facts").
- A provider whose traffic leaves through another address passes on its connection's classification, wherever its exit is. Examples are a proxy-miner slot behind an upstream, or a VPN on the provider's host.

**Hosting providers are in the pool.** Main, 17:05Z:

| Connected US providers (rollup) | Count |
|---|---|
| ARIN subscriber, no risk | 3,824 (2.6%) |
| non-Quality: hosting, unknown, excluded or ambiguous | 140,322 |
| risk | 2,711 |

| Healthy public US providers (`egress_quality`) | Providers | Distinct egress keys, 24 h |
|---|---|---|
| subscriber | 2,956 | 758 |
| not subscriber | 29,686 | 8,338 |

**Unique exit alone is not residential.** Live unique-exit assignments by their provider's rollup class:

| State | Assignments | On a subscriber connection |
|---|---|---|
| active | 13,564 | 2,010 (15%) |
| pending | 12,343 | 1,991 (16%) |
| replacing | 9,696 | 3,872 (40%) |

The allocator draws find-providers2's Quality bucket, which borrows as above (`model/proxy_unique_exit_model.go`, `findProvidersUniqueExitCandidates`).

**The classification separates hosting from consumer ISPs.** Sampling the first address of each GeoLite2-ASN prefix against the ARIN database 2026.11.22:
- all 17 prefixes of the small US hosting ASN in the report are `unknown` (non-Quality), 4 of them with risk;
- 104,808 prefixes of a large US cable ISP are `subscriber`, 37 `excluded` and 14 `unknown`;
- a large cloud host is `excluded` throughout.

## 2. What exists

### 2.1 Unique exit (HOSTED-PROXY-UNIQUE-EXIT.md §13)

**Pinning.**
- A unique-exit proxy is pinned to one provider, a fixed window of exactly one client (`model.UniqueExitPinnedLocation`, connect `FixedDestinationSize`).
- The device polls its assignment every 15 s. It confirms the exit through its own tunnel on each new assignment, and every 30 minutes after (`proxy/proxy_unique_exit.go`).

**How long the exit is kept.**
- There is no time-based rotation: the exit is kept until it fails or the customer rotates it.
- The provider's ISP can still change the address. A confirm that sees a new address keeps the exit and its `exit_id`, and only updates the stored key (`changed_unique`).
- Mimir, last 24 h: 115,240 confirms matched, 96 were `changed_unique` (0.08%), and 0 collided.

**When the exit fails.** The window has no other exit, so traffic fails while the provider is down.
- `auto` (the default): the sweeper marks the exit offline, and after the 120 s grace moves the proxy to a new unique exit, which is a new IP. The device follows within its 15 s poll. Counting the 30 s sweep, the gap is about 2.5–3 minutes.
- `manual`: after the grace the exit is held, `replacing` with reason `manual`, until `/network/proxy/rotate-exit`.
  - If the provider returns with the same IP, traffic flows again through it, but the state stays `replacing`.
  - If the provider returns with a new IP, traffic flows through the new IP. Manual does not fail closed on an address change.
- Other states: `replacing` with `cap`, `no_supply`, and the reasons `offline`, `unreachable`, `verdict`, `collision`, `cap` and `manual`.

**Exclusivity: a unique exit is unique within one network only.**
- The partial unique index is on `(network_id, egress_key)`.
- A provider carries up to K = 3 live pins across networks (`PinsPerProvider`).
- Ordinary proxies and app users of any network may use the same provider: find-providers2 does not exclude pinned providers.

### 2.2 Location
- A hosted proxy has one location: a country, a region (a US state, of 52 US regions on Main), a city, a location group, or best available. A hosted device's best available is the US.
- The location groups are country sets: the EU, the Nordic countries, and strong privacy laws. There is no "US East", and one proxy cannot name a set of states today.
- find-providers2 already takes several specs.

### 2.3 The IP classification (server/arindbctl)

**The states** (ARINDB.md, "Subscriber state and independent risk"):
- `subscriber`: a reviewed access approval, or an inference from an identified subscriber ISP;
- `excluded`: reviewed contrary use, such as hosting or transit;
- `unknown` and `ambiguous`: no identity, or conflicting evidence;
- risk, which is separate: proxy, VPN, Tor, virtual ISP or geographic.

**The clean label** is `subscriber` with `non_quality` false and no risk: `server.ArinInfo.QualityVerified`.

**The evidence:**
- registry hosting tokens (DATACENTER, VPS, HOSTING, CLOUD, COLO…) against access tokens (DSL, FTTH, DOCSIS, PPPOE, LTE…), in `arindbctl/registry_assignments.go`;
- RIS visibility and RPKI validity;
- reviewed-country checks;
- Tor, iCloud Private Relay and WARP risk lists.

**Validation against RIPE Atlas** (v13, 2026-10-05), a held-out reference:

| Measure | Value |
|---|---|
| clean-label precision | 98.08% |
| datacentre clean rate | 2.33% |
| residential recall | 52.70% |

**Where it runs.**
- api, connect, mcp and alt open the database pair at warmup. Taskworker opens it at its first score publication.
- The proxy opens none and does no IP lookups (`cli/proxy/main.go`).
- A process reads a new database only when it restarts (`server/ip.go`, memory: connect and mcp keep the old pair until restarted).

**Where the facts land.** Connection facts go to `network_client_location`, per connection. The reliability rollup summarizes them per provider about every 30 minutes (`network_client_location_reliability.arin_risk` and `arin_non_quality`; the latter includes "not verified" while the policy is on).

## 3. Design: the residential lock

### 3.1 The API (Design, built)

**`proxy_config.exit_class: "residential"`** (`/network/auth-client`), Pro only.
- Every exit of the proxy must have a residential egress class and a residential connection (§3.2).
- Any other value is refused. Absent means any exit, as today.
- It works with and without `unique_exit`. Without it, the proxy's windows still spread over several residential exits.

**`proxy_config.exit_location_ids`**, with `unique_exit` only.
- Up to 64 country, region or city ids. The exit is drawn from any of them, in place of the device location.
- This is how "US East" is expressed (§3.8).

**`unique_exit_replace: "strict"`**: manual that fails closed (§3.6).

**Results:**
- `exit.exit_class`;
- the state reasons `exit_class` (the exit stopped passing the lock) and `ip_changed` (a strict exit answered from another address);
- the state `pending`, for a strict proxy's exit that its device has not confirmed yet (§3.6).

**Refusals** (HTTP 200 with `error`; nothing is created, and neither the cap nor the rate is spent):
- `upgrade_required`: "Residential-only exits are a UR Pro feature…";
- an unknown class;
- `exit_location_ids` without `unique_exit`, over the cap, or naming an unknown location;
- `no_unique_supply`, with a residential message;
- the new `no_residential_supply`, for a non-unique locked proxy when no residential exit exists where its device draws.

**`find-providers2` `exit_class`.**
- The same filter, applied to every draw: native, borrowed Speed and Online, and named providers.
- Over http it is Pro only, answered for the request's caller (`api/handlers`, `model.FindProviders2ExitClassRefusal`):
  - The route stays public and reads no credential, except for a request with `exit_class`. That request is authenticated as an optional-auth route authenticates (`router.WrapWithInputOptionalAuthWhen`), so a Pro network can use the lock with its credential, an API key or a client token.
  - Without a credential, or for a network not on UR Pro, the answer is HTTP 200 with `error.upgrade_required`, a message and no providers: the shape auth-client refuses a Pro feature in.
  - A credential that does not verify is a 401, and an unknown class is a 400 that names the accepted value, checked before the plan as auth-client checks it.
  - The first build refused every http caller, Pro included, with a bare 500: the route read no credential, and the gate's refusal was a plain error.
- Hosted devices get it set by the platform (§3.4).

### 3.2 The classification source and its freshness

**Two facts, both required.**
1. **The egress address's class.** The egress probe's ingest (`controller/provider_egress_location_controller.go`, `SubmitProviderEgressLocation`) already holds the address the operator's `/my-ip-info` echo saw through the provider's tunnel.
   - It now classifies that address with the api's serving ARIN database: `model.ProviderEgressClassForArinInfo` gives `residential`, `risk`, `excluded`, `unknown`, `ambiguous` or unclassified.
   - It stores the class, the database's build epoch and the observed time beside the address's keyed hash, in one statement (`model.SetProviderEgressKeyAndClass`).
   - The class therefore always describes the key beside it.
2. **The connection address's class.** The rollup's `arin_risk` and `arin_non_quality` flags are false: the existing per-connection facts.

**Freshness.**
- The egress class must be no older than `ResidentialExitSettings.ClassMaxAge` (24 h), the same as a unique exit's key.
- The probe refreshes a provider about every 4 hours (`ProviderEgressProbeRefreshAge`).
- The rollup is up to about 30 minutes old. The live hard exclusions (risk, verdicts) still apply at request time.

**A new ARIN database** reaches the egress class at the api's next restart, then at each provider's next probe (≤ 4–8 h). Rows written before the deploy are unclassified, so the lock admits no provider until probes classify them (§6).

**Why the egress address and not only the connection address.** The customer sees the exit, and §1 shows the two can differ. The connection check is kept as a second, live-er fact: a provider that moved to a hosting connection since its last probe is refused before its next probe.

### 3.3 Classifying without exposing an IP
- The address is classified in the api process, where the ingest already parsed it, and then dropped. Only an enum, an epoch and a time are stored. This is the egress key's existing practice.
- The proxy computes only the keyed hash of what its echo saw, as before. It never classifies and never stores an address.
- Customers see `exit_class` and the exit's place, never the IP or its ASN.
- The mobile carrier filter (2026-12-07, `model/provider_carrier_model.go`) follows the same rule. Beside the class, the ingest stores the address's ASN and organization from GeoLite2 ASN, and the ARIN database's mark that the address's routes are a mobile network's (`origin_mobile`). Customers see only:
  - aggregate carrier lists (`/network/find-provider-carriers`), each carrier with at least 5 modern providers in the location, the only providers a lookup answers (FP2-MODERN.md, since 2026-12-14);
  - the providers find-providers2's `carrier` filter keeps, where the carrier is listed.

  A provider named by client id is answered without the filter, so no answer gives one exit's carrier, ASN or address.

### 3.4 Where the lock is enforced, and the proxy migration

| Component | What it enforces |
|---|---|
| api | auth-client validation, the Pro gate, the supply check before the create is counted, the stored `exit_class` |
| model, everywhere it runs | find-providers2's filter; the unique-exit allocator, which reads the lock again over whatever its source answers (`filterUniqueExitCandidates`) |
| proxy (`localclient.Authority.SetExitClass`) | sets the class on every find-providers2 request a locked device makes, in process. Windows, sticky redials and modern confirmations cannot remove it. The strict gate lives here too. |
| taskworker (`sweep_proxy_exits`) | moves (auto) or holds (manual, strict) a pinned exit whose provider stopped passing |

**UNIFYPROXY** (`proxy/UNIFYPROXY.md`, being deployed 2026-11-30) moves the proxy service from crisp and fireside to the edges beside lb_alt.
- It changes placement, routing and memory, and states "Not in scope: changes to lb_alt, connect or the proxy binary."
- The lock lives in the proxy binary's code and in the api, model and taskworker. It is enforced identically on old and new hosts.
- The proxy still opens no ARIN database, so the edges' 28 GiB cap and 24 GiB Go limit are unaffected.
- **Deploy concern:** roll the proxy on every host that holds locked proxies. During the migration both crisp/fireside and the edges run blocks, and an old proxy binary ignores `exit_class` in a device config.

### 3.5 No supply: an error, never a fallback
- **Create:** `no_unique_supply` or `no_residential_supply`. Nothing is created.
- **A running auto-window proxy:** its windows find only residential providers. With none, the windows are empty and requests fail. They never fall back to non-residential exits.
- **A pinned proxy whose exit stops passing:**
  - `auto` replaces it with another residential exit, or holds it as `no_supply` and retries with the existing back-off;
  - `manual` and `strict` hold it.
- **A failed lock read admits no provider:** find-providers2 returns the error, the allocator draws nothing, and the sweeper decides nothing that pass.

### 3.6 Strict pin: the same IP for the session, fail when it goes

`unique_exit_replace: "strict"` is `manual` with a gate on the device (`proxy/proxy_unique_exit.go`, `uniqueExitGate`).

**While the gate is closed, the device:**
- refuses new HTTP, SOCKS and CONNECT dials;
- ends open connections at their next read or write;
- drops WireGuard packets.

The confirm echo dials the tunnel directly and passes.

**The gate opens only on a confirm that matched the pinned address's key.** It closes when:
- the exit is pending (never confirmed): at create, and after a rotate;
- the exit is marked failing (offline, unreachable, collision, exit_class);
- a confirm sees another address;
- the exit is held.

**Confirms.** The device polls every 15 to 19 s (15 s plus up to a quarter of it). At a poll, a strict device confirms:
- while its gate is closed: always;
- while the proxy is in use, with user traffic in the last 10 minutes (`StrictInUseWindow`): when `StrictConfirmInterval` (15 s) has passed, so at every poll;
- while the proxy is quiet: when `StrictQuietConfirmInterval` (60 s) has passed. Its first traffic makes the next poll confirm.

Before the change of 2026-12-04, every open strict device confirmed once a minute. `auto` and `manual` devices confirm every 30 minutes, as before. A pinned address that comes back reopens the proxy within a poll.

**A held exit reopens only when the sweep would not hold it again.** A check that sees the pinned address answers two failures by itself, through the proxy's own tunnel: the address (`ip_changed`) and that the device reaches the exit (`unreachable`). Before it reopens the exit, the model reads the sweep's other reasons, with the sweep's own reads (`strictProxyExitFailure`):
- the provider has no bad verdict (`verdict`);
- with a lock, the provider is still residential (`exit_class`);
- the provider is not offline (`offline`);
- and, as before, the key is still free in the network and the provider is under the pin cap.

A read that fails leaves the exit held. The reads hold no database connection and no row. Before the fix of 2026-12-04, a held exit reopened whatever it was held for, except its class: an exit held for a bad verdict was open again 15 to 19 s later, until the next pass of the sweep.

**A held exit keeps its slot for a day** (owner decision, 2026-12-13: "Reserve for 24 h"; HOSTED-PROXY-UNIQUE-EXIT.md §16). A confirmed exit that is held keeps its place among its provider's K pins for 24 hours from when it went down. No other network's draw can take that place, so the pin cap never stops the reopen. After the day the place is free. The exit still reopens if its address answers while the provider has room; otherwise it stays held, with its failure as the reason, until the proxy is rotated. Before this, other networks could fill the provider while the exit was down, and the same address then could not reopen.

**A strict exit never takes a new address.**
- A confirm that sees one marks it `ip_changed`.
- A probe that sees one makes the sweeper hold it `ip_changed`.
- Only `rotate-exit` moves it, to a new `exit_id`.

**What the api reports** (`model.proxyExitApiState`). A strict exit reads `assigned` only while its gate can be open: confirmed (`active`) and with no failing reason.
- Before its first confirm, after a create or a rotate, it reads `pending`.
- From the moment it is marked failing (the device's `unreachable` report, the sweeper's `offline` mark, `ip_changed`, `exit_class`), it reads held: `replacing`, with the failure as `state_reason`. That covers the sweeper's 120 s grace, before the sweeper holds it.
- The first build reported both as `assigned`, so the Proxies list showed the exit's place while the device refused every connection.
- `auto` and `manual` proxies have no gate and read as before: `assigned` until the sweeper replaces or holds the exit.

**The residual window.** Traffic can leave from a changed address until the confirm that finds it. The longest time, when the address changes right after a confirm:

| | Until the next confirm starts | With the confirm |
|---|---|---|
| now (15 s in use) | one poll: 19 s | about 20 s |
| before (60 s) | four polls: 75 s | about 76 s |

- The last column is for an exit that answers in under 1 s. The echo's own limit is 20 s; with every echo at that limit the times are 59 s and 99 s.
- A quiet proxy has the same bound: the poll after its first traffic confirms.
- After a rotate, the old exit can answer until the device's next poll, under 19 s.
- A confirm needs the database. While it can't be read, the device keeps its gate as it was, open or closed.
- A provider that goes offline carries nothing meanwhile: its one window client is down.

**Cost** (measured 2026-12-04). One confirm is a new TLS connection through the tunnel: about 10 kB of the network's data (7.2 kB down and 1.7 kB up, plus headers), one `/my-ip-info` request (one indexed read at the api) and one row update at Main. It writes nothing to Redis.

| Strict proxy | Confirms a day | Data a day | 1,000 of them |
|---|---|---|---|
| in use, now | 5,000 | 49 MB | 58 echoes a second |
| in use, before | 1,270 | 12 MB | 15 echoes a second |
| quiet, now and before | 1,270 | 12 MB | 15 echoes a second |

- At the cap of 1,000 proxies, all in use around the clock, the confirms are 1.3 TiB of a Pro month's 10 TiB (13%; it was 3%).
- A device stays loaded up to 45 minutes past its last traffic, and is not confirmed once it is closed. About 60% of all loaded devices had no traffic in the last 2 minutes (average of the day before 2026-12-04). Without the quiet interval such devices would cost as much as those in use. That is why only a proxy in use is confirmed every 15 s.
- 58 echoes a second is 0.9% of the api's requests and 0.1% of Main's commits.
- An exit sees one small connection every 15 to 19 s from each strict proxy in use, about 5 kbit/s, from at most 3 proxies (K = 3).

**For the lock in `auto` or `manual` (not strict):** a confirm that sees a new address marks the exit `exit_class`, because no probe classified that address. `auto` replaces it at once; `manual` holds it.

### 3.7 The Pro gate and caps

**The Pro gate:**
- `IsProFresh` at create, as for unique exit;
- `IsPro` (cached) for `exit_class` on the http find-providers2 route, for the network of the request's credential (§3.1).

**Caps:**
- unchanged hosted proxy caps (UR Pro: 20 active, Pro (Founder): 1,000 active; 20 creates a minute);
- K = 3 pins per provider;
- the unique-exit replacement caps (6 an hour per proxy, 10% of the network an hour), with `exit_class` counted as a failure;
- rotate at most once a minute and 60 times a day;
- `exit_location_ids` at most 64 (`UniqueExitSettings.MaxExitLocationIds`).

### 3.8 "US East"

One proxy can now name a set of states: `exit_location_ids` with the states' region location ids. On Main, US regions are `location_type = 'region'`, `country_code = 'us'`.

**This document's default definition** (an owner decision, §8): the US Census Northeast and South Atlantic divisions, which are ME, NH, VT, MA, RI, CT, NY, NJ, PA, DE, MD, DC (both of Main's DC rows), VA, WV, NC, SC, GA and FL.

Adding OH, MI, IN, KY and TN (the rest of the Eastern time zone) adds only 11 healthy residential providers (§5).

The examples repo has the snippet.

### 3.9 Effect on find-providers2, windows and CPU

**find-providers2.** A locked request adds one read per candidate batch: two primary-key lookups per candidate (`provider_egress_location`, `network_client_location_reliability`), in batches of 256. Candidates it refuses leave every draw of the request, like the post-quantum filter.
- Unlocked requests are unchanged: the field is empty and nothing is read.
- A typical request loads about 1,000 candidates, so the read is about 2,000 index probes.

**Unique-exit allocation.** Each draw reads the lock once more over its 128 candidates, in the filter. Because the draw itself carries the lock, the source returns residential providers first.

An unlocked unique-exit draw reads the lock too, over the candidates it kept, and takes the exits the lock admits last (owner decision, 2026-12-13: "Prefer non-residential"; HOSTED-PROXY-UNIQUE-EXIT.md §17). The locked proxies can take no other exit, so they keep first claim on the residential ones.

**Windows.** A locked auto-window proxy draws from a pool about a tenth the size of the unlocked one (§5). Its windows fill more slowly and refill from the same small set, and every refill is a locked find-providers2 call. A strict or unique-exit proxy builds no window to discover: it is a fixed window of one.

**The sweeper** reads the lock once per page of up to 500 assignments, for the locked ones only.

**The proxy process** adds a few atomic loads per connection, and no database or IP lookups.

## 4. What the customer gets (Design)
- **"A US East consumer ISP":** `unique_exit` plus `exit_class: residential` plus `exit_location_ids`, the eastern states.
- **"The same IP for the whole session":**
  - `unique_exit` keeps one provider until it fails or the customer rotates;
  - `strict` also stops carrying traffic once a confirm sees another address (§3.6);
  - one proxy per browser profile.
- **"Fail if the exit goes offline":** with `strict`, connections fail closed while the exit is down and reopen only on the same address.
- **Exclusivity:** unique within the network. Up to 3 networks may pin the same exit, and other users may share it. A reserved exit would be a new product decision (§8).

## 5. Supply on Main (2026-11-30 ~17:10Z, read-only)

US East as defined in §3.8:

| Measure | Count |
|---|---|
| connected public providers (rollup region in the set) | 50,373 |
| ARIN subscriber connection, no risk | 3,072 |
| … with a healthy egress run (`egress_quality`) | 2,712 |
| … also with an egress key observed in the last 24 h | 2,290 |
| … distinct egress keys among those | 568 |
| … keys held by one provider | 559 |
| … keys held by 2–3 providers | 7 |
| … keys held by 50 or more providers (2 keys) | 1,717 providers |
| providers already pinned by some network | 754 |
| providers at the K = 3 pin cap | 510 |
| distinct keys with a provider below the cap | 109 |
| the Eastern time zone variant (+OH, MI, IN, KY, TN): healthy subscriber providers / distinct keys | 2,723 / 579 |

**Read these as upper bounds.**
- The egress class is not stored yet, so the connection's class stands in for it.
- About 568 distinct residential US East exit IPs exist now.
- About 109 of them are open to a new unique-exit pin under K = 3.
- An auto-window locked proxy draws from the 2,290.

## 6. Rollout (Design)

1. **`db migrate`:** two additive column migrations with constant defaults under a 2 s lock bound. They apply before or after the deploy.
2. **The api:** the ingest classifies; auth-client and find-providers2 accept the fields.
   - Wait for probes to classify supply, about 4–8 h. Watch `provider_egress_location.egress_class` counts; once the taskworker carries the gauge below, the taskworker dashboard's residential supply row shows the same by region.
   - Until then, locked creates are refused for no supply, which is safe.
3. **The proxy, on every host that runs blocks:** the forced class and the strict gate.
4. **The taskworker:** the sweeper's lock checks and strict holds.
5. **The connect spec, the examples, and the ur.io guide and KB** (not on this branch).

**Rollback:** a locked or strict proxy made under a new api keeps its device config. An older proxy binary ignores `exit_class` and `unique_exit_strict`: it draws unlocked and runs no gate. Roll back the api first, so that no new locked proxies are created.

## 7. Tests (built, on the attested local env)
- **The cause, pinned** (`TestResidentialLockNeverPinsAHostingExit`):
  - without the lock, a hosting exit ranked first is pinned;
  - with the lock, the residential one is pinned;
  - the next locked create is refused, never given a hosting exit.
  - With the filter disabled, the test fails.
- **The lock's read admits exactly a fresh residential egress over a clean connection.** It refuses unknown, excluded, risk, unclassified, stale, and a residential egress over a non-Quality connection.
- **Ingest:** the class is stored beside the key with its epoch, and replaced by newer probes only. The address is never in the row.
- **Sweeper:** a locked exit that stops being residential is moved (auto) or held (manual).
- **Strict, in the model:** a new address is held as `ip_changed` and never moved; the pinned address reactivates the exit; rotate moves it.
- **Strict, held** (`model/proxy_unique_exit_strict_hold_test.go`, and with the device's loop `proxy/proxy_unique_exit_strict_hold_test.go`): an exit held for a bad verdict, as offline or for its class stays held at every matching check until the reason clears; one held as unreachable or `ip_changed` reopens at a matching check, unless the provider fails for another reason by then; a failed read keeps it held; the reads hold no row.
- **Strict, the interval** (`proxy/proxy_unique_exit_strict_test.go`): a proxy in use is checked at every poll, through pauses in its traffic, and a quiet one once a minute; `auto` and `manual` are unchanged.
- **Strict, in the api's reads** (`TestProxyExitApiStateReportsAStrictExitThatCarriesNoTraffic`, `TestStrictUniqueExitReadsPendingUntilConfirmedAndHeldWhileFailing`): `pending` until the first confirm, held from the unreachable report before any sweep, `assigned` again when the pinned address answers; a manual proxy in the same grace still reads `assigned`. The pure test fails with the strict branch removed.
- **Strict, on the device:** the gate starts closed; it closes on failing, changed or pending; it reopens only on a match; dials, open connections and WireGuard all fail closed.
- **The rest:**
  - auth-client: Pro gate, unknown class, `exit_location_ids` rules, `no_residential_supply`, and the device config carrying the class;
  - `exit_location_ids` drawing from every named location;
  - the local authority forcing the class;
  - the http Pro gate, through the route handlers the api serves: a caller without UR Pro gets the 200 `upgrade_required` refusal, an unknown class a 400, a credential that does not verify a 401, and a request without `exit_class` reads no credential (`api/handlers/network_client_location_exit_class_route_test.go`; the first three failed with a 500 before the fix);
  - `router.WrapWithInputOptionalAuthWhen`;
  - the classification mapping;
  - the connect spec's names.
- The monitor's contracts for the two migrations are in `monitor/migration_proxy_residential_lock.go`, each versioned by its migration's position, with their tests in `monitor/migration_proxy_residential_lock_test.go`. The monitor's tests run on the monitor's own host, not with this branch's tests.

## 8. Open decisions for the owner

| # | Question | Recommendation |
|---|---|---|
| R1 | Ship the lock as built: Pro only, opt-in `exit_class: residential`, no extra charge? | Yes: Pro only, included, opt-in. |
| R2 | "Residential" = ARIN clean label (consumer access ISP, home broadband or mobile), on both egress and connection address. Include mobile carriers? | Yes, keep mobile in: CGNAT mobile addresses are consumer access and the classification cannot split them reliably today. |
| R3 | Define "US East" for docs and the example | Census Northeast + South Atlantic (§3.8); customers can pass any state list. |
| R4 | `strict` replace mode as built (fail closed, 60 s confirms) | Yes; revisit the interval if echo load matters. Owner, 2026-12-04: "Fix the wording, then check more often". The interval is 15 s in use and 60 s while quiet (§3.6). |
| R5 | Exclusive exits (one network per exit, K = 1) for a premium tier? | Not now: US East residential supply open to new pins is about 109 exits; exclusivity would sell out quickly. Say "unique within your network" in the reply. |
| R6 | Should the default Quality draw stop borrowing non-subscriber providers for hosted proxies? | No change by default (it would cut hosted capacity sharply); the opt-in lock covers customers who need it. |
| R7 | Deploy order, and holding customer-facing docs until probes classify supply | As §6. Tell the customer only after api, proxy and taskworker roll and supply shows in the class counts. |
| R8 | Add a monitor contract and a supply gauge by class (`…_supply_keys{country,class}`) | Yes, as a follow-up, with a grafana panel. |

## 9. Built on the branch

`feat/residential-exit-lock-1130`.

**server:**
- `model/proxy_exit_class_model.go`;
- `db_proxy_residential_lock_schema.go` and its two migrations;
- the ingest classifier (`controller/provider_egress_location_controller.go`);
- find-providers2's filter, in both modes;
- the unique-exit allocator, sweeper and strict mode (`model/proxy_unique_exit_model.go`);
- auth-client fields and refusals (`model/network_client_model.go`);
- `localclient.Authority.SetExitClass`;
- the proxy device's gate (`proxy/proxy_unique_exit.go`, `proxy/proxy_device.go`);
- the http Pro gate (`api/handlers`), with the route's optional auth for `exit_class` (`router.WrapWithInputOptionalAuthWhen`).
- the supply gauge by class and region (`model/proxy_exit_class_supply.go`, R8): `urnetwork_proxy_unique_exit_supply_class_keys{country,region,class}`, distinct fresh egress keys whose providers pass the lock (`residential`) or not (`other`), set by the unique-exit sweep every 10 minutes beside the country supply, with its own snapshot time. A region without a residential key is summed into its country's series with an empty region, so the series grow with the regions that have residential supply. The taskworker dashboard shows it as a table by region and the top 20 regions over time.

**connect:** `api/bringyour.yml` and `api/test_spec.py`.

**examples:** `python/hosted-proxy/residential_lock.py` and its self-test.

## 10. Known limits
- The egress class is per probe address. A provider whose exit address differs by destination would be judged on the probe's view. Confirms match the probe's key 99.9% of the time.
- Precision is the classification's. About 2.3% of Atlas datacentre networks carry the clean label, mostly ISP-hosted anchors, and leased space inside eyeball blocks is the main known gap (ARINDB.md).
- "Residential" does not mean low-risk. A residential IP can still be a residential-proxy resale exit. The 2 US East keys carrying 1,717 provider slots are such resale exits. The unique-exit uniqueness counts each once.
- Session stickiness is per proxy. An auto-window locked proxy without `unique_exit` still changes IP within a session.
- The sweep visits an exit once per pass. On Main a pass takes about half an hour (median 32 minutes over the day before 2026-12-04, 38,600 live exits), not the sweep's 30 s schedule. A bad verdict, an offline mark or a lost class reaches an exit that late. A strict device's own checks find a changed address or an unreachable exit on their own interval (§3.6).
