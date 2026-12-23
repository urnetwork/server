# OPENVPN: the OpenVPN bridge for UR Pro, design

Status: landed on main on 2026-12-12 in the proxy, server, connect, sdk, warp, xops, mmm and
localizations repos. The bridge turns on per proxy host block once that block has the
OpenVPN port and the vault has `openvpn.yml` (Operations). This document is for a reviewer
who was not part of the work. It describes the design and the code as landed, and every
claim cites the code as `repo/path:line`. The repos sit side by side, so `server/...` is
this repo, and `proxy/...` is the `urnetwork/proxy` repo, not this repo's `proxy/`
directory.

## 1. Purpose and scope

The bridge lets stock OpenVPN clients use a hosted proxy: OpenVPN Connect on phones and
desktops, the `openvpn` command line client, and routers. It is for routers and devices
that only speak OpenVPN. A client's tunnel goes into the proxy's hosted URnetwork device,
exactly as a WireGuard peer's does, and its traffic leaves through the network's providers.

The owner asked for it as its own change (Decisions, item 13), and set its scope:

> "the openvpn bridge should be in proxy/openvpn.go similar to proxy/wg.go"
>
> "we should do a minimal version of openvpn that only support the exact configuration of
> profile we hand out. the openvpn profile should allow the user to choose tcp or udp as
> their transport. we should lock in all the encryption options to the version we think is
> strong enough."

So the bridge is not a general OpenVPN server:

- **One profile, every setting locked.** The person chooses one thing, the transport, UDP or
  TCP, per profile. Everything else is fixed, and a client that asks for anything else is
  refused (section 3).
- **UR Pro.** Making a profile needs Pro, and a live session is checked against the plan at
  every key (section 5).
- **Hosted proxies only.** A profile belongs to one hosted proxy, and a proxy carries
  WireGuard or OpenVPN, not both.
- **No sealed session.** The tunnel ends on URnetwork's proxy host, inside the operator,
  which translates OpenVPN into the network's own protocol. The proxy host sees what the
  providers' exits see, and the plaintext of anything the client's own protocol does not
  encrypt. This is the same trade as the WireGuard bridge. Every surface that offers
  OpenVPN says so, the profile's first lines say it (`proxy/openvpn_profile.go:248`), and
  the apps remain the most private path.

Why our own Go and not the OpenVPN daemon: no sound, maintained Go OpenVPN server exists
(`ooni/minivpn` is a client, `sagernet/sing-openvpn` is GPL-2.0 at v0.1.0, `veepin` carries
sixteen protocols and no audit). Running the C daemon beside the proxy would add C to the
attack surface, a kernel tun forwarded into the device, and a second process to deploy. The
bridge is in-process like the WireGuard bridge, memory safe, and speaks only what our
profile uses. It is written from OpenVPN 2.6's sources and the wire protocol, not ported
from them.

## 2. Architecture

### Where it sits

```
client (UDP or TCP, one external port per proxy block)
  -> warp DNAT to the block's internal port 8085 (udp and tcp)
  -> proxy host process: OpenVpnProxy (proxy repo)
       tls-crypt-v2 unwrap -> TLS 1.3 control channel -> key method 2 -> tls-ekm data keys
       -> P_DATA_V2 AES-256-GCM data channel
  -> ovpnTunnel -> the proxy's hosted device (WgTun: SetReceiveForAddress, Send)
  -> the privacy NAT (connect TunnelNat): every connection leaves from a reserved address
  -> the device's multi client -> the network's providers
```

- **The bridge** is `OpenVpnProxy` in the proxy repo (`proxy/openvpn.go:227`). One process
  serves UDP and TCP on the same port (`proxy/openvpn.go:323`, `proxy/openvpn.go:358`), and
  marks its sockets with the block's firewall mark (`proxy/openvpn_listen_linux.go:16`,
  `server/proxy/openvpn_server.go:139`).
- **On the proxy host** the server's `openVpnServer` runs it
  (`server/proxy/openvpn_server.go:124`). It starts only on a block with the OpenVPN port
  (`InternalOpenVpnPort`, 8085, `server/proxy/openvpn_server.go:41`) and a vault with
  `openvpn.yml` (`server/proxy/openvpn_server.go:129`). Otherwise it logs one line and the
  rest of the proxy runs as before. The proxy command wires it beside the WireGuard server
  (`server/cli/proxy/main.go:245`): profiles from the proxy client deliveries
  (`server/cli/proxy/main.go:276`), the capability announcement once the block takes
  sessions and both OpenVPN transports are listening (`server/cli/proxy/main.go:302`),
  and the drain's exit (`server/cli/proxy/main.go:247`).
- **A session's tunnel goes into the proxy's hosted device** through the same `WgTun` calls
  as a WireGuard peer: `SetReceiveForAddress` attaches it (`proxy/openvpn.go:1351`) and
  `Send` carries its packets (`proxy/openvpn.go:1285`). The device comes from
  `openVpnTunFactory` (`server/proxy/openvpn_server.go:498`), one open at a time with a
  cooldown after a failure, as for a WireGuard peer.
- **The privacy NAT.** The device's attachment maps the session's tunnel address through
  the tunnel NAT, so every connection leaves from one reserved list, 10.0.0.2 to 10.0.0.9,
  a random pick per NAT (connect `tunnel_nat.go`, `server/proxy/proxy_device_tunnel_nat.go:37`).
  No tunnel address reaches a provider. The bridge draws each proxy's /30 from 10/8 outside
  the subnets home routers use, and never from 10.0.0.0/24, which holds the whole reserved
  list (`proxy/openvpn.go:1141`, `proxy/openvpn.go:1158`). A device that is asked to map an
  address of the list cancels itself rather than send from it. The NAT holds a mapping
  until the device closes, so all sessions of a proxy share one tunnel address
  (`proxy/openvpn.go:1178`), and a device maps one address however often its client
  reconnects.
- **One session per proxy.** A new session of a proxy replaces the one before it, which is
  told `HALT` rather than coming back and flapping (`proxy/openvpn.go:1054`). This is the
  way a WireGuard config roams.

### The control plane

- **Profiles live in `proxy_client_openvpn_profile`** (section 6). Each change writes a
  `proxy_client_change` row, which is the host's durable wakeup
  (`server/model/network_client_proxy_openvpn_model.go:679`).
- **The host reads them as it reads WireGuard peers.** `GetProxyClientsSince` loads each
  proxy's profiles with its read (`server/model/network_client_proxy_model.go:1089`), and
  `openVpnServer` follows those deliveries (`server/proxy/openvpn_server.go:325`) and the
  30-minute full sync (`server/proxy/openvpn_server.go:340`).
- **Each proxy has a view**, the profiles of its newest read
  (`server/proxy/openvpn_server.go:294`):
  - a read older than the one applied changes nothing;
  - a read that did not load profiles, such as a warmup's WireGuard read, revokes nothing;
  - a newer read that no longer lists a profile revokes it;
  - a full sync keeps any newer read a delivery has already applied. A successful read
    from every watched host can retire missing proxies, including when the set is empty.
    Deliveries and full syncs publish their views and bridge changes in the same order
    (`server/proxy/openvpn_server.go`, `publishProxyClients`).
- **The capability.** Each serving block announces in Redis that it serves OpenVPN, with
  the fingerprints of its CA and tls-crypt-v2 server key. It does this every minute, with a
  three-minute TTL, while it takes sessions (`server/proxy/openvpn_server.go:440`,
  `server/model/network_client_proxy_openvpn_model.go:288`). The api makes a profile only
  for a block whose announced fingerprints match its own issuer's
  (`server/model/network_client_proxy_openvpn_model.go:301`,
  `proxy/openvpn_profile.go:179`). A block with different trust receives no profiles.
  After an announcing instance stops, its last advertisement can remain valid until its
  TTL expires.
