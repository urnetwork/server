package work

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The URL lane's census advances the full test's schedule.
func TestUrlProbeCensusAdvancesTheFullTestSchedule(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, ok, err := model.GetProviderFullTestStatus(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ok, false)

		urlProbeFleetRefresh.Lock()
		urlProbeFleetRefresh.last = time.Time{}
		urlProbeFleetRefresh.Unlock()
		refreshProviderUrlProbeFleetMetrics(ctx)

		status, ok, err := model.GetProviderFullTestStatus(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, status.StageName, "offer_24h")
		// no export has published an offer here
		connect.AssertEqual(t, status.Stop, model.ProviderFullTestStopOffer)
	})
}
