# Attempt artifacts: closing the reads

Written 2026-12-12 for owner decision 51, "Sign-in, 30-day delete
(Recommended)". The validators upload their attempt objects (metadata, records
and proofs) to `POST /sn/attempt-artifact`, and read them back at `GET` and
`HEAD /sn/attempt-artifact`. Their records and proofs carry each trial hop's
`client_id`, time and keyed egress hash.

## Who reads them

Once closed, the reads answer the same readers as the verification evidence
indexes (`api/handlers/verify_handlers.go`, `verifyEvidenceReaderOf`):

- **the operator's monitor**, with the operator secret (`X-UR-Operator-Secret`,
  `provider_egress.yml` `ingest_secret`);
- **an admitted validator**, with its bearer and the validator class token minted
  for that client at `POST /sn/validator-class` (`X-UR-Validator-Class`).

Everyone else gets 401. A bearer that cannot be checked while a dependency is
down gets 503. Every answer is `Cache-Control: private, no-store`, open or
closed: no cache keeps an object any more.

## The switch

The switch is st.yml `attempt_artifact_reads`, and `testnet-attempt-artifact-reads`
for the testnet profile:

- `open`, the default (also when unset), serves everyone. It stays open until
  every validator runs the reader that signs in.
- `sign-in` closes the reads to everyone but the two readers above.
- Any other value also signs in, and the api logs it; it never disables the
  st subsystem.

The api reads st.yml once, at start, so a change takes an api restart.

`urnetwork_sn_attempt_artifact_reads_total` counts every read by `method` (`get`,
`head`), `reader` (`operator`, `validator`, `none`, `unchecked`) and `answer`
(`served`, `refused`). While the reads are open, `none` and `unchecked` are served.

## Closing the reads

1. **Check that the validators sign in.** Every admitted validator must run an sn
   release whose attempt reads always send its bearer and class token. The sn
   branch `privacy/attempt-reader-sign-in-1212` covers the reads made after the
   operator runtime starts. That release must also cover the startup history
   replay, which runs before the api identity is installed and so reads without
   credentials today (sn `validator/release_run.go`, the "disk and intent history"
   stage runs before `startReleaseOperator`). Under sign-in that replay would get
   401 and the validator would not start. Check each validator's reported version.
2. **Check that anonymous reads have stopped.** Over at least the last 7 days,
   anonymous reads should be zero:

   ```promql
   sum by (method) (increase(urnetwork_sn_attempt_artifact_reads_total{reader="none",answer="served"}[7d]))
   ```

   If they are not zero, find the reader before closing: a validator still on the
   old release, the monitor without its secret, or someone else.
3. **Close.** Set `attempt_artifact_reads: sign-in` in vault `main/st.yml`, and
   `testnet-attempt-artifact-reads: sign-in` for the testnet. Restart the api.
4. **Verify.**
   - An anonymous `GET /sn/attempt-artifact?kind=metadata&hash=0x…` gets 401.
   - `reader="validator",answer="served"` keeps rising as validators release epochs.
   - `answer="refused"` stays flat after the first hour.
5. **Roll back** if validators fail their attempt reads: set `open` and restart the
   api. Nothing is lost; the objects stay where they are.

## Deletion

Once deletion is on, the objects go about 30 days after their settlement's
approval window. It is off for now: see "Off until the validators stop reading
old epochs" below.

**The window.** An epoch's root may be approved until the end of the next epoch
(`STSettlement2.approveDistribution` refuses from `epochEndBlock(epoch + 1)`).
Production epochs are 7 days. An epoch's objects are uploaded from its start.

**The retention.** The bucket lifecycle expires everything under
`<prefix>/st/v2/attempt/` 44 days after its upload: 30 days past the window for an
object uploaded at its epoch's start, 37 days for one uploaded at its end. The
noncurrent versions the expiry leaves in the versioned bucket go a day later, so
the bytes are reclaimed.

**How it runs.** `controller/st_attempt_object_retention.go` defines the rule.
The taskworker applies it with the store's other code-owned rules
(`ApplyBlobRetention`), on processes where the st subsystem is enabled. MinIO
deletes from its data scanner, so an object can outlive its 44 days by the
scanner's lag.

**Off until the validators stop reading old epochs.** The rule is set only when
st.yml `attempt_object_expiry` is `on` (`testnet-attempt-object-expiry` for the
testnet). The default is `off`. Today the validators read old objects (validator
lookback review, 2026-12-12):

- Every restart re-publishes every retained terminal since the validator's
  activation, replaying each at the origin (sn `validator/release_runtime_v2.go`,
  `publish`).
- The startup history replay re-reads every retained input and closure, unless
  the signed verified-progress record covers it.
- Consent recovery and mainnet `admit-committed` replay any closed epoch.
- The provider request lane re-uploads and reads back every window since its
  birth on each start, which would also re-create a deleted window.
- Mainnet has one origin, so this store holds the only copy.

A deleted object answers 502 today, which validators retry forever, so one deleted
object of an old epoch stalls a restart.

**Before turning it on:**

1. An sn validator release skips re-publication and the startup replay for epochs
   whose evidence is anchored and past the retention. It bounds consent recovery,
   `admit-committed` and the provider request lane to the retention.
2. Every validator runs that release.
3. GET answers 404 for an absent object, as HEAD does, so readers see a definitive
   absence.
4. The owner confirms the length against the claim window: 8 + 1 epochs, about 63
   days, which SIGNALS.md §22.8 asks retention to cover.

Then set `attempt_object_expiry: on` in vault `main/st.yml` and restart the
taskworker, which applies the rule.

**The monitor.** The operator's monitor retires an anchored payload 30 days after
its anchor (`PayloadRetiredBlocks`). It no longer reads the payload, and its
absence is not a `payload-lost` page.

**One edge.** An object uploaded again keeps the age of its first upload, since
the store writes an address once. Identical attempt bytes across epochs would
need identical trials, so this is not expected.

**Check after turning it on.**

1. The rule is in the bucket's lifecycle:

   ```sh
   mc ilm rule ls <alias>/<bucket>
   ```

   Look for `urnetwork-ttl-<prefix>-st-v2-attempt`: 44 days, noncurrent 1 day.
2. A week later, objects older than 44 days are gone. Pick a known-old hash from
   an anchor and expect `404` at both origins.
3. `subnet-history-availability` raises no `payload-lost` for an epoch whose
   anchors are older than 30 days.