- **Client removal.** A removed client's proxies end their sessions through the same
  removal notice that closes their devices (section 5).

### The api

| Call | What it does | Code |
|---|---|---|
| `POST /network/auth-client` with `proxy_config.enable_openvpn` | Creates a proxy and its first profile | `server/model/network_client_proxy_openvpn_model.go:357` |
| `POST /network/proxy/openvpn-profile` | Gives a proxy a new profile, also to switch transport | `server/api/api.go:232`, `server/api/handlers/network_client_handlers.go:80`, `server/model/network_client_proxy_openvpn_model.go:535` |
| `POST /network/proxy/openvpn-profile/revoke` | Revokes one profile or all of a proxy's | `server/api/api.go:233`, `server/api/handlers/network_client_handlers.go:87`, `server/model/network_client_proxy_openvpn_model.go:718` |
| `GET /network/proxies` | Lists each proxy's live profiles, public fields only | `server/model/network_client_proxy_openvpn_model.go:926` |

- **Access.** Both profile routes take the network's own credential only; a client token
  is refused (`server/api/route_authz.go:174`, `server/api/route_authz.go:175`). Every
  answer that can hold a profile is sent `Cache-Control: no-store`.
- **Idempotency.** `POST /network/proxy/openvpn-profile` takes an `Idempotency-Key` (or
  `X-UR-Idempotency-Key`) header, as a new WireGuard config does
  (`server/routeidempotency/routes.go`, its `POST /network/proxy/openvpn-profile` entry). A keyed request is recorded in Postgres, scoped
  by the caller, and its answer is kept sealed (AES-256-GCM) for 5 minutes
  (`server/router/idempotency.go:248`). The reason: running a repeat again could, with
  `revoke_previous`, revoke the profile the first answer handed out. A repeat of the key
  gets the first answer, and while the record cannot be reached the call is refused with
  503 rather than run. A request without a key runs as before. Revoke takes no key: it is
  idempotent by itself, and a repeat answers as the revoke did, from the revoke's record
  (section 6).
- **The spec of record** is connect `api/bringyour.yml`:
  - the profile route, with its key parameters and the 400, 409, 422 and 503 answers
    (`connect/api/bringyour.yml:3741`);
  - the revoke route (`connect/api/bringyour.yml:3815`);
  - the `OpenVpnProfile` object and the args and results
    (`connect/api/bringyour.yml:16064`, `connect/api/bringyour.yml:16130`,
    `connect/api/bringyour.yml:16150`, `connect/api/bringyour.yml:16182`,
    `connect/api/bringyour.yml:16196`);
  - `enable_openvpn`, `openvpn_transport` and `openvpn_unavailable` on `proxy_config`
    (`connect/api/bringyour.yml:17038`, `connect/api/bringyour.yml:17050`,
    `connect/api/bringyour.yml:17459`).

  The sdk's TypeScript client is generated from it (`sdk/js/src/generated/client.ts:3802`).

## 3. The profile and protocol, exactly

### The `.ovpn` file

`proxy/openvpn_profile.go:245` writes the whole file. It holds:
- `client`, `dev tun`, and one of `proto udp` or `proto tcp-client`;
- `remote <proxy host> <port>`, `nobind` and `resolv-retry infinite`;
- `remote-cert-tls server`, `verify-x509-name urnetwork-openvpn name` and
  `tls-version-min 1.3`;
- `data-ciphers AES-256-GCM`, plus `explicit-exit-notify 1` on UDP;
- the CA, the client certificate and key, and the tls-crypt-v2 client key, all inline.

It has no `tls-groups` line, because the issuer is never given one
(`server/model/network_client_proxy_openvpn_model.go:239`). The client offers its library's
default groups, and the server picks: a client with X25519MLKEM768 negotiates it on its own.

An issuer given groups takes only the TLS 1.3 groups that `openvpn` takes by name on
OpenSSL 1.1.1 and on 3.0: `X25519`, `X448`, `secp256r1`, `prime256v1`, `secp384r1` and
`secp521r1`, each group once, and `X25519` must be one of them
(`proxy/openvpn_profile.go:69`, `proxy/openvpn_profile.go:128`). Any other name, or a list
without `X25519`, is refused with the reason, before any profile is made (owner,
2026-12-21). `openvpn`
on an OpenSSL older than 3.5 exits at startup on a line naming a hybrid such as
X25519MLKEM768 ("Failed to set allowed TLS group list"), as 2.6.19 on OpenSSL 3.0.13 does
here, and on a group named twice. `P-256`, `P-384`, `P-521`, `x25519`, `x448` and `ffdhe*`
are OpenSSL 3.0's alone. A pinned TLS 1.3 suite must be `TLS_AES_128_GCM_SHA256`,
`TLS_AES_256_GCM_SHA384` or `TLS_CHACHA20_POLY1305_SHA256`, which OpenSSL 1.1.1 and 3.0 and
Go's TLS all have. A named list keeps every client to it, so a client with the hybrid no
longer offers it, and the bridge negotiates only its own groups, X25519MLKEM768 and X25519:
a client kept to `secp384r1` or `X448` alone gets a handshake failure, so every named list
holds `X25519`, and the other groups follow as extras.

### Locked settings

| Setting | Value | Code |
|---|---|---|
| Transport | UDP or TCP, the profile's one choice; the same port serves both | `proxy/openvpn_profile.go:252`, `proxy/openvpn.go:323` |
| Control channel wrapping | tls-crypt-v2 on every control packet, with a client key of each profile's own, whose metadata names the profile | `proxy/openvpn_tlscrypt.go:229`, `proxy/openvpn_tlscrypt.go:252`, `proxy/openvpn.go:69` |
| TLS | TLS 1.3 only, from Go's crypto/tls; the client certificate is required and verified against the CA; session tickets off | `proxy/openvpn.go:1089`, `proxy/openvpn.go:1092`, `proxy/openvpn.go:1095` |
| Client certificate | Its common name must be the profile id, and its SHA-256 must be the one the profile row pins | `proxy/openvpn.go:1101`, `proxy/openvpn.go:1104` |
| Key exchange | X25519MLKEM768 (hybrid post-quantum) first, X25519 from a client without it; each handshake counted by group | `proxy/openvpn.go:106`, `proxy/openvpn.go:1094`, `proxy/openvpn.go:618`, `server/proxy/openvpn_server.go:68` |
| TLS 1.3 suite | Any of TLS 1.3's AEAD suites; `openvpn.yml` can pin `TLS_AES_256_GCM_SHA384`, which then goes in the profile and is enforced | `server/model/network_client_proxy_openvpn_model.go:216`, `proxy/openvpn_session.go:771` |
| Data channel keys | Key method 2, with the keys from the TLS keying material exporter (`tls-ekm`, label `EXPORTER-OpenVPN-datakeys`) | `proxy/openvpn_session.go:44`, `proxy/openvpn_session.go:791` |
| Data channel | AES-256-GCM only, `P_DATA_V2` with a peer id, a sliding replay window | `proxy/openvpn_session.go:57`, `proxy/openvpn_session.go:124`, `proxy/openvpn_packet.go:169`, `proxy/openvpn_session.go:66` |
| Certificates | ECDSA P-256 throughout: CA, server certificate named `urnetwork-openvpn`, client certificates | `proxy/openvpn_profile.go:288`, `proxy/openvpn_profile.go:313`, `proxy/openvpn_profile.go:198`, `proxy/openvpn_profile.go:29` |
| Compression | None: a client with any compression setting is refused, and none is ever pushed | `proxy/openvpn_session.go:471` |
| Device | `dev tun`, IP packets; `dev tap` is refused | `proxy/openvpn_session.go:478` |
| Fragmentation | None: `fragment` is refused; the server pushes `tun-mtu 1280` to a client that takes it | `proxy/openvpn_session.go:481`, `proxy/openvpn_session.go:1270`, `proxy/openvpn.go:120` |
| Credentials | Certificates only: a username and password are refused | `proxy/openvpn_session.go:778` |
| Client version | OpenVPN 2.6 or later: `tls-ekm` and `P_DATA_V2` are required | `proxy/openvpn_session.go:456`, `proxy/openvpn_session.go:459` |
| Tunnel | IPv4, a random /30 per proxy kept across its reconnects; `redirect-gateway def1`; DNS 1.1.1.1; `block-outside-dns` for Windows clients | `proxy/openvpn_session.go:1236`, `proxy/openvpn.go:1141`, `proxy/openvpn.go:1178` |
| IPv6 | Neither carried nor blocked, as for the WireGuard profile: `block-ipv6` needs an IPv6 address on the tunnel, and OpenVPN 2.6 on Linux exits when it cannot set one. A client's IPv6 traffic goes around the tunnel, and the site says so | `proxy/openvpn_session.go:1237` |
| Keys over time | The server never renegotiates. It follows the client's soft resets (hourly by default), and ends with `RESTART` a session whose newest key is over two hours old | `proxy/openvpn.go:115`, `proxy/openvpn_session.go:1035` |
| Handshake | 60 seconds to complete | `proxy/openvpn.go:107`, `proxy/openvpn_session.go:740` |

