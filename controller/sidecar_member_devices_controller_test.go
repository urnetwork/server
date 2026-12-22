//go:build sidecar_pending

package controller

// A new device waits for one of its member's others (DESIGN §5.6; START-2): its first binding prompts the others'
// core topic, whose answer names it to them and to nobody else, until the log admits it.

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar"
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
