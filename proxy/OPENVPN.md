# OPENVPN: the OpenVPN bridge for Pro (2026-12-10)

Stock OpenVPN clients (OpenVPN Connect, the `openvpn` command line client, routers)
connect to a hosted proxy. Each client's tunnel goes into the proxy's hosted URnetwork
device, exactly as a WireGuard peer's does, and its traffic leaves through the network's
providers.

The owner's decisions:
- "Design and build an OpenVPN bridge for Pro as its own change".
- "the openvpn bridge should be in proxy/openvpn.go similar to proxy/wg.go".
- "we should do a minimal version of openvpn that only support the exact configuration of
  profile we hand out. the openvpn profile should allow the user to choose tcp or udp as
  their transport. we should lock in all the encryption options to the version we think is
  strong enough."
- The key exchange (2026-12-10), option A of three: offer X25519MLKEM768 first and accept
  X25519 from clients without it, counted by `urnetwork_proxy_openvpn_key_exchanges`. Not
  chosen: X25519MLKEM768 only, which OpenVPN Connect for Windows 3.9, every OpenSSL 3.0
  build and mbedTLS routers cannot make; and a per-profile post-quantum-only switch.
- The CA key on the edges (owner decision 22, 2026-12-10), option A of two: accept for
  launch that `openvpn_issuer.yml` reaches every edge with the vault sync, documented here
  (Ops), and narrow the proxy's vault mount later (Follow-up). Not chosen: an api-only
  vault path for the CA key before launch.

The api is specified for the ur.io/app UI in `~/Library/Caches/sidecar-6d/par/openvpn/API.md`.

## No sealed session

The OpenVPN tunnel ends on the proxy host, inside the operator, which translates OpenVPN
into the network's own protocol. So the bridge has no sealed session and cannot have one,
the same trade as the WireGuard bridge. The proxy host sees the client's traffic as the
providers' exits do, and its plaintext where the client's own protocol is not encrypted.
The apps and the SDK remain the most private path. Every surface that offers OpenVPN says
so; the profile's first lines say it too.

## Where the code is

| Repo | File | What |
|---|---|---|
| proxy | `openvpn.go` | The bridge: settings, profiles, udp and tcp listeners, sessions, the tunnel handoff to the device |
| proxy | `openvpn_session.go` | One session: tls-crypt-v2, the reliability layer, TLS 1.3, key method 2, push, the AEAD data channel |
| proxy | `openvpn_tlscrypt.go`, `openvpn_packet.go` | tls-crypt and tls-crypt-v2 keys; the wire format |
| proxy | `openvpn_profile.go` | Issuing profiles: CA, server certificate, client certificate, tls-crypt-v2 key, the `.ovpn` file |
| server | `proxy/openvpn_server.go` | The bridge on a proxy host: vault trust, profile sync from proxy client deliveries, Pro check, metrics, capability |
| server | `model/network_client_proxy_openvpn_model.go` | Profiles: create with a proxy, new, revoke, list, what hosts read |
| server | `proxy_client_openvpn_profile_schema.go` | The `proxy_client_openvpn_profile` table |

The protocol is our own Go, written from OpenVPN 2.6's sources and the wire protocol draft,
not a port of them. No sound, maintained Go OpenVPN server exists: `ooni/minivpn` is a
client, `sagernet/sing-openvpn` is GPL-2.0 at v0.1.0, `veepin` (v1.0.0, 2026-12-07) carries
sixteen protocols and no audit. Running the OpenVPN daemon beside the proxy would mean C on the attack surface, a
kernel tun forwarded into the device, and a second process to deploy. The bridge is
in-process like the WireGuard bridge, memory safe, and speaks only what our profile uses.

## Locked settings

