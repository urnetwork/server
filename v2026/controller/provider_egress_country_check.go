package controller

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The country checks as the operator API serves them (model/
// provider_egress_country_check.go): which sites a pool names for them, which
// claimed turns may make one, and what a submitted one becomes. The catalog's
// settings.country_checks turns all of it on and off.

// Reads which country sites the refresh graduated into scoring; ok is false when
// that was not read in time.
func readScoredProviderEgressCountrySites(ctx context.Context) (scored map[model.ProviderEgressCountrySiteKey]bool, ok bool) {
	ok = model.RunProviderEgressCountryCheckStep(ctx, model.ProviderEgressCountryCheckStepStates, model.DefaultProviderEgressCountryCheckSettings(), func(ctx context.Context) {
		read := map[model.ProviderEgressCountrySiteKey]bool{}
		for key, state := range model.GetProviderEgressCountrySites(ctx) {
			if state.Scored {
				read[key] = true
			}
		}
		scored = read
	})
	return scored, ok
}

// Leaves the catalog's country sites in the pool about to be served only when it
// is known which of them are scored: unknown, a site on trial could be drawn in
// place of a general destination. Every turn draws a general one then.
func (self *ProviderEgressSites) loadScoredCountrySites(ctx context.Context) {
	if len(self.Countries) == 0 {
		return
	}
	scored, ok := readScoredProviderEgressCountrySites(ctx)
	if !ok {
		self.Countries = map[string][]egresshealth.Destination{}
		return
	}
	self.scoredCountrySites = scored
}

// How long a process keeps which countries have a site on trial. The refresh
// changes it once a day.
const providerEgressTrialCountriesAge = time.Minute

// The countries whose list has a site on trial, for the claims this process
// answers.
type providerEgressTrialCountriesCache struct {
	stateLock sync.Mutex
	// the catalog version they were read for, and when
	sources   *providerEgressUrlSources
	readTime  time.Time
	countries map[string]bool
}

var providerEgressTrialCountries providerEgressTrialCountriesCache

// None while country checks are off, the catalog cannot be read or the sites'
// states cannot, and for a claim that meets another one's read: a claim never
// waits for a second one.
func (self *providerEgressTrialCountriesCache) get(ctx context.Context, now time.Time) map[string]bool {
	sources := getProviderEgressUrlSources(ctx)
	if sources == nil || !sources.countryChecks || len(sources.countrySites) == 0 || !self.stateLock.TryLock() {
		return nil
	}
	defer self.stateLock.Unlock()
	if age := now.Sub(self.readTime); self.sources == sources && 0 <= age && age < providerEgressTrialCountriesAge {
		return self.countries
	}
	self.sources, self.readTime, self.countries = sources, now, nil
	if scored, ok := readScoredProviderEgressCountrySites(ctx); ok {
		countries := map[string]bool{}
		for name, countryCodes := range sources.countrySites {
			for _, countryCode := range countryCodes {
				if !scored[model.ProviderEgressCountrySiteKey{Name: name, CountryCode: countryCode}] {
					countries[countryCode] = true
				}
			}
		}
		self.countries = countries
	}
	return self.countries
}

// Marks which turns of a finished claim may make a country check. The claim is
// complete before it, and is served whatever becomes of it, within one step's
// bound.
func markProviderUrlProbeCountryCheckTurns(ctx context.Context, now time.Time, providers []model.ProviderUrlProbeDue) {
	settings := model.DefaultProviderEgressCountryCheckSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.StepTimeout)
	defer cancel()
	model.MarkProviderUrlProbeCountryCheckTurns(ctx, now, providers, providerEgressTrialCountries.get(ctx, now), settings)
}

// The submitted run with its country check only when this server wants it and it
// is valid. A check is made beside a turn and must not cost it its outcome, so
// one that is not is taken out rather than refused with the run. args is unchanged.
func (self *SubmitProviderEgressHealthArgs) withValidCountryCheck(sources *providerEgressUrlSources) *SubmitProviderEgressHealthArgs {
	if !self.UrlProbeEvidence.HasCountryCheck() {
		return self
	}
	if sources != nil && sources.countryChecks {
		err := self.UrlProbeEvidence.ValidateCountryCheck(self.TotalCount)
		if err == nil {
			return self
		}
		model.RecordProviderEgressCountryCheckStepFailure(model.ProviderEgressCountryCheckStepSubmitted, err)
	}
	args := *self
	args.UrlProbeEvidence = self.UrlProbeEvidence.WithoutCountryCheck()
	return &args
}

// The outcome with its country check placed: the country whose list the site is
// on, and its later legs judged by place. A site this host's catalog lists for no
// country is left, and tallied for none. health is unchanged.
func placeProviderEgressCountryCheck(ctx context.Context, health *model.ProviderEgressHealth, sources *providerEgressUrlSources) *model.ProviderEgressHealth {
	if !health.UrlProbeEvidence.HasCountryCheck() {
		return health
	}
	placed := health
	model.RunProviderEgressCountryCheckStep(ctx, model.ProviderEgressCountryCheckStepPlace, model.DefaultProviderEgressCountryCheckSettings(), func(ctx context.Context) {
		source, countryCodes := sources.of(health.UrlProbeEvidence.CountryCheck.Evidence.Destination)
		if source != model.ProviderEgressUrlSourceCountry {
			return
		}
		inCountry := *health
		inCountry.CountryCheckCountryCode = providerEgressUrlCountryOf(ctx, health.ClientId, countryCodes)
		server.Raise(ctx.Err())
		placed = model.JudgeProviderEgressCountryCheckLegs(ctx, &inCountry)
	})
	return placed
}
