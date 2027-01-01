//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close of the MODEL cases (INTEGRATION.md 10.3): what a chat and a terminal showed, the words their person
// typed and read, which no service may hold, and the runs a chat left on its device.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the canaries' kinds
	userModelAsked = "what the person asks"
	userModelTold  = "what the model answers"
	// the views the close reads, by name
	userModelChatView     = "the chat"
	userModelTerminalView = "the terminal"

	// where the cases read what the close would ask of them
	userModelCounted   = "the case counts what its engines and providers were asked after each step"
	userModelRebuilt   = "another of the person's devices rebuilds the run's calls from the vault (verifyUserModelVault)"
	userModelSaved     = "the case reads each chat's run on its device, whole and without a gap (requireUserModelRuns)"
	userModelFree      = "the case sells no credit, and reads that the local answers cost nothing (checkUserModelSpend)"
	userModelReconcile = "the case holds the person's balance to the nano-USD to what the provider charged, after each step"
	userModelPlanPays  = "every call is the person's own plan's, and the case reads that the broker authorized none"
	userModelPlanRead  = "the case reads each kind of entry in the person's record and looks in it for every token (userPlanRecord, checkTokens)"
)

// The shared close of a MODEL case.
type userModelClose struct {
	*caseClose
}

// caseId's close. money says where the case reads what was charged, and record where it reads what was recorded.
func newUserModelClose(t *testing.T, caseId string, money string, record string) *userModelClose {
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut(userModelCounted, sidecartest.CaseCheckOnce)
	closing.leaveOut(money, sidecartest.CaseCheckMoney)
	closing.leaveOut(record, sidecartest.CaseCheckRecord)
	return &userModelClose{caseClose: closing}
}

// Plants texts of the person's own, which some device shows and no service may hold.
func (self *userModelClose) plant(kind string, texts ...string) {
	for _, text := range texts {
		self.Plant(self.currentCapture(), kind, text)
	}
}

// What device showed as the provider's text is the signed policy's own, each part of its first version.
func (self *userModelClose) saysFirstText(device string) {
	self.Screens().Says(device, "the provider's text", "Synthetic test text for "+directFixtureDisclosure+", version 1.",
		"What "+directFixtureDisclosure+"'s test text says could be exposed, version 1.", "What "+directFixtureDisclosure+"'s test text says stays private, version 1.")
}

// Every line view's app draws from here on is something device showed.
func (self *userModelClose) hearChat(t testing.TB, device string, view *sdk.SidecarHarness) {
	t.Helper()
	listener := view.AddListener(userModelHarnessListener(func(line string) {
		self.Screens().Showed(device, userModelChatView, line)
	}))
	t.Cleanup(listener.Close)
}

// The same for an agent a terminal draws.
func (self *userModelClose) hearAgent(t testing.TB, device string, agent sidecar.HarnessAgent) {
	t.Helper()
	t.Cleanup(agent.Subscribe(func(event *sidecar.HarnessEvent) {
		line, err := json.Marshal(event)
		if err != nil {
			t.Errorf("an event of %s's chat does not encode: %v", device, err)
			return
		}
		self.Screens().Showed(device, userModelChatView, string(line))
	}))
}

// What a command left on device's terminal, the typed words above its output.
func (self *userModelClose) ran(device string, typed string, output []byte) {
	self.Screens().Showed(device, userModelTerminalView, "$ ur "+typed+"\n"+string(output))
}

// count calls are answered from another model than they declared, which the broker tells its operators once a call
// (QD-1476).
func (self *userModelClose) expectMismatches(t testing.TB, count int) {
	t.Helper()
	if err := self.Surprises().Expect(userOvrAlarmReasons[userOvrAlarmMismatch], sidecartest.CaseSurpriseAlarm,
		fmt.Sprintf(`^urnetwork_compute_alarms_total\{kind=%s\} rose by %d$`, userOvrAlarmMismatch, count), 1, 1); err != nil {
		t.Fatal(err)
	}
}

// The run that agent's chat on running records.
func userModelRunId(t testing.TB, running *sidecar.Sidecar, agent string) sidecar.Id {
	t.Helper()
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	id, err := sidecar.ParseId(agent)
	if err != nil {
		t.Fatal(err)
	}
	opened, ok := harness.Agent(id)
	if !ok {
		t.Fatalf("the device holds no agent %s", agent)
	}
	return opened.Run().Id()
}

// What device's log says of the entries its runs lack.
func logUserModelGaps(t testing.TB, world *World, device string) {
	t.Helper()
	for _, line := range world.SidecarLogLines(device) {
		if strings.Contains(line, "did not record") || strings.Contains(line, "did not journal") {
			t.Logf("%s: %s", device, line)
		}
	}
}

// The device holds each of runIds, whole.
func requireUserModelRuns(ctx context.Context, t testing.TB, running *sidecar.Sidecar, runIds ...sidecar.Id) {
	t.Helper()
	record, err := running.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("land the chats in the member's vault: %v", err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	for _, runId := range runIds {
		if saved, err := runs.Get(runId); err != nil || saved == nil || saved.RunId != runId || len(saved.Gaps) != 0 {
			t.Fatalf("the chat's record on its device: %+v, %v", saved, err)
		}
	}
}

// Ends a case on this world. deviceViewParts is what each device must have shown by now, by device and view.
func (self *userPlanWorld) finishClose(ctx context.Context, t testing.TB, deviceViewParts map[[2]string][]string) {
	t.Helper()
	for deviceView, parts := range deviceViewParts {
		self.closing.Screens().Says(deviceView[0], deviceView[1], parts...)
	}
	// checkSecrets put the apps' folders in the capture. The epoch file there holds its key's public half on purpose, to
	// seal new records while the device is locked, and nothing else may.
	for _, folder := range self.appFolders {
		for _, device := range self.devices {
			epochs := fmt.Sprintf("%s net/%s/ingest/spool-epoch/", folder, device.Sidecar().Identity().NetworkId)
			if err := self.closing.currentCapture().ExpectCredential("spool_public_key", sidecartest.PrivacyClassStore, epochs); err != nil {
				t.Fatal(err)
			}
		}
	}
	self.closing.finish(ctx, t)
}
