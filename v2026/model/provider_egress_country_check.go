// The server's side of a turn's country check (egresshealth
// url_country_check.go) runs in steps apart from the counted check it rides on:
// a turn is claimed, served, judged and stored exactly as without one. A step
// has a bound, and one that fails or runs out costs a country check at most. It
// is counted here, and never raised.
package model

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

type ProviderEgressCountryCheckSettings struct {
	// The longest one step may hold the request it belongs to.
	StepTimeout time.Duration
	// A turn this soon after a failed measured load of its provider is a repeat
	// (provider_url_probe_country_check_turns.go). Above the failure interval
	// with its jitter, and below the success interval with its own, so an
	// ordinary turn after a failure is none.
	RepeatAge time.Duration
}

func DefaultProviderEgressCountryCheckSettings() *ProviderEgressCountryCheckSettings {
	return &ProviderEgressCountryCheckSettings{
		StepTimeout: 2 * time.Second,
		RepeatAge:   15 * time.Minute,
	}
}

// The steps, as the counter labels them.
const (
	// reading which country sites are scored: the pool is served without any
	// country site, and claims mark no turn
	ProviderEgressCountryCheckStepStates = "states"
	// deciding which claimed turns may make a check: none does
	ProviderEgressCountryCheckStepTurns = "turns"
	// taking a submitted check: the turn is stored without it
	ProviderEgressCountryCheckStepSubmitted = "submitted"
	// placing a submitted check and its later legs: it is stored with its turn
	// and tallied for no site
	ProviderEgressCountryCheckStepPlace = "place"
	// storing its certificates and its pair: both are lost
	ProviderEgressCountryCheckStepPair = "pair"
)

var providerEgressCountryCheckStepFailuresTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Name:      "egress_country_check_step_failures_total",
	Help:      "Steps of the country checks beside URL turns that failed or ran out of time, by step: states (which country sites are scored was not read; the pool is served without country sites, or no turn is marked), turns (claimed turns not marked), submitted (a check a prober sent was not valid; its turn is stored without it), place (a check was not placed; it is stored and not tallied), pair (its certificates and its pair were not stored). None changes a provider's counted check",
}, []string{"step"})

func init() {
	for _, step := range []string{
		ProviderEgressCountryCheckStepStates, ProviderEgressCountryCheckStepTurns, ProviderEgressCountryCheckStepSubmitted,
		ProviderEgressCountryCheckStepPlace, ProviderEgressCountryCheckStepPair,
	} {
		providerEgressCountryCheckStepFailuresTotal.WithLabelValues(step)
	}
	prometheus.MustRegister(providerEgressCountryCheckStepFailuresTotal)
}

// The failures counted for step, for a test of the controller.
func Testing_ProviderEgressCountryCheckStepFailures(step string) prometheus.Counter {
	return providerEgressCountryCheckStepFailuresTotal.WithLabelValues(step)
}

// Counts and logs a step that failed.
func RecordProviderEgressCountryCheckStepFailure(step string, err error) {
	providerEgressCountryCheckStepFailuresTotal.WithLabelValues(step).Inc()
	glog.Warningf("[egress]country check step %s failed: %s\n", step, err)
}

// Runs one step within its bound, and reports whether it ended. do must leave
// nothing half done that the caller reads when it did not.
func RunProviderEgressCountryCheckStep(ctx context.Context, step string, settings *ProviderEgressCountryCheckSettings, do func(ctx context.Context)) bool {
	stepCtx, cancel := context.WithTimeout(ctx, settings.StepTimeout)
	defer cancel()
	ended := true
	server.HandleError(func() {
		do(stepCtx)
	}, func(err error) {
		ended = false
		RecordProviderEgressCountryCheckStepFailure(step, err)
	})
	return ended
}
