//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The PAR cases: work runs side by side, only what needs a thing waits for it, and nothing polls (DESIGN-COMPUTE §34).
package sidecare2e

import (
	"testing"
)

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
