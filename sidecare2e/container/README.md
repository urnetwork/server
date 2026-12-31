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

The host needs Docker, Python 3.9 or later, Git and the module's Go toolchain with a filled module cache. `GO` can name a Go wrapper. Run it from a Server checkout beside the siblings its `go.mod` names, and `mmm`, `localizations`, `skill` and `factury`, whose files some tests read. Links to them are followed. A file that a planned test reads and its checkout lacks ends the build with its name.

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

The exit status is 0 when every shard's runner exited 0 and every phase that counts passed. A phase that its shard never reached, because the shard met its wall or was stopped, is `no result` and fails the campaign. An unqualified variant is `not run`, as in the runner. Once a phase has ended, the runner ends every process it left running and names it in the phase's `left_running`: a test binary that meets its timeout runs no cleanup, and its `ur` daemons would write their files beside the cases after it.

A container is named `sidecar-test-e2e-<campaign>-<shard>` and labelled `sidecar-e2e-worker=<campaign>`. The driver removes it once it has copied `/receipts` out. Stop a campaign with SIGTERM or Ctrl-C: each shard gets a minute to write its receipts. If the driver itself was killed, its containers still end at their walls, and `docker ps -a --filter label=sidecar-e2e-worker` lists what to copy and remove.

## Binaries in place of `go test`

The container has no Go. The driver computes the plan with `run.py`'s own functions, cross-compiles one test binary for each package and set of build tags in it, `ur`, and `test2json`, and lists them with their checksums in a manifest. The `go` stand-in, first in the worker's `PATH`, answers `go test -json` by running the matching binary under `test2json`, with Go's own flags, time limit and kill margin. It answers the few other commands that the runner and the suite use from the same manifest, checks each binary's checksum before it runs, and exits 97 on anything else. `plan.json` and `campaign.json` carry the manifest.

Two differences from `go test` remain. The binaries are built with `-vet=off` and stripped, so vet the tagged package on its own. The sources in the container are the checkouts' tracked and new files without Go code, so a test that reads a Go source file needs a row in the table below.

`needs.tsv` lists what a test needs beyond its build tags. A `host-table` test and its `ur` are built with the host table in `testdata/<name>`, and that table's names are added to `/etc/hosts`. A test off the `hosted` variant whose source asks for a host table gets `store5` without a row. A `module-test` row builds a Sidecar package's own test binary, for a case that runs it through `go test`. A `test-binary` row builds one that the case starts itself, and names the variable that carries its path. A `js-program` row builds a main package as js/wasm, which the case runs in Node with the toolchain's own `lib/wasm`, and names its variable the same way. A `release-ur` row builds the `ur` a test stamps into a release of its own (`sidecartest/cmd/releaseur`) with the host table it names, and passes its path in `UR_E2E_RELEASE_UR`, with ur.io's `install.sh`, `uninstall.sh` and `uninstall.ps1` beside it from the mmm checkout beside the server's. A `model-ur` row builds the `ur` of a desktop whose local model the case scripts (`testdata/native_model/build.sh`) with the host table it names, and passes its path in `UR_SITE3_UR`. A `mail-ur` row builds the `ur` that asks a case's own DNS for its mail to the internet (`testdata/terminalmail/build.sh`), which that case gets as `UR_S5_NATIVE_BINARY` in place of the one built for all. A `go-ur` row builds the `ur` that has the Go compiler inside, as a release has it, for a case that builds a Go app (`testdata/go_apps/build.sh`), and passes its path in `UR_WASM1_UR`. A `program` row builds a main package, in the module that holds it, and names the variable that carries its path. A `source` row sends a Go file that the case reads, and a `variable` row sets a variable. A `site` row builds the web site in that folder beside the Server checkout with its own `vite build`, and names the bundle to the case, which opens it in the worker's browser. That needs Node and the site's installed packages on the host. Where they are missing the case reports `not run`. A case scheduled without a row it needs reports `not run` or fails here, so add the row with the schedule's. `test_worker.py` reads the sources and names a scheduled test that asks for a host table, a release's `ur`, the site or a package's tests without its row. The tests of one package phase share one binary, so they cannot need different host tables, and `run.py` groups the suite's own tests by them.

An `unlock` row is for a case that sits at a terminal and answers `ur`'s question for the computer's unlock. The driver makes up one password for the campaign, `entry.sh` gives it to the container's own account (`unlock.sh`), and the case gets it in `UR_E2E_UNLOCK_PASSWORD`. The `ur` and its root helper `ur-unlock` are the real ones. The image has no system bus and no polkit, so Sidecar's stand-ins for both (`sidecartest/computer`) run `ur-unlock` as root as polkit's policy names it and check the typed password against the account. They hold nothing of polkit itself: `sidecar/sidecartest/conformance/attachedlive/run.sh` runs `ur` against the real one. These cases have containers of their own, since every other case runs on a computer without polkit. The shard's `unlock.log` says who was asked what, and whether it passed.