### How a client that differs is refused

- **No valid tls-crypt-v2 key, a revoked, expired or unknown profile, or a different
  transport from the one issued:** no answer before TLS. The client's own handshake
  timeout ends it (`proxy/openvpn.go`, `clientWithLock`).
- **TLS below 1.3, or a certificate we did not issue:** the TLS handshake fails
  (`proxy/openvpn_session.go:751`, `proxy/openvpn_session.go:756`).
- **Anything else after TLS** (another data cipher, compression, `dev tap`, `fragment`, a
  username and password, a client too old for `tls-ekm`, no Pro): the server sends its key
  method, then `AUTH_FAILED` with the reason, and the client stops instead of retrying
  (`proxy/openvpn_session.go:845`).
- **Every refusal is counted by reason** in `urnetwork_proxy_openvpn_refusals`
  (`proxy/openvpn.go:625`, `server/proxy/openvpn_server.go:62`).

### How a session ends, and what the client is told

| Event | The client gets | Code |
|---|---|---|
| The profile was revoked | `AUTH_FAILED,this profile was revoked` | `proxy/openvpn.go:511` |
| A newer profile replaced it more than 30 days ago | `AUTH_FAILED,this profile was replaced and has expired` | `proxy/openvpn.go:715` |
| The proxy was removed | `AUTH_FAILED,this proxy was removed` | `proxy/openvpn.go:543`, `proxy/openvpn.go:1253` |
| The network no longer has Pro | `AUTH_FAILED,OpenVPN is a UR Pro feature, and this proxy's network does not have UR Pro`, at the next key | `server/proxy/openvpn_server.go:231` |
| Another connection of the same proxy | `HALT,another connection of this proxy replaced this one` | `proxy/openvpn.go:1054` |
| The proxy host drains, or the session's key is over two hours old | `RESTART`; the client reconnects on its own | `proxy/openvpn.go:405`, `proxy/openvpn_session.go:1037` |

### The key exchange decision (owner item 20)

The server prefers X25519MLKEM768 and accepts X25519. TLS 1.3 binds the group into the
handshake transcript, and tls-crypt-v2 wraps the handshake as well. So nobody on the path
can push a client that can do X25519MLKEM768 down to X25519. Requiring X25519MLKEM768 would
refuse these clients, so the owner chose the fallback:
- OpenVPN Connect for Windows 3.9.0, whose OpenSSL is 3.4;
- every OpenSSL 3.0 build, such as Ubuntu 24.04 and Debian 12;
- OpenVPN 2.7 on mbedTLS, as on OpenWrt;
- RHEL 9 under its default crypto policy.

The split is counted, so the fallback's share can be watched (the dashboards, section 10).

Clients, as surveyed and tested:

- **Tested here, over UDP and TCP:**
  - `openvpn` 2.7.9 on OpenSSL 4.1;
  - 2.6.23 on Alpine 3.23 with OpenSSL 3.5, which negotiates X25519MLKEM768;
  - 2.6.14 on Debian 12 with OpenSSL 3.0, which falls back to X25519.

  The last two ran in Linux containers with real traffic (section 9).
- **From release notes, package lists and binaries:**
  - **OpenVPN Connect** for iOS 3.7.4, Android 3.7.3 and macOS 3.9.1 negotiates
    X25519MLKEM768; Windows 3.9.0 uses X25519.
  - **`openvpn` 2.6 and 2.7** on OpenSSL 3.5 or later negotiate X25519MLKEM768: the
    Windows installers 2.6.23 and 2.7.10, Tunnelblick 10, Viscosity 1.13, Ubuntu 26.04,
    Debian 13, Fedora, RHEL 10 with EPEL, and Alpine.
  - **Routers:**
    - OpenWrt 25.12's `openvpn-openssl` negotiates X25519MLKEM768, and its
      `openvpn-mbedtls` connects with X25519;
    - OPNsense 26.1.8 and later connect, and 26.7 negotiates X25519MLKEM768;
    - Asuswrt-Merlin 3004.388 and 3006 negotiate X25519MLKEM768;
    - DD-WRT and FreshTomato connect;
    - pfSense works with the tls-crypt-v2 key pasted into its custom options.
- **Cannot connect:**
  - OpenVPN 2.5 and older, which lack `tls-ekm`: Ubuntu 22.04's own package (its
    backports 2.6.12 works), RHEL 9 with EPEL, Synology DSM 7, and UniFi gateways;
  - OpenVPN 2.6 on mbedTLS, which has no TLS 1.3, as OpenWrt 24.10's `openvpn-mbedtls`;
  - firmware with OpenVPN 2.4 or older, which has no tls-crypt-v2: OPNsense 25.7 and
    older, and TP-Link Omada;
  - MikroTik RouterOS, which has its own OpenVPN, on TLS 1.2 without the exporter.

## 4. Keys and PKI

### The trust and where it lives

| Vault file | Holds | Read by |
|---|---|---|
| `openvpn.yml` | `ca_cert`, `server_cert`, `server_key`, `tls_crypt_v2_server_keys` (a list), `tls13_cipher_suite` | the proxy hosts and the api (`server/model/network_client_proxy_openvpn_model.go:183`) |
| `openvpn_issuer.yml` | `ca_key` | the api only (`server/model/network_client_proxy_openvpn_model.go:225`) |

- **`openvpn.yml` is read strictly.** A key it does not know is refused, not ignored
  (`server/model/network_client_proxy_openvpn_model.go:192`). That includes
  `key_exchange` and `tls_groups`, so no file can seem to choose what is locked.