| Setting | Value |
|---|---|
| Control channel | TLS 1.3 only, crypto/tls |
| Control channel wrapping | tls-crypt-v2, a key of each profile's own; its metadata names the profile |
| Key exchange | X25519MLKEM768 first, and X25519 from a client without it (the owner's choice); `urnetwork_proxy_openvpn_key_exchanges` counts each by group. Not a setting |
| TLS 1.3 suite | any of TLS 1.3's AEAD suites; `tls13_cipher_suite: TLS_AES_256_GCM_SHA384` pins one |
| Data channel | AES-256-GCM, P_DATA_V2 with a peer id |
| Data channel keys | the TLS keying material exporter (`tls-ekm`): OpenVPN 2.6 or later |
| Certificates | ECDSA P-256; the client's pinned by SHA-256 in the profile store |
| Compression | none |
| Tunnel | `dev tun`, IPv4, a random /30 per proxy, kept across its reconnects; `redirect-gateway def1`; DNS 1.1.1.1 |

Refusals: a packet without a valid tls-crypt-v2 key of a held profile gets no answer, before
any TLS work. TLS below 1.3 or a certificate we did not issue fails the handshake. A client
that differs after TLS (another data cipher, compression, `dev tap`, `fragment`, a
username, too old for tls-ekm, no Pro) gets `AUTH_FAILED` with the reason and stops.

How a session ends, and what the client is told:

| Event | The client gets | Found by |
|---|---|---|
| Profile revoked, or replaced past its expiry | `AUTH_FAILED,this profile was revoked` / `…was replaced and has expired` | The proxy client delivery (change row) |
| Proxy removed (`/network/remove-client`) | `AUTH_FAILED,this proxy was removed` | The client's removal notice, which also closes its devices (`proxy_client_removed.go`); a device open that finds the client gone (`proxyDeviceGone`) |
| Network lost Pro | `AUTH_FAILED,OpenVPN is a UR Pro feature…` at the next key | `ProxyFeatureAllowed` on every key |
| Another connection of the same proxy | `HALT,another connection of this proxy replaced this one` | The bridge |
| Proxy host drains or a key is over two hours old | `RESTART` | The bridge |

A removed proxy's profiles stay gone: a delivery read before the removal and applied after
it does not bring them back (`openVpnServer.endRemovedClient`), and the next full sync drops
the proxy.

The server never renegotiates. It follows the client's soft resets (hourly by default) and
ends with `RESTART` a session whose newest key is over two hours old.

IPv6 is neither carried nor blocked, as for the WireGuard profile: `block-ipv6` needs an
IPv6 address on the tunnel, and OpenVPN 2.6 on Linux exits when it cannot set one.

## The privacy NAT

The bridge hands a session's tunnel to the device with `SetReceiveForAddress(addr,
receive)` and its packets with `Send`, the WireGuard peer's calls (proxy `openvpn.go`
`OpenVpnProxy.attach` and `ovpnTunnel.fromClient`). On main today the device rewrites the
source to its NAT address on the way out and back on the way in (`natRewriteEgress`,
`natRewriteReturn`), so no tunnel address reaches a provider.

The privacy NAT that lands before this change (connect `tunnel_nat.go`, sdk
`DeviceLocal.MapTunnelNatAddresses`, server `proxy/proxy_device_tunnel_nat.go`; on
`integ/privacy-main-1210`, not on main when this was written) sends every hosted tunnel's
connections from one reserved list, 10.0.0.2 to 10.0.0.9 and fd00:7572:6e65:1::2 to ::9, a
random pick per NAT. Where the OpenVPN path meets it:

1. **The hook is already there.** `ProxyDevice.SetReceiveForAddress` maps the peer address
   through the tunnel NAT (`mapPeerTunnelNatAddressWithLock`), and the bridge reaches the
   device only through it. No bridge code changes.
2. **The bridge never draws a reserved address.** The landing cancels a device asked to
   map an address of the list. The bridge draws its /30s from 10/8 outside 10.0.0.0/24
   (`newOvpnTunnelAddrs`, `TestOpenVpnTunnelAddrs`). Once `connect.IsTunnelNatAddress` is on
   main, `newOvpnTunnelAddrs` should also skip any address it names.
3. **One address per proxy.** A mapping holds until the device closes, so the bridge gives
   all sessions of a proxy the same tunnel address (`OpenVpnProxy.proxyTunnelAddrs`), and a
   device maps one address however often its client reconnects.
4. **One test to rewrite at the rebase.** `TestOpenVpnTrafficGoesThroughTheDeviceNat` uses
   `natTestDevice`, `natAddrs`, `sendOwnedPacketForTest` and `deliverReturnPackets`, which
   the landing removes. Rebuilt on the landing's test device, it keeps its check: a real
   client's packets reach a provider only from a reserved address, never the tunnel
   address.

## Ops

What to add:

1. **Vault `openvpn.yml`** (proxy and api):
   `ca_cert`, `server_cert`, `server_key`, `tls_crypt_v2_server_keys` (a list; the first
   wraps new profiles' keys, any unwraps), and `tls13_cipher_suite` (empty, or
   `TLS_AES_256_GCM_SHA384` to pin that suite). Any other key is refused, `key_exchange`
   among them: the key exchange is locked.
2. **Vault `openvpn_issuer.yml`**: `ca_key`. Only the api reads it, but the edges' vault
   sync copies all of `vault/main` to every edge, and the proxy mounts the whole vault, so
   the CA key sits beside the proxy on every edge. The owner accepts this for launch
   (2026-12-10): an edge already holds the server key and the tls-crypt-v2 server key, so an
   edge's compromise means a new trust and new profiles either way, and client
   certificates are pinned per profile, so the CA key adds little. Narrowing the proxy's
   vault mount is follow-up work (Follow-up).
3. Make them once with `bringyourctl proxy openvpn-keygen`, which prints both files: the
   proxy repo's `GenerateOpenVpnCa` (ECDSA P-256, 20 years), `IssueOpenVpnServerCertificate`
   (named `urnetwork-openvpn`, 5 years) and `GenerateOpenVpnTlsCryptV2ServerKey`.
4. **services.yml**: a new version, a copy of the newest with `8085` added to the proxy's
   `ports` and `8085: ovpn` to its `public_ports`. Never edit or drop an old version: warp
   gives each port block its port over all versions, oldest first, and a new block the
   lowest external port never used, so dropping a version moves every port. The new
   external ports are therefore not next to `wg`'s (the ones after them are status ports):
   read them from `warpctl service create-units main proxy`, never guess. warp forwards
   every port block on udp and tcp, with UDP replies sent back from the external port, and
   the router opens each public port as one tcp+udp rule, as for `wg`.
5. **proxy.yml** (edited by hand): each block's `ovpn: <external port>` beside its `wg`, the
   same port on every host. The api reads it at start.
6. **DNS and certificates**: none new; profiles name the proxy host as WireGuard configs do.
7. **Monitoring**: the proxy dashboard (`grafana/dashboards/proxy.json`) has an OpenVPN row:
   sessions and profiles, session events, refusals by reason, data packets, the TLS suites,
   and the key exchange split with the post-quantum share over 24 hours. The removal row
   counts the sessions a client's removal ended, and the Pro features row names OpenVPN.

The order:

1. Land the vault files and the new services.yml version.
2. Render the proxy units (`create-units`): each block gains only `8085:<ext>:<internal>`,
   and every other entry stays the same.
3. Migrate the database (the new table), and deploy the proxy image. The bridge stays off
   on a block without the port, so this is safe before the next steps.
4. One edge at a time: converge it without restarting its services, then restart its proxy
   blocks one at a time (restarting all at once has queued hundreds of clients), and check
   the units.
5. Converge each edge's router. Its rule numbers shift as rules are added: let the router
   migration renumber them, never edit them by hand. Hosts still listed in services.yml but
   not serving get the port too.
6. Smoke-test each edge with a local proxy.yml that lists `ovpn` (the smoke test checks the
   tcp side only).
7. Land proxy.yml, sync the vault, deploy the api and restart it, rolling.

## Follow-up

1. **Narrow the proxy's vault mount** (owner decision 22, 2026-12-10): warp mounts the
   proxy only the vault files it reads, so `openvpn_issuer.yml` no longer sits beside the
   proxy on the edges. Until then the proxy can read the CA key on every edge, as accepted
   for launch (Ops, item 2).
2. **At the rebase onto the privacy NAT**: rebuild `TestOpenVpnTrafficGoesThroughTheDeviceNat`
   on the landing's test device, and have `newOvpnTunnelAddrs` skip any address
   `connect.IsTunnelNatAddress` names (The privacy NAT, points 2 and 4).
