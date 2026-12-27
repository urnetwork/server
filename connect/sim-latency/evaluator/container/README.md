# Container evaluator

The evaluator uses one immutable image per canonical submission patch. It does
not accept a miner Dockerfile, build command, repository URL, tool artifact,
or runtime command. Prospective `mono_root_v1` rounds accept screened source
changes across the ten repositories their allowed paths name; `sidecar` and
`operator-core`, which the `sidecar/1` graph also locks, are outside every
allowed path of the production template, so no submission changes them. An
omitted `path_base` retains the historical server-relative policy.

The trusted release builds a base image containing clean pinned source clones,
the Go toolchain, a warmed module cache, the simulator/scorer, the structural
patch validator, and the fixed entrypoint. The current builder additionally
requires its own pinned validator from its immutable host release, so an old
base-image validator cannot silently choose patch semantics. `build-submission.sh` derives a
candidate from that base using only `canonical.patch` and `policy.json`. Every
candidate build step has `network=none`, revalidates both input hashes, applies
the patch, creates a deterministic clean Git commit, runs the frozen compile
checks, and records the base/patch/policy/builder/build identities in OCI
labels and `/opt/urnetwork/image-identity.json`. Its cache key covers the base
image id, canonical patch, patch policy, and composite trusted builder release; an
existing tag is reused only after every identity label authenticates.

`server/connect/sim-latency/**` is a protected evaluator tree, not submission code
(`connect/sim-latency/**` under the historical server-relative policy).
The API validator rejects it from a hard-coded denylist even if a malformed
operator policy allowlists a file there, the frozen policy must repeat that
deny rule explicitly, and the builder requires the directory's Git tree id to
remain identical before and after the candidate commit. A direct edit, nested
edit, rename, copy, new file, deletion, mode change, or symlink attempt is a
terminal invalid submission. Runtime source is mounted read-only, and the
trusted baseline and scorer continue to execute from the pristine base image.

For every production evaluation attempt, `prepare-evaluation-source.sh` copies fresh
`server`, `connect`, `sdk`, `proxy`, `glog`, `goidenticons`, `userwireguard`,
`sn`, `warp`, `gvisor`, `sidecar`, and `operator-core` repositories out of that
authenticated base image into a bounded temporary directory. It checks out a local
`sim-latency` branch at each epoch source-lock commit without reading or
changing any host repository checkout. Explicit v2 staging instead copies exactly
the same twelve repositories above, using only
`sim-latency-staging` branches and a staging-authenticated image and source lock.
The staging builder neither discovers nor contacts the retired remote. Existing
production images and eleven-pin locks retain their original identity as
historical evidence; no new production or staging release requires the deleted
`operator-proxy` repository.
Baseline and candidate have distinct
trees; the builder applies the canonical patch only to the candidate tree.
The selected tree is mounted read-only at `/workspace` in each runner and is
removed before evidence is retained. This keeps continuously updated control
code on `main` separate from the measured source.

Sealing transfers host ownership to the container uid before the baseline runs.
The later host-side protected-tree comparison trusts each exact authenticated
repository only for that Git command; it never adds global or wildcard trust.
Git inspection failures are infrastructure failures, not evidence of a changed
protected tree. The builder returns exit 2 for these failures so a healthy
Docker daemon cannot turn a Git error into a terminal submission rejection.
The base builder, image build stages, and isolation checks also require a
successful Git inspection before accepting an empty status as a clean tree.
The isolation check only passes a protected-source probe after the specific
submission rejection, not an unrelated build or infrastructure failure.

New rounds use policy schema 2, which freezes the host evaluator command path
and SHA-256 as well as the evaluator image. Moving to a different release
directory or changing the script requires a new round; a worker configuration
change cannot silently change an existing schema-2 round. Schema-1 rounds
remain readable and evaluable during the upgrade, but have no historical host
script pin to compare. Keep their configured release unchanged until they
drain; this upgrade does not rewrite an open round's policy or evidence. Upgrade
both the API and worker before creating a schema-2 round; old workers cannot
evaluate that new policy version.

