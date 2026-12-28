//go:build sidecar_pending

package model

// The recovery code notice (security_notice_recovery_code.go; owner decision 1377), on Postgres with MG0, MG1 and MG6
// and T2's FakeBlobs for the Team's log: an Owner's recovery owes that Owner their notice once, whichever process
// applies the entry; one that is over owes none; an older one that waits beside a newer says that its code is enough, as
// it is again once the newer is stopped; one in a Team whose rules ask for a second signature says that it takes one, and
// not where an admin signed already;
// a day's count of them goes out at once and the last one after it waits; and a personal network and a person with no
// email address are owed none.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// A Team whose Owner has two sign-in addresses and a recovery code.
type recoveryCodeTeam struct {
	*creatorRoleTeam
	person *keyNoticePerson
	key    *sidecartest.AdmissionRecoveryKey
}

func newRecoveryCodeTeam(t testing.TB) *recoveryCodeTeam {
	t.Helper()
	return newRecoveryCodeTeamOf(t, newRightsTeam(t).creatorRoleTeam)
}

func newRecoveryCodeTeamOf(t testing.TB, team *creatorRoleTeam) *recoveryCodeTeam {
	t.Helper()
	person := newKeyNoticeAccount(t, team.ctx, team.owner.UserId, newKeyNoticeEmail("owner"))
	person.addGoogleSignIn(t, team.ctx, newKeyNoticeEmail("owner-google"))
	seed := sha256.Sum256([]byte("synthetic recovery key"))
	signingKey, err := bridge.NewSigningKey(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	self := &recoveryCodeTeam{
		creatorRoleTeam: team,
		person:          person,
		key:             &sidecartest.AdmissionRecoveryKey{MemberId: sidecar.Id(team.owner.MemberId), Key: signingKey},
	}
	self.land(t, bridge.SignedType_SIGNED_RECOVERY_BIND, &protocol.RecoveryBind{
		Header:           self.world.Header(),
		MemberId:         self.key.MemberId.Bytes(),
		SigningKeySha256: self.key.Sha256(),
		SealedBody:       []byte("synthetic sealed body"),
	})
	return self
}

// The code signs in a new device of the Owner's; returns when its window ends. Its effects are not applied yet.
func (self *recoveryCodeTeam) recover(t testing.TB) time.Time {
	t.Helper()
	admission, err := proto.Marshal(&protocol.SidecarAdmit{
		Header:            self.world.Header(),
		NetworkId:         sidecar.Id(self.networkId).Bytes(),
		SidecarId:         sidecar.NewId().Bytes(),
		IdentityPublicKey: testAdmissionIdentityKey(t),
		IdentityAlg:       "mldsa65-ed25519",
		MemberId:          self.key.MemberId.Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	header := self.world.Header()
	header.NotAfterMs = self.world.Clock().Now().Add(7 * 24 * time.Hour).UnixMilli()
	body, err := proto.Marshal(&protocol.AuthorityProposal{
		Header: header, StatementType: uint32(bridge.SignedType_SIGNED_SIDECAR_ADMIT), Statement: admission,
	})
	if err != nil {
		t.Fatal(err)
	}
	purpose, _ := sidecar.ConfigStatementPurpose(bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL)
	signature, err := self.key.Key.Sign(purpose, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, body)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := proto.Marshal(&bridge.Signed{
		Body: body, SignerId: self.key.MemberId.Bytes(), KeyId: self.key.Sha256(), Signature: signature,
		Type: uint32(bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL), PublicKey: self.key.Key.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	pin, err := self.sequencer.AppendStatement(self.ctx, self.networkId, signed)
	if err != nil {
		t.Fatalf("the recovery: %v", err)
	}
	self.world.SetTip(pin)
	state, err := self.sequencer.CaughtUpState(self.ctx, self.networkId)
	if err != nil || state == nil {
		t.Fatalf("the tip state: %v", err)
	}
	rule := state.RecoveryRule(sidecartest.AdmissionStatementId(signed))
	if rule.StopBy != sidecar.SidecarStopByOwner || rule.Alone != state.AuthFeatureOn(sidecar.AuthFeatureTeamRoles) {
		t.Fatalf("the recovery's rule: %+v", rule)
	}
	return time.UnixMilli(rule.WindowTimeMs).Add(72 * time.Hour).UTC()
}

// Applies the log's effects as a process that has applied none.
func (self *recoveryCodeTeam) applyFresh(t testing.TB) {
	t.Helper()
	settings := DefaultConfigLogSettings()
	settings.Clock = self.world.Clock()
	if _, err := ApplyConfigLogEffects(self.ctx, NewConfigLogSequencer(self.cluster, settings, nil), self.networkId, DefaultConfigLogEffectsSettings()); err != nil {
		t.Fatal(err)
	}
}

// One notice as the outbox holds it.
type recoveryCodeNotice struct {
	*testOutboxNotice
	SecurityRecoveryCodeNotice
}

// The unsent notices of the network, those of one address in the order they were owed.
func recoveryCodeNotices(t testing.TB, ctx context.Context, networkId server.Id, address string) []*recoveryCodeNotice {
	t.Helper()
	notices := []*recoveryCodeNotice{}
	for _, unsent := range unsentTestNotices(t, ctx, networkId, SecurityRecoveryCodeTemplateName) {
		if unsent.userAuth != address {
			continue
		}
		notice := &recoveryCodeNotice{testOutboxNotice: unsent}
		if err := json.Unmarshal([]byte(unsent.templateJson), &notice.SecurityRecoveryCodeNotice); err != nil {
			t.Fatal(err)
		}
		notices = append(notices, notice)
	}
	return notices
}

// How many the network owes, to whomever.
func recoveryCodeNoticeCount(t testing.TB, ctx context.Context, networkId server.Id) int {
	t.Helper()
	return len(unsentTestNotices(t, ctx, networkId, SecurityRecoveryCodeTemplateName))
}

// The Owner alone is told, once at each of their addresses and at once, with the time the window ends. A second process
// that walks the same entries owes nothing more, and a second recovery owes its own.
func TestAnOwnersUsedRecoveryCodeOwesTheirNoticeOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRecoveryCodeTeam(t)
		activateTime := self.recover(t)
		for range 2 {
			self.applyFresh(t)
			connect.AssertEqual(t, recoveryCodeNoticeCount(t, self.ctx, self.networkId), len(self.person.emails))
			for _, email := range self.person.emails {
				notices := recoveryCodeNotices(t, self.ctx, self.networkId, email)
				if len(notices) != 1 {
					t.Fatalf("%d notices to one address, want one", len(notices))
				}
				notice := notices[0]
				if !notice.ActivateTime.Equal(activateTime) || notice.NeedsSignature {
					t.Fatalf("the notice says %s, want %s by the code alone", notice.templateJson, activateTime)
				}
				if notice.deliverTime == nil || server.NowUtc().Before(*notice.deliverTime) {
					t.Fatalf("the notice is due %v, want at once", notice.deliverTime)
				}
			}
		}

		self.world.Clock().Advance(time.Minute)
		nextTime := self.recover(t)
		self.applyFresh(t)
		notices := recoveryCodeNotices(t, self.ctx, self.networkId, self.person.emails[0])
		if len(notices) != 2 || !notices[1].ActivateTime.Equal(nextTime) || !nextTime.After(activateTime) {
			t.Fatalf("after another recovery: %d notices", len(notices))
		}
	})
}

// Of two that wait when the entries are applied, the older too says when it gets in by its code alone. It takes a
// signature only until the newer one is stopped, and an Owner who stops that one has to know of both.
func TestAnOlderRecoverysNoticeDoesNotLeanOnTheNewer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRecoveryCodeTeam(t)
		olderTime := self.recover(t)
		self.world.Clock().Advance(time.Minute)
		newerTime := self.recover(t)
		self.applyFresh(t)
		notices := recoveryCodeNotices(t, self.ctx, self.networkId, self.person.emails[0])
		if len(notices) != 2 {
			t.Fatalf("%d notices, want one of each recovery", len(notices))
		}
		slices.SortFunc(notices, func(a *recoveryCodeNotice, b *recoveryCodeNotice) int { return a.ActivateTime.Compare(b.ActivateTime) })
		if !notices[0].ActivateTime.Equal(olderTime) || notices[0].NeedsSignature {
			t.Fatalf("the older one says %s", notices[0].templateJson)
		}
		if !notices[1].ActivateTime.Equal(newerTime) || notices[1].NeedsSignature {
			t.Fatalf("the newer one says %s", notices[1].templateJson)
		}
	})
}

