//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How PAR-15, PAR-16 and PAR-17 end with the shared close (INTEGRATION.md 10.3, case_close_test.go). Each of their worlds
// is a test of its own, so its close reads that world alone.
package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Runs a test of caseId on its default variant and prints its receipt last, once its close has found nothing.
func runParDeskCase(t *testing.T, caseId string, run func(t *testing.T, stock *parDeskStock)) {
	t.Helper()
	stock := readParDeskStock(t, caseId)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	run(t, stock)
	if stock != nil {
		stock.completed = !t.Failed()
	}
}

// Opens caseId's close, the first thing its test makes but for its receipt. money and record say where the case reads
// those itself.
func openParClose(t *testing.T, caseId string, money string, record string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("the case holds each call its runs made to its script, one for one", sidecartest.CaseCheckOnce)
	closing.leaveOut(money, sidecartest.CaseCheckMoney)
	closing.leaveOut(record, sidecartest.CaseCheckRecord)
	return closing
}

// Tells the close what device's app showed as what of a run, each event's line and each message as its text, which must
// say every part of parts.
func (self *caseClose) parRunShown(t testing.TB, device string, what string, events []*sidecar.HarnessEvent, parts ...string) {
	t.Helper()
	shown := &strings.Builder{}
	for _, event := range events {
		line, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("write a %s event: %v", event.Type, err)
		}
		shown.Write(line)
		shown.WriteByte('\n')
		if message := event.Message(); message != nil {
			shown.WriteString(message.Text())
			shown.WriteByte('\n')
		}
	}
	self.Screens().Showed(device, what, shown.String())
	self.Screens().Says(device, what, parts...)
}

// Everything a device reads in the signed history of a run.
func sessionRunText(view *sidecar.SessionRunView) string {
	text := &strings.Builder{}
	for _, node := range view.Nodes {
		if node.Body != nil {
			text.Write(node.Body.GetItem())
			text.WriteByte('\n')
		}
	}
	return text.String()
}

// The case's one fault: the compute broker restarts, and reads device's network again before the case goes on.
func restartParBroker(t testing.TB, ctx context.Context, world *directComputeWorld, device *sidecart3.T3Device, stock *parDeskStock) {
	t.Helper()
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	world.awaitCaller(ctx, device)
	stock.faults++
}