This replaces custom per-job cgroup filesystem code. Docker creates the
container cgroups; Compose puts runner, PostgreSQL, and Redis below one
root-owned `cgroup_parent` and applies explicit CPU-set, memory/swap, PID, and
file-descriptor limits. It also drops all Linux capabilities, enables
`no-new-privileges`, uses read-only root filesystems and tmpfs state, publishes
no ports, and gives the run stack an `internal` bridge. The file-only scorer
runs later with `network_mode: none`.

The frozen host split gives untrusted builds and evaluations 10 physical cores
and reserves 2 physical cores for the worker, Docker control plane, and cleanup.
The active stack is capped at 96 GiB total (runner 72 GiB, PostgreSQL 16 GiB,
Redis 8 GiB). The 4 GiB host evidence tmpfs is budgeted separately, including
retained pages from previous stages and host-side copies. Qualification requires
at least 24 GiB after both ceilings, not merely after the active containers.
Submission builds use the same 10-core set in a separate
cgroup parent, with a 12 GiB no-swap limit, a 600-second TERM/KILL deadline,
and bounded, fully drained build logs. `resource-boundary.sh` derives the exact
logical CPU ids from topology and rejects overlapping sets or insufficient
memory capacity.

The evaluator mounts its complete untrusted work/evidence tree as a root-owned
4 GiB `tmpfs` with `nosuid,nodev,noexec`. Candidate output, repeated run
copies, and scorer inputs therefore share one hard aggregate ENOSPC ceiling.
Compose binds the frozen host `config/local` and `vault/local` directories
directly, independently, and read-only. Their sorted-file manifest digests are
part of the evaluation policy and are checked before and after every run. No parent
`/runtime`, `config`, or `vault` bind crosses the container boundary, so sibling
`main`, `all`, and `site` paths remain unreachable. A dedicated key now makes
`vault/local` self-contained; no key is resolved from `vault/all`. Per-stage
throwaway store passwords use an explicit local-evaluator-only override. After
candidate execution ends, the worker validates the tree, copies only the
bounded evidence to durable storage, authenticates it, and seals it read-only.
A compile/vet failure returns the terminal typed
`candidate_build_failed` result. A confirmed conflict against the authenticated
epoch source returns the terminal `patch_does_not_apply` submission rejection.
Both retain build-boundary evidence without claiming runtime reset or
accounting for a measurement that never started.

Post-run checks validate PostgreSQL and Redis state as well as the runner:
backing services must remain healthy, running, unrestarted, and free of OOM
or nonzero-exit evidence. Resource flags come from the observed container
states, not unconditional success constants. A candidate process exit is a
terminal `run_process_failed` only after its containment and backing services
authenticate. Candidate-only memory-limit exits are terminal when complete
cgroup counters prove the attribution; unknown or backing-service OOMs remain
infrastructure failures, as do failed baselines. Terminal classification also
requires complete container, network, and evidence-mount cleanup. A new attempt
refuses to start if evaluator resources remain from earlier work, and separate
per-attempt cgroup identities prevent stale counters from affecting retries.
Failed attempts retain a restricted, authenticated diagnostic archive
through `server/blob`, without inventing a successful score or full-run marker.

Docker does not replace host qualification. The authoritative host still needs
exactly 12 physical CPUs exposed (10 evaluation + 2 management), fixed
SMT/governor/turbo/NUMA/IRQ policy, frozen kernel and microcode, Docker
user-namespace remapping or an equivalently
rootless daemon, a default-deny host firewall, and a root-owned parent slice.
The evaluator must verify the actual container cgroup ids, limits, network,
image ids, exit/OOM state, and accounting after every stage.

## Releases by source graph

The evaluator measures one of two source graphs, and a round's frozen
`evaluation_policy.source_graph_policy` says which. Omitted, it is the ten
repositories every earlier round measured. `sidecar/1` is those ten with
`sidecar` and `operator-core` as the eleventh and twelfth, which every server
commit that requires the sidecar module and operator-core needs beside it to
build (QD-769, QD-1393). The release was re-cut for operator-core before it was
ever qualified; no release takes sidecar alone.

