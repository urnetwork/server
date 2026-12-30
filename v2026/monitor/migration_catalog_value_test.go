// The migration catalog is built on its first read, never at package
// initialization.
package monitor

import (
	"testing"
)

// The counts package initialization left. Every package-level variable, in
// source and test files, is initialized before any init function runs.
var migrationCatalogBuildCountAtInit, snMainnetMigrationContractCountAtInit int64

func init() {
	migrationCatalogBuildCountAtInit = migrationCatalogBuildCount.Load()
	snMainnetMigrationContractCountAtInit = snMainnetMigrationContractCount.Load()
}

// Package initialization constructs no migration contract and builds no
// migration catalog value. Reading every catalog value builds each exactly
// once, whichever test read it first, and reading them again builds nothing.
func TestMigrationCatalogIsBuiltOnFirstUse(t *testing.T) {
	if snMainnetMigrationContractCountAtInit != 0 || migrationCatalogBuildCountAtInit != 0 {
		t.Fatalf("package initialization constructed %d migration contracts and built %d catalog values; declare the value through migrationCatalogValue, or build it inside a function", snMainnetMigrationContractCountAtInit, migrationCatalogBuildCountAtInit)
	}
	if len(migrationCatalogValues) == 0 {
		t.Fatal("the migration catalog declares no value")
	}
	for read := 1; read <= 2; read++ {
		for _, value := range migrationCatalogValues {
			value()
		}
		if builds := migrationCatalogBuildCount.Load(); builds != int64(len(migrationCatalogValues)) {
			t.Fatalf("read %d built %d of %d catalog values", read, builds, len(migrationCatalogValues))
		}
	}
	// the count the initialization check relies on is live
	if snMainnetMigrationContractCount.Load() == 0 {
		t.Fatal("reading the catalog constructed no contract")
	}
}