- **One command makes the trust:** `bringyourctl proxy openvpn-keygen`
  (`server/bringyourctl/main.go:2793`) prints both files. It makes:
  - an ECDSA P-256 CA for 20 years (`proxy/openvpn_profile.go:288`);
  - a server certificate named `urnetwork-openvpn`, with the server-auth usage, for 5
    years (`proxy/openvpn_profile.go:313`);
  - a tls-crypt-v2 server key (`proxy/openvpn_tlscrypt.go:184`).
- **No secret is in any repo.** All of it comes from the vault.
- **Where the CA key lives (owner item 22).** Only the api reads `openvpn_issuer.yml`. But
  the edges' vault sync copies all of `vault/main` to every edge
  (`xops/main/ansible/playbook-edges.yml:789`), and the proxy mounts the whole vault. So
  the proxy can read the CA key on every edge. The owner accepted this for launch:
  - an edge already holds the server key and the tls-crypt-v2 server key, so an edge's
    compromise means a new trust and new profiles either way;
  - client certificates are pinned per profile, so a certificate the CA key signs is
    useless without its row.

  Narrowing the proxy's vault mount is follow-up work (section 7).
- **Fingerprints** name the trust a block serves with: `ca:` and the first 8 bytes of the
  CA certificate's SHA-256, and `tc:` and the tls-crypt-v2 server key's fingerprint
  (`proxy/openvpn_profile.go:179`). Blocks announce theirs, and the api places profiles
  only where they match its own (section 2).

### Making a profile

The issuer runs in the api (`proxy/openvpn_profile.go:185`). For each new profile it makes:
- a new P-256 key (`proxy/openvpn_profile.go:198`);
- a client certificate whose common name is the profile id, with the client-auth usage,
  valid 10 years or to the CA's expiry, whichever is sooner
  (`proxy/openvpn_profile.go:202`, `proxy/openvpn_profile.go:208`,
  `proxy/openvpn_profile.go:213`);
- a tls-crypt-v2 client key whose metadata carries the profile id, wrapped by the first
  server key of the list (`proxy/openvpn_profile.go:224`,
  `server/model/network_client_proxy_openvpn_model.go:242`).

Only the certificate's SHA-256 is kept (`proxy/openvpn_profile.go:234`). The client's
private key and its tls-crypt-v2 key go into the answer, the only place they are ever shown,
and the issuer clears its copy of the key (`proxy/openvpn_profile.go:237`).

### Revocation and replacement

- **Revoke** (`server/model/network_client_proxy_openvpn_model.go:718`) deletes one
  profile's row, or every row of the proxy, and writes a change row. The hosts take the
  revocation at their next delivery. A live session on the profile is told
  `AUTH_FAILED,this profile was revoked` and closed within seconds
  (`proxy/openvpn.go:488`). New connections get no answer.
- **A repeated revoke** answers as the revoke did (owner, 2026-12-15). The revoke records
  each profile it deletes in `proxy_client_openvpn_profile_revoke`, in its transaction,
  with its change row. A revoke sent again after its answer was lost finds nothing left to
  delete, names the same profiles from the record and writes nothing: with `profile_id`,
  that profile if the proxy's revoke revoked it; without, the profiles of the proxy's last
  revoke. An id that was never the proxy's is refused, as is a profile ended another way
  (replaced, `revoke_previous`, expired), which is not recorded.
- **A new profile** (`server/model/network_client_proxy_openvpn_model.go:535`) ends any
  profile replaced before it (`server/model/network_client_proxy_openvpn_model.go:637`).
  The profile used until now keeps working for 30 days
  (`server/model/network_client_proxy_openvpn_model.go:648`), or ends at once with
  `revoke_previous`, for a lost device or a leaked file
  (`server/model/network_client_proxy_openvpn_model.go:641`).
- **No CRL.** The bridge uses no certificate revocation list. A profile exists while its
  row does, and the bridge accepts only the certificate whose hash the row pins.

### Rotation

- **The tls-crypt-v2 server keys are a list.** The first wraps new profiles' keys, and any
  of them unwraps (`proxy/openvpn.go:934`). A new key goes first, and an old one stays
  until no profile it wrapped is live.
- **The server certificate** renews by issuing another with the same CA. Profiles are
  unaffected.
- **A new CA** is a new trust: every profile must be made again. The fingerprint check
  keeps a block whose trust differs from the api's from getting new profiles meanwhile.

## 5. Accounting and limits

### The Pro gate

- **Making a profile** needs Pro (`server/model/network_client_proxy_openvpn_model.go:378`,
  `server/model/network_client_proxy_openvpn_model.go:566`). Without Pro the answer is
  `upgrade_required`, and nothing is made or spent.
- **A live session** is checked against the plan at every key of every session, the first
  included (`server/proxy/openvpn_server.go:231`). A network that loses Pro keeps its
  profiles. Its connections are refused at their next handshake, and clients re-key hourly
  while the server ends any session whose key is over two hours old. So a live tunnel ends
  within the hour, two at most. The profiles work again once the network has Pro.
- **Both checks follow `pro.yml`'s `enforce_features` switch**, as SOCKS and WireGuard do:
  while it is off, every plan may use them (`server/model/pro.go:873`,
  `server/model/pro_model.go:562`). `openvpn_proxy` follows `wireguard_proxy` when
  `pro.yml` does not name it (`server/model/pro.go:399`).

### The Pro features in use notice

- **A use is marked when a session is established**
  (`server/proxy/openvpn_server.go:252`), and the mark holds for `ProxyFeatureUseWindow`,
  14 days (`server/model/proxy_feature_use_model.go:58`,
  `server/model/proxy_feature_use_model.go:69`).
- **The list names it.** `/network/proxies` lists `openvpn_proxy` in the `pro_features` of
  a proxy used in that window (`server/model/network_client_model.go:2854`).
- **The sdk counts it** beside SOCKS and WireGuard for the apps' and ur.io's notice
  (`sdk/pro_features_status.go:118`, `sdk/pro_features_status.go:140`), and the notice's
  words name OpenVPN in every locale (localizations `keys/pro_features_stopped.yaml` and
  its siblings).

### Rate limits

| Limit | Value | Code |
|---|---|---|
| New profiles of one proxy | one a minute, 20 a UTC day | `server/model/network_client_proxy_openvpn_model.go:63`, `server/model/network_client_proxy_openvpn_model.go:598` |
| New sessions, the whole bridge | 500 a second, a burst of 1000 | `proxy/openvpn.go:123` |
| New sessions per source address, and per profile | 30 a minute each, a burst of 10 | `proxy/openvpn.go:125`, `proxy/openvpn.go:644` |
| Sessions held | 100,000 | `proxy/openvpn.go:122`, `proxy/openvpn.go:1009` |
| A replayed reset | refused: a client session id seen in the last two handshake times | `proxy/openvpn.go:666`, `proxy/openvpn.go:968` |

Only resets that authenticate spend the new-session budgets, so a flood of forged packets
cannot use up a profile's budget. Each refusal is counted, including `rate_limited` and
`max_sessions`.

### Removal

When a client is removed (`/network/remove-client`), its proxies' rows go with it. The
proxy host learns of it from the client removal notice, the same notice that closes the
client's devices (`server/proxy/proxy_client_removed.go:148`).
- **The bridge is a holder of what a removal ends** (`server/proxy/proxy_client_removed.go:172`).
  It ends the sessions of the client's proxies with `AUTH_FAILED,this proxy was removed`,
  and their profiles get no answer from then on (`server/proxy/openvpn_server.go:377`,
  `proxy/openvpn.go:519`). This also covers a session whose device had closed idle, which
  would otherwise have served on until the next full sync.
- **A delivery read before the removal and applied after it** cannot bring the profiles
  back: each removed proxy keeps its view, with no profiles and the removal as its read.
