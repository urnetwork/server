# The suite's Linux worker in a container

`worker.py` runs `sidecar-e2e.sh` on a host that is no Linux worker, or has no room for one. It gives each shard of a campaign its own throwaway container with no network, its own PostgreSQL, Redis and MinIO on tmpfs, and test binaries built on the host. Inside the container the ordinary runner does the work: `sidecar-e2e.sh`, `test-env.sh` and `run.py` make the plan, keep the walls and write the receipts.

```sh
sidecare2e/container/worker.py smoke   /path/to/logs --shards 4
sidecare2e/container/worker.py nightly /path/to/logs --jobs 6 --seed 42
sidecare2e/container/worker.py full    /path/to/logs --jobs 6 --seed 42
sidecare2e/container/worker.py nightly /path/to/logs --leg stack --test START-2 --variant hosted --seed 42
sidecare2e/container/worker.py full    /path/to/logs --test GATE-1 --test TestE2eBlogger --seed 42
sidecare2e/container/worker.py nightly /path/to/logs --plan-only
```

The host needs Docker, Python 3.9 or later, Git and the module's Go toolchain with a filled module cache. `GO` can name a Go wrapper. Run it from a Server checkout beside the siblings its `go.mod` names. Links to them are followed.

- `--leg`, `--test`, `--variant` and `--seed` mean what they mean to `sidecar-e2e.sh`. Every shard gets the same seed. Repeat `--test` to replay the phases that failed.
- `--shards` defaults to the fewest shards whose phases fit the mode's wall at their own time limits: 1 hour for `smoke`, 90 minutes for `nightly`, 4 hours for `full`. Ask for more to finish sooner.
- `--jobs` is how many shards run side by side.
- `--slots` names a folder shared with whatever else starts such containers on the host. Its `slots` file holds how many may run, and `locks/slotN` are their locks. `--min-free` holds a shard back until that percentage of memory is free.

## What it leaves

Each campaign writes one folder under the log directory:

| File | What it holds |
|---|---|
| `summary.txt` | one line per phase: failures first, then phases without a result, then `not run` with the reason, then passes |
| `results.jsonl` | every phase's `run.py` result in the plan's order, with its shard |
| `campaign.json` | the seed, the revisions of the checkouts the phases were built from and whether each was modified, the image, the checksums of this folder and of every binary, each shard's exit and time |
| `shard-NN/runs/` | the runner's own folder: `plan.json`, `results.jsonl`, `runner.log`, and each phase's JSON and stderr |
| `shard-NN/worker.log`, `worker.txt`, `stores/` | the container's output, what it left running, its memory peak, and the stores' logs |

The exit status is 0 when every shard's runner exited 0 and every phase that counts passed. A phase that its shard never reached, because the shard met its wall or was stopped, is `no result` and fails the campaign. An unqualified variant is `not run`, as in the runner.

A container is named `sidecar-test-e2e-<campaign>-<shard>` and labelled `sidecar-e2e-worker=<campaign>`. The driver removes it once it has copied `/receipts` out. Stop a campaign with SIGTERM or Ctrl-C: each shard gets a minute to write its receipts. If the driver itself was killed, its containers still end at their walls, and `docker ps -a --filter label=sidecar-e2e-worker` lists what to copy and remove.

## Binaries in place of `go test`

The container has no Go. The driver computes the plan with `run.py`'s own functions, cross-compiles one test binary for each package and set of build tags in it, `ur`, and `test2json`, and lists them with their checksums in a manifest. The `go` stand-in, first in the worker's `PATH`, answers `go test -json` by running the matching binary under `test2json`, with Go's own flags, time limit and kill margin. It answers the few other commands that the runner and the suite use from the same manifest, checks each binary's checksum before it runs, and exits 97 on anything else. `plan.json` and `campaign.json` carry the manifest.

Two differences from `go test` remain. The binaries are built with `-vet=off` and stripped, so vet the tagged package on its own. The sources in the container are the checkouts' tracked and new files without Go code, so a test that reads a Go source file needs a row in the table below.

`needs.tsv` lists what a test needs beyond its build tags. A `host-table` test and its `ur` are built with the host table in `testdata/<name>`, and that table's names are added to `/etc/hosts`. A test off the `hosted` variant whose source asks for a host table gets `store5` without a row. A `module-test` row builds a Sidecar package's own test binary, for a case that runs it through `go test`. A `test-binary` row builds one that the case starts itself, and names the variable that carries its path. A `js-program` row builds a main package as js/wasm, which the case runs in Node with the toolchain's own `lib/wasm`, and names its variable the same way. A `release-ur` row builds the `ur` a test stamps into a release of its own (`sidecartest/cmd/releaseur`) with the host table it names, and passes its path in `UR_E2E_RELEASE_UR`, with ur.io's `install.sh`, `uninstall.sh` and `uninstall.ps1` beside it from the mmm checkout beside the server's. A `model-ur` row builds the `ur` of a desktop whose local model the case scripts (`testdata/native_model/build.sh`) with the host table it names, and passes its path in `UR_SITE3_UR`. A `source` row sends a Go file that the case reads, and a `variable` row sets a variable. A `site` row builds the web site in that folder beside the Server checkout with its own `vite build`, and names the bundle to the case, which opens it in the worker's browser. That needs Node and the site's installed packages on the host. Where they are missing the case reports `not run`. A case scheduled without a row it needs reports `not run` or fails here, so add the row with the schedule's. `test_worker.py` reads the sources and names a scheduled test that asks for a host table, a release's `ur`, the site or a package's tests without its row. The tests of one package phase share one binary, so they cannot need different host tables.

