package work

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The regular task that sets the real country of the live connections whose providers'
// confirmed pings name another one than the connection's, and clears it where none does
// (owner decisions 2026-12-30; model/provider_real_country.go). A run writes only what
// differs.

const (
	// from the end of one run to the next: well under the rollup's period, so what a run
	// sets is listed with the next one
	providerRealCountryInterval = 10 * time.Minute
	providerRealCountryMaxTime  = 5 * time.Minute
)

var providerRealCountryProviders = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_provider_real_country_providers",
	Help: "Connected providers whose confirmed pings place them in another country than the one their address is listed in, and which are listed there, as this process's last run found them",
})

var providerRealCountryChangesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_provider_real_country_changes_total",
	Help: "Providers whose real country a run changed: set to a country, or cleared",
}, []string{"change"})

var providerRealCountryLastRunTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_provider_real_country_last_run_timestamp_seconds",
	Help: "When this process last finished a run of the real country task",
})

func init() {
	prometheus.MustRegister(
		providerRealCountryProviders,
		providerRealCountryChangesTotal,
		providerRealCountryLastRunTimestamp,
	)
	for _, change := range []string{"set", "cleared"} {
		providerRealCountryChangesTotal.WithLabelValues(change)
	}
}

type SetProviderRealCountriesArgs struct{}

type SetProviderRealCountriesResult struct{}

// Schedules a run now, coalescing with a pending one.
func ScheduleSetProviderRealCountries(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleSetProviderRealCountriesAt(clientSession, tx, server.NowUtc())
}

func scheduleSetProviderRealCountriesAt(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		SetProviderRealCountries,
		&SetProviderRealCountriesArgs{},
		clientSession,
		task.RunOnce("set_provider_real_countries"),
		task.RunAt(runAt),
		task.MaxTime(providerRealCountryMaxTime),
	)
}

func SetProviderRealCountries(
	args *SetProviderRealCountriesArgs,
	clientSession *session.ClientSession,
) (*SetProviderRealCountriesResult, error) {
	changes := model.SetProviderRealCountries(clientSession.Ctx)
	providerRealCountryProviders.Set(float64(changes.Located))
	providerRealCountryChangesTotal.WithLabelValues("set").Add(float64(changes.Set))
	providerRealCountryChangesTotal.WithLabelValues("cleared").Add(float64(changes.Cleared))
	providerRealCountryLastRunTimestamp.SetToCurrentTime()
	glog.Infof("[prc]real country: %d providers have one; %d set and %d cleared in this run\n", changes.Located, changes.Set, changes.Cleared)
	return &SetProviderRealCountriesResult{}, nil
}

func SetProviderRealCountriesPost(
	args *SetProviderRealCountriesArgs,
	result *SetProviderRealCountriesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleSetProviderRealCountriesAt(clientSession, tx, server.NowUtc().Add(providerRealCountryInterval))
	return nil
}
