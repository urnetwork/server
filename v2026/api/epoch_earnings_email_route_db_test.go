package api

// The epoch earnings email switch through the routes the API serves, against
// the database (controller/epoch_earnings_email_setting.go). The test decodes
// the wire answers itself, as an app does.

import (
	"context"
	"net/http"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The earnings email setting as the routes answer it.
type epochEarningsEmailRouteSetting struct {
	EmailLogin         bool `json:"email_login"`
	EpochEarningsEmail bool `json:"epoch_earnings_email"`
	Error              *struct {
		Code string `json:"code"`
	} `json:"error"`
}

// The root cause: an address that stopped the earnings email with its
// one-click link had no way back in but support. With the opt-out the send
// checks recorded, POST /preferences/set-epoch-earnings-email with the
// network's sign-in token turns the earnings email back on and removes the
// opt-out, so the next earnings email is sent; GET
// /preferences/epoch-earnings-email reads it, with a client token too, as
// GET /preferences does; and an API key turns it off again.
func TestEpochEarningsEmailRoutesTurnTheEarningsEmailBackOn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		userAuth, ok := model.GetNetworkEmailLogin(ctx, self.networkId)
		if !ok {
			t.Fatal("the fixture network has no email login")
		}
		const stream = "epoch_earnings"
		// what the earnings email's one-click link records
		model.AddEmailUnsubscribe(ctx, userAuth, stream, server.NowUtc())

		var on epochEarningsEmailRouteSetting
		self.call(t, http.MethodPost, "/preferences/set-epoch-earnings-email", self.root(), map[string]any{"epoch_earnings_email": true}, http.StatusOK, &on)
		if on.Error != nil || !on.EmailLogin || !on.EpochEarningsEmail {
			t.Fatalf("turning the earnings email on = %+v", on)
		}
		if model.HasEmailUnsubscribe(ctx, userAuth, stream) {
			t.Fatal("the opt-out the earnings email's send checks is still recorded")
		}

		_, clientToken := self.mintClient(t, self.root(), nil)
		var read epochEarningsEmailRouteSetting
		self.call(t, http.MethodGet, "/preferences/epoch-earnings-email", "Bearer "+clientToken, nil, http.StatusOK, &read)
		if !read.EmailLogin || !read.EpochEarningsEmail {
			t.Fatalf("the setting read with a client token = %+v", read)
		}

		var off epochEarningsEmailRouteSetting
		self.call(t, http.MethodPost, "/preferences/set-epoch-earnings-email", self.key(), map[string]any{"epoch_earnings_email": false}, http.StatusOK, &off)
		if off.Error != nil || !off.EmailLogin || off.EpochEarningsEmail {
			t.Fatalf("turning the earnings email off = %+v", off)
		}
		if !model.HasEmailUnsubscribe(ctx, userAuth, stream) {
			t.Fatal("turning the earnings email off recorded no opt-out")
		}
		self.call(t, http.MethodGet, "/preferences/epoch-earnings-email", self.root(), nil, http.StatusOK, &read)
		if !read.EmailLogin || read.EpochEarningsEmail {
			t.Fatalf("the setting after turning it off = %+v", read)
		}
	})
}
