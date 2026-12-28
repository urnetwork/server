//go:build sidecar_pending

package model

// A claim of a name with an X account (sidecar DESIGN-NAMES.md, section 2). Each test is a way a person could lose a name,
// or get one, that they shouldn't.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const testNetworkNameXId = "1200000000000000001"

// A claimant network and a holder network that has the name "ravenwood".
type testNetworkNames struct {
	ctx             context.Context
	now             time.Time
	holderId        server.Id
	holderSession   *session.ClientSession
	claimantId      server.Id
	claimantSession *session.ClientSession
}

func runTestNetworkNames(t *testing.T, test func(t testing.TB, names *testNetworkNames)) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		names := &testNetworkNames{ctx: ctx, now: server.NowUtc()}
		names.holderId, names.holderSession = testRenameNetwork(t, ctx, "ravenwood")
		names.claimantId, names.claimantSession = testRenameNetwork(t, ctx, "claimant-network")
		test(t, names)
	})
}

// A sign-in at X as handle, by an account old enough.
func (self *testNetworkNames) proof(xUserId string, handle string) *NetworkNameXProof {
	return &NetworkNameXProof{
		NetworkId: self.claimantId, UserId: self.claimantSession.ByJwt.UserId, XUserId: xUserId, XHandle: handle,
		XAccountTime: self.now.Add(-1000 * 24 * time.Hour), ProofTime: self.now,
	}
}

// Claims what the offer says, as a person who read it does.
func (self *testNetworkNames) claim(t testing.TB, proof *NetworkNameXProof, outcome string, reason string) *NetworkNameClaim {
	t.Helper()
	offer := OfferNetworkNameClaim(self.ctx, proof, self.now)
	if offer.Outcome != outcome || offer.Reason != reason {
		t.Fatalf("the offer is %q for %q, want %q for %q", offer.Outcome, offer.Reason, outcome, reason)
	}
	if outcome == NetworkNameOfferNo {
		return nil
	}
	claim, _, err := ClaimNetworkName(self.claimantSession, proof, offer, self.now)
	if err != nil {
		t.Fatalf("the claim: %v", err)
	}
	return claim
}

// What X says of the claim's account now.
func (self *testNetworkNames) check(t testing.TB, claim *NetworkNameClaim, reading *NetworkNameXReading) *NetworkNameClaim {
	t.Helper()
	if err := CheckNetworkNameClaim(self.ctx, claim.ClaimId, reading, self.now); err != nil {
		t.Fatalf("the check: %v", err)
	}
	var read *NetworkNameClaim
	server.Db(self.ctx, func(conn server.PgConn) {
		read = getNetworkNameClaimInTx(self.ctx, conn, `WHERE claim_id = $1`, claim.ClaimId)
	})
	return read
}

func (self *testNetworkNames) requireNames(t testing.TB, holderName string, claimantName string) {
	t.Helper()
	if holder, claimant := networkNameOf(self.ctx, self.holderId), networkNameOf(self.ctx, self.claimantId); holder != holderName || claimant != claimantName {
		t.Fatalf("the holder is %q and the claimant %q, want %q and %q", holder, claimant, holderName, claimantName)
	}
}

// The kinds of the notices the network was sent, in their order.
func (self *testNetworkNames) notices(networkId server.Id) (kinds []string) {
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(self.ctx, `
			SELECT template_json::jsonb->>'kind' FROM account_message_outbox
			WHERE network_id = $1 AND template_name = $2
			ORDER BY create_time
		`, networkId, NetworkNameNoticeTemplateName)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				server.Raise(result.Scan(&kind))
				kinds = append(kinds, kind)
			}
		})
	})
	return
}

func requireNetworkNameRefusal(t testing.TB, err error, code string) {
	t.Helper()
	if refusal := NetworkNameErrorOf(err); refusal == nil || refusal.Code != code {
		t.Fatalf("answered %v, want the refusal %s", err, code)
	}
}