Each graph has its own immutable producer release for each scoring policy, and
its own preparation program that pins that producer by SHA-256:

| scoring policy | ten repositories (omitted) | twelve repositories (`sidecar/1`) |
| --- | --- | --- |
| legacy | `evaluator.sh`, `prepare-round-baseline.sh` | `evaluator-sidecar.sh`, `prepare-round-baseline-sidecar.sh` |
| `minimum-work/1` | `evaluator-minimum-work.sh`, `prepare-round-baseline-minimum-work.sh` | `evaluator-minimum-work-sidecar.sh`, `prepare-round-baseline-minimum-work-sidecar.sh` |
| `seeded-crawl-coverage/v1` | `evaluator-work-coverage.sh`, `prepare-round-baseline-work-coverage.sh` | `evaluator-work-coverage-sidecar.sh`, `prepare-round-baseline-work-coverage-sidecar.sh` |

The six programs of the ten repositories are sealed: controls are
authenticated against their bytes, so they never change. The
`seeded-crawl-coverage/v1` pair here is the protected release's, which also
authenticates the trusted coverage helpers; the pair before it, which a control
that names no release kind was made with, is in the releases installed from it
and pinned in the controller. A producer of the
twelve is its sibling with the longer repository list and the selector in its
request schema, and nothing else. It refuses a request that does not name
`sidecar/1`, and a producer of the ten refuses one that does, because each
checks the exact key set of `evaluation_policy`. A preparation program of the
twelve writes `source_graph_policy` into its completion receipt, which the
worker compares with the frozen round.

`build-base.sh`, `prepare-evaluation-source.sh`, `build-submission.sh`,
`evaluator-subevaluation.sh`, `Dockerfile.base` and `Dockerfile.submission` in
this directory hold the twelve repositories, so this tree builds and runs only
the `sidecar/1` graph.
A round of the ten runs from its own installed release, whose helpers are the
bytes that release pinned.

The controller's dependency map for the twelve
(`roundBaselineSidecarDependencyDigests` in
`controller/competition_round_baseline_preparation.go`) pins each script at
this tree's bytes. It records no digest for the compiled patch validator
(`competitionpatch` and `competitionpatch.sha256`), which is built when the
release is qualified on the evaluator hosts, and the worker refuses the release
until both are recorded. Nothing here builds an image or qualifies a host.

One more step stands before that qualification (QD-1618). Main changed the ten's
producers after the twelve's were cut and left their pins behind: e2de93bd7 made
the builder's exit status 42 the terminal code `patch_does_not_apply` in all
three, and 4e7f7ce5d and 7d44dc3c2 gave the work coverage producer and its
preparation program the G7 helper's custody. The twelve's producers lack those
lines. Once main settles its producers and their pins, cut the twelve's three
producers and three preparation programs from them again, record the six new
SHA-256 digests, and only then qualify the release. Until main settles them, its
own seal tests fail, and so do the two that hold the ten's bytes for this
release: `TestSourceGraphHistoricalProducersAndPinsAreUnchanged` (controller)
and `TestSourceGraphHistoricalProducersStayByteForByte` (this command).

`Dockerfile.base` builds with Go 1.27.4, the line server's module requires
(QD-674, QD-1393), from the `golang:1.27.4-bookworm` index digest main recorded
when it moved the evaluator to go1.27.4 (b842a56e6). `build-base.sh` still
refuses an unrecorded digest, the all-zero one included, before anything else.
The guards that judge what the image compiles, such as
`tracked-submission-build.sh`'s binary check, the reviewed-source sandbox and
the host entrypoints, require go1.27.4 with it.

## Trust and data flow

1. The API authenticates a text patch, canonicalizes it, stores its SHA-256,
   and queues the immutable patch/round identity.
2. The trusted worker creates fresh baseline/candidate source directories from
   the base image's authenticated repositories, then writes only the patch and
   frozen policy into a new build context. `build-submission.sh` patches only
   the temporary candidate checkout and produces one content-addressed image.
   Cache reuse is permitted only for the same base image id, patch SHA-256,
   policy SHA-256, and composite trusted builder SHA-256. Candidate builds disable
   BuildKit's variable default attestation and retain the authenticated build
   identity in the worker's immutable evidence instead.
