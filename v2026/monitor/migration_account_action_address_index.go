// The partial index the sweep of the address-keyed account action attempts
// reads (server account_action_address_retention_schema.go, owner 2026-12-10)
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// The address-keyed actions, as the index catalog renders the predicate.
const accountActionAddressIndexPredicate = "((action)::text = ANY ((ARRAY['extender_activate_address_v4'::character varying, 'extender_activate_address_v6'::character varying, 'extender_activate_proven_address_v4'::character varying, 'extender_activate_proven_address_v6'::character varying, 'stripe_trial_start_address'::character varying, 'stripe_purchase_start_address'::character varying])::text[]))"

// Versioned by its position wherever a merge places it. The migration builds
// the index concurrently, so the contract reads it as the index catalog does:
// present only once valid and ready, with its complete definition and
// predicate.
var accountActionAddressIndexMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.AccountActionAddressIndexMigrationVersion(),
		"address-keyed account action attempts by time",
		migrationFp2Index("network_user_action_attempt", "network_user_action_attempt_address_time",
			"create_time", accountActionAddressIndexPredicate, false))
})
