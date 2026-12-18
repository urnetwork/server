//go:build sidecar_localstack && sidecar_pending

// FS-150 on the local stack. The clients use server's exchange and the
// configuration log uses its sequencer. Only T2 can bypass that sequencer.
package sidecart3

import "testing"

// Run the signed readers and their clean twins in the same build as the services.
func TestFs150OnT3(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-150", "", nil)
	})
}

// Refused proofs must leave the same clients able to verify one another.
func TestFs150HelloOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-150", "hello", nil)
	})
}

// An edge must reject either damaged half of the visitor's grant.
func TestFs150TokensOnT3(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-150", "tokens", nil)
	})
}

// Check refused and accepted admissions against server's sequencer.
func TestFs150ConfigStatementsOnT3(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		RunRegisteredClause(tb, "FS-150", "config statements", nil)
	})
}

// Check the listener's admission verdict separately from the ticket's evidence.
func TestFs150AdmissionTicketOnT3(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		RunRegisteredClause(tb, "FS-150", "admission ticket", nil)
	})
}
