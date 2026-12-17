# Gated extender release: checks before enabling gated preference

Written 2026-11-02 with the server half of connect/EXTENDER-UPDATE2.md §1.
Nothing here changes production. It is the read-only evidence the rollout
gates ask for before clients prefer gated records: that the release has a
fleet to draw from, and that the blocked state's inputs are recorded.

Updated 2026-12-12 for the volunteer share (owner, "Half gated, then more"):
where gated records come from now, how to turn the share on, the kill switch,
the gossip guard, the checks after turning it on, and the rollback.

## Where gated records come from (2026-12-12)

The owner's goal: "segment some of the extenders to slow release them, so not
every extender would be released to the open extenders by default." The owner
chose "Half gated, then more": half of new volunteer activations, on fresh
addresses never published, go gated now; the share is a config value, raised as
updated apps spread; published addresses stay open; no operator fleet.

- **The share** is `directory.volunteer_gated_share` in vault `extender.yml`, from 0
  to 1. Unset is 0, which gates nothing. A key's place in the share depends on the
  key alone (`controller/extender_config.go`), so nothing but the share moves an
  extender.
- **What the store gates** (`model/network_extender_volunteer_gated.go`): a key it
  already holds keeps its tier, so a published extender stays open however the
  share grows. A new key the share selects is gated only on an address no open
  record listed (an address row of an open extender or a canary, any network, active
  or not; IPv6 by its /64), and only from a build that sends a run id (every
  extender build since connect a90821a0, 2026-11-02). Lowering the share signs a
  gated key it no longer selects open at its next activation, which publishes it,
  so the share is only ever raised; rollback is the kill switch (below).
- **Only new identities on fresh addresses become gated.** Existing extenders keep
  their tier and stay open. New identities appear as volunteers start, move or
  restart without their state.
- **Gated volunteers earn** as open ones do. The pools' E5 marks the durable networks
  (`directory.durable_network_ids`), not the tier (`model/extender_eligibility.go`).
  The census row's `gated` flag means "on a durable network".
- **The census hides their addresses.** A gated volunteer's census row carries a
  label of its address prefix, as every row does. Each published census build keys
  those labels with a fresh random key that is never stored (provider sweep Q4), so
  no one, validators and the operator included, can test a /29 against a row, gated
  or open.
- **Clients** reach gated records only through a release. The sdk asks for releases
  in the official main space a build bundles, by default (sdk
  `extender_release_space.go`). Until an app release with that default reaches users,
  no client asks for a release. **At a share of 0.5, half of new extenders serve no
  one until the sdk default reaches users.** They are in no open channel, and no
  deployed app asks for them. They still earn the extender pool's per-unit half.

## Turning the share on

The owner chose half gated now: the share goes to 0.5 once this server change and
the ledger patch are deployed, without waiting for the app release. Until that
release reaches users, half of new extenders serve no one (above).

In this order:

1. **The ledger's transaction-id patch lands first** (owner, 2026-12-12). It is
   another developer's change: the release ledger and block reports write their
   country counts in transactions of their own. Confirm it is deployed.
2. **This server change is deployed**: the share, the store's rule, the kill switch
   and the E5 fix. The release builder rolls server main to production about daily
   (xops `builder/BUILD.md`).
3. **The public record list matches** (mmm `ur.io/docs/THREAT-MODEL.md`): the 31-day
   device link, the per-extender country counts, the block reports kept a day, and
   the volunteer gated tier.
4. **Vault:** set the share in `main/extender.yml`:

   ```yaml
   directory:
     volunteer_gated_share: 0.5
   ```

   The resource is read once per process.
5. **Restart** the api, the taskworker and connect, in waves. The api signs
   activations and answers releases. The taskworker drips and publishes dns. Connect
   serves the api names over h3 and whodis since alt was folded into the lb (LBALT
   D14).
6. **New identities gain the gated tier as they activate.** Only new identities on
   fresh, never-published addresses become gated. Existing extenders keep their tier
   and stay open.

## The kill switch

`directory.release_disabled: true` in vault `extender.yml`, then the restarts of step
5. Every release answers `unavailable` with a six-hour retry time, which the sdk
keeps, and every block report is answered not recorded. Neither route reads or writes
the ledger. Clients fall back to open records within their bounded gated attempt.
The gated volunteers stay gated and carry no client until the switch is off again.

## Gossip

