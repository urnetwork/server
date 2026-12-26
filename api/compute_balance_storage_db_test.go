//go:build sidecar_pending

package api

// The storage a plan includes in the balance's answer (DESIGN-COMPUTE §9.10), through the route the API serves, over
// the ledger of the test's own database.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// It comes with the period alone, a network without any has none, and a read of it that fails refuses the whole
// answer, rather than a balance which leaves out what is used before it.
func TestComputeApiBalanceCarriesTheStorageAPlanIncludes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		if !server.SidecarMgC1Linked() {
			t.Fatal("this binary links no MG-C1")
		}
		ctx := context.Background()
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil)}, &core.Grants{Db: true})
		if err != nil {
			t.Fatal(err)
		}
		coretest.SetGlobalEnv(t, env)
		self := newRouteAccessDbFixture(t, ctx)
		var bundle *model.NetworkStorageBundle
		var bundleErr error
		bundleReads := 0
		setComputeApiRead(t, &computeApiStorageBundle, func(_ context.Context, networkId server.Id) (*model.NetworkStorageBundle, error) {
			if networkId != self.networkId {
				t.Errorf("read the storage of %s", networkId)
			}
			bundleReads += 1
			return bundle, bundleErr
		})
		for _, test := range []struct {
			path    string
			bundle  *model.NetworkStorageBundle
			err     error
			status  int
			storage string
			reads   int
		}{
			{path: "/compute/balance", bundle: &model.NetworkStorageBundle{IncludedByteCount: 10}, status: http.StatusOK},
			{path: "/compute/balance?with=period", status: http.StatusOK, reads: 1},
			{path: "/compute/balance?with=period", bundle: &model.NetworkStorageBundle{IncludedByteCount: 10_000_000_000, MonthNanoUsd: 500_000_000},
				status: http.StatusOK, storage: `{"included_byte_count":10000000000,"held_byte_count":0,"month_nano_usd":500000000}`, reads: 1},
			{path: "/compute/balance?with=period", bundle: &model.NetworkStorageBundle{IncludedByteCount: 10_000_000_000, HeldByteCount: 12_000_000_001, MonthNanoUsd: 500_000_000},
				status: http.StatusOK, storage: `{"included_byte_count":10000000000,"held_byte_count":12000000001,"month_nano_usd":500000000}`, reads: 1},
			{path: "/compute/balance?with=period", err: errors.New("did not read"), status: http.StatusServiceUnavailable, reads: 1},
		} {
			bundle, bundleErr, bundleReads = test.bundle, test.err, 0
			r := httptest.NewRequest(http.MethodGet, test.path, nil)
			r.RemoteAddr = "198.51.100.46:4000"
			r.Header.Set("Authorization", self.root())
			w := httptest.NewRecorder()
			self.router.ServeHTTP(w, r)
			answer := map[string]json.RawMessage{}
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != test.status || string(answer["storage"]) != test.storage || bundleReads != test.reads {
				t.Errorf("%s with %+v, %v: %d %s, read %d times", test.path, test.bundle, test.err, w.Code, w.Body.String(), bundleReads)
			}
			if _, available := answer["available_nano_usd"]; available != (test.status == http.StatusOK) {
				t.Errorf("%s with %+v: %s", test.path, test.bundle, w.Body.String())
			}
			if _, period := answer["period"]; period != (test.status == http.StatusOK && test.reads != 0) {
				t.Errorf("%s with %+v: %s", test.path, test.bundle, w.Body.String())
			}
		}
	})
}
