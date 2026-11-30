//go:build !sidecar_pending

package server

// A release leg links no MG-S1 until M13's Gn-out moves it here (db_migrations_searchsigner.go).
func searchSignerPendingMigrations() []any {
	return nil
}
