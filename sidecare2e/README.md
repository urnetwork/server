# Sidecar integration test leg

Run the leg from an independent Server checkout alongside its physical Go module replacements. The worker needs Bash, Python 3.9 or later, `flock`, GNU `timeout`, and the prerequisites for `test-env.sh`.

```sh
./sidecar-e2e.sh nightly /path/to/private-environment.sh /path/to/logs
./sidecar-e2e.sh full /path/to/private-environment.sh /path/to/logs
```

Use a dedicated worker or network namespace with private PostgreSQL, Redis, and MinIO. The environment file is a trusted shell fragment that exports the private portable root and store settings accepted by `test-env.sh`. The world's MinIO fixture uses the worker's loopback port 59000. Reserve disk space above MinIO’s configured free-space threshold. A rejected MinIO write can first appear as a configuration bootstrap HTTP 503, with HTTP 429 on later publish attempts. [Portable test services](../local/README.md#harness-readiness-and-portable-services)

[The worker in a container](container/README.md) runs the same commands on a host with Docker, one throwaway container with no network for each shard.

`nightly` runs the all-host lifecycle, the contract-gated world smoke test, and the concurrent quota case. Its package checks include the mounted App Store and Google Play reconciliation tests, plus tests for the API, controllers, task worker, and block hosts. `full` uses the same package coverage and adds the baseline `sidecare2e` scenarios, the compute ledger and broker recovery cases, and the gateway and agent concurrency cases. Both modes also run any qualified user variants. [Scheduled test inventory](scheduled-tests.txt)

A `nightly` or `full` row runs in a build without test hooks. End a `sidecare2e` row with `tags=sidecar_testhooks` when its tests need them, and it gets the build that user phases have. Go passes over a named test that is not in the build, and the runner then reports it `not run`. `test_run.py` checks that every scheduled test exists in the build its row gets. The suite's own tests run in groups of six, with ten minutes for each test, so one that hangs costs its own group and no other.

Every run acquires the same lock for a given private fixture. A concurrent run against that fixture exits with status 75 and records the lock conflict in `runner.log`. Tests run sequentially, with a one-hour wall limit for `smoke`, 90 minutes for `nightly`, and four hours for `full`. `GO` can name a Go wrapper. Each scheduled test must start once and pass once. Its package must also pass, including every subtest that ran.

Each run creates a private timestamped log directory. `plan.json` records the Go version, available Git revisions or archive pins, runner hashes, exact test commands and their user-case settings. `results.jsonl` records each phase's status, its Go events and exit status when invoked, and the source revisions. User-case results include the case ID, leg, variant, seed, and whether the run requested chaos. The package JSON and stderr files provide the underlying evidence. `runner.log` reports preflight, verification, and the overall exit status. After a time limit or interruption, compare the plan with the recorded outcomes to see which phases reached a result.

## User scenarios

The user-case inventory records the cases planned in Sidecar's `INTEGRATION.md` and selects one stack variant for each of the 12 smoke cases. Register a user variant in `scheduled-tests.txt` after the Go test or its fixture consumes the selected run settings and the variant passes the first milestone it exercises. A user row contains `user stack <variant> sidecare2e <exact Go test name>`. A case may have further tests of its own, for an "Also" case that needs another world. Name such a test after its case's, as `TestE2eUserStart2LostPhone`, and give it a row on one of the case's variants. It runs with the case and carries the case's ID, such as `START-2` and nothing after it, in its receipt. `test_run.py` reads the source of every scheduled case and fails for one that cannot print a receipt. `go test ./sidecare2e` without build tags needs no container either: it follows the names through the suite's syntax tree, fails for a user row whose test prints no line, two lines, or one of another case or variant, and logs the rows it cannot judge. A further test that makes no fault of its own calls `reportUserCase` first. A row for one exact test can append `tags=sidecar_tag[,sidecar_other_tag]` to add build tags to that test and variant. Every user phase is built with `sidecar_native_s5` already. [Planned user cases](user-tests.tsv)

[`schedule_tables.py`](schedule_tables.py) prints, family by family, which planned variants have a row, a case's further tests, and what is not scheduled with its reason. `schedule_tables.py --into <INTEGRATION.md>` writes the same tables into section 11 of Sidecar's plan. They say what is scheduled, and a campaign's `summary.txt` says what passed.

At the end of the selected assertions, log one `SIDECAR_E2E_QUALIFICATION ` line from the top-level test, followed by a JSON object. Use `case`, `leg`, `variant` and `seed` strings for the case and the world that ran. Use a `chaos` boolean and a `faults` integer that counts only additional faults fired by the chaos scheduler. The full cadence requires at least one additional fault and the ordinary cadence requires zero. Both cadences still exercise the faults prescribed by the case. Obtain the settings from the world and scheduler that ran the assertions. The runner requires this receipt after all subtests finish and checks that each subtest starts and finishes within its parent test. It saves the verified fields and fault count under `qualification` in `results.jsonl`. Scheduled package phases also receive the recorded seed through `SIDECAR_E2E_SEED`.

```sh
./sidecar-e2e.sh smoke /path/to/private-environment.sh /path/to/logs
./sidecar-e2e.sh nightly /path/to/private-environment.sh /path/to/logs --leg stack --shard 1/15 --seed 42
./sidecar-e2e.sh full /path/to/private-environment.sh /path/to/logs --leg stack --shard 1/17 --seed 42
./sidecar-e2e.sh nightly /path/to/private-environment.sh /path/to/logs --leg stack --test START-2 --variant hosted --seed 42
```

`--leg stack` selects the planned user cases, with `--test` and `--variant` available to select a specific case and variant. `--test` takes a case ID, which selects all of that case's tests, or one exact Go test name, and can be repeated. Without `--leg` and `--variant` it also selects a scheduled package test by its Go name, to replay one that failed. A name that the mode does not plan is an error. `nightly` requests one seed. `full` requests three consecutive seeds and chaos. Shards divide the selected runs by their five- or ten-minute budgets, and a variant that has not qualified takes none of them. Give each shard its own private fixture and the same base seed to reproduce a campaign.

Unqualified variants appear as `not run` in the nightly and full receipts. The scheduled phases determine the exit status of those runs. Smoke and explicit user selections require every selected phase to pass. An unqualified variant or skipped test in one of these selections returns a nonzero status. A skipped test is `not run`, with the test's own reason among its problems. `--leg live` reports the planned live legs as `not run` until a dedicated live runner can execute them. The private stack runner uses its own fixture. A case can be replayed using the command and `SIDECAR_E2E_LEG`, `SIDECAR_E2E_VARIANT`, `SIDECAR_E2E_SEED`, and `SIDECAR_E2E_CHAOS` values in `plan.json`, inside the private test environment.

## The record of a case, and its example

Every user case is also a public example of how to use Sidecar. With `SIDECAR_E2E_RECORDS` set to a directory, each case leaves one JSON file there as its shared close ends: the commands the person typed, what each printed, what each device showed and what the case requires of it, in order. A record changes nothing about the case, and one that can't be written is only logged. `cmd/case-examples` in Sidecar makes the examples from the records of cases that passed.

A fixture that builds a person's command passes it through `caseTyped`, and one that reads the command's output passes that through `casePrinted` (`case_example_test.go`). `Screens().Showed` and `Screens().Says` are heard already.

With `SIDECAR_E2E_EXAMPLES` set to the examples' folder, a case that passed is held to its example at its very end, and a difference is logged after `SIDECAR_E2E_EXAMPLE`. With `SIDECAR_E2E_EXAMPLES_MUST` set as well, a difference fails the case.

## A domain at an outside DNS host

`World.StartDnsHosts` puts a DNS internet around a running world for cases about mail records and a Team's own domain. It stands up a signed registry, one DNS host with Domain Connect and one without, relays in front of the world's name servers, and four validating resolvers: the two the check asks, a public one, and the one the world's devices use. Production's reader, signer, routes, job and monitor run unchanged and reach it by its public addresses. [World fixture](world_dns_hosts_test.go) and [its own checks](world_dns_hosts_check_test.go)

- `AddVerifiedDomain` registers a Team's domain at a host and verifies it through DNS.
- `Internet().Host(name)` adds and removes records as the customer would, opens a Domain Connect apply link, and logs every query and apply. It refuses a record that is already there. Applying the template again adds what is missing of its records and keeps the rest.
- `Internet().Resolver(name)` and `Internet().Relay(name)` take faults: a stale or forged answer, a lost query, a server that lags the other. A fault counts where it acted and the log marks each old answer, so a case can require that it did.
- The devices' questions are in the log of `Resolver("devices")`, and a device's own check of its selector is in the relays' logs. `world.dnssec.As(name)` gives a device a resolver that logs its questions under that name.
- `NewReceiver` judges mail as an outside mail server's owner would, under RFC 7489 or RFC 9989, and gives the rows of its aggregate report. `NewMta` is an outside sending server that caches an MTA-STS policy and retries for days on its clock.
- `RunCheck` runs one whole pass of the mail records job at a given time. `RunMonitor` runs the monitor's shared check and its log check, and pages the fake rota at `Pager`. An answer in a network's own zone that does not validate raises the job's `hosted_dnssec` alarm, which pages as `mail-dns-hosted-bogus`; a world with no DNS fault raises none, and `worldDnsFindings` says so.
- A case about mail records sets `WorldSettings.LbIpv6Router` before `NewWorld`. The world's routers then have both address families, as production's do, and each mail host answers its AAAA. Without it a mail host has no AAAA.
- The check judges a mail host's TLSA by its key alone, so a receiver on its own certificate reads `ok`. An MTA-STS row also needs a trusted certificate, so a case about one sets `CheckRoots`. With no receiver online both read `by_design` with the reason `no_receiver`.

The API reads real time and ignores a check dated in the future. A case that moves days takes one clock that many days back, `clock.Skewed("dns", -30*24*time.Hour)` of the world clock in [Time](#time), and gives it to the hosts, `RunOn` and the MTA, so that it ends near the present.

## The shared close

A user case ends in the ten checks of Sidecar's `INTEGRATION.md` 10.3. `case_close_test.go` runs them on a `World`, over `sidecartest.CaseClose`, which holds what does not need a server. START-1, START-2 and STORE-1 are the models.

```go
closing := newCaseClose(t, "STORE-1", nil)             // first, before the environment, the world and any t.TempDir
world, space := newUserSdkWorld(t, closing.join)       // or settings.CaseClose = closing before NewWorld
closing.Effects().Did("file version", caseFileVersion(path, 1, "laptop")) // beside the step that did it
closing.Screens().Showed("phone", "notes", text)       // what a device showed, and Says for the words it must hold
closing.leaveOut("why", sidecartest.CaseCheckMoney)    // a check the case has nothing for, by name
closing.finish(ctx, t)                                 // last, while the devices are still open
```

`finish` turns on every check that is not left out, so a check is either read or named with its reason in the receipt. A check that is on and was given nothing to look at fails. The test logs one `SIDECAR_E2E_CLOSE` line with each check's state, what it looked at and what it found. Register a qualification's `t.Cleanup` before `newCaseClose`: the close's own findings then withhold it. A test that has already failed keeps its own message, and the close's findings are logged beside it. One that skips before `finish` is not judged, and one that skips after it, to name a part it does not reach, is judged like any other.

| Check | Read from | What the case says |
| --- | --- | --- |
| `privacy` | Every canary of the world's capture, in all encodings, over CC1 to CC5: the blocks' and api's traffic with each message of a WebSocket, every frame through the exchange, which must be sealed between two devices, the stores, Redis, pushes, metrics, the logs of the services and of each native `ur` daemon, and the store a Community network's device holds. The world is scanned while it stands, and what it sends as it closes is scanned after | `capture.CanaryText(kind)` for text it makes, `closing.Plant(capture, kind, text)` for its own words. A canary no device showed fails; `UnshownKindReasons` names one that no surface can show, and `NoCanaryReason` says why a case plants none, whose traffic is then looked through for its keys alone. A key a service keeps for itself may stand in the one place its design gives it, by `capture.ExpectCredential`, and a server may take a credential on some of its routes, by `capture.ExpectCredentialAt` |
| `metadata` | The object layouts and Redis key families against `metadata_list.yml` | A family no row names by its key goes in `defaultCaseRedisFamilies` (`case_close_redis_test.go`) with the row that covers it in words, or the platform file that has it without Sidecar. The other halves run apart from a case: every message and route of the wire on the Mac, `TestSchemaGuard` in `sidecartest`, and every column of Postgres in `TestSidecarSchemaGuard`, server's |
| `once` | The sources it names with `Effects().Read` | `Did`, `Refused` and `Undid` for each effect by its key |
| `money` | `closing.transferLedger(networks...)` and `closing.computeLedger(networks...)`, read once the blocks have stopped and settled what they held on a lease, or a ledger of its own. What a network drew on evs is, to the byte, what evs itself counted as it crossed | One line a cause: `Moves`, `MovesNothing`, `DrawsAtLeast`. The compute ledger's causes are `credits dana`, `given back dana` and one a kind of charge, `inference dana` |
| `record` | `closing.authorityRecord(name, client, names)`, each statement's chain and signature worked out again | `Holds(kind, "by "+device)` for every statement, in the log's order, or `HoldsNothing(reason)`. A member's vault, which their app makes in its own time, and the listeners repo need no line; state one the case is about, and then it must be there |
| `screen` | What the devices showed | `Showed` or `Reads`, then `Says`, or `SaysError` for the words and the next step. The receipt names each admitted device that never had to say anything |
| `surprises` | Every device's error lines and events, an sdk app's where `newUserSdkPhoneOn` opened it or its opener has called `hearCaseApp`, the error lines of the services and of each native `ur` daemon, with every panic one recovered from and every watchdog, at whatever level it is logged, the alarm metrics, and every compute account against its own lots and charges until it goes with its deleted network, which a case that leaves its money out is held to as well | `Surprises().Expect(reason, kind, pattern, min, max)` for one the case causes. One that never comes fails too |
| `leftovers` | Processes, listeners, goroutines, files under the temp folder, and the socket leases in Redis that run on for longer than a stopped device's would, once everything has closed. A device that stops says nothing, and its lease lapses in 45 s | `SharedGoroutines` (a worker the process starts once, by its function and the state it rests in) or `SharedPathReasons` with a reason, `Leftovers().Gone(what, read)` for more |
| `bounds` | The case's time against its priority's bound in `user-tests.tsv`: five minutes for P0 and for a name that is not in it, ten for the others, or `settings.Close.Bound`. At the bound it dumps the blocks, devices and goroutines. The runner gives go test two minutes more, and a case's context ends one minute before that, so a wait for something that never comes fails with what it waited for; a case that passed past its bound fails in the runner | Nothing |
| `replay` | The seed, variant, chaos, tips, and the SHA-256 of the `ur` build and of this binary, which holds the fixtures | `closing.Replay(name, value)` for more |

A case on whole networks says most of this with one `closing.expect(&caseNetwork{...})` for each: its devices, the files each wrote with their versions (where they are in several repos, a file's key says which, `repo 2's` and so on), what else it drew (`draws`, mail on `mx`), and its log's statements in order. A Team's first device files its directory and right after it its team record (DESIGN.md §7.5), so `repo_create(directory) by X` stands for both rows, and a case neither makes nor names the record's. A network whose log the case must leave as it was, another person's, says why in `unwritten`. A network that keeps its own store says `community`: it must then draw nothing, and no object, log, repo or key of it may be in a hosted store. `expect` takes a client and a repo of a device that is still open and admitted at the close. `caseRecoverySigner` is the signer where a recovery code signed.

A push service is `newCaseWakeVendor(world, platform)`, never `sidecartest.NewFakeWakeVendor` itself: the close then scans every push and holds it to a topic class and a version. `startUserStartSelectionDaemon` keeps each daemon's log for the close, whether the case keeps it or not. For a daemon that something else starts, such as a computer's own systemd, `_, read, err := closing.hearDaemon(path)` before it starts takes what it writes to the file at `path`, and `read()` goes after its end. A world whose devices are all native needs it: its scan has no other device's log to read.

`ur login` leaves the auth key it used in the answer api keeps for a retry (`admin_token_use.result`, DESIGN 7.8). The close passes a key there and nowhere else, and only one that admits nobody by now, its use spent or its time over, so a case declares nothing for it. A case in which a sign-in was refused leaves that key unspent and says so: `closing.expectUnspentAuthKeys(1, "why")` (`case_close_auth_key_test.go`).

A device of a case's own that holds a network's store is read as the variant worlds' are: `closing.readHeldStores("the nas", folder)`, called once the device has stopped and before its folder goes, however early in the case, looks through each `<state>/store/<network_id>` under the folder. A network that says `community` and had no store read fails; a case with none says on its receipt that no device holds a store.

A frame through the exchange fails unless it is sealed, an ack or a handshake, or goes to the platform. What the platform sends in its own name stands in the clear: a push's hint fields, and the messages of connect's transport, each held to its fields (`sidecartest/privacy_exchange_control.go`). A message or a field that connect adds there is a finding until it has a line in that file.

`TestE2eCaseCloseFindsEachPlantedFault` plants one fault of each kind in a world and reads each back.

### People

`newCasePerson(closing, "dana", nil)` acts only through a device's own surface. `approve` and `decline` take the app and what the person reads on the card, wait for the one card that says it, and answer with the id on the card. They take no approval id, request or core, so a test cannot approve in a person's place. A card that lacks the words, or two that both hold them, is not answered. `sees` waits for a view to say its words, `says` answers a command's prompt at a terminal. Each goes into the case's screens. A test may still deliver a joining device's request with `OpenAdmission` where no post reaches the phone, never `DecideApproval`.

### Devices

`openCasePhone` enrolls an sdk phone over a link of its own (`sidecartest.CaseLink`, Wi-Fi or cellular). `sleep` tells the app it is in the background, waits until it has paused and takes its network. `wake` gives it a network and waits until it is online. `wakeWindow` is a push's few seconds, and `move` changes the network, ending every connection of the first. A move that ended none fails, since the case would prove nothing. `newCaseComputer` stops and continues a daemon's process, only one its case started.

### Time

`newCaseWorldClock(t, closing)` is one clock for a world: real time and an offset, so 72 hours or 30 days pass by the step while TLS and tokens keep real time. `runSequencer` gives it to the authorization log and its recovery windows, `runGraceWorker` runs the downgrade grace pass at each of its hours, and `Every` adds another worker. `advanceTo` runs each pass at its own time on the way. `runDevices` gives it to the devices, whose proofs api judges at real time, so a device's clock can be stepped by less than a minute. `Skewed` is one part whose clock is wrong. Postgres' `now()` does not move: a case that needs a row in the past writes it there.

## Hosted, store and island worlds

`newUserVariantWorld` opens Dana's network as `SIDECAR_E2E_VARIANT` names it, with the same handles on each, so one test body serves a case's three variants. `user_variant_proof_test.go` is the smallest one, and START-1 on `island`, START-2 on `store` and STORE-1 on both are the models.

```go
variant := userVariantOfEnv(t, userVariantHosted, userVariantStore, userVariantIsland) // the variants the case serves
closing := newCaseClose(t, "STORE-1", nil)                    // first; the world joins the running close by itself
world := newUserVariantWorld(t, DefaultUserVariantSettings(variant)) // or newUserVariantMailWorld, newUserVariantRecoveryWorld
```

| Variant | The network | Who holds its store |
| --- | --- | --- |
| `hosted` | on a compute plan | evs and gkm. `Owner` is its first device |
| `store` | Community | `Nas`, a stock `ur daemon` designated with `ur indexer add --store`. The laptop and the phone join it by its safety number |
| `island` | Community | the one device a case opens, the phone by default. `settings.Phone` and `settings.Laptop` choose. Two devices are two islands |

`Phone` is an sdk app, `Laptop` and `Nas` are stock `ur` processes. `run`, `Terminal`, `Stop`, `Start` and `AwaitStorage` drive a `ur` device. After `Stop`, a `ur` command or a git push on the same device starts a daemon again by itself, as on a person's computer: `EndSpawned` ends that one. `AllowMail`, which `newUserVariantMailWorld` calls, saves the policy a network needs before anyone makes an address, on the device that may write it on each variant. It also registers the passkey of Dana's phone (`AllowPhoneApprovals`), without which her phone may not approve what she asks for on that phone. An `OpenApp` of a case's own hands `phone.presence` to the sdk for it. `newUserVariantBase` stops before the sign-up, for a case that watches it: `SignUp`, `OpenDevices`, `NewPhone` with `StandPhone`, `NewNative` with `LoginNative`, `AddNative`, `AddPhone`, and `OpenNasIsland` with `DesignateNas` make each later step. `Grant`, `FileStatement`, `SaveHead` and `NameDevice` write to the network's log from the phone wherever that log is.

Every device reaches the services through `Ingress`, at the origins of the host table built into it. `Calls` lists what a device asked, `AddFault` answers or loses the calls it matches and counts each, `SetOffline` cuts a device, and `CutAfter` cuts it in the middle of a transfer. On `store` and `island` a case ends by showing that evs and gkm were asked nothing and that `HostedTip` is 0. Its `closing.expect` sets `community`: its files draw on no balance, and the stores hold nothing of it.

A test that puts an ingress of its own before a world sends each request on with `caseIngressRequest`, so a service can answer before the last of the request has gone on, as behind the lb. An ingress that clones the request itself can cut a streamed answer short, which a device reports as a read reply that ends before its last frame.

A network with no policy of its own lets no device make a mail address. The mail world saves one that does, on the device that writes the network's config. In a world of another kind `AllowMail` does the same.

Community's rules hold at api in every world. A case that brings a hosted log home turns the move on (`model.NetworkLogLocalSettings.MoveHome`), which is off by default and in every block's config. The container has no systemd session, so each `ur` device finds a stand-in `systemctl` and `loginctl` first on its PATH: `ServiceCalls` lists what it was asked, and it refuses a call it was not scripted for. It starts nothing. Each daemon's own output is in `daemon.log` under its directory.

`newUserVariantRun` reads the seed and chaos of a scheduled row and logs its receipt at `Complete`. `newUserVariantPrivacy` looks through every row, key and log line for its canaries and secrets; its `Canary` hands the text to the close too, which reads the traffic and wants a device to have shown it. A row needs `tags=sidecar_native_s5`, and its test a `host-table` row in `container/needs.tsv`: the binaries carry the host table of `testdata/store5`, whose names the hosts file has on loopback. By hand, `e2e run --host-table store5` does the same.

## Redis process restart

`TestE2eComputeLedgerAfterRedisProcessRestart` needs a namespace with only loopback up. It starts a second `redis-server` on loopback port 56401 for the ledger, stops that process once PostgreSQL holds both outstanding states, sees a fresh connection refused, and starts another. The new process must have its own process and run ids and hold no key, and the coordinator Redis on 56379 must stay the same process throughout.

The test takes `redis-server` from the PATH or the end-to-end image. Set `SIDECAR_LEDGER_REDIS_SERVER` to its command, words split at spaces, to use another. Without one the test reports `not run`. It uses fresh Redis sockets and synthetic inference outcomes at the ledger controller.

## STORE-5 private replay

STORE-5 needs Linux, Git, and an `ur` binary built from the paired Sidecar source. Compile the test binary with `sidecar_e2e,sidecar_pending,sidecar_localstack,sidecar_testhooks,sidecar_native_s5`. Pass a Go overlay generated by `sidecare2e/store5-private.sh --overlay /path/to/sidecar` when compiling the test and native binaries. The overlay supplies the fixture host table.

With the private stores running in a loopback-only network namespace, invoke the launcher from the Server checkout. Use the namespace holder's PID and absolute paths to the fixture environment and both binaries.

```sh
sidecare2e/store5-private.sh "$namespace_pid" "$fixture_env" "$test_binary" "$ur_binary"
```

The launcher verifies the namespace routes and binary checksums, then runs the exact `TestE2eUserStore5` selector. Its receipt includes the Go output, exit status, and verification of the native binary used by the fixture. This replay covers the private hosted scenario. The scheduled stack variants still require their own qualification.

## WEB-1 at a real browser

`TestE2eUserWeb1Chromium` signs a member in with headless Chromium. `container/make-inputs.py --part web1` builds ur.io's own `/authorize` page from the MMM and SDK checkouts for the world's issuer, with the driver and Playwright, and names the folder to the test as `UR_WEB1_CHROMIUM_STAGE`. The browser starts signed out, opens the published name, enters the member's email and password in the shipped sign-in dialog, follows the OAuth redirects, and checks the page, the edge cookie and a WebSocket. It trusts the issuer and the certificate authority through its own certificate store and reaches those two names alone.

## LIFE-6 stock EVS rollback

Run this case on Linux with the worker's private PostgreSQL, Redis, and MinIO. The worker uses a loopback-only namespace with empty IPv4 and IPv6 route tables. Use the private portable resource environment described above and an executable scratch directory for `TMPDIR`, where the test copies its stock EVS executables. The launcher sources `test-env.sh` so the stock processes inherit legitimate attestation for the one leased Redis endpoint they use.

Make two disposable sibling source trees. Each tree contains the repositories named in [the stock workspace pins](testdata/life6-stock/workspaces.tsv) at their exact clean Git revisions. Build under the unprivileged worker in the route-free namespace with the installed Go 1.27.5 toolchain and a populated offline Go module cache. Write each artifact directory outside both source trees. Use absolute paths for the roots, artifacts, and binary below.

```sh
sidecare2e/life6-stock-private.sh build older "$older_root" "$older_artifact"
sidecare2e/life6-stock-private.sh build newer "$newer_root" "$newer_artifact"
```

Both builds use the stock `./cli/evs` entry point and record Git revisions before and after the build, selected packages, build information, and executable checksums. Each build uses the module replacements its Server commit holds, which name the sibling repositories. The run checks both source manifests for each artifact. Keep the complete artifact directories with their receipts.

Build the test from the current paired Server checkout and its normal paired Go workspace in the same route-free environment. Then run the exact selector via the fixture launcher. The receipt root must already exist.

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -p 1 -mod=readonly -vet=off \
  -ldflags=-w -tags sidecar_e2e,sidecar_pending,sidecar_localstack,sidecar_testhooks,sidecar_native_s5 \
  -c -o "$test_binary" ./sidecare2e

sidecare2e/life6-stock-private.sh run \
  "$fixture_env" "$test_binary" "$older_artifact" "$newer_artifact" "$receipt_root"
```

The private fixture owns the stores and their teardown. The test joins each EVS process before starting the next version and reads all acknowledged signed versions from a second enrolled device after each transition. This replay covers one EVS block on format 1, including its rollback.

`TestE2eUserLife6` runs that replay, the activation of format 2 and a rollout of two `ur` releases in one phase. The [container runner](container/README.md#inputs)'s `make-inputs.py` builds its artifacts from the same pins on any host, and lists them for `--inputs`, one line for each variable: `UR_LIFE6_OLDER_BINARY` and `UR_LIFE6_NEWER_BINARY`, the `ur` of the older and the newer pins, and the four `UR_LIFE6_EVS_*` settings above. `TestE2eUserLife6EveryBlock` takes the older server's two, `UR_LIFE6_EVS_OLDER_BINARY` and `UR_LIFE6_EVS_OLDER_SHA256`.

`TestE2eUserLife6FormatTurnOn` takes one more artifact in `UR_LIFE6_BEFORE_FORMAT_BINARY`: an `ur` built from the `before-format` pins, the last commits without the `enclaves` feature, with [store5's host table](testdata/store5/api_hosts_v1.json) over Sidecar's through Go's `-overlay`, each service with the requirement that release's own list has. `make-inputs.py` builds that one too.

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