- **A removal reads only its client's views**, through an index of the views by client
  (`server/proxy/openvpn_server.go`, `clientViewProxyIds`). Every proxy process hears
  every removal of the platform, 300 to 500 a second, nearly all of clients it holds
  nothing of, and a block holds a view of every one of its proxies, OpenVPN or not:
  about 37,000 on an edge block and 92,000 on crisp and fireside on 2026-12-13. Reading
  every view for each removal took 38–54% of each block's CPU, with no session anywhere.
- **The check after a resubscription** also reads the removed flags of the clients the
  bridge holds sessions of (`server/proxy/openvpn_server.go:402`).
- **A device open that finds the client gone for good** ends the session the same way
  (`server/proxy/openvpn_server.go:498`, `proxy/openvpn.go:1253`).
- **Sessions ended this way are counted** by trigger
  (`server/proxy/proxy_client_removed.go:31`).

## 6. Data kept and logs

OpenVPN users are non-providers, so the owner's rule for non-providers applies: they keep no
location, anywhere (Decisions, items 16, 18 and 23 of the code decisions). The bridge keeps
nothing about a client's connections beyond what serving them needs.

**`proxy_client_openvpn_profile`** (`server/proxy_client_openvpn_profile_schema.go:27`) has
one row per live profile, and a replaced profile's row until the first hourly sweep after it
expires:

| Column | What | Why |
|---|---|---|
| `profile_id` | the profile's id, also its certificate's common name | identifies the profile |
| `proxy_id` | the proxy it belongs to; the row goes with its `proxy_client` row (`ON DELETE CASCADE`) | which device the tunnel goes into |
| `proxy_host`, `block` | the proxy host block that serves it | which block holds it |
| `transport` | `udp` or `tcp` | the file's one transport |
| `certificate_sha256` | the client certificate's hash | the pin the bridge checks |
| `create_time`, `expire_time` | when it was made, and, for a replaced profile, when it stops | replacement |

- **Kept:** a current profile until it is replaced or revoked. A replaced one is served
  until its `expire_time`, 30 days on, and no host serves it after that
  (`server/model/network_client_proxy_openvpn_model.go:121`).
- **Deleted:**
  - a replaced profile's row at the first run after its `expire_time` of the taskworker's
    hourly sweep (`server/taskworker/work/proxy_openvpn_profile_work.go:46`,
    `server/model/network_client_proxy_openvpn_model.go:783`). The sweep writes a change
    row for each proxy it touches, so the proxy's hosts drop the profile from memory at
    their next poll too. It counts its deletes, and names no profile or proxy in a log;
  - a replaced profile's row sooner, at the proxy's next new profile, which also ends the
    profile early if it is still live (`server/model/network_client_proxy_openvpn_model.go:637`);
  - a revoked profile's row at once (`server/model/network_client_proxy_openvpn_model.go:742`);
  - every row with its proxy, through the cascade; the account deletion's table list names
    it (`server/model/network_deletion_cleanup.go:402`).

**`proxy_client_openvpn_profile_revoke`** (`server/proxy_client_openvpn_profile_revoke_schema.go`,
migration 1068) has one row per profile a revoke revoked: `profile_id`, `proxy_id`, the
`change_id` of the revoke's change row, which orders the proxy's revokes and groups the
profiles of one, and `revoke_time`. A repeated revoke reads it (section 4). The rows go with
their proxy, through the cascade, and the account deletion's table list names it; a proxy
gets at most 20 profiles a day, so it gains at most as many rows a day.

- **Not kept:** no client address, no location, no traffic and no connection times. The
  client's private key and tls-crypt-v2 key are kept nowhere. A keyed new-profile request's
  answer, which holds them, is kept sealed for 5 minutes and then discarded (section 2).
- **In memory only, on the proxy host:**
  - each session's state;
  - a UDP client's current address, which can float;
  - the client session ids seen in the last two handshake times, for the replay check.

  None of this is written anywhere.
- **Feature use marks:** in Redis, per proxy and feature, the last use time, renewed at
  most hourly and expiring 15 days after the last write
  (`server/model/proxy_feature_use_model.go:66`).
- **Logs:** the bridge logs nothing about clients. Its logger is a no-op, as the WireGuard
  device's is, and it names no client in any line (`server/proxy/openvpn_server.go:193`).
- **Metrics** are aggregate counts per process, with no id or address as a label
  (`server/proxy/openvpn_server.go:43`, `server/model/network_client_proxy_openvpn_model.go:249`).

## 7. Security analysis

### Threats and what mitigates them

| Threat | Mitigation |
|---|---|
| Anyone on the internet probes the port, or floods it | tls-crypt-v2 answers nothing but a valid key of a held profile, before any TLS or certificate work (`proxy/openvpn.go:934`). The new-session limits per source, per profile and for the whole bridge, and the replay check, bound the work an attacker can cause (section 5) |
| Someone on the path downgrades the TLS version, the group or the cipher | TLS 1.3 only. The group is bound into the transcript, and tls-crypt-v2 wraps the handshake. The data cipher is fixed, and a client offering another is refused (section 3) |
| Someone impersonates the server | The file pins the server by `verify-x509-name urnetwork-openvpn` and our own CA (`proxy/openvpn_profile.go:262`). Client certificates are named for their profile, never `urnetwork-openvpn`, so a stolen client certificate cannot pass as the server |
| A profile file is stolen or leaked | It has keys of its own: revoke it, or make a new profile with `revoke_previous`. The live session ends within seconds, and the file gets no answer again. One session per proxy means a thief's connection replaces the owner's, which shows |
| Someone guesses or reuses a profile | It must hold the profile's tls-crypt-v2 key, and a certificate signed by our CA that is the exact certificate the row pins (`proxy/openvpn.go:1104`) |
| The tunnel address links a client's flows | The privacy NAT sends every connection from a random address of the reserved list. The tunnel address never reaches a provider, and the bridge never draws from the list (section 2) |
| A client asks for compression, as in the VORACLE attack | Refused, and compression is never pushed |
| A client stays connected after losing Pro or its profile | The plan is checked at every key, and a key lives two hours at most. Revocation and removal end the session within seconds |
| The api leaks a profile's keys | They are shown once, `no-store`, and kept nowhere. Only the network's own credential may make one, not a client token |
| A sync or delivery race restores a revoked or removed profile | Each proxy's view orders the reads (section 2). The tests pin both races (section 9) |

### Residual risks

- **No sealed session.** The proxy host sees the client's traffic, and the plaintext of any
  protocol the client does not encrypt. This is disclosed on every surface and in the file.
- **The CA key sits beside the proxy on every edge** (owner item 22, accepted for launch).
  A process that reads the proxy's vault mount can sign client certificates. These are
  useless without a matching row, but they would also let it sign a server certificate
  that clients trust. An edge compromise already exposes the server key and the
  tls-crypt-v2 server key, so recovery is a new trust and new profiles either way.
- **IPv6 goes around the tunnel.** A client's IPv6 traffic leaves directly, which the site
  says. Blocking IPv6 would make OpenVPN 2.6 on Linux exit.
- **Old OpenVPN Connect cores** (before 3.11.8, such as Windows 3.9.0) do not enforce
  `remote-cert-tls`. `verify-x509-name` still pins the server, and client certificates
  never pass it.
- **X25519 fallback.** A client without ML-KEM gets a classical key exchange, by the owner's
  choice. The share is on the dashboard.

### Open questions and follow-up

