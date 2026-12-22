//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The PAR cases: work runs side by side, only what needs a thing waits for it, and nothing polls (DESIGN-COMPUTE §34).
package sidecare2e

import (
	"testing"
)

// PAR-15. Web search, Google and an enclave are out of reach and a disclosure changed with no one there to give it. Only
// the calls that need them fail, each naming what is missing, and the runs go on to their ends.
func TestE2eUserPar15(t *testing.T) {
	stock := readParDeskStock(t, "PAR-15")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runPar15Attended(t, stock)
	runPar15Scheduled(t)
	runPar15Remote(t)
	if stock != nil {
		stock.completed = !t.Failed()
	}
}

// PAR-15's working ssh_exec, and a command its enclave's image lacks.
func TestE2eUserPar15Enclave(t *testing.T) {
	t.Skip("PAR-15 step 4's ssh_exec and the missing command need a measured enclave guest that serves SSH to a laptop's Harness: " +
		"sidecare2e has no fixture that boots one, and sidecar's own (newTestSshCommand in ssh_command_test.go) attests an in-memory guest inside its package's tests")
}

// PAR-15 on Community while the store's holder is away: reads come from the cache and writes queue (R-HARN-13).
func TestE2eUserPar15StoreAway(t *testing.T) {
	t.Skip("PAR-15's store away needs the shared store-holder world (INTEGRATION.md 10.8 item 10), a Community network whose " +
		"store indexer the test can take away: sidecare2e's own holder (user_home_holder_test.go) serves sealed objects alone, not evs/store")
}

// PAR-16. The bench times each model's work and waits on real runs, turns off for each what hurts it, and Dana's next run
// takes the settings from the signed policy.
func TestE2eUserPar16(t *testing.T) {
	stock := readParDeskStock(t, "PAR-16")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	measured := measurePar16Models(t)
	runPar16Ship(t, stock, measured, measurePar16Second(t, measured[par16Single].report.Provenance.ModelVersion))
	if stock != nil {
		stock.completed = !t.Failed()
	}
}

// PAR-17. The mentor works beside the agent and only the delivery consult holds it; the checks of the finished work start
// at once, and each consult is on the meter's mentor line.
func TestE2eUserPar17(t *testing.T) {
	stock := readParDeskStock(t, "PAR-17")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runPar17Notes(t, stock)
	runPar17Charges(t)
	if stock != nil {
		stock.completed = !t.Failed()
	}
}