The gossip service withholds every record that is not an ordinary open one, gated
or channel-restricted, whatever queued it (`gossip/publish.go`, `openChannelMessage`,
since server e10358b3b, 2026-11-01). The activation never queues a gated record in
the first place. The release builder deploys gossip once per run, at the end of the
100% wave (xops `builder/BUILD.md`), so every gossip build since that date carries
the guard. Before raising the share, confirm with warpctl that the gossip blocks run
a version built after 2026-11-01. The guard logs
`carries a gated or channel restricted record and is withheld` when it withholds
one; the count should stay 0, since nothing queues one.

## Checks after turning the share on

Run read-only, bucketed, as in the battery below.

```sql
BEGIN READ ONLY;
SET LOCAL statement_timeout = '15s';
SET LOCAL lock_timeout = '1s';

WITH raw(metric, n) AS (
	SELECT * FROM (VALUES
		-- volunteers in the gated tier: rises as new identities activate
		('gated_active_extenders', (
			SELECT COUNT(*) FROM network_extender
			WHERE active AND directory_tier = 1 AND canary_channel IS NULL
		)),
		-- must stay 0: a gated extender with a record queued for the mesh
		('gated_with_publish_rows', (
			SELECT COUNT(*) FROM network_extender AS e
			WHERE e.directory_tier = 1 AND EXISTS (
				SELECT 1 FROM network_extender_publish AS p
				WHERE p.extender_id = e.extender_id AND p.kind = 1
			)
		))
	) AS v(metric, n)
)
SELECT metric, CASE
	WHEN n = 0 THEN '0'
	WHEN n < 10 THEN '1-9'
	WHEN n < 100 THEN '10-99'
	WHEN n < 1000 THEN '100-999'
	ELSE '>=1000'
END AS bucket
FROM raw;

ROLLBACK;
```

- `gated_with_publish_rows` must read `0`. Anything else means a gated record was
  queued for the mesh. Use the kill switch: set `directory.release_disabled: true`
  in vault `extender.yml`, restart the api, then investigate before going on. Never
  lower the share for this: a share of 0 publishes every gated volunteer at its next
  activation (Rollback, below). An extender an operator moved by hand is the one
  expected exception.
- The gated addresses never appear in `dig A`, `dig AAAA` or `dig TXT` of
  `extender.<host>`, or in a feed sample.
- Releases: `urnetwork_extender_releases_total` by outcome on the extenders
  dashboard ("gated release" row). `empty` falls as the gated tier grows and clients
  update. Watch `country_capacity` against the cap of 10 identities per record per
  country.
- The battery below: `gated_active_addresses` is no longer `0`, and `probed_1h` stays
  at `100%` for the gated tier.

## Rollback

**Rollback is the kill switch, never a share of 0.**

- **The kill switch** stops releases and block reports and keeps every gated record
  hidden (above).
- **Never lower the share to roll back.** A share of 0 signs each gated volunteer
  open at its next activation, within a day, which publishes every gated address at
  once and cannot be undone.
- **Release and report rows** age out on their own: 31 days for releases and country
  counts, an hour for requests, a day for block reports.

## How the blocked state decides

A record is skipped in a country when both hold:

- At least 3 distinct networks there reported it within 24 hours
  (`POST /network/extender-block-report`). A network counts once however many of
  its clients report, so one account's three devices are one reporter. The network
  is the operator's `network_client` row for the client id in the report's verified
  token, never anything the request says. A report whose client row has since been
  reaped no longer counts.
- The operator's probe (the taskworker's extender probe, every 5 minutes)
  reaches it now: every active address's latest probe succeeded within the
  last hour.

A report sent while the probe fails is not recorded. A failed probe deletes
the extender's reports made before it, in every country, since they describe
the outage rather than a block. The task result counts them
(`discounted_block_reports`), and so does the probe's summary log line.

The probe's log lines name an extender by its id and family, never its address,
since a gated address must not reach a log. To find the address of an extender a
line names, read `network_extender_address` by that id.

## What a client reports

The sender is in the SDK (`extender_block_report.go`), and the rule of what counts
is in connect (`net_extender_directory_gated_block.go`). A client reports a record,
by its public key alone, only when all of these hold:

- A real dial of its verified record failed. That dial alone counts for nothing: it
  only makes the record worth checking. The record is one the client was released,
  or one its connection path drew, and it is current, neither revoked nor expired.
