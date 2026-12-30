//go:build sidecar_pending

package model

// Cases about a name (sidecar DESIGN-NAMES.md, sections 3 to 5): who can say what, what the agent can't do, what moves
// when, and the way back.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

var (
	testNetworkNameAgent       = &NetworkNameStaff{ReviewerId: server.NewId()}
	testNetworkNamePerson      = &NetworkNameStaff{ReviewerId: server.NewId(), Person: true}
	testNetworkNameOtherPerson = &NetworkNameStaff{ReviewerId: server.NewId(), Person: true}
)

func requireNetworkNameStaffRefusal(t testing.TB, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrNetworkNameStaff) {
		t.Fatalf("%s: %v, want a refusal", what, err)
	}
}

func requireNoNetworkNameError(t testing.TB, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func (self *testNetworkNames) runCases(t testing.TB) {
	t.Helper()
	if _, err := RunNetworkNameCases(self.ctx, self.now); err != nil {
		t.Fatal(err)
	}
}

func (self *testNetworkNames) days(count int) {
	self.now = self.now.Add(time.Duration(count) * 24 * time.Hour)
}

func (self *testNetworkNames) caseView(t testing.TB, caseId server.Id, clientSession *session.ClientSession) *NetworkNameCaseView {
	t.Helper()
	return GetNetworkNameCase(self.ctx, caseId, NewNetworkNameCaseReader(clientSession, ""), self.now)
}

func (self *testNetworkNames) fileRights(t testing.TB) server.Id {
	t.Helper()
	caseId, err := FileNetworkNameRights(self.ctx, &NetworkNameRightsArgs{
		ActId: server.NewId().String(), Name: "ravenwood", Ground: NetworkNameGroundRegistered, Mark: "Synthetic Mark", MarkOffice: "Synthetic Office",
		MarkNumber: "SYN-1", Text: "Synthetic words.", ClaimantName: "Synthetic Claimant", ContactEmail: "claimant@names.example",
	}, NewNetworkNameCaseReader(self.claimantSession, ""), self.now)
	requireNoNetworkNameError(t, "the claim by rights", err)
	return caseId
}

// The holder is told only of a claim whose right and whose claimant were checked, has its 20 days, and a person's decision
// moves the name seven days later. Another person reverses it on appeal, and the name comes back.
func TestNetworkNameRightsCaseAndItsReversal(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		caseId := names.fileRights(t)
		if view := names.caseView(t, caseId, names.holderSession); view != nil {
			t.Fatal("the holder reads a claim that nobody checked")
		}
		requireNetworkNameStaffRefusal(t, "telling the holder of an unchecked claim", TellNetworkNameHolder(names.ctx, testNetworkNameAgent, caseId, names.now))
		requireNoNetworkNameError(t, "the right's check", NoteNetworkNameCase(names.ctx, testNetworkNameAgent, caseId, NetworkNameCaseEntryRightOk, "Synthetic check.", nil, names.now))
		requireNetworkNameStaffRefusal(t, "telling the holder with half the checks", TellNetworkNameHolder(names.ctx, testNetworkNameAgent, caseId, names.now))
		requireNoNetworkNameError(t, "the claimant's check", NoteNetworkNameCase(names.ctx, testNetworkNameAgent, caseId, NetworkNameCaseEntryAuthorityOk, "Synthetic check.", nil, names.now))
		requireNoNetworkNameError(t, "telling the holder", TellNetworkNameHolder(names.ctx, testNetworkNameAgent, caseId, names.now))

		upheld := &NetworkNameDecision{CaseId: caseId, Outcome: NetworkNameDecisionUpheld, Reason: "Synthetic reason."}
		requireNetworkNameStaffRefusal(t, "deciding before the holder answered", DecideNetworkNameCase(names.ctx, testNetworkNamePerson, upheld, names.now))
		names.days(19)
		names.runCases(t)
		requireNetworkNameStaffRefusal(t, "deciding a day early", DecideNetworkNameCase(names.ctx, testNetworkNamePerson, upheld, names.now))
		view := names.caseView(t, caseId, names.holderSession)
		if view == nil || !view.CanAnswer || view.ContactEmail != "" {
			t.Fatalf("the holder's case is %+v", view)
		}
		names.days(1)
		names.runCases(t)
		requireNetworkNameStaffRefusal(t, "the agent's decision", DecideNetworkNameCase(names.ctx, testNetworkNameAgent, upheld, names.now))
		requireNoNetworkNameError(t, "the decision", DecideNetworkNameCase(names.ctx, testNetworkNamePerson, upheld, names.now))
		names.days(6)
		names.runCases(t)
		names.requireNames(t, "ravenwood", "claimant-network")
		names.days(1)
		names.runCases(t)
		if holder, claimant := networkNameOf(names.ctx, names.holderId), networkNameOf(names.ctx, names.claimantId); holder == "ravenwood" || claimant != "ravenwood" {
			t.Fatalf("after the decision the holder is %q and the claimant %q", holder, claimant)
		}
		// a decided name is safe from every X claim
		other := *names
		other.claimantId, other.claimantSession = testRenameNetwork(t, names.ctx, "second-claimant")
		if offer := OfferNetworkNameClaim(names.ctx, other.proof(testNetworkNameXId, "ravenwood"), names.now); offer.Outcome != NetworkNameOfferPerson || offer.Reason != NetworkNameReasonDecided {
			t.Fatalf("a decided name's offer is %q for %q", offer.Outcome, offer.Reason)
		}

		_, err := ActInNetworkNameCase(names.holderSession, &NetworkNameCaseAct{CaseId: caseId, Act: "appeal", ActId: "appeal-1", Text: "Synthetic appeal."}, NewNetworkNameCaseReader(names.holderSession, ""), names.now)
		requireNoNetworkNameError(t, "the appeal", err)
		reversed := &NetworkNameDecision{CaseId: caseId, Outcome: NetworkNameDecisionReversed, Reason: "Synthetic reason."}
		requireNetworkNameStaffRefusal(t, "the same person's look at the appeal", DecideNetworkNameCase(names.ctx, testNetworkNamePerson, reversed, names.now))
		requireNoNetworkNameError(t, "the appeal's decision", DecideNetworkNameCase(names.ctx, testNetworkNameOtherPerson, reversed, names.now))
		names.days(7)
		names.runCases(t)
		names.requireNames(t, "ravenwood", "claimant-network")
	})
}

