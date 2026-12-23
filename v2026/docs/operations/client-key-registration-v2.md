# Registration v2: key histories without an account field

Owner decision 52 (2026-12-12) asked for a fix. Decision 53 approved the plan
and took every recommended answer.

`GET /key/<client_id>/history` takes no sign-in. A v1 registration names the
device's `network_id`, its account, so anyone holding device ids could group
devices into accounts. A v2 registration has no account field: no network id,
no commitment, no label. The server still keeps each device's network in
`st_client_key_head.network_id`, and a device still never changes account.

## How it works

- **The step.** A history moves to v2 once. Its first v2 generation re-states
  the v1 head (the same key, or the same withdrawal) and links the head's
  content hash. After that, v2 generations follow as v1 ones did. A client
  never returns to v1.
- **Served from the step.** Once a client is on v2, the history route and the
  validator observation routes serve its v2 generations only, from the step.
- **The request flag.** New apps send `?registration=v2`. An old app cannot
  read v2: its decoder refuses the bytes, and its Required-mode session would
  reject the peer. So a request without the flag, for a client on v2, is
  answered **410**. An old app treats that as unavailable evidence and keeps
  the contract key under its pin.
- **The format.** sn `protocol.ClientKeyRegistrationV2` is canonical. The
  server reproduces it in `startifact/client_key_registration_v2.go`, and
  connect in `transfer_key_history.go`. Shared golden vectors pin all three to
  the same bytes.

## Settings (st.yml)

On testnet, the keys are `testnet-client-key-registration-v2-from-epoch` and
`testnet-client-key-registration-v1-purge`.

| Key | Effect |
|---|---|
| `client_key_registration_v2_from_epoch: E` | A registration whose effective boundary is in epoch E or later is v2. The re-issue then steps every live v1 head. 0 or absent: off. |
| `client_key_registration_v1_purge: true` | Deletes the v1 generations of histories stepped at least 22 days earlier. Needs the epoch key. |

- A malformed value turns registration v2 off and is logged
  (`StConfig.ClientKeyRegistrationV2ConfigError`). The st subsystem keeps
  running.
- The boundary is the operator's finalized chain read that every registration
  carries, so every writer switches at the same chain epoch. Mainnet epochs are
  7 days (sn `deploy/mainnet/policy-v1.yml:44`).

## Order

1. **sn release.** Validators read v2 histories, including one served from the
   step (sn branch `feat/registration-v2-1212`).
2. **App release.** connect verifies v2 and the step, and sends
   `registration=v2`.
3. **Every admitted validator runs the sn release.** A validator without it
   fails its key observations of every client on v2.
4. **Server release with migration 1060.** It is safe at any time, because the
   epoch key is unset. The migration adds two nullable columns to
   `st_client_key_head` and replaces the head and history guards. The release
   requires it, so migrate first, as for any release.
5. **Choose E.** Pick it once the app release has reached most users and step 3
   is confirmed (decision 53, answer 6). Set
   `client_key_registration_v2_from_epoch: E` to a future epoch, then reload
   st.yml (restart the api and the taskworker).

Before setting E:

- **App reach.** In the API access logs, compare `GET /key/*/history` requests
  with `registration=v2` against those without it.
- **Validators.** Confirm that each admitted validator reports the sn release.

## At E

- **What changes.**
  - Registrations are v2. A client with a v1 head is stepped by its next
    registration.
  - The taskworker's `reissue_st_client_key_history_v2` steps every current,
    unretired v1 head of the operator's domain. Withdrawals are re-stated as
    withdrawals.
  - It reads 500 heads a page, oldest client first, a page every few seconds.
    A failed client is retried on the next pass, an hour after a pass ends.