// A held name moves on the seventh day and not a moment before, the holder is told at once and reminded, keeps its network
// and gets another name, and may rename freely after.
func TestNetworkNameClaimMovesAHeldNameAfterItsNotice(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		start := names.now
		claim := names.claim(t, names.proof(testNetworkNameXId, "RavenWood"), NetworkNameOfferHeld, NetworkNameReasonNone)
		if claim.MoveTime == nil || !claim.MoveTime.Equal(start.Add(7*24*time.Hour)) || claim.NextName == "" {
			t.Fatalf("the claim moves at %v to leave %q", claim.MoveTime, claim.NextName)
		}
		same := &NetworkNameXReading{Read: true, Handle: "ravenwood"}
		for day := 1; day < 7; day += 1 {
			names.now = start.Add(time.Duration(day) * 24 * time.Hour)
			names.check(t, claim, same)
			names.requireNames(t, "ravenwood", "claimant-network")
		}
		names.now = start.Add(7*24*time.Hour - time.Second)
		names.check(t, claim, same)
		names.requireNames(t, "ravenwood", "claimant-network")
		names.now = start.Add(7 * 24 * time.Hour)
		if moved := names.check(t, claim, same); moved.State != NetworkNameClaimMoved {
			t.Fatalf("the claim is %q", moved.State)
		}
		names.requireNames(t, claim.NextName, "ravenwood")
		if kinds := names.notices(names.holderId); !slices.Equal(kinds, []string{NetworkNameNoticeClaimed, NetworkNameNoticeRemind, NetworkNameNoticeMovedFrom}) {
			t.Fatalf("the holder was sent %q", kinds)
		}
		status, err := GetNetworkNameStatus(names.holderSession, names.now)
		if err != nil || status.Moved == nil || status.Moved.Name != "ravenwood" || !status.Moved.FreeRename {
			t.Fatalf("the holder's page says %+v, %v", status, err)
		}
		// others see for 90 days that the name changed hands
		if NetworkNameChangedMs(names.ctx, "ravenwood") != names.now.UnixMilli() {
			t.Fatal("nothing says that the name changed hands")
		}
	})
}

// The account must have the handle on the day itself: renamed, suspended or gone, before the day or on it, the name stays.
// Naming the account back starts nothing again.
func TestNetworkNameClaimEndsWithTheXAccount(t *testing.T) {
	for name, one := range map[string]struct {
		reading *NetworkNameXReading
		reason  string
	}{
		"renamed":   {&NetworkNameXReading{Read: true, Handle: "ravenwood2"}, NetworkNameReasonXRenamed},
		"suspended": {&NetworkNameXReading{Read: true, Gone: true}, NetworkNameReasonXGone},
	} {
		for _, day := range []int{1, 7} {
			t.Run(name, func(t *testing.T) {
				runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
					claim := names.claim(t, names.proof(testNetworkNameXId, "ravenwood"), NetworkNameOfferHeld, NetworkNameReasonNone)
					names.now = names.now.Add(time.Duration(day) * 24 * time.Hour)
					if ended := names.check(t, claim, one.reading); ended.State != NetworkNameClaimLapsed || ended.Reason != one.reason {
						t.Fatalf("the claim is %q for %q", ended.State, ended.Reason)
					}
					names.now = names.now.Add(7 * 24 * time.Hour)
					names.check(t, claim, &NetworkNameXReading{Read: true, Handle: "ravenwood"})
					names.requireNames(t, "ravenwood", "claimant-network")
					// the same person has to wait before it asks for a held name again
					names.claim(t, names.proof(testNetworkNameXId, "ravenwood"), NetworkNameOfferNo, NetworkNameReasonLimit)
				})
			})
		}
	}
}

// While X doesn't answer nothing moves, on the seventh day too, and after three days without an answer the claim ends.
func TestNetworkNameClaimNeedsXsAnswer(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		claim := names.claim(t, names.proof(testNetworkNameXId, "ravenwood"), NetworkNameOfferHeld, NetworkNameReasonNone)
		names.now = names.now.Add(7 * 24 * time.Hour)
		if waits := names.check(t, claim, &NetworkNameXReading{}); waits.State != NetworkNameClaimWaiting {
			t.Fatalf("the claim is %q", waits.State)
		}
		names.requireNames(t, "ravenwood", "claimant-network")
		names.now = names.now.Add(3 * 24 * time.Hour)
		if ended := names.check(t, claim, &NetworkNameXReading{}); ended.State != NetworkNameClaimLapsed || ended.Reason != NetworkNameReasonXUnread {
			t.Fatalf("the claim is %q for %q", ended.State, ended.Reason)
		}
		names.requireNames(t, "ravenwood", "claimant-network")
	})
}