// A stranger with the case's id reads nothing, and the claimant's address and the team's notes are in nobody's view.
func TestNetworkNameCaseIsItsSidesAlone(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		caseId := names.fileRights(t)
		requireNoNetworkNameError(t, "a note", NoteNetworkNameCase(names.ctx, testNetworkNameAgent, caseId, NetworkNameCaseEntryNote, "Synthetic secret note.", nil, names.now))
		_, strangerSession := testRenameNetwork(t, names.ctx, "stranger-network")
		if names.caseView(t, caseId, strangerSession) != nil {
			t.Fatal("a stranger reads the case")
		}
		if GetNetworkNameCase(names.ctx, caseId, NewNetworkNameCaseReader(nil, "wrong"), names.now) != nil {
			t.Fatal("a wrong key reads the case")
		}
		view := GetNetworkNameCase(names.ctx, caseId, NewNetworkNameCaseReader(nil, NetworkNameCaseKey(caseId)), names.now)
		if view == nil || view.Role != NetworkNameCaseRoleClaimant {
			t.Fatalf("the mail's key reads %+v", view)
		}
		for _, entry := range view.Entries {
			if strings.Contains(entry.Text, "secret note") {
				t.Fatal("a side reads the team's note")
			}
		}
	})
}

// What the agent hides alone shows again after 24 hours, a person's hiding stays, and a report about a name nobody has
// says nothing.
func TestNetworkNameReportAndItsInterim(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		report := func(name string, category string) {
			t.Helper()
			requireNoNetworkNameError(t, "a report", ReportNetworkName(names.ctx, &NetworkNameReportArgs{
				ActId: server.NewId().String(), Name: name, Category: category, Text: "Synthetic words.", ContactEmail: "reporter@names.example",
			}, names.now))
		}
		report("nobody-has-this", "phishing")
		report("ravenwood", "phishing")
		report("ravenwood", "phishing")
		queue, err := GetNetworkNameStaffQueue(names.ctx, names.now)
		requireNoNetworkNameError(t, "the queue", err)
		if len(queue.Cases) != 1 {
			t.Fatalf("%d cases for one name", len(queue.Cases))
		}
		caseId := queue.Cases[0].CaseId
		requireNoNetworkNameError(t, "hiding", RestrictNetworkName(names.ctx, testNetworkNameAgent, caseId, NetworkNameRestrictionHide, names.now))
		hidden := func() bool { return HiddenNetworkNames(names.ctx, []string{"ravenwood"})["ravenwood"] }
		if !hidden() {
			t.Fatal("the name still shows")
		}
		names.requireNames(t, "ravenwood", "claimant-network")
		// a second press gives the agent no second day
		requireNoNetworkNameError(t, "hiding again", RestrictNetworkName(names.ctx, testNetworkNameAgent, caseId, NetworkNameRestrictionHide, names.now.Add(23*time.Hour)))
		SweepNetworkNames(names.ctx, names.now.Add(25*time.Hour))
		if hidden() {
			t.Fatal("the agent's word lasts longer than a day")
		}
		requireNoNetworkNameError(t, "a person's hiding", RestrictNetworkName(names.ctx, testNetworkNamePerson, caseId, NetworkNameRestrictionHide, names.now))
		SweepNetworkNames(names.ctx, names.now.Add(25*time.Hour))
		if !hidden() {
			t.Fatal("a person's word ended by itself")
		}
		rename := &NetworkNameDecision{CaseId: caseId, Outcome: NetworkNameDecisionRename, Reason: "Synthetic reason.", Reserve: true}
		requireNetworkNameStaffRefusal(t, "the agent's decision", DecideNetworkNameCase(names.ctx, testNetworkNameAgent, rename, names.now))
		requireNoNetworkNameError(t, "the decision", DecideNetworkNameCase(names.ctx, testNetworkNamePerson, rename, names.now))
		names.days(7)
		names.runCases(t)
		if name := networkNameOf(names.ctx, names.holderId); name == "ravenwood" {
			t.Fatal("the name stands after its day")
		}
		if offer := OfferNetworkNameClaim(names.ctx, names.proof(testNetworkNameXId, "ravenwood"), names.now); offer.Outcome != NetworkNameOfferNo || offer.Reason != NetworkNameReasonReserved {
			t.Fatalf("a reserved name's offer is %q for %q", offer.Outcome, offer.Reason)
		}
	})
}