1. **Narrow the proxy's vault mount** (owner item 22): warp mounts only the vault files the
   proxy reads, so `openvpn_issuer.yml` no longer sits beside it. Until then the CA key
   sits on every edge, as accepted for launch.
2. **Use `connect.IsTunnelNatAddress` in the draw**: `newOvpnTunnelAddrs` should also skip
   any address it names. The draw already stays out of 10.0.0.0/24, which holds the whole
   list, and the proxy repo's connect pin must have the function first.
3. **Alerts**: the dashboards have no OpenVPN alerts yet (section 10).

Closed: **a sweep of expired rows**, question 4 before, is built. An expired profile's row
goes at the sweep's next hourly run (section 6).

**For the bridge's owner (2026-12-13): the cost of a removal.**

- **What happened.** After the 8085 turn-on, `endRemovedClient` read every view of the block for
  each client removal. Every proxy process hears every removal of the platform, 300 to 500 a
  second, and a block holds a view of each of its proxies.
- **What it cost.** 38–54% of each block's CPU, about 45–53 proxy cores over the 70 blocks, with
  no session anywhere. crisp and fireside also lost 18–19% of their removal notices.
- **The fix.** A removal now reads only its client's views (`clientViewProxyIds`;
  `proxy/openvpn_server_removal_index_test.go`). Keep every per-removal path in proportion to
  the removed client's proxies.
- **Still open:**
  - **`removedClientTimes`** keeps a tombstone for every removal of the platform until the next
    full sync. That is about 650,000 entries per block, 30–45 MB, which the GC scans because
    `time.Time` holds a pointer. Pointer-free values, or a bound shorter than the full sync,
    would shrink it.
  - **In the proxy repo, `OpenVpnProxy.RemoveProxies` and `sessionsOfWithLock`** read every
    profile and session on each call. Index them by proxy before blocks hold thousands of
    sessions.

## 8. Implementation map

| Repo | Files | What |
|---|---|---|
| proxy | `openvpn.go` | The bridge: settings (`:101`), profiles (`:445` add, `:465` revoke, `:471` sync, `:519` remove proxies), listeners (`:323`, `:740`, `:842`), admission (`:918`), the TLS config (`:1087`), tunnel addresses (`:1141`, `:1178`), the device handoff (`:1207`, `:1351`, `:1370`) |
| proxy | `openvpn_session.go` | One session: the reliability layer (`:270`), the control channel (`:558`), TLS and key method 2 (`:738`), refusals (`:455`, `:845`), establishing (`:889`), the push (`:1236`), the AES-256-GCM data channel (`:119`, `:148`) |
| proxy | `openvpn_tlscrypt.go`, `openvpn_packet.go` | tls-crypt and tls-crypt-v2 keys (`openvpn_tlscrypt.go:134`, `:229`, `:252`); the wire format |
| proxy | `openvpn_profile.go` | The issuer (`:101`, `:185`), the TLS settings it takes (`:43`, `:69`, `:128`), the file (`:245`), the CA and server certificate (`:288`, `:313`), the trust (`:346`) |
| server | `server/proxy/openvpn_server.go` | The bridge on a proxy host: start (`:124`), the plan check (`:231`), use marks (`:252`), deliveries and views (`:294`, `:325`, `:340`), removal (`:377`, `:402`), the capability (`:440`), metrics (`:43`, `:464`), the device (`:498`) |
| server | `server/proxy/proxy_client_removed.go` | The removal holders (`:172`, `:180`) |
| server | `model/network_client_proxy_openvpn_model.go` | Settings (`:48`), the vault (`:153`, `:183`, `:225`, `:975`), the capability (`:288`, `:301`), create with a proxy (`:357`), new (`:535`), revoke (`:718`), the sweep of expired profiles (`:783`), what hosts read (`:828`, `:864`, `:914`), the list (`:926`) |
| server | `taskworker/work/proxy_openvpn_profile_work.go`, `taskworker/taskworker.go:150`, `taskworker/workload_profile.go:155`, `model/retention_metrics.go:51` | The sweep's hourly chain (`taskworker/work/proxy_openvpn_profile_work.go:32`, `:46`), started and registered in both workload profiles; its deletes count as `urnetwork_retention_deleted_rows_total{table="proxy_client_openvpn_profile"}` |
| server | `model/proxy_feature_use_model.go`, `model/network_client_model.go`, `model/pro.go` | The use marks and the `pro_features` list (`model/network_client_model.go:2811`); `openvpn_proxy` in the plan (`model/pro.go:824`) |
| server | `api/api.go:232`, `api/route_authz.go:174`, `routeidempotency/routes.go`, `api/handlers/network_client_handlers.go:80` | The routes, their access and their idempotency |
| server | `proxy_client_openvpn_profile_schema.go`, `db_migrations.go:12266` | The table, migration 1049, after main's 1048 (the SSO subject column); its version is looked up by its SQL (`proxy_client_openvpn_profile_schema.go:48`); binaries require the full head of the list, 1058 since main's later migrations (`db_runtime_migration_test.go`) |
| server | `monitor/migration_proxy_client_openvpn_profile.go`, `monitor/migration_current_suffix.go:1213` | The migration's monitor contract: the table, its columns, keys and both indexes, last in the current suffix |
| server | `cli/proxy/main.go:245`, `bringyourctl/main.go:2793` | The proxy command's wiring; the trust's keygen |
| server | `grafana/dashboards/proxy.json`, `grafana/dashboards/api.json` | The dashboards (section 10) |
| connect | `api/bringyour.yml` | The spec: the routes, objects and fields (section 2) |
| sdk | `pro_features_status.go`, `js/src/utils/pro_features.ts`, `js/test/pro_features_vectors.json`, `js/src/generated/` | The Pro features notice counts `openvpn_proxy`; the client generated from the spec |
| warp | `warpctl/public_port_new_version_test.go` | Adding 8085 in a new services version moves no port |
| xops | `router/smoke-proxy.bash` | The smoke test's note: ovpn's tcp side is checked once `proxy.yml` lists ovpn |
| mmm | `ur.io/react/src/components/openVpnProfile.js`, `CreateProxyFlow.jsx`, `src/auth/api.js`, `src/pages/AppDownload.jsx`, `src/pages/Products.jsx` | ur.io: make, download and revoke profiles in /app; OpenVPN on /install and /products |
| localizations | `keys/site_openvpn_*.yaml`, `keys/pro_features_*.yaml` | The site's OpenVPN strings; the Pro features notice naming OpenVPN |

## 9. Tests

