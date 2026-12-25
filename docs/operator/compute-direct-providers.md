# Switching on a direct compute provider

A direct provider is one a person's device calls itself, with a request the compute
broker signs under URnetwork's hotkey at that provider, K_P (sidecar's
`DESIGN-COMPUTE.md` §6.6 and §10.5). engy and SayGM are the two this build knows. No
environment has one switched on, and the default settings enable none. This page is
what an operator puts in place first, in which order, and how to see that it holds.
The last section is two release steps of the same kind for the web page.

Nothing here is a secret. Every `<...>` is a value to fill in: hotkeys and coldkeys
are public on chain, and seeds, keys and bearers go into the vault files alone,
never into a ticket, a log or a command line.

## What goes where

| File or setting | Where | Who reads it, and when | What it holds |
| --- | --- | --- | --- |
| `compute_gamma.yml` | `config/<env>/` | compute at its start; taskworker's jobs at each run | how each provider is paid, public keys only |
| `compute-gamma-signer.yml` | scoped vault | compute alone, at its start | K_P's seed at each provider |
| `compute-settlement-tag.yml` | scoped vault | compute alone, again by itself | the key of the broker's settlement tags |
| `compute-internal-gate-verify.yml` | scoped vault | compute alone, at its start | the SHA-256 of taskworker's bearer |
| `internal-gate-taskworker.yml` | scoped vault | taskworker, at its start | taskworker's bearer |
| `compute-providers.yml` | scoped vault | compute and taskworker | each provider's own section, such as engy's `receipt_keys` |
| `UR_COMPUTE_URL` | taskworker's `env_vars` | taskworker, at its start | compute's base URL |
| `/v1/gamma/` | compute's `internal_routes` | the lb | the site's own ranges, which alone may ask |

Why two services: `compute_direct_settle` asks the provider what a call cost when its
receipt never came. It runs on taskworker, and such a lookup is signed by K_P, whose
key only compute holds. So taskworker sends the lookup to compute's
`POST /v1/gamma/sign`, which signs account reads and never a call.

## 1. Make the files

**`compute_gamma.yml`**, in the environment's config. A provider listed as `manual` has
no K_P, so its direct calls cannot be settled.

```yaml
mint_coldkey: <the compute mint coldkey, SS58>
providers:
  engy:
    method: gamma
    netuid: <the provider's subnet>
    service_hotkey: <the provider's hotkey from its service document, SS58>
    api_key_hotkey: <K_P's public side, SS58>
    floor_usd: <whole dollars a day>
```

Each provider and each environment has a K_P of its own. A file that lists one K_P
twice, or one equal to the coldkey or to the provider's hotkey, is refused whole.

**`compute-gamma-signer.yml`**. `scheme` is `sr25519` or `ed25519`, and `seed` the
hotkey's 32-byte secret seed as `subkey` and `btcli` write it.

```yaml
providers:
  engy: {scheme: sr25519, seed: "0x<64 hex digits>"}
```

A key that does not make the `api_key_hotkey` above leaves that provider out, and
compute's log says so. Until there is a key the file may hold `providers: {}`: warp's
`compute.yml` names it already, and warp refuses to start a block whose scoped file is
missing.

**`compute-settlement-tag.yml`**: one member, `key`, the base64 of 32 random bytes.
Without it the broker authorizes no direct call. Never replace it while calls are
open, since a device's settlement is checked under it for up to 48 hours past the end
of its 30-day epoch.

**The bearer**, one command for its two files:

```sh
sidecarctl internal bearer-keygen --class=taskworker \
    --out=internal-gate-taskworker.yml --verify=compute-internal-gate-verify.yml
```

The verify file is compute's own. It is not api's `internal-gate-verify.yml`, which
holds every other caller's digest, and the command refuses that name for this class.

**`compute-providers.yml`**: add the provider's section. engy's holds `receipt_keys`,
the receipt keys recorded at its gate. With none, every receipt is refused, and each
call waits for the usage lookup.

## 2. Change the services

Put every file above into the scoped vault home first. Then, in the environment's
`services.yml`, or in the fragments `compute.yml` and `taskworker.yml` of
`warp/services/sidecar-blocks` before `sidecarctl services apply-fragment`:

```yaml
compute:
    internal_routes:
        prefixes:
            - /v1/gamma/
        allow_subnets:
            - <each range the site's blocks reach the lb from>
    secret_files:              # added to those it has, the list in order
        - compute-internal-gate-verify.yml
        - compute-settlement-tag.yml
taskworker:
    env_vars:
        UR_COMPUTE_URL: "https://compute.${WARP_DOMAIN}"
    secret_files:
        - internal-gate-taskworker.yml
```

- `allow_subnets` takes the ranges api's `internal_routes` has, and each lb
  interface's `rate_limit.exclude_subnets` covers them too.
- Build the lb image with a warpctl that knows `internal_routes`. An older one builds
  an lb that refuses nothing, which leaves the bearer as the only guard.
- warp refuses `internal_routes` on a host whose interface runs `lb_alt`, whose front
  does not enforce them. Keep compute off such a host.

## 3. Deploy, and check before anything is switched on