// A name that is frozen under an open case takes no address and goes to nobody by an X claim, which a person decides then.
// Its holder may still rename away from it (DESIGN-NAMES.md section 3), and no other network has it then either.
func TestNetworkNameFreezeHoldsTheName(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		caseId := names.fileRights(t)
		renamer := testNetworkRenamer(func() time.Time { return names.now })
		frozen := func() (frozen bool) {
			server.Db(names.ctx, func(conn server.PgConn) {
				frozen = networkNameFrozenInTx(names.ctx, conn, names.holderId, "ravenwood")
			})
			return
		}
		requireOffer := func(when string, outcome string, reason string) {
			t.Helper()
			offer := OfferNetworkNameClaim(names.ctx, names.proof(testNetworkNameXId, "ravenwood"), names.now)
			if offer.Outcome != outcome || reason != "" && offer.Reason != reason {
				t.Fatalf("%s a claim with X is %q for %q, want %q for %q", when, offer.Outcome, offer.Reason, outcome, reason)
			}
		}
		requireFrozen := func() {
			t.Helper()
			if !frozen() {
				t.Fatal("the name's address may change under an open case")
			}
			if result := renamer.rename(names.claimantSession, &RenameNetworkArgs{NewName: "ravenwood"}); result.Error == nil {
				t.Fatal("another network took a frozen name")
			}
		}
		// anybody can file a claim by rights: one that nobody checked holds nothing
		requireOffer("before the freeze", NetworkNameOfferHeld, "")
		if frozen() {
			t.Fatal("a claim by rights that nobody checked holds the name's address")
		}
		requireNoNetworkNameError(t, "freezing", RestrictNetworkName(names.ctx, testNetworkNameAgent, caseId, NetworkNameRestrictionFreeze, names.now))
		requireFrozen()
		requireOffer("under the freeze", NetworkNameOfferPerson, NetworkNameReasonOpenCase)
		names.requireNames(t, "ravenwood", "claimant-network")

		requireRenamed(t, names.ctx, renamer.rename(names.holderSession, &RenameNetworkArgs{NewName: "away-from-it"}), names.holderId, "away-from-it")
		requireFrozen()
		requireOffer("once the holder let the frozen name go", NetworkNameOfferNo, NetworkNameReasonReleased)
		names.requireNames(t, "away-from-it", "claimant-network")
	})
}