// What a person was shown is what they get: a name that somebody took since, or a handle that changed since, claims nothing.
func TestNetworkNameClaimDoesOnlyWhatWasShown(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		proof := names.proof(testNetworkNameXId, "moonharbor")
		offer := OfferNetworkNameClaim(names.ctx, proof, names.now)
		if offer.Outcome != NetworkNameOfferFree {
			t.Fatalf("the offer is %q for %q", offer.Outcome, offer.Reason)
		}
		testRenameNetwork(t, names.ctx, "moonharbor")
		_, now, err := ClaimNetworkName(names.claimantSession, proof, offer, names.now)
		requireNetworkNameRefusal(t, err, NetworkNameErrorChanged)
		if now.Outcome != NetworkNameOfferHeld {
			t.Fatalf("the new offer is %q", now.Outcome)
		}
		names.requireNames(t, "ravenwood", "claimant-network")
	})
}

// A free name is the claimant's at once, tied to the account's id. Whoever takes the handle at X later doesn't take the
// name: another account with the same handle goes to a person.
func TestNetworkNameStaysWithTheXAccountNotTheHandle(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		names.claim(t, names.proof(testNetworkNameXId, "moonharbor"), NetworkNameOfferFree, NetworkNameReasonNone)
		names.requireNames(t, "ravenwood", "moonharbor")
		other := *names
		other.claimantId, other.claimantSession = testRenameNetwork(t, names.ctx, "second-claimant")
		claim := other.claim(t, other.proof("1200000000000000002", "moonharbor"), NetworkNameOfferPerson, NetworkNameReasonOtherX)
		other.now = other.now.Add(30 * 24 * time.Hour)
		if waits := other.check(t, claim, &NetworkNameXReading{Read: true, Handle: "moonharbor"}); waits.State != NetworkNameClaimPerson {
			t.Fatalf("a claim that a person decides is %q", waits.State)
		}
		names.requireNames(t, "ravenwood", "moonharbor")
	})
}

// An account made last week, and a parody of somebody, don't take a held name by themselves.
func TestNetworkNameClaimOfAYoungOrParodyAccountIsAPersons(t *testing.T) {
	for reason, change := range map[string]func(proof *NetworkNameXProof, now time.Time){
		NetworkNameReasonXNew:    func(proof *NetworkNameXProof, now time.Time) { proof.XAccountTime = now.Add(-89 * 24 * time.Hour) },
		NetworkNameReasonXParody: func(proof *NetworkNameXProof, now time.Time) { proof.XParody = true },
	} {
		t.Run(reason, func(t *testing.T) {
			runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
				proof := names.proof(testNetworkNameXId, "ravenwood")
				change(proof, names.now)
				claim := names.claim(t, proof, NetworkNameOfferPerson, reason)
				names.now = names.now.Add(8 * 24 * time.Hour)
				names.check(t, claim, &NetworkNameXReading{Read: true, Handle: "ravenwood"})
				names.requireNames(t, "ravenwood", "claimant-network")
				// that a person of ours decides, never that the name goes on a day
				if kinds := names.notices(names.holderId); !slices.Contains(kinds, NetworkNameNoticeClaimedPerson) || slices.Contains(kinds, NetworkNameNoticeClaimed) {
					t.Fatalf("the holder was told %q", kinds)
				}
			})
		})
	}
}

// Nobody keeps a name from its claimant by taking it for a minute: a holder who renames away while a claim waits leaves it
// to the claimant, and a third network can't take it between.
func TestNetworkNameCantBeParkedDuringAClaim(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		claim := names.claim(t, names.proof(testNetworkNameXId, "ravenwood"), NetworkNameOfferHeld, NetworkNameReasonNone)
		renamer := testNetworkRenamer(func() time.Time { return names.now })
		requireRenamed(t, names.ctx, renamer.rename(names.holderSession, &RenameNetworkArgs{NewName: "parked-elsewhere"}), names.holderId, "parked-elsewhere")
		thirdId, thirdSession := testRenameNetwork(t, names.ctx, "third-network")
		names.now = names.now.Add(25 * time.Hour)
		if result := renamer.rename(thirdSession, &RenameNetworkArgs{NewName: "ravenwood"}); result.Error == nil {
			t.Fatal("a third network took a claimed name")
		}
		if moved := names.check(t, claim, &NetworkNameXReading{Read: true, Handle: "ravenwood"}); moved.State != NetworkNameClaimMoved {
			t.Fatalf("the claim is %q for %q", moved.State, moved.Reason)
		}
		names.requireNames(t, "parked-elsewhere", "ravenwood")
		if name := networkNameOf(names.ctx, thirdId); name != "third-network" {
			t.Fatalf("the third network is %q", name)
		}
	})
}

