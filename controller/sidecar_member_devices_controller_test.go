//go:build sidecar_pending

package controller

// A new device waits for one of its member's others (DESIGN §5.6; START-2): its first binding prompts the others'
// core topic, whose answer names it to them and to nobody else, until the log admits it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
	device, deviceSession := mintAdminRefusedClaimClient(t, ctx, root, &model.AuthNetworkClientArgs{Description: label, DeviceSpec: "synthetic"})
	_, childSession := mintAdminRefusedClaimClient(t, ctx, deviceSession, &model.AuthNetworkClientArgs{
		SourceClientId: device.ClientId, Description: label + " sidecar", DeviceSpec: "synthetic", AdminRefused: true, StrictExp: true,
	})
	keys := newSidecarBindTestKeys(t)
	if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, childSession, 1)}, childSession); err != nil {
		t.Fatal(err)
	}
	return keys, childSession
}

// An invite to the team that the member inviterId made and the member acceptId accepted, nil for one still open.
func newInviteForTest(t testing.TB, ctx context.Context, teamId server.Id, inviterId server.Id, acceptId *server.Id) server.Id {
	t.Helper()
	inviteId := server.NewId()
	tokenSha256 := sha256.Sum256(inviteId.Bytes())
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_invite (invite_id, network_id, token_sha256, email, role, expire_time, inviter_member_id, accept_member_id)
				VALUES ($1, $2, $3, '', $4, $5, $6, $7)
			`,
			inviteId, teamId, tokenSha256[:], string(model.NetworkMemberRoleMember), server.NowUtc().Add(7*24*time.Hour), inviterId, acceptId,
		))
	})
	return inviteId
}

// The admitted phone is told of the laptop at its binding and named it, once; the laptop, which the log does not
// admit, is named nothing; and a device that is tagged, ephemeral or signed in by a browser is named to nobody.
func TestSidecarSyncCoreNamesAMembersWaitingDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, root := newAdminRefusedClaimNetwork(t, ctx, "waiting-device", session.ByJwt{})
		holdTestNetworkLog(t, ctx, networkId)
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

		// a person may have only a browser, which came in long ago: it is prompted as the phone was
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET source_client_id = NULL WHERE client_id = $1`, *phoneSession.ByJwt.ClientId))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE sidecar_identity SET create_time = create_time - interval '60 days' WHERE sidecar_id = $1`, phoneKeys.sidecarId))
		})
		before = uint64(server.NowUtc().UnixMicro())
		tabletKeys, _ := newBoundAppSidecarForTest(t, ctx, root, "tablet")
		core, version = readSidecarCoreForTest(t, phoneSession)
		if !slices.ContainsFunc(core.MemberDevices, func(device *SidecarSyncCoreDeviceResult) bool { return device.SidecarId == tabletKeys.sidecarId }) {
			t.Errorf("a browser is named %+v, not the tablet", core.MemberDevices)
		}
		if _, again := readSidecarCoreForTest(t, phoneSession); version < before || again != version {
			t.Errorf("the tablet's binding prompted no browser: %d then %d, bound after %d", version, again, before)
		}
	})
}

// A new device's first binding prompts every device its person may let it in on: a phone that was set up two months ago
// and a browser, neither of which is named as one that waits. A browser's own binding prompts nobody.
func TestANewDevicePromptsItsPersonsOldPhoneAndBrowser(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for name, statement := range map[string]string{
			"a phone set up two months ago": `UPDATE sidecar_identity SET create_time = create_time - interval '60 days' WHERE sidecar_id = $1`,
			// a browser's sign-in mints with no parent and no auth key
			"a browser": `
				UPDATE network_client SET source_client_id = NULL
				WHERE client_id IN (SELECT client_id FROM sidecar_identity_binding WHERE sidecar_id = $1)
			`,
		} {
			networkId, root := newAdminRefusedClaimNetwork(t, ctx, strings.ReplaceAll(name, " ", "-"), session.ByJwt{})
			holdTestNetworkLog(t, ctx, networkId)
			keys, deviceSession := newBoundAppSidecarForTest(t, ctx, root, "device")
			world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(root.ByJwt.UserId), sidecar.Id(keys.sidecarId))
			installTestConfigLogSequencer(t, world.Clock())
			signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
			if _, err := NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{
				SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes,
			}, deviceSession); err != nil {
				t.Fatal(err)
			}
			changed := int64(0)
			server.Tx(ctx, func(tx server.PgTx) {
				changed = server.RaisePgResult(tx.Exec(ctx, statement, keys.sidecarId)).RowsAffected()
			})
			if changed != 1 {
				t.Fatalf("%s: %d rows changed", name, changed)
			}

			before := uint64(server.NowUtc().UnixMicro())
			laptopKeys, _ := newBoundAppSidecarForTest(t, ctx, root, "laptop")
			core, version := readSidecarCoreForTest(t, deviceSession)
			if len(core.MemberDevices) != 1 || core.MemberDevices[0].SidecarId != laptopKeys.sidecarId {
				t.Fatalf("%s is named %+v, not the laptop", name, core.MemberDevices)
			}
			// a client never hinted reads api's clock, a new value each time, so a version that stands is the prompt's
			_, again := readSidecarCoreForTest(t, deviceSession)
			if version < before || again != version {
				t.Errorf("the laptop's binding did not prompt %s: %d then %d, bound after %d", name, version, again, before)
				continue
			}

			_, browserSession := mintAdminRefusedClaimClient(t, ctx, root, &model.AuthNetworkClientArgs{Description: "browser", DeviceSpec: "synthetic", AdminRefused: true, StrictExp: true})
			if _, err := SidecarBind(&SidecarBindArgs{Binding: newSidecarBindTestKeys(t).bind(t, browserSession, 1)}, browserSession); err != nil {
				t.Fatal(err)
			}
			if _, after := readSidecarCoreForTest(t, deviceSession); after != version {
				t.Errorf("a browser's binding prompted %s: %d, then %d", name, version, after)
			}
		}
	})
}

// A prompt reaches a bounded number of devices, and each sign-in of a browser is one: the person's phone is among them
// however many browsers they signed in on since, and of the browsers the newest are.
func TestAPromptReachesThePhoneBeforeTheBrowsers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, root := newAdminRefusedClaimNetwork(t, ctx, "prompted-browsers", session.ByJwt{})
		phoneKeys, _ := newBoundAppSidecarForTest(t, ctx, root, "phone")
		newest := server.Id{}
		for i := range 3 {
			_, browserSession := mintAdminRefusedClaimClient(t, ctx, root, &model.AuthNetworkClientArgs{Description: "browser", DeviceSpec: "synthetic", AdminRefused: true, StrictExp: true})
			keys := newSidecarBindTestKeys(t)
			if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, browserSession, 1)}, browserSession); err != nil {
				t.Fatal(err)
			}
			newest = keys.sidecarId
			// each was set up after the one before it, and all after the phone
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE sidecar_identity SET create_time = create_time + make_interval(mins => $2) WHERE sidecar_id = $1`, keys.sidecarId, i+1))
			})
		}
		settings := model.DefaultSidecarMemberDevicesSettings()
		settings.ReadDeviceCount = 2
		devices, err := model.GetSidecarMemberDevices(ctx, settings, networkId, &model.SidecarMemberDevicesOf{MemberId: root.ByJwt.UserId, Prompted: true}, server.NowUtc())
		if err != nil {
			t.Fatal(err)
		}
		if len(devices) != 2 || devices[0].SidecarId != phoneKeys.sidecarId || devices[1].SidecarId != newest {
			t.Errorf("prompted are %d devices, not the phone %s and the newest browser %s: %+v", len(devices), phoneKeys.sidecarId, newest, devices)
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

// A new member's first device, which asks to join by the invite they accepted, is named with that invite to the team's
// Owner and prompts them, though each member lets in their own (self_admit on), again when the join is sent again, and
// the Owner reads its join as it was posted. So is it to whoever made the invite while their role may invite. A new
// member's device that asks by no invite, or by one its member did not accept, is named to nobody else, and so is one of
// a member the log holds a device of.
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
		payTestTeam(t, ctx, teamId, server.NowUtc())
		holdTestNetworkLog(t, ctx, teamId)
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

		spareKeys, spareSession := newBoundAppSidecarForTest(t, ctx, inviteeSession, "spare")
		if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
			t.Fatalf("a member's device that asks by no invite is named to the Owner: %+v", core.MemberDevices)
		}
		_, inviterId, inviterPersonal := testSwitchPersonalNetwork(t, ctx, "invite-inviter")
		var inviter *model.NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			inviter, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: inviterId, Role: model.NetworkMemberRoleMember})
		})
		if err != nil {
			t.Fatal(err)
		}
		computerKeys, computerSession := newBoundAppSidecarForTest(t, ctx, testTeamSession(t, ctx, inviterPersonal, teamId), "computer")

		mac := bytes.Repeat([]byte{7}, sha256.Size)
		join := func(inviteId server.Id, keys *sidecarBindTestKeys, deviceSession *session.ClientSession) error {
			_, err := NetworkMemberInviteJoin(&model.NetworkMemberInviteJoinArgs{InviteId: inviteId, SidecarId: keys.sidecarId, Mac: mac}, deviceSession)
			return err
		}
		inviteId := newInviteForTest(t, ctx, teamId, inviter.MemberId, &member.MemberId)
		// one person's invite joins no other's device, and an ephemeral client joins by none
		for name, foreignId := range map[string]server.Id{
			"an invite nobody made":    server.NewId(),
			"an invite still open":     newInviteForTest(t, ctx, teamId, *created.MemberId, nil),
			"an invite another took":   newInviteForTest(t, ctx, teamId, *created.MemberId, &inviter.MemberId),
			"another network's invite": newInviteForTest(t, ctx, server.NewId(), *created.MemberId, &member.MemberId),
		} {
			if err := join(foreignId, spareKeys, spareSession); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
				t.Errorf("%s is named to the Owner: %+v", name, core.MemberDevices)
			}
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_invite_join WHERE sidecar_id = $1`, spareKeys.sidecarId))
		})
		laptopKeys, laptopSession := newBoundAppSidecarForTest(t, ctx, inviteeSession, "laptop")
		setEphemeral := func(ephemeral bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET ephemeral = $2 WHERE client_id = $1`, *laptopSession.ByJwt.ClientId, ephemeral))
			})
		}
		setEphemeral(true)
		if err := join(inviteId, laptopKeys, laptopSession); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Errorf("an ephemeral client's join: %v", err)
		}
		setEphemeral(false)
		if core, _ := readSidecarCoreForTest(t, phoneSession); 0 < len(core.MemberDevices) {
			t.Fatalf("a refused join is named to the Owner: %+v", core.MemberDevices)
		}

		requireNamed := func(name string, clientSession *session.ClientSession) (version uint64) {
			t.Helper()
			core, version := readSidecarCoreForTest(t, clientSession)
			if len(core.MemberDevices) != 1 || core.MemberDevices[0].SidecarId != laptopKeys.sidecarId ||
				core.MemberDevices[0].MemberId != member.MemberId || core.MemberDevices[0].InviteId == nil || *core.MemberDevices[0].InviteId != inviteId {
				t.Fatalf("%s is named %+v, not the invitee's laptop", name, core.MemberDevices)
			}
			return version
		}
		// the second post is one sent again after a lost answer
		last := uint64(0)
		for _, name := range []string{"the join", "the join sent again"} {
			before := uint64(server.NowUtc().UnixMicro())
			if err := join(inviteId, laptopKeys, laptopSession); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			version := requireNamed("the Owner's phone", phoneSession)
			if _, again := readSidecarCoreForTest(t, phoneSession); version < before || again != version || version <= last {
				t.Errorf("%s prompted no core hint: %d then %d, posted after %d", name, version, again, before)
			}
			last = version
		}
		joins, err := model.GetNetworkMemberInviteJoins(&model.GetNetworkMemberInviteJoinsArgs{}, testTeamSession(t, ctx, ownerPersonal, teamId))
		if err != nil || len(joins.UnverifiedJoins) != 1 || joins.UnverifiedJoins[0].SidecarId != laptopKeys.sidecarId ||
			joins.UnverifiedJoins[0].InviteId != inviteId || !bytes.Equal(joins.UnverifiedJoins[0].Mac, mac) {
			t.Fatalf("the laptop's join as the Owner reads it: %+v %v", joins, err)
		}

		post := func(signedType bridge.SignedType, signed []byte) {
			t.Helper()
			posted, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: signed}, phoneSession)
			if err != nil {
				t.Fatalf("%s: %v", signedType, err)
			}
			world.SetTip(&bridge.AuthPin{Version: posted.N, Chain: posted.Chain})
		}

		// the inviter's own computer, once the log admits it, is named the laptop while they may invite, and prompted
		post(bridge.SignedType_SIGNED_MEMBER_ADMIT, world.SignAsOwner(bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
			Header: world.Header(), MemberId: sidecar.Id(inviter.MemberId).Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
		}))
		post(bridge.SignedType_SIGNED_SIDECAR_ADMIT, world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			Header:            world.Header(),
			NetworkId:         sidecar.Id(teamId).Bytes(),
			SidecarId:         sidecar.Id(computerKeys.sidecarId).Bytes(),
			IdentityPublicKey: computerKeys.identityPublicKey(t),
			IdentityAlg:       "mldsa65-ed25519",
			MemberId:          sidecar.Id(inviter.MemberId).Bytes(),
		}))
		if core, _ := readSidecarCoreForTest(t, computerSession); 0 < len(core.MemberDevices) {
			t.Errorf("a member who may not invite is named %+v", core.MemberDevices)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET rights = $2 WHERE member_id = $1`,
				inviter.MemberId, int64(sidecar.MemberRightRead|sidecar.MemberRightPeople)))
		})
		before := uint64(server.NowUtc().UnixMicro())
		if err := join(inviteId, laptopKeys, laptopSession); err != nil {
			t.Fatal(err)
		}
		version := requireNamed("the inviter's computer", computerSession)
		if _, again := readSidecarCoreForTest(t, computerSession); version < before || again != version {
			t.Errorf("the join prompted no core hint at the inviter's: %d then %d, posted after %d", version, again, before)
		}

		// the member's spare is let in first, so the laptop is the member's own to let in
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

// A join is refused from a person's own network and with a MAC of another length, and the binding stands as it was.
func TestAJoinThatIsNoMembersIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, _ := newSidecarBindTestClient(t, ctx, "bind-join-personal")
		memberId := server.NewId()
		memberJwt := *clientSession.ByJwt
		memberJwt.MemberId = &memberId
		memberSession := session.Testing_CreateClientSession(ctx, &memberJwt)
		keys := newSidecarBindTestKeys(t)
		binding := keys.bind(t, clientSession, 1)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: binding}, clientSession); err != nil {
			t.Fatal(err)
		}
		for name, refused := range map[string]struct {
			session *session.ClientSession
			mac     []byte
			status  string
		}{
			"a personal network's":  {session: clientSession, mac: bytes.Repeat([]byte{7}, sha256.Size), status: "403 "},
			"one of no such member": {session: memberSession, mac: bytes.Repeat([]byte{7}, sha256.Size), status: "403 "},
			"a short MAC":           {session: memberSession, mac: bytes.Repeat([]byte{7}, sha256.Size-1), status: "400 "},
		} {
			_, err := NetworkMemberInviteJoin(&model.NetworkMemberInviteJoinArgs{InviteId: server.NewId(), SidecarId: keys.sidecarId, Mac: refused.mac}, refused.session)
			if err == nil || !strings.HasPrefix(err.Error(), refused.status) {
				t.Errorf("%s: %v, want %s", name, err, refused.status)
			}
		}
		if bound, err := SidecarBind(&SidecarBindArgs{Binding: binding}, clientSession); err != nil || bound.Generation != 1 {
			t.Fatalf("the binding after the refused joins: %+v %v", bound, err)
		}
	})
}
