# Sidecar integration test leg

Run the leg from an independent Server checkout alongside its physical Go module replacements. The worker needs Bash, Python 3.9 or later, `flock`, GNU `timeout`, and the prerequisites for `test-env.sh`.

```sh
./sidecar-e2e.sh nightly /path/to/private-environment.sh /path/to/logs
./sidecar-e2e.sh full /path/to/private-environment.sh /path/to/logs
```

Use a dedicated worker or network namespace with private PostgreSQL, Redis, and MinIO. The environment file is a trusted shell fragment that exports the private portable root and store settings accepted by `test-env.sh`. The world's MinIO fixture uses the worker's loopback port 59000. [Portable test services](../local/README.md#harness-readiness-and-portable-services)

`nightly` runs the all-host lifecycle, the contract-gated world smoke test, and the concurrent quota case. Its package checks include the mounted App Store and Google Play reconciliation tests, plus tests for the API, controllers, task worker, and block hosts. `full` uses the same package coverage and adds the baseline `sidecare2e` scenarios, the compute ledger and broker recovery cases, and the gateway and agent concurrency cases. The [test inventory](scheduled-tests.txt) names every selected test.

Both modes acquire the same lock for a given private fixture. A concurrent run against that fixture exits with status 75 and records the lock conflict in `runner.log`. Tests run sequentially, with a 90-minute wall limit for `nightly` and four hours for `full`. `GO` can name a Go wrapper. A test failure is recorded alongside the other package outcomes. A successful run requires exactly one start and pass for each listed test, a package pass, and zero skips, including in subtests.

Each run creates a private timestamped log directory. `plan.json` records the Go version, available Git revisions or archive pins, runner hashes, and exact test commands. `results.jsonl` records event counts and the Go exit status for each completed package. The package JSON and stderr files provide the underlying evidence. `runner.log` reports preflight, verification, and the overall exit status. After a time limit or interruption, compare the plan with the recorded outcomes to see which packages reached a result.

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
