//go:build sidecar_pending

package controller

// A new device waits for one of its member's others (DESIGN §5.6; START-2): its first binding prompts the others'
// core topic, whose answer names it to them and to nobody else, until the log admits it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The core answer a session reads and its version.
func readSidecarCoreForTest(t testing.TB, clientSession *session.ClientSession) (*SidecarSyncCoreResult, uint64) {
	t.Helper()
	core, err := SidecarSyncTopic(sidecar.PushTopicCore, "", clientSession)
	if err != nil {
		t.Fatal(err)
	}
	version, err := pushservice.ParseVersion(core.Version)
	if err != nil {
		t.Fatal(err)
	}
	return core, version
}

// An app's sidecar, the marked child of a new device client of root's, bound to new keys.
func newBoundAppSidecarForTest(t testing.TB, ctx context.Context, root *session.ClientSession, label string) (*sidecarBindTestKeys, *session.ClientSession) {
	t.Helper()
	return newJoinedAppSidecarForTest(t, ctx, root, label, nil)
}

// newBoundAppSidecarForTest's sidecar, which joins its team by an invite when join is given.
func newJoinedAppSidecarForTest(t testing.TB, ctx context.Context, root *session.ClientSession, label string, join *SidecarInviteJoinWire) (*sidecarBindTestKeys, *session.ClientSession) {
	t.Helper()
	device, deviceSession := mintAdminRefusedClaimClient(t, ctx, root, &model.AuthNetworkClientArgs{Description: label, DeviceSpec: "synthetic"})
	_, childSession := mintAdminRefusedClaimClient(t, ctx, deviceSession, &model.AuthNetworkClientArgs{
		SourceClientId: device.ClientId, Description: label + " sidecar", DeviceSpec: "synthetic", AdminRefused: true, StrictExp: true,
	})
	keys := newSidecarBindTestKeys(t)
	if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, childSession, 1), InviteJoin: join}, childSession); err != nil {
		t.Fatal(err)
	}
	return keys, childSession
}

// The admitted phone is told of the laptop at its binding and named it, once; the laptop, which the log does not
// admit, is named nothing; and a device that is tagged, ephemeral or signed in by a browser is named to nobody.
func TestSidecarSyncCoreNamesAMembersWaitingDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, root := newAdminRefusedClaimNetwork(t, ctx, "waiting-device", session.ByJwt{})
		userId := root.ByJwt.UserId
		phoneKeys, phoneSession := newBoundAppSidecarForTest(t, ctx, root, "phone")

		world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(userId), sidecar.Id(phoneKeys.sidecarId))
		installTestConfigLogSequencer(t, world.Clock())
		signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
		if _, err := NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{
			SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes,
		}, phoneSession); err != nil {
			t.Fatal(err)
		}
		if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
			t.Fatalf("a lone phone is named %+v", core.MemberDevices)
		}

		before := uint64(server.NowUtc().UnixMicro())
		laptopKeys, laptopSession := newBoundAppSidecarForTest(t, ctx, root, "laptop")
		core, version := readSidecarCoreForTest(t, phoneSession)
		if len(core.MemberDevices) != 1 || core.MemberDevices[0].SidecarId != laptopKeys.sidecarId || core.MemberDevices[0].MemberId != userId {
			t.Fatalf("the phone is named %+v, not the laptop", core.MemberDevices)
		}
		// a client never hinted reads api's clock, a new value each time, so a version that stands is the prompt's
		if _, again := readSidecarCoreForTest(t, phoneSession); version < before || again != version {
			t.Errorf("the laptop's binding prompted no core hint: %d then %d, bound after %d", version, again, before)
		}
		if core, _ := readSidecarCoreForTest(t, laptopSession); 0 < len(core.MemberDevices) {
			t.Errorf("a device the log does not admit is named %+v", core.MemberDevices)
		}

		laptopClientId := *laptopSession.ByJwt.ClientId
		set := func(statement string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, statement, laptopClientId))
			})
		}
		for _, mark := range []string{"tagged", "ephemeral"} {
			set(`UPDATE network_client_owner SET ` + mark + ` = true WHERE client_id = $1`)
			if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
				t.Errorf("a device that is %s is named %+v", mark, core.MemberDevices)
			}
			set(`UPDATE network_client_owner SET ` + mark + ` = false WHERE client_id = $1`)
		}
		// a browser's sign-in mints with no parent and no auth key, `ur login` with an auth key
		set(`UPDATE network_client SET source_client_id = NULL WHERE client_id = $1`)
		if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
			t.Errorf("a browser's sidecar is named %+v", core.MemberDevices)
		}
		set(`UPDATE network_client_owner SET auth_key_id = gen_random_uuid() WHERE client_id = $1`)
		if core, _ := readSidecarCoreForTest(t, phoneSession); len(core.MemberDevices) != 1 {
			t.Errorf("a device enrolled with an auth key is not named: %+v", core.MemberDevices)
		}
	})
}