3. A pristine base-image stack measures baseline replicates in its own Compose
   project with fresh tmpfs PostgreSQL/Redis.
4. A candidate-image stack measures candidate replicates in another project
   with another fresh store pair. It receives the authenticated providers file
   and throwaway job credentials, never production credentials or baseline
   artifacts. The workload is necessarily visible to code while it executes;
   default-deny networking prevents exfiltration.
5. A pristine base-image scorer receives read-only baseline/candidate
   artifacts, has no network namespace, and writes the score. The worker then
   authenticates and seals the resource/accounting/score manifests.

Separating those three projects is important. Putting the trusted baseline,
candidate process, hidden workload control material, and scorer into one
container would let a malicious patch read or alter trusted evidence.

## Build

Build the season base only from reviewed commits:

```bash
./connect/sim-latency/evaluator/container/build-base.sh \
  --epoch 0 \
  --tag registry.example/urnetwork/sim-latency-evaluator-base:season-1
sudo docker push registry.example/urnetwork/sim-latency-evaluator-base:season-1
```

Record the pushed `repository@sha256:...` digest in the frozen competition
policy. `--include-worktree` creates deterministic synthetic commits in a
temporary context and is only for local smoke testing; its image is labeled as
a development snapshot.

Build a submission from API-authenticated files:

```bash
attempt_source="$(mktemp -d /var/lib/urnetwork/competition/source.XXXXXXXX)"
/absolute/root-owned/release/prepare-evaluation-source.sh \
  --base-image registry.example/urnetwork/sim-latency-evaluator-base@sha256:... \
  --destination "$attempt_source/candidate"
/absolute/root-owned/release/build-submission.sh \
  --base-image registry.example/urnetwork/sim-latency-evaluator-base@sha256:... \
  --source-root "$attempt_source/candidate" \
  --patch /var/lib/urnetwork/jobs/JOB/canonical.patch \
  --policy /var/lib/urnetwork/jobs/JOB/policy.json \
  --tag registry.example/urnetwork/sim-latency-submission:JOB
```

The production form refuses a tag-only base. `--allow-local-base` exists for a
daemon-local smoke image. The script emits strict JSON containing the image
id/key, base SHA, deterministic candidate SHA, patch SHA-256, policy SHA-256,
the complete candidate commit map of the source graph and its digest, original
source-identity digest, validator digest, and composite builder digest.

### Prospective broad-repository release

This code is preparation, not an installed or qualified evaluator revision.
Do not replace files in a running release or relabel an existing calibration.
`mono_root_v1` requires a new approved image whose actual, SHA-bound
`/opt/urnetwork/source-lock.json` contains `candidate_path_base: mono_root_v1`,
plus its corresponding runtime verifier and fresh protocol qualification.
Omitted capability remains legacy; a new worker policy cannot upgrade an old
image. The preparer retains those exact raw lock bytes beside its original
source identity. Broad submission building refuses absent or changed evidence
before invoking the validator.

After independent code tests and explicit authorization for an idle-host
qualification window, compile `./cli/competitionpatch` with the pinned toolchain
and `CGO_ENABLED=0 GOOS=linux GOARCH=amd64`
from the reviewed control revision. Install that executable as `competitionpatch`
and a file containing its lowercase raw SHA-256 plus optional newline as
`competitionpatch.sha256` in a **new** immutable root-owned release directory.
Also install `submission-builder-identity.sh`, `build-submission.sh`,
`Dockerfile.submission`, `evaluator.sh`, and `prepare-evaluation-source.sh`, along
with the existing complete evaluator bundle. Files and every ancestor must be
root-owned, non-symlinked, and not group/world writable; scripts and the
validator must be executable. Never source a validator from a job directory,
candidate tree, environment override, or mutable base-image binary.

