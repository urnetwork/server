package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The root cause: removing the association of a confirmed adoption deleted the
// adoption's row, the only record of where the device's client comes from,
// while the client stayed on the network. Its token then passed for one of the
// network's own app. The record now outlives the association
// (device_adopt_lineage.go): the owner's removal is answered as before, and the
// device, which holds its own code and secret, cannot remove the record either.
func TestRemovingAConfirmedAdoptionsAssociationKeepsItsRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearDeviceAdoptLineageCache()
		owner, _, _ := testingAdoptNetwork(ctx, "a")
		noAuth := session.Testing_CreateClientSession(ctx, nil)

		created, err := DeviceCreateAdoptCode(&DeviceCreateAdoptCodeArgs{DeviceName: "d", DeviceSpec: "s"}, noAuth)
		connect.AssertEqual(t, err, nil)
		added, err := DeviceAdd(&DeviceAddArgs{Code: created.AdoptCode}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, added.Error, nil)
		confirmed, err := DeviceConfirmAdopt(&DeviceConfirmAdoptArgs{
			AdoptCode:             created.AdoptCode,
			AdoptSecret:           created.AdoptSecret,
			AssociatedNetworkName: "a",
		}, noAuth)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, confirmed.Error, nil)
		adopted, err := session.ParseByJwtUnverified(ctx, confirmed.ByClientJwt)
		connect.AssertEqual(t, err, nil)

		// as an api process with nothing cached decides
		requireAdopted := func(when string) {
			t.Helper()
			Testing_ClearDeviceAdoptLineageCache()
			if !ClientDescendsFromAdoption(ctx, adopted) {
				t.Fatalf("%s, the adopted device's client no longer counts as adopted", when)
			}
		}
		requireAdopted("after the adoption")

		byDevice, err := DeviceRemoveAdoptCode(&DeviceRemoveAdoptCodeArgs{
			AdoptCode:   created.AdoptCode,
			AdoptSecret: created.AdoptSecret,
		}, noAuth)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, byDevice.Error, nil)
		requireAdopted("after the device removed its own code")

		byOwner, err := DeviceRemoveAssociation(&DeviceRemoveAssociationArgs{Code: created.AdoptCode}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, byOwner.Error, nil)
		requireAdopted("after the owner removed the association")
	})
}
