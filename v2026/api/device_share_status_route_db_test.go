package api

// POST /device/share-status names the network that added a shared device. The
// share's source network polls it before it confirms the share; no other
// network is answered, as POST /device/confirm-share already refuses them.

import (
	"net/http"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A network that is neither the share's source nor its guest, holding the
// share code, is answered as for an unknown code and learns no network name,
// while the source still reads the guest's name. Any network credential used
// to read the guest network's name by the code alone.
func TestDeviceShareStatusRefusesANetworkThatIsNotTheSource(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		source := newRouteAccessDbFixture(t, ctx)
		guest := newRouteAccessDbFixture(t, ctx)
		unrelated := newRouteAccessDbFixture(t, ctx)

		clientId, _ := source.mintClient(t, source.root(), nil)
		var share model.DeviceCreateShareCodeResult
		source.call(t, http.MethodPost, "/device/create-share-code", source.root(), map[string]any{"client_id": clientId, "device_name": "shared"}, http.StatusOK, &share)
		if share.Error != nil || share.ShareCode == "" {
			t.Fatalf("create-share-code = %+v", share)
		}
		var added model.DeviceAddResult
		guest.call(t, http.MethodPost, "/device/add", guest.root(), map[string]any{"code": share.ShareCode}, http.StatusOK, &added)
		if added.Error != nil || added.CodeType != model.CodeTypeShare {
			t.Fatalf("device/add = %+v", added)
		}

		var unrelatedStatus model.DeviceShareStatusResult
		unrelated.call(t, http.MethodPost, "/device/share-status", unrelated.root(), map[string]any{"share_code": share.ShareCode}, http.StatusOK, &unrelatedStatus)
		if unrelatedStatus.AssociatedNetworkName != "" || unrelatedStatus.Error == nil || unrelatedStatus.Error.Message != "Invalid share code." {
			t.Fatalf("an unrelated network's share-status = %+v, want the unknown code answer and no network name", unrelatedStatus)
		}

		var sourceStatus model.DeviceShareStatusResult
		source.call(t, http.MethodPost, "/device/share-status", source.root(), map[string]any{"share_code": share.ShareCode}, http.StatusOK, &sourceStatus)
		if sourceStatus.Error != nil || sourceStatus.AssociatedNetworkName != guest.networkName || !sourceStatus.Pending {
			t.Fatalf("the source's share-status = %+v, want pending and the guest network %q", sourceStatus, guest.networkName)
		}
	})
}
