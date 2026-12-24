# Attempt artifacts: closing the reads, then deleting the objects

Written 2026-12-12. Four owner decisions apply:

- decision 51, "Sign-in, 30-day delete (Recommended)";
- decision 55, "Fix validators, 63-day delete (Recommended)", after the review
  found that the validators still read old objects;
- decision 57, "Replay locally, continue (Recommended)": a restart whose
  sign-in doesn't complete replays the validator's own copies;
- decision 58, "Young roles only (Recommended)": `admit-committed` admits only
  roles activated within the retention.

The validators upload their attempt objects (metadata, records and proofs) to
`POST /sn/attempt-artifact`, and read them back at `GET` and `HEAD
/sn/attempt-artifact`. Their records and proofs carry each trial hop's
`client_id`, time and keyed egress hash.

## The order

Two st.yml switches control this, and both are off by default, so nothing changes
until each step is taken:

- `attempt_artifact_reads` is `open`;
- `attempt_object_expiry` is `off`.

Take the steps in this order, each only once the one before it is done:

1. **Every validator runs the release that fixes its reads, and the operator's
   own readers send the operator secret** (step 1 below).
2. **Close the reads** (step 2).
3. **Turn on the deletion** (step 3).

Closing the reads before step 1 would stop validators on the old release from
starting. Deleting before step 1 would stall their restarts.

## Who reads them once closed

The readers are the same as for the verification evidence indexes
(`api/handlers/verify_handlers.go`, `verifyEvidenceReaderOf`):

- **the operator's monitor**, with the operator secret (`X-UR-Operator-Secret`,
  `provider_egress.yml` `ingest_secret`);
- **an admitted validator**, with its bearer and the validator class token minted
  for that client at `POST /sn/validator-class` (`X-UR-Validator-Class`).

Everyone else gets 401. A bearer that cannot be checked while a dependency is
down gets 503.

Every answer is `Cache-Control: private, no-store`, open or closed, so no cache
keeps an object any more. A missing object answers 404 to `GET` as to `HEAD`,
not 502.

`urnetwork_sn_attempt_artifact_reads_total` counts every read by:

- `method`: `get` or `head`;
- `reader`: `operator`, `validator`, `none` or `unchecked`;
- `answer`: `served` or `refused`.

While the reads are open, `none` and `unchecked` are served.

## Step 1: the validators' release and the operator's readers

### The validators' release

It is built on sn branch `privacy/attempt-reader-sign-in-1212`, a validator
release that is not released yet. Its design note is
`docs/ATTEMPT-READS-SIGN-IN.md` on that branch. The release:

- **Signs in every attempt read and head an operator runtime makes**, with the
  validator's bearer and class token.
- **Signs in the startup replay.** A new startup stage, `API sign-in`, runs
  before "disk and intent history":
  - It signs in each operator that keeps the evidence.
  - It hands that session to the operator's runtime.

  If a sign-in doesn't complete, the restart replays the validator's own
  retained copies instead, and reports `startup_replay_local`. The runtime then
  keeps retrying its sign-in, as before (decision 57).
- **Stops re-reading anchored epochs past the retention** at each restart:
  - the re-publication of every retained terminal;
  - the startup history replay.

  Epochs 8 or more before the newest retained terminal are admitted from local
  bytes.
- **Bounds the recovery tools the same way:**
  - Consent recovery signs in before its core replay.
  - The provider request lane stops re-uploading every window since its birth.
  - `admit-committed` refuses a role activated 8 or more epochs back
    (decision 58).

Check each validator's reported version before step 2.

### The operator's own readers

Each must send the operator secret (`provider_egress.yml` `ingest_secret`), and
only to the operator's api origins:

- **The api's monitor** (`monitor/subnet_evidence_credential.go`). It already
  reads the secret from the vault and sends it with its evidence and payload
  reads.
