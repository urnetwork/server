package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The trial's tally in daily partitions (server db_provider_egress_country_trial.go).
// A judgement reads a week and the day in progress, so a day is dropped as soon
// as no judgement can read it.

// The days after today that always have a partition.
const providerEgressCountryTrialAheadDays = 3

func newProviderEgressCountryTrialPartitionFamily() *server.PartitionFamily {
	return &server.PartitionFamily{
		Name:                providerEgressCountryTrialTallyTable,
		Description:         "provider_egress_country_trial_tally, daily by tally_day, kept a week; the registry's retention task drops the days",
		Tables:              []string{providerEgressCountryTrialTallyTable},
		KeyColumn:           "tally_day",
		KeyKind:             server.PartitionKeyTimestamp,
		Granularity:         server.PartitionGranularityDaily,
		AheadRanges:         providerEgressCountryTrialAheadDays,
		Retention:           ProviderEgressCountrySiteWindow,
		ReindexExempt:       true,
		MonitorRunwayRanges: 2,
		// a provider's row of a day is updated by its later checks of that day
		LeafReloptions: []string{"fillfactor=70"},
		// a delayed result keeps the day it was measured on
		CreateFrom: func(ctx context.Context, now time.Time) time.Time {
			return now.Add(-DefaultProviderEgressHealthHistorySettings().MaxIngestAge)
		},
	}
}

var providerEgressCountryTrialPartitionFamily = server.RegisterPartitionFamily(newProviderEgressCountryTrialPartitionFamily())
