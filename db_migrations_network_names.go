package server

// The group of the network names (sidecar DESIGN-NAMES.md): what ties a name to its network, its history, claims made
// with X, cases and reports, names nobody can have, and the network that first received mail at an alias. It waits under
// the sidecar_pending tag (db_migrations_network_names_pending.go) for the Gn-out that registers it.

// The code migration that ends the group and marks it linked.
const networkNamesMigrationId = "sidecar_network_names"

var networkNamesLinked = sidecarGroupLinked(networkNamesMigrationId)

// Whether this binary links the group. Nothing may read or write its tables, or network_name_reclaim's releaser, while it
// is false.
func NetworkNamesLinked() bool {
	return networkNamesLinked()
}

// The marker follows every table of the group, or is zero in an unlinked binary.
func NetworkNamesMigrationVersion() int {
	return CodeMigrationVersion(networkNamesMigrationId)
}