- **The sn economic monitor.** It reads the attempt objects behind the provider
  originals. Its policy's `provider_measurements` needs two keys (sn main, from
  `2b5b2719`):
  - `attempt_operator_secret`, the path of a private file of the monitor's own
    (regular, one link, mode 0600 or narrower) holding the secret;
  - `attempt_operator_origins`, the api origins it goes to.
- **`sn-mainnet activate-validators admit-committed`.** Pass `--operator-secret
  <file>`, a file of root's own with the same custody. The command sends it
  only with the attempt reads of the configured operator origins.

## Step 2: closing the reads

1. **Check that anonymous reads have stopped.** Over at least the last 7 days,
   this should be zero:

   ```promql
   sum by (method) (increase(urnetwork_sn_attempt_artifact_reads_total{reader="none",answer="served"}[7d]))
   ```

   If it is not, find the reader first:
   - a validator still on the old release;
   - one of the operator's own readers without the secret: the api's monitor,
     the sn economic monitor or `admit-committed`;
   - someone else.
2. **Close.** Set `attempt_artifact_reads: sign-in` in vault `main/st.yml`, and
   `testnet-attempt-artifact-reads: sign-in` for the testnet. Restart the api,
   which reads st.yml once, at start. Any value other than `open` also signs in,
   and the api logs it; it never disables the st subsystem.
3. **Verify.**
   - An anonymous `GET /sn/attempt-artifact?kind=metadata&hash=0x…` gets 401.
   - `reader="validator",answer="served"` keeps rising as validators release epochs.
   - `answer="refused"` stays flat after the first hour.
4. **Roll back** if validators fail their attempt reads: set `open` and restart the
   api. Nothing is lost; the objects stay where they are.

## Step 3: turning on the deletion

**The retention.** Objects are kept through their epoch's claim window:

- claims stay open 8 epochs plus 1 epoch of grace, about 63 days, after the root
  finalizes;
- the root finalizes 48 hours after its epoch ends;
- production epochs are 7 days;
- an epoch's objects are uploaded from its start.

So the bucket lifecycle expires everything under `<prefix>/st/v2/attempt/` 72 days
after its upload:

- an object uploaded at its epoch's start goes as the claim window closes;
- one uploaded at the epoch's end goes 7 days later;
- every object goes well after its approval window, which closes at the end of the
  next epoch (`STSettlement2.approveDistribution`).

The noncurrent versions the expiry leaves in a versioned bucket go a day later, so
the bytes are reclaimed.

**How it runs.**

- `controller/st_attempt_object_retention.go` defines the rule.
- The taskworker applies it with the store's other code-owned rules
  (`ApplyBlobRetention`), only where the st subsystem is enabled and
  `attempt_object_expiry` is `on`. Any other value keeps the objects.
- MinIO deletes from its data scanner, so an object can outlive its 72 days by the
  scanner's lag.

**The monitor.** It retires an anchored payload 60 days after its anchor
(`PayloadRetiredBlocks`). That is at least 5 days before the payload can be
deleted. A retired payload is not read, and its absence is not a `payload-lost`
page.

**One edge.** An object uploaded again keeps the age of its first upload, since
the store writes an address once. Identical attempt bytes across epochs would need
identical trials, so this is not expected.

**Turn it on.** Set `attempt_object_expiry: on` in vault `main/st.yml`, and
`testnet-attempt-object-expiry: on` for the testnet. Restart the taskworker.

**Check after turning it on.**

1. The rule is in the bucket's lifecycle:

   ```sh
   mc ilm rule ls <alias>/<bucket>
   ```

   Look for `urnetwork-ttl-<prefix>-st-v2-attempt`: 72 days, noncurrent 1 day.
2. A week later, objects older than 72 days are gone. Take the payload hash of an
   anchor older than that and expect `404` at the origin.
3. `subnet-history-availability` raises no `payload-lost` for anchors older than 60
   days.
4. Validators restart cleanly. A validator stuck re-reading a deleted object means
   it is not on the step 1 release: turn the expiry `off` again. That stops
   further deletion only; the objects already deleted do not come back.