`--inputs FILE` hands over what this host made before the campaign and the driver does not build. [`make-inputs.py`](#inputs) makes all of it, and the file. Each line holds an exact Go test, a variable, and an absolute path or a plain value, separated by tabs. A path is copied into the container and the variable names the copy. `/made/release/./mmm` copies `release` and names the `mmm` in it, for a case that also reads what lies beside. `campaign.json` records each file's checksum. A case whose input is missing reports `not run` with the reason its test gives.

Each shard is sent only the binaries its own phases use.

A phase tagged `sidecar_page_console` imports the SDK's nested `sdk/js` module, which the server's `go.mod` does not require. The driver builds it with `-modfile` and a copy of `go.mod` that adds the module and what only it requires.

`--unoptimized` builds the largest packages without optimization. It takes a quarter of the time on a shared development machine and makes the tests slower, so leave it off when a time or memory bound is what you are checking. `campaign.json` records the flags.

## Inputs

`make-inputs.py` builds every input that a test of the suite takes from this host, and writes `inputs.tsv` for `--inputs`:

```sh
sidecare2e/container/make-inputs.py /path/to/inputs
sidecare2e/container/worker.py nightly /path/to/logs --jobs 6 --inputs /path/to/inputs/inputs.tsv
```

The parts made of a file that the command line names can be added to inputs that are made already:

```sh
sidecare2e/container/make-inputs.py /path/to/inputs --part promtool --promtool /path/to/prometheus-3.5.0.linux-arm64.tar.gz \
  --part ripgrep --ripgrep /path/to/ripgrep-15.2.0-aarch64-unknown-linux-gnu.tar.gz
```

It reads the checkouts beside this one, writes nothing into them and downloads nothing. Run it again, into the same folder or a new one, when one of them has changed: the head of `inputs.tsv` names their commits.

| Part | Variables | What it is | Taken from |
|---|---|---|---|
| `page` | `UR_E2E_PAGE` | the page of sidecar.ur.io with its Worker, as a release builds it and with the cases' own authorities and model (`testdata/page/testbuild/build.sh`) | `mmm`, `sdk`, `sidecar` |
| `inst20`, `site1` | `UR_INST20_SITE`, `UR_SITE1_SITE` | ur.io's guides and CLI page, and for SITE-1 the landing page and the page Sign in with Apple comes back to, too (`testdata/inst20/stage.sh`) | `mmm`, `sdk` |
| `web1` | `UR_WEB1_CHROMIUM_STAGE` | ur.io's sign-in page alone, for the world's issuer (`testdata/web1-browser/stage.sh`) | `mmm`, `sdk` |
| `site7` | `UR_SITE7_SITE` | ur.io's CLI page and docs, as they are today and with the CLI's guides published, before and after the CLI's number is measured (`testdata/site7/stage.sh`) | `mmm`, `sdk` |
| `fl10` | `UR_FL10_SITE` | ur.io's Bot and security pages (`testdata/fl10/stage.sh`) | `mmm`, `sdk`, `sidecar` |
| `device-page` | `UR_E2E_DEVICE_PAGE_WALK` | ur.io's page that lets a device sign in, with the site's own walk of it (`testdata/device-page/stage.sh`) | `mmm`, `sdk` |
| `frontend` | `UR_SITE1_FRONTEND_ROOT` | the site checkout with every built page and text, and the `localizations` checkout beside it (`testdata/frontend/stage.sh`) | `mmm`, `sdk`, `sidecar`, `localizations` |
| `notice` | `UR_NOTICE_SURFACES` | a tar of the published files that name the MCP server's tools, of the reviewed source line and of the test plan | `skill`, `mmm`, `localizations`, `sidecar` |
| `powershell` | `UR_E2E_PWSH` | PowerShell for the worker's platform, with which INST-19 runs `uninstall.ps1` | the archive that `--powershell` names |
| `native-host` | `UR_SITE4_UR` | an `ur` with a test's extension ids (`testdata/native_host/build.sh`) | `sidecar` |
| `release-policy` | `UR_NET3_UR` | an `ur` that carries a compute policy, as a release does, signed with a test's keys (`testdata/release_policy/build.sh`) | `sidecar` |
| `go-release` | `UR_E2E_GO_ROOT` | this host's Go release for the worker's platform (`testdata/due27/build.sh`) | the toolchain |
| `wasm14` | `UR_WASM14_APPS` | the Go programs that WASM-14's agent writes (`testdata/wasm14`), compiled for the engine of the Go apps, each named by its source's SHA-256. The worker has neither Go nor Sidecar's Go source | `sidecar`, the toolchain |
| `tmux` | `UR_E2E_TMUX` | Debian's packages of tmux and of the one library it needs that the image lacks, by the checksums in `testdata/tmux/packages.sha256`. SCRUB-12 unpacks them in the worker | the folder that `--debian` names |
| `life6-older`, `life6-newer` | `UR_LIFE6_OLDER_BINARY`, `UR_LIFE6_EVS_OLDER_BINARY`, `UR_LIFE6_EVS_OLDER_SHA256` and the same for `NEWER` | the `ur` and the evs of the two releases that LIFE-6 goes between | the commits in `testdata/life6-stock/workspaces.tsv` |
| `life6-before-format` | `UR_LIFE6_BEFORE_FORMAT_BINARY` | the last `ur` without the `enclaves` feature | the same table's commits |
| `older-git` | `UR_E2E_OLDER_GIT` | a stock git older than the worker's, with its own commands and templates (`older-git.sh`), made only with `--older-git` | the package that `--older-git` names |
| `promtool` | `URNETWORK_PROMTOOL` | promtool 3.5.0, with which OVR-7 evaluates the dashboard's panels | the file that `--promtool` names |
| `ripgrep` | `UR_E2E_RIPGREP` | ripgrep 15.2.0, to which FIND-3, FIND-4 and FILE-8 hold `ur rg`, made only with `--ripgrep` | the file that `--ripgrep` names |

The rows come from the suite's source: a test gets a row for each of these variables that its code can read, so a new test needs no list. `test_worker.py` fails when a scheduled test asks for a variable that no part gives, no row of `needs.tsv` builds and the worker does not set. The driver builds what a row of `needs.tsv` names by itself, such as `UR_SITE3_UR`, the desktop whose local model a case scripts, from its `model-ur` row.

- The site parts need Node and the installed packages of `ur.io/astro` and `ur.io/react` (`npm ci` in each). `--packages` names another `mmm` checkout that has them.
- `powershell` needs `--powershell powershell-VERSION-linux-ARCH.tar.gz`, PowerShell's own release archive for the worker's platform, which this command does not fetch. Without it INST-19 reports `not run`.
- `tmux` needs `--debian FOLDER` with the two packages, from `pool/main` of Debian 13's archive for arm64. Like the rest of this command, it downloads nothing.
- `promtool` and `ripgrep` each need a file of the release for linux/arm64: its archive as the publisher gives it, `prometheus-3.5.0.linux-arm64.tar.gz` and `ripgrep-15.2.0-aarch64-unknown-linux-gnu.tar.gz`, or the program from it. `testdata/promtool/release.sha256` and `testdata/ripgrep/release.sha256` hold the checksums of both, so another version, another platform's or a cut-off copy is refused. Nothing is started here or downloaded.
- Without `--promtool` that part is left out and OVR-7 reports `not run`, which fails the campaign. `TestE2eUserOvr7Counters` holds the rest of the case and needs no input. Without `--ripgrep` the cases hold `ur rg` to the image's older ripgrep, no case fails for it, and the logs of FIND-3 and FIND-4 name the release and the searches that were not compared.
- LIFE-6's commits are checked out under the output folder, in repositories that borrow the checkouts' objects, and removed once they are built. A shallow checkout lacks them.
- A part that this host cannot build ends with a line that says what is missing, and its rows are left out. The command then exits 1. `--part NAME` builds that part alone afterwards and keeps the others.
- `--jobs` is how many Go builds run side by side, 1 by default. The largest packages take 11 GB to compile, so raise it only where `GO` names a wrapper that holds compiles back. The site parts run beside them, one at a time.
- `logs/` in the output folder has each part's build.

### An older git for the laptop

STORE-1 asks for a laptop with the oldest stock git the design serves, 2.34 (`DESIGN.md` 22.9), and a desktop with the current one. The image holds one git. `--older-git` takes a distribution's git package for the worker's platform, which is Ubuntu 22.04's `git_2.34.1-1ubuntu1.20_arm64.deb` for 2.34, and gives the git in it to the laptop of STORE-1, STORE-3, STORE-5 and STORE-2's folder:

```sh
sidecare2e/container/make-inputs.py /path/to/inputs --older-git /path/to/git_2.34.1-1ubuntu1.20_arm64.deb
sidecare2e/container/make-inputs.py /path/to/inputs --part older-git --older-git /path/to/git_2.34.1-1ubuntu1.20_arm64.deb
```

The second line adds it to inputs that are made already. The laptop's `ur`, its daemon and its `git` commands then run that git, and git-lfs stays the image's. The case's log says which git each device has, and the case fails if the one it was given is not older than the image's or takes its commands from elsewhere. Without the package every device has the image's git, no case fails for it, and the log says so. `older-git.sh GIT_DEB FOLDER` makes the folder alone, for a run that hands files in by itself: `UR_E2E_OLDER_GIT` names the folder's place in the container.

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