- Three attempts of the client's own failed, at least 30 minutes apart, so at least
  an hour from first to last. An attempt dials every carrier the record offers on
  every address it names in the families the client dials, 15 seconds a dial, the
  same budget as the operator's probe.
- The control route answered before each attempt, or nothing is dialed, and after
  it, or it does not count. A client with no network reports nothing.
- All of it on one network path. A path change drops everything and starts over.
- Nothing answered meanwhile. A success or a 429 from any address on any carrier,
  by an attempt or any other dial, drops the record.

**The carrier question.** A report names no carrier, and the operator's probe dials
tcp only. The wire has no carrier field, and needs none: a report goes only after
every carrier the record offers failed, tcp included, and a record with no tcp
carrier on an address of the client's families is never reported. So a report never
means one carrier failed. It means the record as a whole did not answer, while the
same tcp dial from outside did. A client on a network that blocks only udp, say,
never reports a record whose tcp answers.

**Bounds.** One loop per network space does one thing at a time.

- At most one attempt pass every 30 minutes, of at most 3 records. Gated records
  come first, then the oldest.
- A control route that does not answer holds the next pass, from 5 minutes doubling
  to an hour.
- At most 4 reports an hour per identity, 60 seconds apart. A report with no answer
  backs off from 5 minutes to 30 minutes, and a refusal waits out the hour.
- A record reported is left alone for a day, and a record that answered for 6 hours.
- A client with nothing failing makes no extra dial or request. Nothing is stored, so
  a restart starts over.

**Controls.** The sender runs under the same cohort control as gated preference
(`NetworkSpaceValues.ExtenderGatedPreference`), and is off by default. A hosted space
never reports. An account change cancels what is in flight and discards it. A report
changes nothing in what the client trusts or dials. The client logs no address or
key, and counts over fixed labels only.

Read reports as reachability evidence: they say the record did not answer these
clients while the probe reached it. The operator's rules decide from there, as
above. The server counts networks, which are accounts, and not sites: three accounts
behind one office firewall or carrier NAT are three reporters and can still reach the
threshold.

A jump in `pairs_at_threshold_1d` across most gated records of a country at once
points at a client build or a network there, not at a censor that found each record.
Check what rolled out before acting on it. Turning the cohort off stops new reports,
and the ones already recorded age out of the 24-hour window.

## The check

Run on main as a read-only battery. Every count leaves the database as a
bucket or a coarse share, and no row names an extender, address, key, client,
network or country. Use the usual read-only wrapper that reads the password
from stdin.

```sql
BEGIN READ ONLY;
SET LOCAL statement_timeout = '15s';
SET LOCAL lock_timeout = '1s';

-- reports, releases and probes, bucketed
WITH raw(metric, n) AS (
	SELECT * FROM (VALUES
		('reports_all', (SELECT COUNT(*) FROM network_extender_block_report)),
		('reports_1d', (SELECT COUNT(*) FROM network_extender_block_report WHERE (now() AT TIME ZONE 'utc') - interval '1 day' <= report_time)),
		('pairs_at_threshold_1d', (
			SELECT COUNT(*) FROM (
				SELECT 1 FROM network_extender_block_report AS report
				INNER JOIN network_client AS client ON client.client_id = report.client_id
				WHERE (now() AT TIME ZONE 'utc') - interval '1 day' <= report.report_time
				GROUP BY report.extender_id, report.country_code
				HAVING 3 <= COUNT(DISTINCT client.network_id)
			) AS pairs
		)),
		('release_requests_all', (SELECT COUNT(*) FROM network_extender_release_request)),
		('releases_all', (SELECT COUNT(*) FROM network_extender_release)),
		('gated_active_addresses', (
			SELECT COUNT(*) FROM network_extender_address AS a
			INNER JOIN network_extender AS e ON e.extender_id = a.extender_id AND e.active
			WHERE a.active AND e.directory_tier = 1
		))
	) AS v(metric, n)
)
SELECT metric, CASE
	WHEN n = 0 THEN '0'
	WHEN n < 10 THEN '1-9'
	WHEN n < 100 THEN '10-99'
	WHEN n < 1000 THEN '100-999'
	ELSE '>=1000'
END AS bucket
FROM raw;

-- the probe of active addresses by tier and family, as shares
WITH grouped AS (
	SELECT
		CASE WHEN e.directory_tier = 0 THEN 'open' ELSE 'gated' END AS tier,
		a.ip_version AS family,
		COUNT(*) AS whole,
		COUNT(*) FILTER (WHERE (now() AT TIME ZONE 'utc') - interval '1 hour' <= a.last_probe_time) AS probed_1h,
		COUNT(*) FILTER (WHERE a.consecutive_probe_failures = 0 AND (now() AT TIME ZONE 'utc') - interval '1 hour' <= a.last_probe_success_time) AS reached_now
	FROM network_extender_address AS a
	INNER JOIN network_extender AS e ON e.extender_id = a.extender_id AND e.active
	WHERE a.active
	GROUP BY 1, 2
)
SELECT tier, family, metric, CASE
	WHEN part = 0 THEN '0%'
	WHEN part = whole THEN '100%'
	WHEN part * 100 < whole * 50 THEN '<50%'
	WHEN part * 100 < whole * 90 THEN '50-90%'
	ELSE '90-100%'
END AS share
FROM grouped
CROSS JOIN LATERAL (VALUES ('probed_1h', probed_1h), ('reached_now', reached_now)) AS v(metric, part)
ORDER BY tier, family, metric;

ROLLBACK;
```

