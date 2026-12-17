package server

// A Top 200 member keeps no prefix hash (owner 2026-12-12, "Keep less";
// model/sn_fleet_auto.go). The plan reads each device's prefix fresh from its
// evidence when it builds a generation, and the manifest names a member by its
// client and key alone; the member row's copy of the prefix was never read.
//
//   - sn_fleet_auto_member.prefix_hash becomes nullable, a catalog change under
//     a two-second lock bound;
//   - every stored hash is overwritten with 32 zero bytes, which the release
//     before, still running, reads as a prefix of the length it expects and
//     never uses. The table holds a row per chosen device of each generation.
//
// From this release a member is written with zero bytes while the release
// before may run (ReleaseBeforeMayRun), and with none after; the Top 200
// retention sets every row's to null once that release is gone, or
// `bringyourctl db replace-kept-places` does at once after the deploy. A later
// release drops the column.
const snFleetAutoPrefixSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE sn_fleet_auto_member ALTER COLUMN prefix_hash DROP NOT NULL;
	UPDATE sn_fleet_auto_member
	SET prefix_hash = decode(repeat('00', 32), 'hex')
	WHERE prefix_hash <> decode(repeat('00', 32), 'hex');
`

// The position of the migration, for the monitor's contract and for when the
// release before may still run.
func SnFleetAutoPrefixMigrationVersion() int {
	return sqlMigrationVersion(snFleetAutoPrefixSql)
}