// The holder may hand the name over at once, only its own, and only while the claim is open.
func TestNetworkNameHandOver(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		claim := names.claim(t, names.proof(testNetworkNameXId, "ravenwood"), NetworkNameOfferHeld, NetworkNameReasonNone)
		_, strangerSession := testRenameNetwork(t, names.ctx, "stranger-network")
		for _, other := range []*session.ClientSession{names.claimantSession, strangerSession} {
			_, err := HandOverNetworkName(other, claim.ClaimId, "ravenwood", "quietharbor", false, names.now)
			requireNetworkNameRefusal(t, err, NetworkNameErrorSettled)
		}
		_, err := HandOverNetworkName(names.holderSession, claim.ClaimId, "ravenwood", "ravenwoods", false, names.now)
		requireNetworkNameRefusal(t, err, NetworkNameErrorNameTaken)
		if _, err = HandOverNetworkName(names.holderSession, claim.ClaimId, "ravenwood", "quietharbor", true, names.now); err != nil {
			t.Fatalf("the check: %v", err)
		}
		names.requireNames(t, "ravenwood", "claimant-network")
		handOver, err := HandOverNetworkName(names.holderSession, claim.ClaimId, "ravenwood", "quietharbor", false, names.now)
		if err != nil || handOver.NewName != "quietharbor" {
			t.Fatalf("handed over as %+v, %v", handOver, err)
		}
		names.requireNames(t, "quietharbor", "ravenwood")
		_, err = HandOverNetworkName(names.holderSession, claim.ClaimId, "ravenwood", "otherharbor", false, names.now)
		requireNetworkNameRefusal(t, err, NetworkNameErrorSettled)
	})
}

// An objection stops the clock: nothing moves until a person decides, and a refusal leaves the name where it is.
func TestNetworkNameObjectionStopsTheClock(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		claim := names.claim(t, names.proof(testNetworkNameXId, "ravenwood"), NetworkNameOfferHeld, NetworkNameReasonNone)
		_, err := ObjectNetworkNameClaim(names.claimantSession, claim.ClaimId, "Synthetic words.", nil, names.now)
		requireNetworkNameRefusal(t, err, NetworkNameErrorSettled)
		caseId, err := ObjectNetworkNameClaim(names.holderSession, claim.ClaimId, "Synthetic words.", nil, names.now)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ObjectNetworkNameClaim(names.holderSession, claim.ClaimId, "Synthetic words.", nil, names.now)
		requireNetworkNameRefusal(t, err, NetworkNameErrorSettled)
		names.now = names.now.Add(20 * 24 * time.Hour)
		names.check(t, claim, &NetworkNameXReading{Read: true, Handle: "ravenwood"})
		names.requireNames(t, "ravenwood", "claimant-network")
		if _, err := RunNetworkNameCases(names.ctx, names.now); err != nil {
			t.Fatal(err)
		}
		person := &NetworkNameStaff{ReviewerId: server.NewId(), Person: true}
		decision := &NetworkNameDecision{CaseId: caseId, Outcome: NetworkNameDecisionRefused, Reason: "Synthetic reason."}
		if err := DecideNetworkNameCase(names.ctx, &NetworkNameStaff{ReviewerId: server.NewId()}, decision, names.now); !errors.Is(err, ErrNetworkNameStaff) {
			t.Fatalf("the agent decided: %v", err)
		}
		if err := DecideNetworkNameCase(names.ctx, person, decision, names.now); err != nil {
			t.Fatal(err)
		}
		if ended := names.check(t, claim, &NetworkNameXReading{Read: true, Handle: "ravenwood"}); ended.State != NetworkNameClaimRefused {
			t.Fatalf("the claim is %q", ended.State)
		}
		names.requireNames(t, "ravenwood", "claimant-network")
	})
}

// The claimant takes its claim back, and nobody else can.
func TestNetworkNameClaimIsCancelledByItsClaimantAlone(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		claim := names.claim(t, names.proof(testNetworkNameXId, "ravenwood"), NetworkNameOfferHeld, NetworkNameReasonNone)
		requireNetworkNameRefusal(t, CancelNetworkNameClaim(names.holderSession, claim.ClaimId, names.now), NetworkNameErrorSettled)
		if err := CancelNetworkNameClaim(names.claimantSession, claim.ClaimId, names.now); err != nil {
			t.Fatal(err)
		}
		names.now = names.now.Add(7 * 24 * time.Hour)
		names.check(t, claim, &NetworkNameXReading{Read: true, Handle: "ravenwood"})
		names.requireNames(t, "ravenwood", "claimant-network")
	})
}