Run the fixed `submission-builder-identity.sh` from that installed directory to
retain its composite manifest; it hashes the validator, pin file, Dockerfile,
builder, identity helper, evaluator, and preparer. Its digest is the builder
cache identity and appears in build/runtime/isolation receipts. The host and
Docker independently apply the same canonical patch, frozen policy, and
authenticated original identity, then require identical full candidate maps.
A single one-minute Git-operation budget, five-second pipe-drain bound, and
70-second TERM/KILL wrapper bound the trusted application; the Git owner retires
the scoped process group and disables automatic background maintenance.
A dependency-only patch may leave the server revision unchanged. Existing
cache images without the complete new identity labels are rejected.

Broad-mode source text may retain regular Git mode `100644` or `100755`, including
creation/deletion of ordinary text scripts. The execute bit is not permission
to run code on the host: candidate checks still execute only in the discarded
unprivileged sandbox. Mode changes, symlinks, submodules and binary diffs remain
refused. Before applying a patch, the CLI, reviewed staging and publication replay
check each target against its exact pinned Git tree, including when index modes
are omitted. Creation requires successful proven absence, not a Git read error.
Prospective source images seal regular files as `0444` or `0555` from committed
Git modes, preserving clean VCS identity without trusting incidental mode bits.

Host local Git commands are credentialless: global/system configuration and
inherited Git overrides are disabled, and local filter-driver configuration is
an explicit qualification failure. Candidate `.gitattributes` cannot select a
host filter program. Only fixed clone/fetch/push/ls-remote call sites retain
operator transport authentication; clone templates, hooks, filesystem monitors,
signing, recursive submodule transport and background maintenance are disabled.
Existing operator Git configuration is never silently removed to pass this gate.

Qualify both legacy and broad fixtures from the new installed release,
including dependency-only/multi-repository candidates, cache readback, protected
tree/metadata rejection, cancellation and inherited-pipe cleanup, build-init
isolation, and actual runtime source-lock checks. Preserve original calibration
data and record the separately approved prospective instrument/protocol and
statistical bridge or restart decision. None of those runtime gates is satisfied
by a static regression or an identity manifest alone.

## Run

Freeze and hash the direct host `config/local` and `vault/local` directories
with `hash-local-mount.sh`; record those digests in both competition and host
policy. Those two leaf directories are mounted read-only. `prepare-runtime.sh`
is only a smoke-fixture generator and is not called by the production evaluator.
The empty output is writable only to UID/GID 65532 inside the containers.
`docker-id-map.sh` resolves that container identity through a short live probe;
the evaluator uses the translated host UID/GID for bind ownership and retains
the mapping hashes as evidence. This supports daemon `userns-remap` and rootless
split-root mappings without assuming host UID/GID 65532. Production promotion
rejects an identity mapping. Use a unique Compose project and cgroup parent for
every stage.

Start the stores, run the trusted migration gate, authenticate its strict JSON,
and only then start the runner:

```bash
sudo docker compose \
  --env-file /var/lib/urnetwork/jobs/JOB/candidate/compose.env \
  -f connect/sim-latency/evaluator/container/compose.yml \
  --profile run up --detach --wait postgres redis

sudo docker compose \
  --env-file /var/lib/urnetwork/jobs/JOB/candidate/compose.env \
  -f connect/sim-latency/evaluator/container/compose.yml \
  --profile run run --rm --no-deps --no-tty migrate \
  > /var/lib/urnetwork/jobs/JOB/candidate/migration.json

jq -e '.schema == 1 and .database_version > 0 and
       .database_version == .migration_count' \
  /var/lib/urnetwork/jobs/JOB/candidate/migration.json

sudo docker compose \
  --env-file /var/lib/urnetwork/jobs/JOB/candidate/compose.env \
  -f connect/sim-latency/evaluator/container/compose.yml \
  --profile run up --no-deps --abort-on-container-exit --exit-code-from runner runner
```

Do not put the one-shot migrator and runner in the same
`--abort-on-container-exit` invocation: a successful migrator exit would stop
the measurement runner. The trusted worker treats a migration command failure,
malformed result, or version mismatch as an infrastructure failure.