| Property | Tests |
|---|---|
| A real client on the issued file connects and pings, over UDP and TCP | `proxy/openvpn_test.go:403` (host openvpn), `proxy/openvpn_docker_test.go:127` (Alpine 3.23 and Debian 12 in containers, with routes, MTU and traffic) |
| The file and the profile as issued | `proxy/openvpn_test.go:466` |
| The issuer refuses groups and TLS 1.3 suites a client's OpenSSL or the bridge lacks, the old example X25519MLKEM768:X25519 first, and a list without X25519, and writes the portable ones as one line | `proxy/openvpn_profile_test.go` |
| The api's issuer names no groups, and `openvpn.yml` cannot name any | `server/model/network_client_proxy_openvpn_model_test.go:674` |
| Other configurations are refused, with the reason | `proxy/openvpn_test.go:629` (the options strings), `proxy/openvpn_test.go:700` (real clients: another cipher, compression, TLS 1.2, `fragment`, `dev tap`) |
| Unknown, revoked and other-profile packets get no answer | `proxy/openvpn_test.go:743`, `proxy/openvpn_tlscrypt_test.go:17`, `proxy/openvpn_tlscrypt_test.go:64` |
| The key exchange: hybrid first, the X25519 fallback, hybrid-only refusing X25519 | `proxy/openvpn_test.go:1075`; the containers log the group each client negotiated |
| A pinned TLS 1.3 suite | `proxy/openvpn_test.go:1048` |
| Replay, the reliable layer and key method parsing | `proxy/openvpn_test.go:529`, `proxy/openvpn_test.go:560`, `proxy/openvpn_test.go:597`, `proxy/openvpn_test.go:1172` |
| Renegotiation, also past the key id's wrap | `proxy/openvpn_test.go:893`, `proxy/openvpn_test.go:868` |
| Revocation and removal end a live session | `proxy/openvpn_test.go:805`, `proxy/openvpn_test.go:979`, `proxy/openvpn_test.go:841` |
| One tunnel per proxy, one address kept across reconnects | `proxy/openvpn_test.go:933` |
| Tunnel addresses stay off the common subnets and the privacy NAT's list | `proxy/openvpn_test.go:1033` |
| Traffic reaches providers only from a reserved address, never the tunnel address | `server/proxy/openvpn_server_test.go:330` (a real client in a container, through a `connect.TunnelNat`) |
| The api's profiles end to end: create over UDP and TCP, connect, revoke, a new profile switching transport, removal, Pro lost mid-session | `server/proxy/openvpn_server_profile_test.go:266` |
| Deliveries, syncs and their races | `server/proxy/openvpn_server_test.go:99`, `server/proxy/openvpn_server_test.go:182` |
| Publication ordering, initial subscriber registration, and capability stopping with the listeners | `server/proxy/openvpn_server_delivery_test.go` |
| Issued transport, expiry of live sessions, and device attachment during handoff | `proxy/openvpn_lifecycle_test.go` |
| The removal notice ends sessions, also after a resubscription | `server/proxy/openvpn_server_removed_test.go:52` |
| Create, new, revoke, refusals, the plan default, the vault files | `server/model/network_client_proxy_openvpn_model_test.go:160`, `:269`, `:342`, `:408`, `:470`, `:652`, `:673` |
| A revoke sent again answers as the revoke did, one profile or all, and writes nothing; another proxy's profile, live or revoked, and an id that never existed are refused | `server/model/network_client_proxy_openvpn_revoke_repeat_test.go` |
| The sweep: a replaced profile goes at its `expire_time` and not before, its hosts read a change and no longer get it, a batch takes at most its limit, a current profile never goes, the deletes are counted; the task through the queue, rearming once; both workload profiles | `server/model/network_client_proxy_openvpn_model_test.go:539`, `server/taskworker/work/async_maintenance_correctness_test.go:147`, `server/taskworker/proxy_credential_sweep_registration_test.go:16` |
| The routes: the network credential only, `no-store`, refusals, the spec and the idempotency entry | `server/api/openvpn_profile_route_db_test.go:20`, `server/api/route_authz_db_test.go`, `server/api/spec_conformance_test.go`, `server/api/route_idempotency_test.go:17` |
| A profile rotation commits with its replayable download and survives an idempotency claim takeover | `server/api/openvpn_profile_route_db_test.go` |
| The migration's place and contract | `server/db_runtime_migration_test.go`, `server/schema_migration_version_test.go`, and the monitor's current-suffix and catalog-authority tests |
| Every metric is on a dashboard | `server/grafana/grafana_test.go` (`TestInternalDashboardsCoverEveryApplicationMetric`) |
| The notice counts OpenVPN, the same in Go and TypeScript | `sdk/pro_features_status_test.go`, `sdk/js/test/pro_features.test.ts`, `sdk/js/test/pro_features_vectors.json` |
| The new port moves no port, and the router opens it on tcp and udp | `warp/warpctl/public_port_new_version_test.go:29` |
| The site: the profile flow, the pages, the notice, the stamped locales | mmm `ur.io/react/tests/proxy-openvpn-profile.test.mjs`, `openvpn-pages.test.mjs`, `pro-features-notice.test.mjs`, `locales.test.mjs` |
| The deployed bridge end to end, through the api: a temporary proxy created with a UDP profile and given a TCP one by the profile route, the HTTPS campaign and its soak through each with the pushed resolver, each overlapping that proxy's HTTP and SOCKS, both profiles revoked at cleanup. `SKIP` while the api answers that no host serves OpenVPN, `FAIL` with `--require-openvpn=true` | `server/proxy/acceptance` rows `openvpn-udp` and `openvpn-tcp` (`server/proxy/test-main.sh`, `server/proxy/acceptance/openvpn_runner.go`) |
| The acceptance client against the bridge in process, over UDP and TCP: TLS 1.3 with X25519MLKEM768, traffic both ways, DNS through the pushed resolver and its TCP fallback, never the host's, renegotiation past the key id's wrap, the client's exit, and refusals: no answer for a revoked profile, `AUTH_FAILED` with its reason, a classical key exchange, another server name, a server's end of a live session | `server/proxy/acceptance/openvpn_bridge_test.go` |
| The acceptance client is strict: the issued file and the api's fields only, the push the bridge sends only; its wire format both ways; its link trace and errors name no endpoint or key; the runner's second proxy, unavailable answers, cleanup, overlap order and redaction | `server/proxy/acceptance/openvpn_test.go`, `server/proxy/acceptance/openvpn_runner_test.go`, `server/proxy/flowtrace/trace_test.go` |

How to run them:

```sh
# proxy repo; the container tests need docker and the two images
# (proxy/openvpn_docker_test.go:20 and :26 say how to build them)
OPENVPN_DOCKER_TEST=1 \
OPENVPN_DOCKER_IMAGE=urnetwork-openvpn-test:alpine-3.23,urnetwork-openvpn-test:debian-12 \
  go test -count=1 -run OpenVpn .

# server, in a test environment (test-env.sh); the device NAT test needs docker,
# the end-to-end test an openvpn client 2.6 or later on the host
OPENVPN_DOCKER_TEST=1 OPENVPN_DOCKER_IMAGE=urnetwork-openvpn-test:alpine-3.23 \
  go test -count=1 -run 'OpenVpn|ClientRemoved|RealClientToken|SpecRoutesImplemented|EveryIdempotentRouteIsServed|EveryAccountTableIsClassified|ExpiredProxyCredentialSweeps' \
  ./proxy ./model ./api ./taskworker
# the sweep's task through the queue, with the other maintenance tasks
go test -count=1 -run TestMaintenanceTasksCommitSelectiveCleanupAndRecurrence ./taskworker/work

# sdk
go test -count=1 -run ProFeatures . && (cd js && node --test test/pro_features.test.ts)

# warp
go test -count=1 -run TestPublicPortAddedInANewVersionMovesNoPort ./warpctl/

# server: the acceptance client against the bridge in process; no production,
# no root, no openvpn binary
go test -count=1 ./proxy/acceptance ./proxy/flowtrace

# server, against production: two temporary proxies with the test account. The
# OpenVPN rows are SKIP until a host serves OpenVPN; once it is live, require them
./proxy/test-main.sh --require-openvpn=true
```

The acceptance client (`server/proxy/acceptance/openvpn_client.go`) is a userspace OpenVPN
client for exactly the issued profile, written apart from the bridge's unexported codec so a
wire mistake on either side fails the handshake instead of cancelling out. It feeds a gVisor
netstack, as the WireGuard rows' client does, and shares that netstack's packet, DNS and
readiness diagnostics. Its link trace counts control, ack, data and keepalive envelopes, and
its session state carries the server's `AUTH_FAILED`, `HALT` or `RESTART` when one ends it.

