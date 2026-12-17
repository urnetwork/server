package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The residential lock over http with real credentials, through the router
// the api serves: a find-providers2 request with exit_class is answered for
// the network its credential names (api/handlers serveFindProviders2). A Pro
// network's API key and root token are admitted: no refusal, and a list of the
// providers the lock admits, empty in the test env. A request without a
// credential, and a network not on Pro, are refused with a 200 that carries
// error.upgrade_required and no providers.
func TestFindProviders2ExitClassAnswersTheCredentialsNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		pro := newRouteAccessDbFixture(t, ctx)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddProTransferBalanceInTx(tx, ctx, pro.networkId, model.ByteCount(1024*1024), now, now.Add(24*time.Hour)))
		})
		free := newRouteAccessDbFixture(t, ctx)

		find := func(f *routeAccessDbFixture, authorization string) *model.FindProviders2Result {
			var result model.FindProviders2Result
			f.call(
				t,
				http.MethodPost,
				"/network/find-providers2",
				authorization,
				map[string]any{
					"specs":      []map[string]any{{"best_available": true}},
					"count":      1,
					"exit_class": model.ExitClassResidential,
				},
				http.StatusOK,
				&result,
			)
			return &result
		}

		for _, authorization := range []string{pro.key(), pro.root()} {
			if result := find(pro, authorization); result.Error != nil {
				t.Fatalf("a Pro network's credential was refused: %+v", result.Error)
			}
		}
		for _, authorization := range []string{"", free.key(), free.root()} {
			result := find(free, authorization)
			if result.Error == nil || !result.Error.UpgradeRequired {
				t.Fatalf("a caller without UR Pro was not refused with upgrade_required: %+v", result)
			}
			if result.Providers == nil || len(result.Providers) != 0 {
				t.Fatalf("a refusal carries providers: %+v", result.Providers)
			}
		}
	})
}
