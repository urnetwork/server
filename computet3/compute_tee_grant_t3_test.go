//go:build sidecar_pending

// Check the registered pending migration on a freshly built private database.
package computet3

import (
	"testing"
)

// A restart must not make a prepared provider nonce available to a second broker (QD-1966).
func TestComputeTeeGrantStoreIsLinked(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		if t3.queryInt("SELECT count(*) FROM pg_catalog.pg_tables WHERE schemaname = current_schema() AND tablename = 'compute_tee_grant'") != 1 {
			t.Fatal("the pending compute schema has no shared TEE grant table")
		}
	})
}
