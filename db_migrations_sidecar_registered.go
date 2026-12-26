package server

// The sidecar migration groups that a release registered, each in the functions
// it had while it was pending, moved here by local/sidecar-migrations promote.
// Production applied them: no entry changes, and none is added. The migrations
// slice (db_migrations.go) calls them, each at its fixed place.

// The version before the first registered group's, 0 while none is registered.
const sidecarRegisteredBase = 0

// The version each registered group's marker holds, by the marker's id.
var sidecarRegisteredVersions = map[string]int{}
