//go:build sidecar_pending

package handlers

// GET /sidecar/limits says whether the network's payments came from outside the EEA and the UK, a yes alone and never a
// country (model/network_billed_region.go).

import (
	"context"
	"net/http"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestSidecarLimitsSaysBilledOutsideAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "limits-"+networkId.String(), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "daemon", "limits")
		bearer := "Bearer " + session.NewByJwt(networkId, userId, "limits", false, false).Client(deviceId, clientId).Testing_Sign()
		for _, c := range []struct {
			country string
			want    bool
		}{{}, {country: "US", want: true}, {country: "DE"}} {
			server.Tx(ctx, func(tx server.PgTx) {
				model.SetNetworkBilledRegionInTx(tx, ctx, networkId, server.NowUtc(), c.country)
			})
			status, limits, fields := testSidecarLimitsCall(t, ctx, bearer)
			connect.AssertEqual(t, status, http.StatusOK)
			connect.AssertEqual(t, limits.BilledOutsideEeaUk, c.want)
			if _, said := fields["billed_outside_eea_uk"]; said != c.want {
				t.Errorf("after a payment from %q the answer has the field: %t", c.country, said)
			}
		}
	})
}