Deploy in this order: the config release, the lb, compute, then taskworker. compute
goes first of the two, so that it knows the bearer when it is first sent.

Then check each of these. None of them needs a provider to be live:

1. compute's log holds no line with `direct calls stay refused where a K_P does not
   read` and none with `no usage lookup is signed for taskworker`.
2. taskworker's log holds no line with `no usage lookup is signed for this process`.
3. From outside the site, `POST /v1/gamma/sign` at compute's address is answered 403.
   From inside it, with no bearer, it is answered 403 as well.
4. The page `compute-direct-settlement-key` does not stand.

## 4. Switch the provider on

A provider serves once all four hold, so the last one done is the switch. Leave the
policy for last: it is signed, and it is what devices follow.

1. A release enables its adapter in this environment
   (`ComputeProviderSettings.ProviderEnvironments`).
2. Its account is funded: `sidecarctl compute treasury topup`, read back with
   `sidecarctl compute payout status`.
3. Its gate is recorded: `sidecarctl compute provider gate <env> engy
   --gate=G-PROV-engy --result=pass --by=<operator> --evidence=<reference>`.
   `sidecarctl compute provider ls <env>` then shows it gated.
4. The compute policy's `direct` line names it, with its host, its receiver hotkey,
   its subnet, its targets and its models. The subnet is the `netuid` above: compute
   signs nothing for a line whose subnet differs.

## 5. Watch it, and take it back

| Page | What is wrong |
| --- | --- |
| `compute-direct-settle-unread` | taskworker cannot ask the provider about a call. Its log names the provider and the missing part: a file or setting above, the gate, or the policy's line |
| `compute-direct-settlement-key` | compute cannot read `compute-settlement-tag.yml` |
| `compute-direct-receipts` | too many receipts failed, and the broker suspended the provider |
| `compute-direct-zero-retention` | a call did not show the zero retention the policy asks for |
| `compute-provider-balance-low` | the account covers too few days |

Nobody is charged while a lookup cannot be made: the call's hold goes back when its
day ends.

To take a provider out at once, run `sidecarctl compute provider suspend <env> <provider>
--by=<operator> --reason=<text>`, which reaches every broker and job within half a
minute. For good, also take it out of the policy's `direct` line, but only once the
day's last call is settled: a lookup is signed only while the line stands. The files
stay until then too.

- **A new bearer** is the command of step 1 again on the files the vault holds. Deploy
  compute, then taskworker. Two runs drop a bearer that may have been read.
- **A new K_P** is a new `api_key_hotkey` and a new seed together. Suspend the provider,
  let the day's calls settle, and move the balance first, since it stands under the
  old key. Then change both files and deploy compute.

## The TEE sellers' monthly bills

taskworker compares each TEE model's cached price with what its seller billed. No seller
sends a bill to a program, so enter it by hand: once the month's invoice, or the account's
usage export, is final, write the cached input tokens and their amount for each model into
`compute_seller_bills.yml` in the services' `config/<env>/`:

```yaml
chutes:
  2026-12:
    - model: zai-org/GLM-5.2-TEE   # the seller's own id
      cached_tokens: 1200000000
      cached_usd: 84.12
```

- A month that billed no cached token is `2026-12: []`. A seller or month that is not in
  the file is still awaited: nothing is logged, and the prices stay as they are.
- The month is read at the first hourly run once it closed 48 hours ago. taskworker's log
  then says, for each model, that the bill confirms its price, or needs review.
- One entry that is wrong refuses the whole file. The log names it each hour.
- To correct a month that was read already, change the file and restart taskworker.
- Only the newest closed month is read, so enter it before the next one closes.

## The web page: two release steps

Both are closed by default and are opened for each environment by itself. Do the first
before the second.

**`browser_origins` in `config/<env>/connect.yml`.** The platform admits a browser's
WebSocket only from an origin listed here. Without it the page works, but hears no
change as it happens: it asks for what changed every 15 seconds while a tab of it is
looked at, and once an hour otherwise. A Community network's browser cannot reach a
store another device holds.

```yaml
browser_origins:
    - https://<the key origin of this environment>
```

Name the key origin, which serves the page's Worker, and not the site that frames it.
An entry is an exact https origin in lowercase, with no path, port 443, wildcard or
loopback host. Any other is dropped and logged. connect reads the list at its start,
so it takes effect with connect's next roll. Check it with two WebSocket requests: one
with that `Origin` is upgraded, and one with another `Origin` is answered 403.

**`member_device_origins` in the key origin's `allowed-origins.json`** (in mmm, beside
its `stage.mjs`), next to `origins` in the environment's entry. It lets the page open as
a full device of the member. Without it a released page opens read-only and has no
files.

```json
"origins": ["https://<the site that frames the key origin>"],
"member_device_origins": ["https://<the same site>"]
```

Set it only once every page of that site which frames the key origin is served with a
content security policy of its own that allows no inline and no third-party script,
and loads none (sidecar's `DESIGN.md` §18.8, owner decision 794). A script on such a
page would otherwise stand beside the member's keys. Check the header on the served
page, not in the source, since a proxy in front of the site can add scripts. The
loader refuses an origin that `origins` does not hold, and `stage.mjs` writes the
entry into the next staged release. To close it again, remove the member and release.
