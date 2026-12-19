// The Embed terms acceptance without an address (server
// embed_terms_acceptance_address_schema.go) belongs to the migration catalog:
// the trigger function's exact body and the trigger that runs it on every
// insert and every update of client_ip. Every probe evaluates every contract at
// every head, so a contract reads only the catalog: the migration's clear of
// the stored addresses is proven by its database test instead
// (model TestEmbedTermsAcceptanceKeepsNoAddress).
package monitor

import (
	"fmt"

	"github.com/urnetwork/server/v2026"
)

// The trigger as pg_get_triggerdef renders the published definition.
const embedTermsAcceptanceNoAddressTriggerDefinition = `CREATE TRIGGER embed_terms_acceptance_no_address BEFORE INSERT OR UPDATE OF client_ip ON public.embed_terms_acceptance FOR EACH ROW EXECUTE FUNCTION embed_terms_acceptance_no_address()`

// The published trigger: enabled, row level, on the published function.
var embedTermsAcceptanceNoAddressTriggerPresent = migrationCatalogValue(func() string {
	return fmt.Sprintf(`EXISTS(SELECT 1 FROM pg_trigger t
 WHERE t.tgrelid=to_regclass('public.embed_terms_acceptance') AND t.tgname='embed_terms_acceptance_no_address' AND NOT t.tgisinternal
 AND t.tgenabled IN ('O','A') AND t.tgfoid=to_regprocedure('public.embed_terms_acceptance_no_address()')
 AND NOT t.tgdeferrable AND NOT t.tginitdeferred AND t.tgnargs=0
 AND pg_get_triggerdef(t.oid)=%s)`,
		snMainnetMigrationLiteral(embedTermsAcceptanceNoAddressTriggerDefinition))
})

// Follow the migration's position after merges instead of pinning a number.
// Without the trigger an older writer could store an address again.
var embedTermsAcceptanceAddressMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.EmbedTermsAcceptanceAddressMigrationVersion(),
		"the Embed terms acceptance keeps no address",
		snMainnetMigrationFunction("embed_terms_acceptance_no_address()", "trigger", "plpgsql", "v", false, server.EmbedTermsAcceptanceNoAddressBodySql),
		embedTermsAcceptanceNoAddressTriggerPresent())
})
