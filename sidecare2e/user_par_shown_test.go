//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How PAR-6 to PAR-10 end in the shared close (INTEGRATION 10.3): what each of Dana's devices shows at the end is the
// signed history of every run in her vault, read back from the store, which must hold every private text of the case.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Why a case of these leaves its money out of the close.
const (
	parFreeModels = "a model on the person's own device costs nothing, and nothing here is bought"
	parOwnLedger  = "the case holds each charge, and the balance after them, to the sellers' own calls (parSellerLedger)"
	parPlanLedger = "the one call goes to the person's own subscription, and the case counts none at the broker"
)

// What a device shows at the close.
const parSignedRuns = "the signed history of its runs"

// Makes the close of a case, whose money is left out for the reason given. It comes after parStockRunFor and before
// anything else of the test.
func newParCaseClose(t *testing.T, caseId, money string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("each model holds the case to one call for each of its scripted turns, and the case counts what each did", sidecartest.CaseCheckOnce)
	closing.leaveOut(money, sidecartest.CaseCheckMoney)
	closing.leaveOut("the case opens its signed runs itself, and each device's screen here is every one of them", sidecartest.CaseCheckRecord)
	return closing
}

// The stack's settings for a case that ends in closing.
func parClosingSettings(closing *caseClose) *parStackSettings {
	settings := defaultParStackSettings()
	settings.FirstVault = true
	settings.ConfigureWorld = append(settings.ConfigureWorld, closing.join)
	return settings
}

// The case's last step. unshown names each private text that no one was shown, with why.
func (self *parStack) finishCase(ctx context.Context, t testing.TB, closing *caseClose, unshown map[string]string) {
	t.Helper()
	texts := []string{}
	for _, planted := range self.planted {
		if unshown[planted.label] == "" {
			texts = append(texts, planted.text)
		}
	}
	for label, why := range unshown {
		if !slices.ContainsFunc(self.planted, func(planted *parPlanted) bool { return planted.label == label }) {
			t.Errorf("the case says no one was shown %s, which it never used", label)
		}
		closing.settings.Privacy.UnshownKindReasons[label] = why
	}
	devices := []struct {
		name   string
		record *sidecar.SidecarRecord
	}{{"laptop", self.laptopRecord}, {"phone", self.phoneRecord}}
	for _, device := range devices {
		if device.record != nil {
			userBot4Flush(ctx, t, device.record)
		}
	}
	for _, device := range devices {
		if device.record == nil {
			continue
		}
		history := parSignedHistory(ctx, t, device.record, self.vaultId)
		for label, why := range unshown {
			for _, planted := range self.planted {
				if planted.label == label && strings.Contains(history, planted.text) {
					t.Errorf("Dana's %s shows %s, though %s", device.name, label, why)
				}
			}
		}
		closing.Screens().Showed(device.name, parSignedRuns, history)
		closing.Screens().Says(device.name, parSignedRuns, texts...)
	}
	closing.finish(ctx, t)
}

// Every message of every signed run in the vault, as the device that holds record reads them from the store.
func parSignedHistory(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId sidecar.Id) string {
	t.Helper()
	if err := record.Reader().Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the vault's record: %v", err)
	}
	entries, _ := record.Reader().EntriesOfKinds(vaultId, 0, sidecar.RecordKindSessionEntry)
	runIds := []sidecar.Id{}
	for _, entry := range entries {
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil {
			t.Fatalf("a session entry of no run: %v", err)
		}
		if !slices.Contains(runIds, runId) {
			runIds = append(runIds, runId)
		}
	}
	history := &strings.Builder{}
	for _, runId := range runIds {
		view, err := record.SessionReader().Open(ctx, vaultId, runId)
		if err != nil {
			t.Fatalf("open the signed run %s: %v", runId, err)
		}
		for _, node := range view.Nodes {
			if node.Body == nil {
				t.Fatalf("a message of the signed run %s does not open", runId)
			}
			history.Write(node.Body.GetItem())
			history.WriteByte('\n')
			// a long text is kept beside its message, in parts
			for _, part := range node.PartBytes {
				history.Write(part)
				history.WriteByte('\n')
			}
		}
	}
	return history.String()
}