- **Watch.**
  - `urnetwork_st_client_key_registration_v2_reissue_total{outcome}`:
    reissued, skipped (nothing to step, or no longer active) and failed.
  - `urnetwork_st_client_key_registration_v2_reissue_pass{value}`:
    `cursor_time_seconds` is the creation time the pass has reached, and
    `completed` is 1 once a pass ended.
  - `urnetwork_st_client_key_registration_v2_written_total{kind}`:
    registration, step or reissue.
  - `urnetwork_st_client_key_history_answers_total{answer}`: v1, v2,
    `v2_unrequested` (410) and none. A steady `v2_unrequested` rate is old
    apps.
- **Check, with a provider's client id.**
  - `curl "$API/key/<client_id>/history?registration=v2"` returns the history
    from the step, and no record contains `network_id`.
  - The same request without the flag returns 410.
- **Done when** this count, the live v1 histories, is 0
  (`model.CountStClientKeyV1Heads`):

  ```sql
  SELECT count(*) FROM st_client_key_head h
  JOIN network_client n ON n.client_id = h.client_id AND n.network_id = h.network_id AND n.active
  WHERE h.domain_hash = $domain AND h.is_current AND NOT h.retired AND h.v2_generation IS NULL;
  ```

## Deleting the v1 evidence

**The window.** No validator reads a client-key registration or observation
back from the server once its capture returns:

- Validators keep the complete response and replay it from their own files (sn
  `validator/release_client_key_history_v2.go:3-5`,
  `validator/release_decision_history_v2.go:270-292`).
- A missing capture is refused, never re-read from the server (`:414-415`).
- A live capture lasts one steering pass (`validator/release_head_v2.go:220-254`).

The floor is therefore the 22 days the owner set on 2026-12-08 for removing
client-key registration evidence (`evidencemove/move.go:264-286`). It covers
that pass, a 7-day epoch with its 48-hour finalize and challenge windows, and
the 7-day history floor. `model.StClientKeyHistoryV1PurgeFloor` and the
history guard both enforce it.

**Steps.**

1. **Snapshot, as soon as the re-issue completes.** Run
   `bringyourctl evidence snapshot-hashes --out=<file>`. It keeps every v1
   row's evidence hash, including rows the purge or the gone-client retention
   deletes later.
2. **Remove the registration objects, 22 or more days after the re-issue
   completed.** Run
   `bringyourctl evidence move-flat --snapshot=<file> --remove-created-before=<completion time>`.
   It refuses a cutoff younger than 22 days. Older v2 objects are removed too.
   That is harmless: the observation routes publish a missing one again.
3. **Purge the rows.** Set `client_key_registration_v1_purge: true`. The
   taskworker's `purge_st_client_key_history_v1` deletes the generations before
   each history's step, for histories stepped at least 22 days ago, 200 heads a
   batch. Watch `urnetwork_st_client_key_history_v1_purged_rows_total`.
   - The guard admits only these deletes, only under the purge's transaction
     setting, and only past the floor by the database's clock.
   - The step and later generations are never deleted.
4. **Verify.**
   - `SELECT count(*) FROM st_client_key_history r JOIN st_client_key_head h USING (client_id, domain_hash) WHERE r.generation < h.v2_generation`
     falls to the histories stepped within the last 22 days.
   - `bringyourctl evidence remove-verify --journal=<path>` checks a sample of
     the removed objects.

**Observation objects.** No table indexes them. They carry the client id,
generation, the registration's hash and the validator's request, and no
network id. Once the v1 registrations are gone, their hashes name nothing.
Removing them would need a sweep that lists the sharded content folder (never
the flat one, `evidencemove/move.go:7-16`) and reads each object's kind. That
tool is not built, and its cost is a separate decision.

## Rollback

- **Set the epoch key to 0, or remove it, and reload.**
  - Clients still on v1 stay on v1.
  - The re-issue stops.
  - Clients already stepped stay on v2: the protocol has no step back. They
    are still served from their step, and old apps still get 410 for them.
- **Before the purge,** the v1 rows are kept but not served. Leave
  `client_key_registration_v1_purge` off until registration v2 has run cleanly
  for the 22 days.
- **Turn the purge off** by setting it to false. A batch rolls back whole if it
  fails.
