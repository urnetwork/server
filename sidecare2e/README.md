# Sidecar integration test leg

Run the leg from an independent Server checkout alongside its physical Go module replacements. The worker needs Bash, Python 3.9 or later, `flock`, GNU `timeout`, and the prerequisites for `test-env.sh`.

```sh
./sidecar-e2e.sh nightly /path/to/private-environment.sh /path/to/logs
./sidecar-e2e.sh full /path/to/private-environment.sh /path/to/logs
```

Use a dedicated worker or network namespace with private PostgreSQL, Redis, and MinIO. The environment file is a trusted shell fragment that exports the private portable root and store settings accepted by `test-env.sh`. The world's MinIO fixture uses the worker's loopback port 59000. Reserve disk space above MinIO’s configured free-space threshold. A rejected MinIO write can first appear as a configuration bootstrap HTTP 503, with HTTP 429 on later publish attempts. [Portable test services](../local/README.md#harness-readiness-and-portable-services)

[The worker in a container](container/README.md) runs the same commands on a host with Docker, one throwaway container with no network for each shard.

`nightly` runs the all-host lifecycle, the contract-gated world smoke test, and the concurrent quota case. Its package checks include the mounted App Store and Google Play reconciliation tests, plus tests for the API, controllers, task worker, and block hosts. `full` uses the same package coverage and adds the baseline `sidecare2e` scenarios, the compute ledger and broker recovery cases, and the gateway and agent concurrency cases. Both modes also run any qualified user variants. [Scheduled test inventory](scheduled-tests.txt)

Every run acquires the same lock for a given private fixture. A concurrent run against that fixture exits with status 75 and records the lock conflict in `runner.log`. Tests run sequentially, with a one-hour wall limit for `smoke`, 90 minutes for `nightly`, and four hours for `full`. `GO` can name a Go wrapper. Each scheduled test must start once and pass once. Its package must also pass, including every subtest that ran.

Each run creates a private timestamped log directory. `plan.json` records the Go version, available Git revisions or archive pins, runner hashes, exact test commands and their user-case settings. `results.jsonl` records each phase's status, its Go events and exit status when invoked, and the source revisions. User-case results include the case ID, leg, variant, seed, and whether the run requested chaos. The package JSON and stderr files provide the underlying evidence. `runner.log` reports preflight, verification, and the overall exit status. After a time limit or interruption, compare the plan with the recorded outcomes to see which phases reached a result.

## User scenarios

The user-case inventory records the cases planned in Sidecar's `INTEGRATION.md` and selects one stack variant for each of the 12 smoke cases. Register a user variant in `scheduled-tests.txt` after the Go test or its fixture consumes the selected run settings and the variant passes the first milestone it exercises. A user row contains `user stack <variant> sidecare2e <exact Go test name>`. A case may have further tests of its own, for an "Also" case that needs another world. Name such a test after its case's, as `TestE2eUserStart2LostPhone`, and give it a row on one of the case's variants. It runs with the case and carries the case's ID in its receipt. A row for one exact test can append `tags=sidecar_tag[,sidecar_other_tag]` to add build tags to that test and variant. [Planned user cases](user-tests.tsv)

At the end of the selected assertions, log one `SIDECAR_E2E_QUALIFICATION ` line from the top-level test, followed by a JSON object. Use `case`, `leg`, `variant` and `seed` strings for the case and the world that ran. Use a `chaos` boolean and a `faults` integer that counts only additional faults fired by the chaos scheduler. The full cadence requires at least one additional fault and the ordinary cadence requires zero. Both cadences still exercise the faults prescribed by the case. Obtain the settings from the world and scheduler that ran the assertions. The runner requires this receipt after all subtests finish and checks that each subtest starts and finishes within its parent test. It saves the verified fields and fault count under `qualification` in `results.jsonl`. Scheduled package phases also receive the recorded seed through `SIDECAR_E2E_SEED`.

```sh
./sidecar-e2e.sh smoke /path/to/private-environment.sh /path/to/logs
./sidecar-e2e.sh nightly /path/to/private-environment.sh /path/to/logs --leg stack --shard 1/15 --seed 42
./sidecar-e2e.sh full /path/to/private-environment.sh /path/to/logs --leg stack --shard 1/17 --seed 42
./sidecar-e2e.sh nightly /path/to/private-environment.sh /path/to/logs --leg stack --test START-2 --variant hosted --seed 42
```

`--leg stack` selects the planned user cases, with `--test` and `--variant` available to select a specific case and variant. `nightly` requests one seed. `full` requests three consecutive seeds and chaos. Shards divide the selected runs by their five- or ten-minute budgets, and a variant that has not qualified takes none of them. Give each shard its own private fixture and the same base seed to reproduce a campaign.

Unqualified variants appear as `not run` in the nightly and full receipts. The scheduled phases determine the exit status of those runs. Smoke and explicit user selections require every selected phase to pass. An unqualified variant or skipped test in one of these selections returns a nonzero status. A skipped test is `not run`, with the test's own reason among its problems. `--leg live` reports the planned live legs as `not run` until a dedicated live runner can execute them. The private stack runner uses its own fixture. A case can be replayed using the command and `SIDECAR_E2E_LEG`, `SIDECAR_E2E_VARIANT`, `SIDECAR_E2E_SEED`, and `SIDECAR_E2E_CHAOS` values in `plan.json`, inside the private test environment.

## A domain at an outside DNS host

`World.StartDnsHosts` puts a DNS internet around a running world for cases about mail records and a Team's own domain. It stands up a signed registry, one DNS host with Domain Connect and one without, relays in front of the world's name servers, and three validating resolvers. Production's reader, signer, routes, job and monitor run unchanged and reach it by its public addresses. [World fixture](world_dns_hosts_test.go) and [its own checks](world_dns_hosts_check_test.go)

- `AddVerifiedDomain` registers a Team's domain at a host and verifies it through DNS.
- `Internet().Host(name)` adds and removes records as the customer would, opens a Domain Connect apply link, and logs every query and apply.
- `Internet().Resolver(name)` and `Internet().Relay(name)` take faults: a stale or forged answer, a lost query, a server that lags the other. A fault counts where it acted, so a case can require that it did.
- `RunCheck` runs one whole pass of the mail records job at a given time. `RunMonitor` runs the monitor's shared check and its log check, and pages the fake rota at `Pager`.
- `NewMta` makes a sending mail server that caches an MTA-STS policy and retries for days on its clock. `NewReceiver` makes a receiver that judges DMARC by RFC 7489 or RFC 9989.

The API reads real time and ignores a check dated in the future. A case that moves days starts its fake clock that many days back and ends near the present.

## Redis process restart

Run this selector on its own on Linux. Set `redis_fixture` to the absolute physical path of a fresh fixture directory owned by the worker with mode 0700. Set `redis_owner` to the unique label value used when provisioning that fixture. Use 1–64 ASCII letters, digits, dashes, or underscores, starting with a letter or digit.

The fixture supplies private PostgreSQL, MinIO, and coordinator Redis on loopback port 56379. Put the full IDs in `anchor.cid` and `redis.cid`. Name those containers `<redis_owner>-net` and `<redis_owner>-redis` and label both `urnetwork.sidecar-integration=<redis_owner>`. Use Docker's `none` network for the anchor and share its network namespace with the store containers. The supervisor checks the full IDs, label, names, namespace, Redis image and port configuration.

On the host, start `sidecare2e/compute_redis_process_restart.sh "$redis_fixture" "$redis_owner"` with access to local Docker and namespace inspection. After `$redis_fixture/redis-restart/supervisor-ready` appears, run the following from the checkout inside the fixture's loopback-only namespace with the private `test-env.sh` environment. Run Go under the fixture owner's unprivileged identity with no access to the Docker socket.

```sh
export SIDECAR_LEDGER_REDIS_RESTART_DIR="$redis_fixture/redis-restart"
export WARP_TEST_ENV_FAIL_FAST=1
go test -mod=readonly -count=1 -p 1 -timeout 10m \
  -tags sidecar_e2e,sidecar_pending,sidecar_localstack,sidecar_redis_restart_diagnostics \
  -run '^TestE2eComputeLedgerAfterRedisProcessRestart$' ./sidecare2e
```

After Go exits, publish an atomic copy of `supervisor-ready` as `runner-finished` in the same directory, even if Go fails. Wait for the supervisor to exit before base fixture teardown. It owns the dedicated ledger Redis on port 56401, waits for the test to witness the outage, records both Redis process identities, and removes its container. A passing run requires both successful exits and the test's `verified` marker. The fixture uses fresh Redis sockets and synthetic inference outcomes at the ledger controller.

## STORE-5 private replay

STORE-5 needs Linux, Git, and an `ur` binary built from the paired Sidecar source. Compile the test binary with `sidecar_e2e,sidecar_pending,sidecar_localstack,sidecar_testhooks,sidecar_native_s5`. Pass a Go overlay generated by `sidecare2e/store5-private.sh --overlay /path/to/sidecar` when compiling the test and native binaries. The overlay supplies the fixture host table.

With the private stores running in a loopback-only network namespace, invoke the launcher from the Server checkout. Use the namespace holder's PID and absolute paths to the fixture environment and both binaries.

```sh
sidecare2e/store5-private.sh "$namespace_pid" "$fixture_env" "$test_binary" "$ur_binary"
```

The launcher verifies the namespace routes and binary checksums, then runs the exact `TestE2eUserStore5` selector. Its receipt includes the Go output, exit status, and verification of the native binary used by the fixture. This replay covers the private hosted scenario. The scheduled stack variants still require their own qualification.

## WEB-1 Chromium private replay

Use Linux with Node 22.12 or newer, a locally installed Chromium with durable CDP network recording, an npm cache with the pinned Astro and React dependencies, and a C compiler with `pkg-config` and NSS development libraries. The asset recipe reads the pinned MMM and JavaScript SDK Git revisions from the supplied checkouts. It verifies and applies the bundled sign-in dialog mount fix to the archived MMM source, then builds the real `/authorize` route and its React modules in production mode for the private issuer. Use scratch on a filesystem that permits executable mappings for the locked Astro native dependencies.

```sh
sidecare2e/testdata/web1-browser/stage-authorize.sh "$browser_stage" "$mmm_checkout" "$sdk_checkout"
sidecare2e/web1-browser-private.sh --overlay "$sidecar_checkout" > "$overlay"
go test -mod=readonly -c -overlay "$overlay" \
  -tags sidecar_e2e,sidecar_pending,sidecar_localstack,sidecar_testhooks,sidecar_native_s5 \
  -o "$test_binary" ./sidecare2e
(cd "$sidecar_checkout/cli" && go build -mod=readonly -overlay "$overlay" -o "$ur_binary" .)
```

Use the paired Sidecar workspace for both Go builds and absolute paths for the overlay and binaries. Start the fixture's private PostgreSQL, Redis, and MinIO in a loopback-only namespace. Supply the trusted `test-env.sh` environment fragment and allow the worker to bind the fixture issuer on loopback port 443. Use a short `TMPDIR` for the native daemon sockets. Invoke the launcher as the fixture's unprivileged worker from the Server checkout. The hosted run used Chromium Headless Shell 149.0.7827.55.

```sh
UR_WEB1_CHROMIUM_EXECUTABLE="$chromium" sidecare2e/web1-browser-private.sh \
  "$namespace_pid" "$fixture_env" "$test_binary" "$ur_binary" "$browser_stage"
```

The receipt verifies one `TestE2eUserWeb1Chromium` run and the browser success marker. Chromium starts signed out and enters the verified fixture member's email and password in the shipped sign-in dialog. Chromium follows the published origin's OAuth redirects, runs the shipped authorization screen, and verifies the protected file, edge cookie and WebSocket. The same fixture continues through the enrolled-device, public and unpublish phases with the native CLI and SDK.

## LIFE-6 stock EVS rollback

Run this case on Linux with the worker's private PostgreSQL, Redis, and MinIO. The worker uses a loopback-only namespace with empty IPv4 and IPv6 route tables. Use the private portable resource environment described above and an executable scratch directory for `TMPDIR`, where the test copies its stock EVS executables. The launcher sources `test-env.sh` so the stock processes inherit legitimate attestation for the one leased Redis endpoint they use.

Make two disposable sibling source trees. Each tree contains the repositories named in [the stock workspace pins](testdata/life6-stock/workspaces.tsv) at their exact clean Git revisions. Build under the unprivileged worker in the route-free namespace with the installed Go 1.27.4 toolchain and a populated offline Go module cache. Write each artifact directory outside both source trees. Use absolute paths for the roots, artifacts, and binary below.

```sh
stock_fixture=sidecare2e/testdata/life6-stock
cp -- "$stock_fixture/newer.go.work" "$newer_root/life6.go.work"
cp -- "$stock_fixture/newer.go.work.sum" "$newer_root/life6.go.work.sum"

sidecare2e/life6-stock-private.sh build older "$older_root" "$older_artifact"
sidecare2e/life6-stock-private.sh build newer "$newer_root" "$newer_artifact"
```

Both builds use the stock `./cli/evs` entry point and record Git revisions before and after the build, selected packages, build information, and executable checksums. The older build uses the committed module replacements. The newer build uses the pinned sibling workspace above. The run checks both source manifests for each artifact and the newer workspace checksums. Keep the complete artifact directories with their receipts.

Build the test from the current paired Server checkout and its normal paired Go workspace in the same route-free environment. Then run the exact selector via the fixture launcher. The receipt root must already exist.

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -p 1 -mod=readonly -vet=off \
  -ldflags=-w -tags sidecar_e2e,sidecar_pending,sidecar_localstack,sidecar_testhooks \
  -c -o "$test_binary" ./sidecare2e

sidecare2e/life6-stock-private.sh run \
  "$fixture_env" "$test_binary" "$older_artifact" "$newer_artifact" "$receipt_root"
```

The private fixture owns the stores and their teardown. The test joins each EVS process before starting the next version and reads all acknowledged signed versions from a second enrolled device after each transition. This replay covers one EVS block on format 1, including its rollback. Mixed application versions, format activation, and the other blocks are separate LIFE-6 coverage.

## Scheduling with systemd

The user timers start `nightly` at 02:00 UTC every day and `full` at 05:00 UTC on Sundays. The user manager skips slots it misses while stopped. Both timers call the same oneshot service, which uses the runner's fixture lock, limits, and receipt format.

Use a dedicated non-root worker account with a systemd user manager active during the scheduled windows. Services started by that manager must be able to reach the worker's already provisioned private PostgreSQL, Redis, and loopback MinIO. The account needs read access to the paired source and its trusted fixture environment file, ownership of the private portable root, and write access to the log directory.

Create `sidecar-e2e/worker.env` under the user manager's configuration directory, normally `~/.config`. Set these variables to the worker's absolute paths. The file uses systemd environment assignments. The fixture file named by `SIDECAR_E2E_FIXTURE_ENV` is sourced by the runner as shell code.

```ini
SIDECAR_E2E_RUNNER="/srv/sidecar-checks/server/sidecar-e2e.sh"
SIDECAR_E2E_FIXTURE_ENV="/srv/sidecar-checks/private/fixture.env.sh"
SIDECAR_E2E_LOG_DIR="/srv/sidecar-checks/private/receipts"
```

To put the templates into service, run these commands from the Server checkout as the worker account.

```sh
unit_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
install -d "$unit_dir"
install -m 0644 sidecare2e/systemd/sidecar-e2e@.service \
  sidecare2e/systemd/sidecar-e2e-nightly.timer \
  sidecare2e/systemd/sidecar-e2e-full.timer "$unit_dir/"
systemctl --user daemon-reload
systemctl --user enable --now sidecar-e2e-nightly.timer sidecar-e2e-full.timer
```

Use `systemctl --user list-timers 'sidecar-e2e-*'` to check the next calendar slots. The service journal records the runner's exit status and receipt path under `sidecar-e2e@nightly.service` or `sidecar-e2e@full.service`. Use `runner.log` and `results.jsonl` in that receipt to check which tests passed.
