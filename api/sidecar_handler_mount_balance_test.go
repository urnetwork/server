//go:build sidecar_pending

package api

// GET /compute/balance of a network whose plan was granted to it and that never bought a credit, so that the ledger holds no
// account of it (sidecar_handler_mount.go).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// Its Owner reads an active balance of nothing, with nothing set aside: no error, whose words the storage screen would show
// in place of it. An api that never got its process Env answers internal, and nothing of why.
func TestComputeApiBalanceOfAGrantedPlanWithNoAccount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := t.Context()
		if !server.SidecarMgC1Linked() {
			t.Fatal("the compute ledger's tables are not linked")
		}
		self := newRouteAccessDbFixture(t, ctx)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, 'granted-plan', $4, $5, $6, $4)
			`, self.networkId, int16(sidecarmodel.ComputeTierLevelPro), int16(sidecarmodel.ComputeMarketStripe), now,
				now.Add(30*24*time.Hour), int16(sidecarmodel.ComputeTierStateActive)))
		})
		env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		if err != nil {
			t.Fatal(err)
		}
		previousEnv := operator.GlobalEnv()
		defer operator.SetGlobalEnv(previousEnv)
		read := func(env operator.Env) *httptest.ResponseRecorder {
			operator.SetGlobalEnv(env)
			request := httptest.NewRequest(http.MethodGet, "/compute/balance", nil)
			request.RemoteAddr = "198.51.100.45:4000"
			request.Header.Set("Authorization", self.root())
			response := httptest.NewRecorder()
			self.router.ServeHTTP(response, request)
			return response
		}
		served := read(env)
		balance := &sidecar.ComputeBalance{}
		if err := json.Unmarshal(served.Body.Bytes(), balance); err != nil || served.Code != http.StatusOK {
			t.Fatalf("a granted plan with no account: %d %s, %v", served.Code, served.Body.String(), err)
		}
		if balance.State != sidecar.ComputeAccountStateActive || balance.BalanceNanoUsd != 0 || balance.AvailableNanoUsd != 0 || balance.HeldNanoUsd != 0 ||
			balance.StorageReserve != nil {
			t.Errorf("a granted plan with no account reads %s", served.Body.String())
		}
		without := read(nil)
		if code, _, _ := testComputeApiRefusalOf(t, without); without.Code != http.StatusInternalServerError || code != handler.ComputeApiRefusalInternal {
			t.Errorf("with no Env the balance is %d %s", without.Code, without.Body.String())
		}
	})
}
