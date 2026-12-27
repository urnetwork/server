//go:build sidecar_pending

package connect

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The count of a network's connected sidecar clients is for our own numbers (owner decision 1515): a nomination whose
// count failed connects the device all the same, though the client's mark reads as its resident is built, and leaves
// no resident behind.
func TestExchangeNominatesADeviceWhoseSidecarCountFailed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceSidecarLimits(true)()
		model.Testing_ForgetSidecarClientMarks()
		exchange := testingSidecarAdmissionExchange(t, ctx)
		networkId, clientIds := testingSidecarAdmissionClients(t, ctx, 1)
		failed := 0
		exchange.beforeSidecarCountForTest = func(clientId server.Id) {
			failed += 1
			panic("the count failed")
		}

		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], server.NewId(), nil), true)
		connect.AssertEqual(t, failed, 1)
		resident := exchange.testingResident(clientIds[0])
		if resident == nil || resident.sidecarCountNetworkId == nil || *resident.sidecarCountNetworkId != networkId {
			t.Fatal("the device's resident was not published with its mark read")
		}
		connect.AssertEqual(t, resident.sidecarCountExpiryMs.Load(), int64(0))
	})
}