What the gate needs:

- `gated_active_addresses` is not `0` in both families the rollout cohort
  dials, and the fleet is sized for the cohort (EXTENDER-UPDATE2 §1.2: at
  most 10 identities per record per country over 30 days).
- `probed_1h` is `100%` for the gated tier in both families. A family whose
  `reached_now` stays low (for example IPv6 on a prober without it) keeps
  every dual-family record on it from ever being judged blocked.
- `reports_all` is not `0` once clients send block reports. Until then the
  blocked state never blocks anything, and a blocked record is still
  released.

## Status on 2026-11-02

From the battery above, on main:

- Block reports: none recorded within the 31-day retention. No client sends
  them: neither connect nor the SDK calls the route.
- Releases: no request and no release recorded. No deployed client calls the
  route. The SDK's fetch (slice A) reached sdk main on 2026-11-02, and it asks
  only for a space a cohort has turned gated preference on for.
- Gated fleet: none. Every active extender address is in the open tier, so a
  release answers `empty` for every identity.
- Probe: running. Every active address in both families was probed within
  the hour, the newest within 10 minutes. 90-100% of IPv4 and 50-90% of IPv6
  addresses are reached now.

So the probe half of the blocked state's input is recorded, and the report
half is not. Before gated preference is enabled for a cohort, a client must
send block reports, and the operator must move hosts into the gated tier.

Later on 2026-11-02 the SDK's block report sender reached sdk main, under the same
cohort control, so a build with it sends reports as soon as a cohort is turned on.
`reports_all` stays `0` until then. After a cohort is on, a sustained `0` with gated
addresses failing is a reason to look at the sender.

## Receipts (owner, 2026-12-12)

A release keeps no link from a device to its records. The client keeps a
receipt of each record, sealed to the device, and sends them back; a request
without them is answered `update_required`, and the client falls back to open
records. What the operator keeps:

- `network_extender_release_country`: a row of the record, the country and the
  day for each counting, under a random id, written in a transaction that
  writes nothing else. Kept 31 days.
- Redis: a device's requests in the hour and its disclosures in the epoch, and
  a vantage's requests in the hour, as counters named by HMACs under the
  epoch's key. They hold numbers and expire with their windows.
- `extender_release_epoch_key` (unlogged): one random key for each epoch,
  deleted a day after the epoch. Once it is gone, nothing ties the Redis
  counters to a device.
- `network_extender_release` and `network_extender_release_request` are no
  longer written. A device's rows from before receipts are read once, at its
  first request with receipts, made into its receipts and deleted; the hourly
  sweep deletes every release row of an earlier epoch.

Before the cohort's clients send receipts, ops excludes the key table's rows
from the database archive: `pg_dump --exclude-table-data=public.extender_release_epoch_key`
(xops db-archive). Without that, an archive keeps the keys for its retention.

Metrics: `urnetwork_extender_release_modes_total{mode}` is the share of
requests without receipts (clients that predate them), which reads zero once
every cohort build keeps them; `urnetwork_extender_release_receipts_total{result}`
counts the receipts sent and those refused by why;
`urnetwork_extender_release_epoch_key_draws_total` reads one an epoch across
the api, and more means a key was lost and drawn again.