// A person's session in a team they are a member of, switched to from their own network.
func testTeamSession(t testing.TB, ctx context.Context, personal *session.ClientSession, teamId server.Id) *session.ClientSession {
	t.Helper()
	switched, err := NetworkSwitch(&NetworkSwitchArgs{NetworkId: teamId}, personal)
	if err != nil || switched.Error != nil {
		t.Fatalf("the switch into the team: %v %+v", err, switched)
	}
	byJwt, err := session.ParseByJwt(ctx, switched.ByJwt)
	if err != nil {
		t.Fatal(err)
	}
	return session.Testing_CreateClientSession(ctx, byJwt)
}

// A new member's first device, which joined by an invite, is named with that invite to the team's Owner and prompts
// them, though each member lets in their own (self_admit on), and the Owner's device reads its join as it was posted. A
// new member's device that joined by none is named to nobody else, and so is one of a member the log holds a device of.
func TestSidecarSyncCoreNamesAnInviteesFirstDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		_, _, ownerPersonal := testSwitchPersonalNetwork(t, ctx, "invite-owner")
		teamName := fmt.Sprintf("invite-team-%s", strings.ReplaceAll(server.NewId().String(), "-", "")[24:32])
		created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: teamName}, ownerPersonal)
		if err != nil || created.Error != nil || created.NetworkId == nil {
			t.Fatalf("team-create: %v %+v", err, created)
		}
		teamId := *created.NetworkId
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", teamId))()
		phoneKeys, phoneSession := newBoundAppSidecarForTest(t, ctx, testTeamSession(t, ctx, ownerPersonal, teamId), "phone")
		world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(teamId), sidecar.Id(*created.MemberId), sidecar.Id(phoneKeys.sidecarId))
		installTestConfigLogSequencer(t, world.Clock())
		signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
		base, err := NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{
			SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes,
		}, phoneSession)
		if err != nil {
			t.Fatal(err)
		}
		world.SetTip(&bridge.AuthPin{Version: base.N, Chain: base.Chain})

		_, inviteeId, inviteePersonal := testSwitchPersonalNetwork(t, ctx, "invite-invitee")
		var member *model.NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			member, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: inviteeId, Role: model.NetworkMemberRoleMember})
		})
		if err != nil {
			t.Fatal(err)
		}
		inviteeSession := testTeamSession(t, ctx, inviteePersonal, teamId)

		spareKeys, _ := newBoundAppSidecarForTest(t, ctx, inviteeSession, "spare")
		if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
			t.Fatalf("a member's device that joined by no invite is named to the Owner: %+v", core.MemberDevices)
		}
		join := &SidecarInviteJoinWire{InviteId: server.NewId(), Mac: bytes.Repeat([]byte{7}, sha256.Size)}
		// one person's invite joins no other's device, and an ephemeral client joins by none
		device, deviceSession := mintAdminRefusedClaimClient(t, ctx, inviteeSession, &model.AuthNetworkClientArgs{Description: "early", DeviceSpec: "synthetic"})
		early, earlySession := mintAdminRefusedClaimClient(t, ctx, deviceSession, &model.AuthNetworkClientArgs{
			SourceClientId: device.ClientId, Description: "early sidecar", DeviceSpec: "synthetic", AdminRefused: true, StrictExp: true,
		})
		earlyKeys := newSidecarBindTestKeys(t)
		refuseEarly := func(name string) {
			t.Helper()
			_, err := SidecarBind(&SidecarBindArgs{Binding: earlyKeys.bind(t, earlySession, 1), InviteJoin: join}, earlySession)
			if status, code := sidecarRefusalCode(err); status != 400 || code != "binding_invalid" {
				t.Errorf("%s: %v", name, err)
			}
		}
		refuseEarly("an invite its member did not accept")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET invite_id = $2 WHERE member_id = $1`, member.MemberId, join.InviteId))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET ephemeral = true WHERE client_id = $1`, *early.ClientId))
		})
		refuseEarly("an ephemeral client's join")
		if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
			t.Fatalf("a refused join is named to the Owner: %+v", core.MemberDevices)
		}
		before := uint64(server.NowUtc().UnixMicro())
		laptopKeys, _ := newJoinedAppSidecarForTest(t, ctx, inviteeSession, "laptop", join)
		core, version := readSidecarCoreForTest(t, phoneSession)
		if len(core.MemberDevices) != 1 || core.MemberDevices[0].SidecarId != laptopKeys.sidecarId ||
			core.MemberDevices[0].MemberId != member.MemberId || core.MemberDevices[0].InviteId == nil || *core.MemberDevices[0].InviteId != join.InviteId {
			t.Fatalf("the Owner's phone is named %+v, not the invitee's laptop", core.MemberDevices)
		}
		if _, again := readSidecarCoreForTest(t, phoneSession); version < before || again != version {
			t.Errorf("the laptop's join prompted no core hint: %d then %d, bound after %d", version, again, before)
		}
		identity, err := GetSidecarIdentity(&GetSidecarIdentityArgs{SidecarId: &laptopKeys.sidecarId}, phoneSession)
		if err != nil || identity.InviteJoin == nil || identity.InviteJoin.InviteId != join.InviteId || !bytes.Equal(identity.InviteJoin.Mac, join.Mac) {
			t.Fatalf("the laptop's join as the Owner's phone reads it: %+v %v", identity, err)
		}
		if identity, err := GetSidecarIdentity(&GetSidecarIdentityArgs{SidecarId: &spareKeys.sidecarId}, phoneSession); err != nil || identity.InviteJoin != nil {
			t.Fatalf("a device that joined by no invite: %+v %v", identity, err)
		}

		// the member's spare is let in first, so the laptop is the member's own to let in
		post := func(signedType bridge.SignedType, signed []byte) {
			t.Helper()
			posted, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: signed}, phoneSession)
			if err != nil {
				t.Fatalf("%s: %v", signedType, err)
			}
			world.SetTip(&bridge.AuthPin{Version: posted.N, Chain: posted.Chain})
		}
		post(bridge.SignedType_SIGNED_MEMBER_ADMIT, world.SignAsOwner(bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
			Header: world.Header(), MemberId: sidecar.Id(member.MemberId).Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
		}))
		post(bridge.SignedType_SIGNED_SIDECAR_ADMIT, world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			Header:            world.Header(),
			NetworkId:         sidecar.Id(teamId).Bytes(),
			SidecarId:         sidecar.Id(spareKeys.sidecarId).Bytes(),
			IdentityPublicKey: spareKeys.identityPublicKey(t),
			IdentityAlg:       "mldsa65-ed25519",
			MemberId:          sidecar.Id(member.MemberId).Bytes(),
		}))
		if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
			t.Errorf("another device of a member who has one is named to the Owner: %+v", core.MemberDevices)
		}
	})
}

// A join is refused from a person's own network and with a MAC of another length, and binds nothing.
func TestSidecarBindRefusesAJoinThatIsNoMembers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, _ := newSidecarBindTestClient(t, ctx, "bind-join-personal")
		memberId := server.NewId()
		memberJwt := *clientSession.ByJwt
		memberJwt.MemberId = &memberId
		memberSession := session.Testing_CreateClientSession(ctx, &memberJwt)
		keys := newSidecarBindTestKeys(t)
		for name, refused := range map[string]struct {
			session *session.ClientSession
			mac     []byte
		}{
			"a personal network's": {session: clientSession, mac: bytes.Repeat([]byte{7}, sha256.Size)},
			"a short MAC":          {session: memberSession, mac: bytes.Repeat([]byte{7}, sha256.Size-1)},
		} {
			_, err := SidecarBind(&SidecarBindArgs{
				Binding: keys.bind(t, refused.session, 1), InviteJoin: &SidecarInviteJoinWire{InviteId: server.NewId(), Mac: refused.mac},
			}, refused.session)
			if status, code := sidecarRefusalCode(err); status != 400 || code != "binding_invalid" {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
			t.Fatalf("the client was bound by a refused join: %v", err)
		}
	})
}
