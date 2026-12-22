# server

## Canonical build sources

[The source lock](local/source-graph/lock.yml) locks the sibling repositories to
complete commit IDs. Check out those revisions beside `server`, using the listed
directory names, and use Go 1.27.5. The source gate verifies the effective module
replacements and refuses stale or dirty sibling inputs. Any changed or untracked
file in a sibling is refused. An ignored one, such as a test binary, a profile or
`node_modules` that the sibling's own suite left, is refused only when go reads
it to build or test server, and the refusal names the package that reads it.
Build first to populate the checksum-verified module cache used by the offline
source check:

```sh
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=0 go build -mod=readonly -p 2 ./cli/api ./cli/taskworker ./cli/connect ./cli/proxy
GOWORK=off GOTOOLCHAIN=local go test -mod=readonly -p 2 ./local/source-graph -count=1
```

Review and update the lock's refs together when changing the source graph.
Connect owns the tracked `sctp/` fork. Server and SN's fixture generator consume
the same local gVisor sibling, whose revision is locked by the same file. Frozen
PERF arms therefore use their own captured source. The release builder converts
this local replacement to the checked-out fork's immutable module revision when
preparing published modules.
These compile checks do not run integration fixtures.

The nightly builder does not read the lock: it builds each sibling's main head
and tags every repository it versions `v<release>`. After a nightly, bump the
lock to the heads it built: each sibling's `v<release>` tag less the builder's
version commits (subject `<release>`). Every hand or hotfix build kit must run
the nightly lock check first, with the running nightly's tag, and stop unless it
exits 0. It exits 1 when the lock pins a sibling older than the head that
nightly built, so a build from the lock would roll the nightly back, and 2 when
it cannot tell (a missing tag or commit; it never fetches):

```sh
local/source-graph/nightly-lock-check.sh v2026.12.17-1127213230 [lock.yml] [siblings directory]
```

The lock defaults to the checked-in one and the siblings directory to the one
holding `server`.

The service build, every-package and SN import checks compile against the locked
commits wherever the sibling checkouts stand. A checkout at its locked commit
that holds nothing else, ignored files included, is used in place; any other
sibling's locked commit is exported from its repository, never fetched. Run them
alone before landing a server change, so that main never needs a sibling API the
lock does not pin. The source checks set `GOENV=off`, so pass a `GOMODCACHE` or
`GOCACHE` set with `go env -w` through the environment.

The every-package check covers all programs, tests and Linux-only files, and
links nothing. Run the three checks on the merged tree before every push to
server main, whether or not the change touches the lock. When server needs a
newer sibling API, land the sibling first and bump the lock in the same push:

```sh
GOWORK=off GOTOOLCHAIN=local go test -mod=readonly ./local/source-graph -run 'TestReleaseSourceGraph(BuildsRuntimeConsumers|ChecksEveryPackage|ResolvesActualSnServiceImports)$' -count=1
```

## Local integration tests

Server integration tests create and drop PostgreSQL databases and lease Redis
logical databases. Start the isolated backing services in one terminal:

```sh
./local/run-local.sh
```

The launcher manages the dedicated loopback address and host mappings; do not
point the local service names at `127.0.0.1`, where a production tunnel could be
listening.

Use the canonical test runner from a second terminal:

```sh
./test.sh -run TestName
```

For a direct package release gate, source the same environment and dependency
preflight first. For example:

```sh
source ./test-env.sh &&
  go test . ./stats -count=1 -timeout=30m
```

The preflight sets `WARP_ENV=local` only when it is unset, refuses any non-local
value, resolves the required PostgreSQL/Redis resources, and checks both
services before tests start. An isolated server checkout uses the public,
throwaway resources under `local/testdata`; normally a sibling `vault`/`config`
checkout or explicit `WARP_VAULT_HOME`/`WARP_CONFIG_HOME` takes precedence. Set
`WARP_TEST_ENV_USE_PORTABLE_RESOURCES=1` to force the throwaway resources in an
environment that also has sibling configuration checkouts.

To run tests on a PostgreSQL and Redis of their own, without the launcher, start
a throwaway pair. It has the local environment's images and settings plus
`fsync=off` and `full_page_writes=off`, which made a sample of 150 `./model`
tests about 30% faster; tests that mostly wait, as in `./session`, gain nothing:

```sh
pair="$(mktemp -d)"
./local/throwaway/up.sh "$pair"
(export WARP_TEST_ENV_THROWAWAY_SERVICES="$pair"
  source ./test-env.sh && go test ./session -count=1)
./local/throwaway/down.sh "$pair"
```

`up.sh` needs both images on the machine already and the `sn` checkout beside
the server, whose generator makes the test resources. Only the variable selects
the pair, also for `test.sh`; without it nothing changes. `test-env.sh` then asks
Docker where the pair's own two containers listen and refuses anything else.
`down.sh` removes them with their data.

Use the same resource selection for the launcher and tests. For example, forcing
portable resources only for `go test` cannot authenticate to a container started
with different `vault/local/pg.yml` credentials. A persistent PostgreSQL volume
retains its initialized password even if the container environment changes.
Prefer the matching local profile; see [local setup](local/README.md) before
reinitializing a volume.

A test binary reads only fixture vaults. When the launcher runs with a sibling
or `WARP_HOME` vault's `local` credentials, `test-env.sh` names the vault it
selected by the launcher's rules for the test vault guard, and a test then reads
only `pg.yml`, `pg_maintenance.yml` and `redis.yml` from that vault's `local`
directory, while the launcher attestation stays valid and names their
endpoints, and everything else from `local/testdata/vault`. Run DB tests that
way, as described in
[DB tests and the test vault guard](local/README.md#db-tests-and-the-test-vault-guard),
not with `URNETWORK_TEST_REAL_VAULT=1` and not by cherry-picking a change onto a
base from before the guard.
