// The migration catalog is every contract, artifact query and list of them
// that the migrations signal reads. Building it rebuilds much of the server's
// published migration SQL to place each contract at its version, hundreds of
// milliseconds and hundreds of megabytes of allocation. So each value is built
// on its first read rather than at package initialization: linking the package,
// as the monitor and every test binary that imports it do, builds none of it
// until a probe or a test reads it.
package monitor

import (
	"sync"
	"sync/atomic"
)

// A catalog value built by build on its first read and shared by every later
// read. Declare each catalog value as a package-level var through this, so it
// joins migrationCatalogValues during package initialization; never call it
// from a function. Reads are safe for concurrent use: the first builds, the
// rest wait for it, and a panic in build repeats on every read.
func migrationCatalogValue[T any](build func() T) func() T {
	value := sync.OnceValue(func() T {
		migrationCatalogBuildCount.Add(1)
		return build()
	})
	migrationCatalogValues = append(migrationCatalogValues, func() { value() })
	return value
}

// Catalog values built so far. Package initialization builds none
// (TestMigrationCatalogIsBuiltOnFirstUse).
var migrationCatalogBuildCount atomic.Int64

// Every catalog value, in initialization order, so a test can build them all.
var migrationCatalogValues []func()