The migrator and the runner are `WARP_ENV=local` processes, which dial
PostgreSQL and Redis only at attested endpoints (server
`test_env_dial_guard.go`). Before `migrate` and `run` exec, the entrypoint
reads the `pg.yml` and `redis.yml` authorities, resolves each host once with
`getent ahosts`, requires exactly one address that is not loopback, and
exports the endpoints as `WARP_TEST_ENV_ATTESTED_ADDRS`. Any other answer
stops the job before a process starts.

After capturing container inspect data and cgroup counters, remove only that
fully resolved project:

```bash
sudo docker compose \
  --env-file /var/lib/urnetwork/jobs/JOB/candidate/compose.env \
  -f connect/sim-latency/evaluator/container/compose.yml \
  --profile run down --volumes --remove-orphans
```

Run baseline and candidate with distinct project/input/output paths. Invoke
the `score` profile with the pristine base image and `EVALUATION_ACTION` set to
`baseline` or `score` as appropriate. `job.env.example` documents every frozen
limit and runner variable; a production worker writes separate Compose and
container env files so unrelated orchestration values are not exposed to the
candidate.

The Compose file deliberately sets `pull_policy: never`. A trusted setup step
pre-pulls every digest and verifies it before the host is taken offline. Builds
of the base image use the host build network to freeze dependencies (and must
retain provenance/SBOM evidence); submission builds and all evaluation stages
may not.

## Live development smoke

Run `./connect/sim-latency/evaluator/container/smoke-test.sh` after building a
development base.
The test derives a harmless allowed patch twice, requires authenticated cache
reuse of the same image id, starts fresh tmpfs PostgreSQL/Redis and the
candidate below a common cgroup parent on the 10 evaluation cores while the
test orchestration stays on the 2 management cores,
applies and verifies every repository migration before runner launch, and
inspects the live non-root/read-only/capability/limit/internal-network settings.
It then runs the exact authenticated official preflight, completes a real
simulator lifecycle, authenticates the run manifest and final marker, and
starts the pristine scorer with `network_mode: none`. Runtime JWT, client,
password, proxy, WireGuard, PostgreSQL, and Redis secrets are generated anew
when the default throwaway fixture is used and never come from a production
vault.

Run the same lifecycle against the exact host leaves that production will bind:

```bash
SMOKE_CONFIG_LOCAL_DIR=/srv/warp/config/local \
SMOKE_VAULT_LOCAL_DIR=/srv/warp/vault/local \
  ./connect/sim-latency/evaluator/container/smoke-test.sh \
  urnetwork/sim-latency-evaluator-base:dev
```

Both variables are mandatory in direct mode. The test canonicalizes the paths,
requires the exact `config/local` and `vault/local` suffixes, authenticates both
directory manifests before execution and after every Compose stage, inspects
the live read-only leaf binds, and fails if either source changes. Any value in
those two leaves must be treated as readable by hostile candidate code and
therefore must be evaluator-safe local material, never a production secret.
The per-stage PostgreSQL and Redis passwords remain independently randomized.

The plumbing fixture deliberately uses 8 providers, 2 clients, 30 arrivals per
minute, the simulator's 3-second test and 2-second announce timeouts, and the
seeded multi-minute provider uptime schedule. The old fixture compressed every
provider to 10-second churn, forced both platform timeouts to 10 milliseconds,
and drove 120 arrivals per minute; that tiny-fleet overload made the unchanged
97% scorer floor intermittently fail. A source regression test freezes the
corrected profile. Two consecutive live runs on 2026-08-17 shared config
SHA-256 `857b6e1b03b694987a31af21a1c2b9b6dc8dac6b487ac8fcd0dba051ec5e5045`
and each produced exactly 910 measured rows, zero failures, a non-empty
matchmaking pool, and a passing baseline/candidate score. Cleanup left no
smoke container or network behind.

Before accepting a submission builder, also run the adversarial build-isolation
gate:

