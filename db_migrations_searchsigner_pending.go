//go:build sidecar_pending

package server

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/searchsigner"
)

// MG-S1 waiting for M13's Gn-out (db_migrations_searchsigner.go; DESIGN-COMPUTE §14.4), which moves it whole into
// the release twin and never changes it after. It is additive and works with the signer's release running when it
// applies, as every sidecar group is (connect/CODESTYLE.md, "Database migrations and deploy order"). A part's
// entries move verbatim at promotion, so a part holds only migration values and calls the release file can make too.

// Panics unless the binary may link a pending list (sidecarPendingAllowed), as the sidecar's groups do: it runs in
// MG-S1's list's initializer, so a release leg built with the tag by mistake never reaches main.
func searchSignerPendingMigrations() []any {
	env, _ := Env()
	if !sidecarPendingAllowed(env, testing.Testing()) {
		panic(fmt.Errorf("the sidecar_pending build tag links MG-S1, unregistered, which runs only in local, canary or tests, not WARP_ENV=%q", env))
	}
	return sidecarMgS1Migrations()
}

// MG-S1, §14.4's signer tables (M13), in the signer's own database: SRCH's part, then its marker.
func sidecarMgS1Migrations() []any {
	return slices.Concat(
		sidecarMgS1SignerMigrations(),
		[]any{
			// the list's marker (SidecarMgS1Linked); it changes nothing
			newCodeMigration(sidecarMgS1MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG-S1's §21.5 part, SRCH's (SRCH-M13-03): search_signer_nonce, search_signer_day, search_signer_cursor,
// search_signer_facilitator and search_signer_screen, from searchsigner's own SearchSignerMigrations, each a statement.
func sidecarMgS1SignerMigrations() []any {
	return sidecarComputeMigrationValues(searchsigner.SearchSignerMigrations())
}
