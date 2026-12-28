//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The person answers card while evs takes nothing from their device. The device keeps the answer signed and says so on
// the card, which offers no other answer and takes none, and unanswered holds whoever asked to still waiting. Once evs
// takes it again the answer goes out by itself, and the card with it.
func (self *casePerson) answersUnsent(ctx context.Context, t testing.TB, world *World, device string, app *sdk.Sidecar, card *casePersonCard, decision string, unanswered func()) {
	t.Helper()
	item, err := self.awaitCard(ctx, app, card)
	if err != nil {
		t.Fatalf("%s looks for the card on the %s: %v", self.name, device, err)
	}
	if text, err := casePersonCardText(item); err != nil || !casePersonReads(text, card.Reads) {
		t.Fatalf("the %s card on the %s does not say %q: %v %s", card.Kind, device, card.Reads, err, text)
	}
	if item.AnswerUnsent {
		t.Fatalf("the %s says %s answered a card nobody touched", device, self.name)
	}

	// every push of the device, its answer's among them
	fault := userLostPushOf(app.Core().Identity().ClientId, sidecar.Id{}, nil)
	fault.Status, fault.Count = http.StatusServiceUnavailable, 0
	away, err := world.T3().Api().AddFault(fault)
	if err != nil {
		t.Fatal(err)
	}
	defer away.Stop()
	if answered := self.tellsDevice(ctx, t, app, item.ApprovalId, decision); !answered.Ok {
		t.Fatalf("the %s took no %s while evs was away: %s %s", device, decision, answered.Code, answered.Message)
	}
	select {
	case <-away.Met():
	case <-ctx.Done():
		t.Fatalf("the %s never sent %s's answer: %v", device, self.name, ctx.Err())
	}
	var kept *sdk.SidecarApprovalItem
	userRevokeWait(ctx, t, "the "+device+" to say that the answer has not gone out", func() (bool, error) {
		kept = casePersonCardOf(app, item.ApprovalId)
		return kept != nil && kept.AnswerUnsent, nil
	})
	if kept.Decisions != nil && kept.Decisions.Len() != 0 {
		t.Errorf("the %s offers an answer to a card it says is answered", device)
	}
	if self.screens != nil {
		text, err := casePersonCardText(kept)
		if err != nil {
			t.Fatal(err)
		}
		self.screens.Showed(device, "answer not sent yet", text)
	}
	other := sdk.SidecarDecisionApprove
	if decision == other {
		other = sdk.SidecarDecisionDeny
	}
	for _, again := range []string{other, decision} {
		if answered := self.tellsDevice(ctx, t, app, item.ApprovalId, again); answered.Ok || answered.Code != sdk.SidecarCodeApprovalDecided {
			t.Errorf("the %s took %s as a second answer: %+v", device, again, answered)
		}
	}
	unanswered()

	if away.Stop() == 0 {
		t.Fatal("evs was away and refused nothing")
	}
	gone, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
	defer cancel()
	err = self.awaitGone(gone, app, item.ApprovalId.String())
	self.log.Add(self.name, decision+" on "+device+" while evs is away", strings.TrimSpace(card.Kind+" "+card.Action), err)
	if err != nil {
		t.Fatalf("evs takes the answer again: %v", err)
	}
}

// What app answers one decision.
func (self *casePerson) tellsDevice(ctx context.Context, t testing.TB, app *sdk.Sidecar, approvalId *sdk.Id, decision string) *sdk.SidecarResult {
	t.Helper()
	type answer struct {
		result *sdk.SidecarResult
		err    error
	}
	answers := make(chan *answer, 1)
	decideListedApproval(app.GetApprovals(), approvalId, decision, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		answers <- &answer{result: result, err: err}
	}))
	wait, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
	defer cancel()
	select {
	case told := <-answers:
		if told.err != nil || told.result == nil {
			t.Fatalf("the device answered %s with nothing: %v", decision, told.err)
		}
		return told.result
	case <-wait.Done():
		t.Fatalf("the device never answered %s: %v", decision, wait.Err())
	}
	return nil
}

// The card app lists under approvalId, nil for none.
func casePersonCardOf(app *sdk.Sidecar, approvalId *sdk.Id) *sdk.SidecarApprovalItem {
	pending := app.GetApprovals().GetPending()
	if pending == nil {
		return nil
	}
	for index := range pending.Len() {
		if item := pending.Get(index); item.ApprovalId != nil && item.ApprovalId.String() == approvalId.String() {
			return item
		}
	}
	return nil
}
