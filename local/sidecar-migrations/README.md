# sidecar-migrations

The sidecar migration groups' tools (DESIGN.md §19.7, D-OPS-6). Run them from
a server checkout.

## list

```
go run ./local/sidecar-migrations list
```

Prints the pending groups in the order they register, with the versions each will
hold: MG0 to MG9, MG-C1 to MG-C3, MG-F1, and the follow-ups by their own names, as
`TeamCharges`.

## promote

```
go run ./local/sidecar-migrations promote MG0
go run ./local/sidecar-migrations promote all
```

A group's Gn-out registers it with this one edit. It moves the group's function and
its parts, as they stand, from the pending file into
`db_migrations_sidecar_registered.go`, and the group's call from
`sidecarPendingMigrations` into the migrations slice in `db_migrations.go`, ahead of
the pending tail. It prints the versions the group now holds, and writes them beside
the group. From then on the group never changes, and
`TestRegisteredSidecarGroupsKeepTheirVersions` holds it there. `all` registers every
pending group, in order.

- It refuses while an earlier group is still pending: groups register in order.
- It refuses a group that uses a name only the pending files declare, since that
  would not compile on a release leg, and one without its marker.
- It moves each function byte for byte, raw SQL strings included, so each migration
  keeps the identity a local database recorded while it was pending. The compute
  groups' statements stay registered in `sidecar/model`, and must not change there
  any more either.
- It writes nothing unless every check of every group passes and all files parse.
- Migrations that come later go after the registered groups, in the last `[]any` of
  the slice, never into the first.
- Each version it registers needs an artifact contract, from which the monitor tells
  that a live schema holds the migration. It moves with the group, as below, so the
  Gn-out writes none.
  `TestMigrationsCatalogAuthorityRequiresContiguousExplicitContracts` names a version
  without one.

It compiles nothing. After it, build both legs (`go build .` and
`go build -tags sidecar_pending .`) and run the migration tests on both. They ask
which groups are registered, so none has to be edited:

```
go test -run 'Sidecar|ReleaseBuild|ComputeGroups|ComputeMigration' .
go test -tags sidecar_pending -run 'Sidecar|ComputeGroups|ComputeMigration' .
go test ./monitor -run Migration
```

The marker moves with its group, so code gated on `SidecarMgNLinked` turns on in
release builds with no other edit.

So do the monitor's contracts, which the release's catalog test asks of every
registered version: `monitor/migration_group_schema_rows.go` holds each one's by its
place before the group's marker, and a pending build's tests already hold every
version to one. A new group names its marker in `migrationSuffixWaitingGroups`
(`monitor/migration_current_suffix_waiting_test.go`), and a group that grew has its
rows made again, as `TestMigrationGroupSchemaRowsAreTheDatabases` says.

## check-tables

```
go run ./local/sidecar-migrations check-tables
```

Compares the tables MG0 to MG9 and their mail follow-ups create, pending or
registered, with xops's `sidecar-tables.conf`, the one list behind D-OPS-18's dumps,
and each line with §2.8's `metadata_list.yml`. The compute ledger's, the feedback
service's and the Services inquiries' tables stay in the main dump and need no line.
It fails on:

- a table a group creates with no line, or a line naming another group;
- a line whose row §2.8's list lacks or withdrew, or whose row's store does not
  name the table;
- a table marked `dump` whose ttl is at most 7 d, or one marked `none` whose ttl is
  past 7 d (§19.6, D-OPS-18). A ttl counted from an event of its own, "30 d after
  expiry", bounds nothing, so either mark stands for it.

It reads `../xops/...` and `../sidecar/metadata_list.yml` beside the server
checkout, so it runs in the monoroot; `-tables` and `-metadata` point elsewhere.
A table a group creates through SQL held in a constant declared elsewhere is not
seen: the groups write their SQL inline.

No tool reads vault, dials a database or touches the network.