`--inputs FILE` hands over what this host made before the campaign and the driver cannot build, such as LIFE-6's pinned EVS binaries, INST-20's site, `UR_INST20_SITE`, which `testdata/inst20/stage.sh` builds with no download, FL-10's, `UR_FL10_SITE`, which `testdata/fl10/stage.sh` builds the same way, or the site checkout with its built pages that SITE-1, TEE-14 and HSTR-2's strings read, `UR_SITE1_FRONTEND_ROOT`. SITE-1 takes INST-20's site too, as `UR_SITE1_SITE`. SITE-1 and SITE-3 open ur.io's page in Node, from the folder `UR_E2E_PAGE` that `testdata/page/testbuild/build.sh` fills, and SITE-4 speaks to the `ur` of `UR_SITE4_UR`, which `testdata/native_host/build.sh` builds with a test's extension ids. NOTICE-2 reads a tar, `UR_NOTICE_SURFACES`, of the published files that name the MCP server's tools: `skill/`, `ur.io/` and `localizations/`, each at its path in its repository. Each line of the file holds an exact Go test, a variable, and an absolute path or a plain value, separated by tabs. A path is copied into the container and the variable names the copy. `/made/release/./mmm` copies `release` and names the `mmm` in it, for a case that also reads what lies beside: TEE-14 and HSTR-2 look for the `localizations` checkout there. `campaign.json` records each file's checksum. A case whose input is missing reports `not run` with the reason its test gives.

Each shard is sent only the binaries its own phases use.

DUE-27 and DUE-28 run a repository's own Go tests with the release in `UR_E2E_GO_ROOT`, another of those inputs, which `testdata/due27/build.sh` makes from this host's own release.

SITE-3's desktop, and HOME-2's paired laptop, are the `ur` of `UR_SITE3_UR`, another of those inputs, whose local model the case scripts. `testdata/native_model/build.sh` builds it.

A phase tagged `sidecar_page_console` imports the SDK's nested `sdk/js` module, which the server's `go.mod` does not require. The driver builds it with `-modfile` and a copy of `go.mod` that adds the module and what only it requires.

SITE-7 reads ur.io twice, before and after its number is measured, from the folder `UR_SITE7_SITE`, which `testdata/site7/stage.sh` builds with no download and `--inputs` hands over. SITE-5, SITE-6, HUMAN-10's and IMP-1's journeys at ur.io and DEC-10's browser leg open the page of SITE-1's `UR_E2E_PAGE`, and so does `TestE2eSitePageFiles`, ur.io's half of FILE-9, OPEN-1 and OPEN-10.

`--unoptimized` builds the largest packages without optimization. It takes a quarter of the time on a shared development machine and makes the tests slower, so leave it off when a time or memory bound is what you are checking. `campaign.json` records the flags.

## The image

`Dockerfile.base` and `Dockerfile` are the recipe of `sidecar-test-e2e-worker`. The first adds Debian's packages and Node to PostgreSQL's image and needs the network. The second adds the local stack's Redis and MinIO from images named by digest.

```sh
docker build --tag sidecar-test-e2e-worker:1 --file sidecare2e/container/Dockerfile.base sidecare2e/container
docker build --tag sidecar-test-e2e-worker:2 sidecare2e/container
```

Debian's archive moves, so a rebuild can bring newer packages. `campaign.json` records the ID of the image each campaign ran on. The driver sends this folder's `entry.sh`, `go`, `nc` and `hosts` with every shard and starts that entry point, so a change to them needs no new image. The recipe is for linux/arm64.

## On a schedule

The timers in `systemd/` start the same campaigns in containers once the drop-in `systemd/sidecar-e2e@.service.d/container.conf` is installed beside `sidecar-e2e@.service`. In `worker.env`, set `SIDECAR_E2E_WORKER` to this checkout's `sidecare2e/container/worker.py`, `SIDECAR_E2E_LOG_DIR`, and `GO` if the toolchain needs a wrapper. `SIDECAR_E2E_WORKER_OPTIONS` can hold more words for the driver, such as `--jobs 8`. The service ends a campaign after 12 hours, which fails it, so give `full` enough jobs to finish well before that. The account needs access to Docker instead of a private fixture. [Scheduling with systemd](../README.md#scheduling-with-systemd)

A host without systemd can start `worker.py nightly` and `worker.py full` from its own scheduler at the same times.