```bash
./connect/sim-latency/evaluator/container/test-build-isolation.sh \
  --allow-local-base \
  --base-image urnetwork/sim-latency-evaluator-base:dev \
  --policy connect/sim-latency/evaluator/container/policy.example.json
```

It injects candidate package initialization that attempts to overwrite the
trusted entrypoint, runner, validator, database migrator, source lock, and
`go.mod`. Vet/tests execute as UID/GID 65532 in a discarded stage; compilation
uses a separate fresh stage; and the final image copies only the resulting
binary into the authenticated patched-source stage. The gate requires every
protected file to remain byte-identical to the base and removes its exact test
image afterward.

Run the hostile-resource cleanup gate as a separate mandatory qualification:

```bash
./connect/sim-latency/evaluator/container/test-resource-bomb-cleanup.sh
./connect/sim-latency/evaluator/container/test-resource-bomb-cleanup.sh --production-memory-limit
```

It starts simultaneous CPU and memory bombs on the evaluation CPU set. The CPU
bomb must be observed on every evaluation CPU and remain live until the
management-only cleanup path kills it; observing any execution outside that set
is fatal. The default fast mode uses a 128 MiB no-swap OOM probe. Host
qualification must additionally run `--production-memory-limit`, which derives
the actual 72 GiB runner ceiling from `resource-boundary.sh`. Both modes require
exit 137 and `OOMKilled=true`; label-resolved cleanup must remove every container
and network within 10 seconds. The 2026-08-17 production-pressure run saturated
the exact 10-core set, reached the 72 GiB limit, completed management-only
cleanup in 1,019 ms, and left zero residual objects. This proves the local
mechanism, not the still-missing authoritative-host qualification.

The latest 2026-08-17 local production-evaluator integration used the full
1,800-provider/200-client/80-arrival, three-minute profile against the rebuilt
10-evaluation/2-management boundary and corrected identity/Connect code, with
base image
`sha256:22547cd4e19214b1f4688f0eb969d57c70b3f7dc47e02ad9647c4faf7b16a296`
and candidate image
`sha256:09b219eb9a5a321f6552ebbbb201295bfdc8bae69c8cf86588ae486b370c189d`.
Before candidate execution, the evaluator independently re-authenticated the
strict builder record, base/patch/policy/builder/image-key tuple, final OCI
labels, image id, and runtime identity. It ran separate baseline and candidate
stacks, authenticated database version 580 of 580, sampled live cgroup
counters, ran the networkless pristine scorer, replayed all 54 evidence hashes
and all six published artifact hashes, verified the completion chain, reported
all 15 security booleans true, and left no job containers, networks, or mounted
work tree.

The scorer returned `eval_error: null`, `placeable: true`, and all G1-G6 gates
passed. The single baseline and comment-only candidate raw scores were
27,174.12 ms and 27,051.04 ms; the baseline's paired provisional
significant-better line was 19,957.81 ms. Success was 99.609% and 99.430%;
matchmaking pool p05 was 1,165 in both runs with no empty sample. Live inspection
showed the runner on exactly the 10 evaluation CPUs and the evaluator on the
management set. Peak stack RSS was 14.31/14.54 GB; neither run was OOM-killed,
hard-killed, or outside its limit. These are development artifacts and one
directional pair, not a stable baseline or published season digests. They also
predate the direct-local-mount policy and cannot qualify that new boundary.

At 2026-08-17 19:56 UTC the root-owned CPU and IRQ systemd units were installed,
enabled, active, and passed their live checks. Exactly 12 physical CPUs are
online, SMT is off, the governor is `performance`, turbo is disabled,
`vm.overcommit_memory=1`, and the live split is 10+2. All 49 discovered movable
device IRQs are pinned to management CPUs `20,22`; the complete affinity digest
is `487d80c7b6b6446e323c5bf3096a1d05b6bc16262627f94d1fc703cb54637cbf`.
A reboot proof remains open. The evaluator and promotion path are
user-namespace aware and fail closed, but the current Docker daemon still uses
an identity mapping and reports its pre-control 24-CPU view. Installing the
hardened daemon config and restarting Docker must occur in a controlled window;
host-firewall qualification also remains open.