// In a Team from before the newer rules, with three Owners and Admins, the code is one of two signatures: the notice says
// that it takes the other. With two of them the code is enough there.
func TestARecoveryThatTakesASecondSignatureSaysSo(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRecoveryCodeTeamOf(t, newCreatorRoleTeam(t))
		needsSignature := func(count int) bool {
			t.Helper()
			self.recover(t)
			self.applyFresh(t)
			notices := recoveryCodeNotices(t, self.ctx, self.networkId, self.person.emails[0])
			if len(notices) != count {
				t.Fatalf("%d notices, want %d", len(notices), count)
			}
			return notices[count-1].NeedsSignature
		}
		connect.AssertEqual(t, needsSignature(1), false)

		thirdId := sidecar.NewId()
		self.land(t, bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
			Header: self.world.Header(), MemberId: thirdId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
		})
		self.land(t, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Header: self.world.Header(),
			Owners: [][]byte{self.key.MemberId.Bytes()},
			Admins: [][]byte{sidecar.Id(self.creator.MemberId).Bytes(), thirdId.Bytes()},
		})
		self.world.Clock().Advance(time.Minute)
		connect.AssertEqual(t, needsSignature(2), true)
	})
}

// Where an Owner's new code isn't enough alone, since two admins reported the device that made it (owner decision 1392),
// the code that signs beside an admin's device completes the two signatures: the notice doesn't say that somebody still
// has to sign. One that the code began itself says so. An append asks the
// database whether the log waits for a hand-back.
func TestARecoveryThatAnAdminSignedNeedsNoSignature(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(_ testing.TB) {
		net := newTestConfigLogActivationNet(t)
		owner := net.Owner()
		key := net.RecoveryKey(owner.MemberId, "owner")
		memberB := net.AdmitMember(owner, "admin b", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		memberC := net.AdmitMember(owner, "admin c", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		adminB, adminC := net.Device("admin b laptop", memberB), net.Device("admin c laptop", memberC)
		net.AdmitDevice(owner, adminB, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED))
		net.AdmitDevice(owner, adminC, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED))
		net.MustLand(net.Sign(owner, bridge.SignedType_SIGNED_ADMIN_SET, net.AdminSet([]sidecar.Id{owner.MemberId}, []sidecar.Id{memberB, memberC}, 0)))
		signedByTwo := func(first *sidecartest.AdmissionDevice, second *sidecartest.AdmissionDevice, signedType bridge.SignedType, body proto.Message) {
			t.Helper()
			proposalId, _ := net.Propose(first, signedType, body)
			if verdict := net.MustLand(net.Sign(second, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, net.Cosign(proposalId))); !verdict.Completed() {
				t.Fatalf("two signatures did not complete the %s", signedType)
			}
		}
		codeN := net.Tip().GetVersion() + 1
		signedByTwo(owner, adminB, bridge.SignedType_SIGNED_RECOVERY_BIND, net.RecoveryBind(key))
		signedByTwo(adminB, adminC, bridge.SignedType_SIGNED_SIDECAR_REVOKE, net.Revocation(owner, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE, codeN))

		signedId, _ := net.Propose(adminB, bridge.SignedType_SIGNED_SIDECAR_ADMIT, net.Admission(net.Device("owner tablet", owner.MemberId), nil, false, 0, 0))
		net.MustLand(net.SignByRecovery(key, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, net.Cosign(signedId)))
		unsignedId := net.ProposeByRecovery(key, net.Device("owner phone", owner.MemberId))

		read, err := net.sequencer.readConfigLogEffects(net.Context(), server.Id(net.NetworkId()), 1024)
		if err != nil {
			t.Fatal(err)
		}
		needsSignature := map[string]bool{}
		for _, effect := range read.effects {
			if recovery := effect.ownerRecovery; recovery != nil {
				connect.AssertEqual(t, recovery.memberId, server.Id(owner.MemberId))
				needsSignature[string(recovery.proposalId)] = recovery.notice.NeedsSignature
			}
		}
		connect.AssertEqual(t, needsSignature, map[string]bool{string(signedId): false, string(unsignedId): true})
	})
}

