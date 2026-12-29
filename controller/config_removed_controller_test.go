//go:build sidecar_pending

package controller

// The refusal of a removed device's read of the log (§5.6, §7.10; D-CORE-29), over HTTP with its own credential: 401
// with the one signed entry that removed it, and nothing else of the log; every other refusal stays as plain as it was.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// A removed device reads the signed entry that removed it, whichever way it was removed, and nothing past it.
func TestARemovedDevicesRefusalNamesItsSignedRemovalAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, root := newAdminRefusedClaimNetwork(t, ctx, "config-removed", session.ByJwt{})
		holdTestNetworkLog(t, ctx, networkId)
		mint := func(label string) (string, *session.ClientSession) {
			result, clientSession := mintAdminRefusedClaimClient(t, ctx, root, &model.AuthNetworkClientArgs{
				Description: label, DeviceSpec: "synthetic", AdminRefused: true, StrictExp: true,
			})
			return *result.ByClientJwt, clientSession
		}
		bound := func(label string) (string, *session.ClientSession, *sidecarBindTestKeys) {
			byJwt, clientSession := mint(label)
			keys := newSidecarBindTestKeys(t)
			if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
				t.Fatal(err)
			}
			return byJwt, clientSession, keys
		}
		ownerJwt, ownerSession, ownerKeys := bound("laptop")
		phoneJwt, _, phoneKeys := bound("phone")
		tabletJwt, tabletSession, tabletKeys := bound("old tablet")
		unboundJwt, unboundSession := mint("tablet")

		blobs := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
		cluster, err := blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(root.ByJwt.UserId), sidecar.Id(ownerKeys.sidecarId))
		settings := model.DefaultConfigLogSettings()
		settings.Clock = world.Clock()
		sequencer := model.NewConfigLogSequencer(cluster, settings, nil)
		model.SetConfigLogSequencer(sequencer)
		t.Cleanup(func() { model.SetConfigLogSequencer(nil) })
		t.Cleanup(model.InstallSidecarRevStore(model.NewSidecarRevStore(cluster, nil, nil)))
		signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
		base, err := NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes}, ownerSession)
		if err != nil {
			t.Fatal(err)
		}
		world.SetTip(&bridge.AuthPin{Version: base.N, Chain: base.Chain})
		post := func(signed []byte) uint64 {
			t.Helper()
			tip, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: signed}, ownerSession)
			if err != nil {
				t.Fatal(err)
			}
			world.SetTip(&bridge.AuthPin{Version: tip.N, Chain: tip.Chain})
			return tip.N
		}
		for _, keys := range []*sidecarBindTestKeys{phoneKeys, tabletKeys} {
			post(world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
				Header: world.Header(), NetworkId: sidecar.Id(networkId).Bytes(), SidecarId: sidecar.Id(keys.sidecarId).Bytes(),
				IdentityPublicKey: keys.identityPublicKey(t), IdentityAlg: "mldsa65-ed25519", MemberId: sidecar.Id(root.ByJwt.UserId).Bytes(),
			}))
		}

		read := func(byJwt string) (int, map[string]json.RawMessage) {
			t.Helper()
			request := httptest.NewRequest(http.MethodGet, "/network/config/projection?after=0", nil)
			request.Header.Set("Authorization", "Bearer "+byJwt)
			recorder := httptest.NewRecorder()
			router.WrapRequireClientOrRefuse(func(clientSession *session.ClientSession) (*NetworkConfigProjectionResult, error) {
				return NetworkConfigProjection(&NetworkConfigProjectionArgs{}, clientSession)
			}, NetworkConfigRefusal, recorder, request)
			body := map[string]json.RawMessage{}
			json.Unmarshal(recorder.Body.Bytes(), &body)
			return recorder.Code, body
		}
		plain := func(what string, byJwt string) {
			t.Helper()
			if status, body := read(byJwt); status != http.StatusUnauthorized || len(body["revocation"]) != 0 || len(body["entries"]) != 0 {
				t.Errorf("%s: HTTP %d with %d fields", what, status, len(body))
			}
		}
		if status, body := read(phoneJwt); status != http.StatusOK || len(body["entries"]) == 0 {
			t.Fatalf("the admitted phone's read: HTTP %d", status)
		}

		revokedAt := post(world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			Header: world.Header(), SidecarId: sidecar.Id(phoneKeys.sidecarId).Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST,
		}))
		if _, err := model.ApplyConfigLogEffects(ctx, sequencer, networkId, model.DefaultConfigLogEffectsSettings()); err != nil {
			t.Fatal(err)
		}
		// one more entry, which the removed phone may never read
		post(world.MemberAdmit())

		// the refusal carries the entry at position, as the log holds it, and nothing else
		named := func(what string, byJwt string, position uint64) {
			t.Helper()
			status, body := read(byJwt)
			if status != http.StatusUnauthorized || len(body) != 3 {
				t.Fatalf("%s: HTTP %d with %d fields", what, status, len(body))
			}
			var code string
			var entryBytes []byte
			if err := json.Unmarshal(body["code"], &code); err != nil || code != "sidecar_revoked" {
				t.Errorf("%s: the refusal's code: %q, %v", what, code, err)
			}
			if err := json.Unmarshal(body["revocation"], &entryBytes); err != nil {
				t.Fatal(err)
			}
			entry := &bridge.AuthEntry{}
			if err := proto.Unmarshal(entryBytes, entry); err != nil || entry.GetN() != position {
				t.Fatalf("%s: the refusal carries entry %d, not the removal at %d: %v", what, entry.GetN(), position, err)
			}
			held, err := NetworkConfigProjection(&NetworkConfigProjectionArgs{After: position - 1}, ownerSession)
			if err != nil || string(held.Entries[0]) != string(entryBytes) {
				t.Fatalf("%s: the refusal's entry is not the log's own bytes: %v", what, err)
			}
		}
		named("the removed phone's read", phoneJwt, revokedAt)
		if status, _ := read(ownerJwt); status != http.StatusOK {
			t.Errorf("the laptop that stays: HTTP %d", status)
		}

		// a member's removal ends their clients before an admin's device signs it (§7.10): the refusal names nothing until the
		// log holds the signature, and names it from then on, before its effects ran
		if result, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: *tabletSession.ByJwt.ClientId}, root); err != nil || result.Error != nil {
			t.Fatalf("ending the tablet's client: %v %+v", err, result)
		}
		plain("a refused tablet whose removal nobody signed yet", tabletJwt)
		tabletRevokedAt := post(world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			Header: world.Header(), SidecarId: sidecar.Id(tabletKeys.sidecarId).Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST,
		}))
		if identity := model.GetSidecarIdentityByClient(ctx, networkId, *tabletSession.ByJwt.ClientId); identity == nil || identity.Status == model.SidecarIdentityStatusRevoked {
			t.Fatalf("the removal's effects ran already: %+v", identity)
		}
		named("the tablet's read once its removal is signed", tabletJwt, tabletRevokedAt)

		if result, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: *unboundSession.ByJwt.ClientId}, root); err != nil || result.Error != nil {
			t.Fatalf("removing a client no sidecar binds: %v %+v", err, result)
		}
		plain("a removed client no sidecar binds", unboundJwt)
		plain("a credential api never signed", phoneJwt+"x")
	})
}
