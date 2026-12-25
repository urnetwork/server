package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// `bringyourctl provider inspect` and the exempt-country gauge read the guard
// the score export published (egress_online_success.go). For a fleet the
// guard left out, the inspection names the outlier networks of the
// provider's country beside the country's counts, which include them, and the
// verdict the export decided without them; the gauge lists no exempt
// country.
func TestProviderInspectionNamesTheGuardsOutlierNetworks(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		egressTestCountryFloorOff(t)
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		fleet := onlineOutlierTestConnect(ctx, t, server.NewId(), city, 12, 0)
		for range 4 {
			onlineOutlierTestConnect(ctx, t, server.NewId(), city, 1, 1)
		}
		egressTestPasses(ctx, t)

		inspection := InspectProviderEgress(ctx, fleet[0].clientId)
		connect.AssertEqual(t, inspection.OnlineSuccessBaselineKnown, true)
		connect.AssertEqual(t, inspection.OnlineSuccessCountryExempt, false)
		connect.AssertEqual(t, inspection.OnlineSuccessCountryMeasured, 16)
		connect.AssertEqual(t, inspection.OnlineSuccessCountrySucceeded, 4)
		connect.AssertEqual(t, inspection.OnlineSuccessCountryOutlierNetworks, 1)
		connect.AssertEqual(t, inspection.OnlineSuccessCountryOutlierMeasured, 12)
		connect.AssertEqual(t, inspection.OnlineSuccessCountryOutlierSucceeded, 0)
		connect.AssertEqual(t, inspection.NoUrlSuccess, true)
		connect.AssertEqual(t, inspection.Reason, ProviderExcludedNoSuccess)

		exemptCountries, ok := GetProviderOnlineSuccessExemptCountries(ctx)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, len(exemptCountries), 0)
	})
}