// A log whose entries are first applied when the recovery's window is over, one moved here or brought back late, owes
// no notice of a time that has passed.
func TestARecoveryThatIsOverOwesNoNotice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRecoveryCodeTeam(t)
		activateTime := self.recover(t)
		self.world.Clock().AdvanceTo(activateTime)
		self.applyFresh(t)
		connect.AssertEqual(t, recoveryCodeNoticeCount(t, self.ctx, self.networkId), 0)
	})
}

// A synthetic recovery of the member's, its proposal named by number.
func testOwnerRecovery(memberId server.Id, number int, activateTime time.Time) *configLogOwnerRecovery {
	return &configLogOwnerRecovery{
		proposalId: bytes.Repeat([]byte{byte(number)}, sha256.Size),
		memberId:   memberId,
		notice:     SecurityRecoveryCodeNotice{ActivateTime: activateTime},
	}
}

func oweTestOwnerRecovery(ctx context.Context, networkId server.Id, recovery *configLogOwnerRecovery) {
	server.Tx(ctx, func(tx server.PgTx) {
		oweSecurityRecoveryCodeNoticeInTx(ctx, tx, networkId, recovery)
	})
}

// Nobody floods a mailbox with an Owner's code: a day's count goes out at once, and what starts after it is one notice,
// which waits until the day of the first has passed. It has the earliest date of those it stands for, and asks for a
// signature only where each of them needs one. Another Team's first goes out at once all the same,
// and one recovery owes one notice however often it is owed.
func TestRecoveryCodeNoticesAreCountedByTheDay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("owner"))
		team := newKeyNoticeTeam(t, ctx, owner)
		memberId := owner.member.MemberId
		dayCount := DefaultSecurityNoticeSettings().RecoveryCodeDayMaxCount
		start := server.NowUtc().Truncate(time.Second).Add(72 * time.Hour)
		at := func(number int) time.Time { return start.Add(time.Duration(number) * time.Minute) }
		for number := range dayCount + 3 {
			activateTime := at(number)
			if number == dayCount+2 {
				// begun before their person became an Owner: started last, and the first of the waiting to go in
				activateTime = at(-1)
			}
			recovery := testOwnerRecovery(memberId, number, activateTime)
			recovery.notice.NeedsSignature = dayCount <= number && number != dayCount+1
			for range 2 {
				oweTestOwnerRecovery(ctx, team.networkId, recovery)
			}
		}
		notices := recoveryCodeNotices(t, ctx, team.networkId, owner.emails[0])
		if len(notices) != dayCount+1 {
			t.Fatalf("%d notices, want the day's %d and one that waits", len(notices), dayCount)
		}
		now := server.NowUtc()
		for number, notice := range notices[:dayCount] {
			if notice.deliverTime == nil || now.Before(*notice.deliverTime) || !notice.ActivateTime.Equal(at(number)) {
				t.Fatalf("notice %d is due %v and says %s", number, notice.deliverTime, notice.templateJson)
			}
		}
		waiting := notices[dayCount]
		if waiting.deliverTime == nil || !waiting.deliverTime.Equal(notices[0].createTime.Add(24*time.Hour)) || !waiting.ActivateTime.Equal(at(-1)) || waiting.NeedsSignature {
			t.Fatalf("the notice that waits is due %v and says %s", waiting.deliverTime, waiting.templateJson)
		}

		other := newKeyNoticeTeam(t, ctx, owner)
		oweTestOwnerRecovery(ctx, other.networkId, testOwnerRecovery(owner.member.MemberId, 1, at(1)))
		if first := recoveryCodeNotices(t, ctx, other.networkId, owner.emails[0]); len(first) != 1 || first[0].deliverTime == nil || server.NowUtc().Before(*first[0].deliverTime) {
			t.Fatalf("another Team's first: %+v", first)
		}
	})
}

// A personal network's owner is owed none, nor is an Owner who signs in with a phone number alone, nor a member the
// Team no longer has; and none of them fails the transaction.
func TestARecoveryCodeNoticeTakesATeamAndAnAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		activateTime := server.NowUtc().Add(72 * time.Hour)
		person := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("personal"))
		phoneOwner := newKeyNoticePerson(t, ctx, "+12025550143")
		team := newKeyNoticeTeam(t, ctx, phoneOwner)
		for name, c := range map[string]struct {
			networkId server.Id
			memberId  server.Id
		}{
			"a personal network":    {person.personalSession.ByJwt.NetworkId, person.userId},
			"an Owner with no mail": {team.networkId, phoneOwner.member.MemberId},
			"nobody's membership":   {team.networkId, server.NewId()},
		} {
			oweTestOwnerRecovery(ctx, c.networkId, testOwnerRecovery(c.memberId, 1, activateTime))
			if count := recoveryCodeNoticeCount(t, ctx, c.networkId); count != 0 {
				t.Errorf("%s is owed %d notices", name, count)
			}
		}
	})
}