**Before setting `tls13_cipher_suite`.** Production's `openvpn.yml` sets none, so its profiles
carry no `tls-ciphersuites` line and the acceptance client's refusal of that line never fires.
Setting `TLS_AES_256_GCM_SHA384` writes the line into every new profile, and the acceptance
client refuses such a profile: Go's TLS 1.3 client cannot offer one suite alone, and a bridge
that pins a suite refuses the one Go negotiates. The OpenVPN rows would then fail until the
client can meet the pin.

## 10. Operations

### What to add

1. **Vault `openvpn.yml` and `openvpn_issuer.yml`**, made once with
   `bringyourctl proxy openvpn-keygen` (section 4).
2. **services.yml**: a new version, a copy of the newest, with `8085` added to the proxy's
   `ports` and `8085: ovpn` to its `public_ports`.
   - Never edit or drop an old version. warp gives each port block its port over all
     versions, oldest first, and a new block the lowest external port never used
     (warp `warpctl/config.go:224`), so dropping a version moves every port. The new
     external ports are therefore not next to `wg`'s.
   - Read the new ports from `warpctl service create-units main proxy`; never guess them.
   - warp forwards every port block on udp and tcp, sending UDP replies from the external
     port, and the router opens each public port as one tcp+udp rule, as for `wg`.
     `warp/warpctl/public_port_new_version_test.go:29` pins all of this.
3. **proxy.yml**, edited by hand: each block's `ovpn: <external port>` beside its `wg`, the
   same port on every host. The api reads it at start.
4. **DNS and certificates:** none new. Profiles name the proxy host, as WireGuard configs
   do.

### The deploy order

1. Land the vault files and the new services.yml version.
2. Render the proxy units (`create-units`). Each block gains only `8085:<ext>:<internal>`.
3. Migrate the database to the release's head (1049 or later), which adds the new, empty
   table. Deploy the proxy image. The bridge stays off on a block without the port, so
   this is safe before the next steps.
4. One edge at a time: converge it without restarting its services, then restart its proxy
   blocks one at a time, and check the units. Restarting them all at once has queued
   hundreds of clients.
5. Converge each edge's router. Its rule numbers shift as rules are added; let the router
   migration renumber them, never edit them by hand.
6. Smoke-test each edge with a local `proxy.yml` that lists `ovpn`. The smoke test checks
   the tcp side only (`xops/router/smoke-proxy.bash:7`).
7. Land `proxy.yml`, sync the vault, then deploy and restart the api, rolling. The api
   offers OpenVPN only on blocks that announce it with a matching trust.

The taskworker starts the hourly sweep of expired profiles when it starts (section 6). Its
place in this order does not matter: until it runs, an expired profile's row waits,
unserved.

### Metrics and dashboards

- **The proxy dashboard's OpenVPN row** (`server/grafana/dashboards/proxy.json:5411`):
  - sessions and profiles;
  - the sessions established and refused per second;
  - session events: established, renegotiation, control resend, client exit, revoked and
    replaced;
  - refusals by reason;
  - data packets by direction;
  - TLS suites;
  - the key exchange split, with the post-quantum share over 24 hours.

  Its removal panel counts the OpenVPN sessions a removal ended, and its Pro features row
  counts OpenVPN uses.
- **The api dashboard** shows profile requests by operation and result
  (`server/grafana/dashboards/api.json:496`).
- **The metrics:**
  - `urnetwork_proxy_openvpn_sessions`, `_profiles`, `_events`, `_refusals`,
    `_key_exchanges`, `_tls_suites` and `_packets`, from each proxy process;
  - `urnetwork_proxy_client_removed_openvpn_session_ends_total`;
  - `urnetwork_proxy_openvpn_profile_requests_total`, from the api;
  - `urnetwork_retention_deleted_rows_total{table="proxy_client_openvpn_profile"}`, from the
    taskworker: the expired profiles the sweep deleted, on the taskworker dashboard's
    expired rows panel (`server/grafana/dashboards/taskworker.json:90`).
- **Alerts:** none yet. A sustained rise in `unknown_profile` or `rate_limited` refusals is
  someone probing. `unavailable` answers on the api mean no block announces OpenVPN.

### Rollback

- **To turn OpenVPN off on a block:** remove its `ovpn` entry from `proxy.yml`, or the
  port, or `openvpn.yml`. The api stops placing profiles on a block whose announcement
  lapses, within three minutes. A block without the port or the file does not serve, and
  logs one line.
- **The migration only adds an empty table**, which the release before it never reads. A
  rollback leaves it in place.
- **Profiles survive a rollback** in their rows, and work again once the bridge is back.
- **A taskworker from before the sweep** does not delete expired rows; they wait, unserved,
  as they did before it.
- **Revoking everything:** revoke the profiles, or rotate the trust: a new CA and
  tls-crypt-v2 server key, after which every profile must be made again.

## 11. Decisions

The owner's words, from the code decisions record (items 13, 20 and 22), and a later
decision.

- **Item 13, OpenVPN (2026-12-10).** The owner: "`- the OpenVPN bridge, as its own change;`
  start working on this now in parallel, including updates the mmm/ur.io /app ui to suport
  creating openvpn profiles, and listing openvpn on the /install page and /products page".
  The scope, in the owner's words: "the openvpn bridge should be in proxy/openvpn.go similar
  to proxy/wg.go", and "we should do a minimal version of openvpn that only support the
  exact configuration of profile we hand out. the openvpn profile should allow the user to
  choose tcp or udp as their transport. we should lock in all the encryption options to the
  version we think is strong enough."
- **Item 20, the key exchange (2026-12-10).** Requiring X25519MLKEM768 breaks OpenVPN
  Connect for Windows 3.9.0, every OpenSSL 3.0 build (Ubuntu 24.04, Debian 12), mbedTLS
  router builds, and RHEL 9 under its default policy. The owner chose "Post-quantum, X25519
  fallback (Recommended)": offer X25519MLKEM768 first and accept X25519 from clients
  without it; the existing urnetwork_proxy_openvpn_key_exchanges metric counts the split.
  Not chosen: X25519MLKEM768 only, and a per-profile post-quantum-only switch.
- **Item 22, the CA key (2026-12-10).** The bridge's CA key would reach every edge
  (playbook-edges.yml copies all of vault/main; the proxy mounts the whole vault); only the
  api reads it. The owner chose "Accept for launch (Recommended)": ship as is and document
  it (OPENVPN.md); narrow the proxy's vault mount later. Not chosen: an api-only vault path
  for the CA key before launch.
- **The profile's groups (2026-12-21).** The issued profiles name no groups, but
  `OpenVpnProfileTls.Groups` gave "X25519MLKEM768:X25519" as its example, and a profile with
  that line stops `openvpn` on any OpenSSL older than 3.5 at startup. The owner chose "Refuse
  unsupported groups (Recommended)": the setting stays, its example is fixed, and the issuer
  refuses groups that common OpenSSL versions lack. Clients keep negotiating the hybrid on
  their own when they have it (section 3). The owner then kept "Keep 1.1.1 + 3.0 rule
  (Recommended)": only the names `openvpn` takes on both OpenSSL 1.1.1 and 3.0, so `P-256`,
  `P-384`, `P-521`, `x25519`, `x448` and `ffdhe*` are refused. And, since the bridge's TLS
  offers only X25519MLKEM768 and X25519, "Require X25519 in any list (Recommended)": every
  issued profile can connect, with `X448` and the `secp*` groups as extras.
