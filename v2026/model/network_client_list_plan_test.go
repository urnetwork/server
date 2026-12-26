package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Root cause (Main, 2026-12-13): the client lists' reads were planned with
// parallel workers. A large network's estimates price a one-worker Gather as
// cheapest for the proxies listing (its generic plan on Main is one), so a GET
// /network/proxies call (34 to 48 a second after the 12-12 roll) could launch a
// parallel worker, a share of Main's 50 launches a second, and a list that
// ended before its worker attached logged "could not map dynamic shared memory
// segment". The lists must read with parallel workers off and plan each call,
// so that no session's cached generic plan brings a Gather back.
func TestNetworkClientListsReadWithoutParallelWorkers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userSession := testProFeaturesNetwork(t, ctx, "networklistplan")
		Testing_CreateDevice(ctx, userSession.ByJwt.NetworkId, server.NewId(), server.NewId(), "listed device", "")

		var parallelWorkers string
		var planCacheMode string
		Testing_NetworkClientListSession = func(ctx context.Context, query server.PgCanQuery) {
			result, err := query.Query(ctx, `SELECT current_setting('max_parallel_workers_per_gather'), current_setting('plan_cache_mode')`)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&parallelWorkers, &planCacheMode))
				}
			})
		}
		defer func() {
			Testing_NetworkClientListSession = nil
		}()

		for _, list := range []func(*session.ClientSession) (*NetworkClientsResult, error){GetNetworkProxies, GetNetworkClients} {
			parallelWorkers, planCacheMode = "", ""
			_, err := list(userSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, parallelWorkers, "0")
			connect.AssertEqual(t, planCacheMode, "force_custom_plan")
		}
	})
}
