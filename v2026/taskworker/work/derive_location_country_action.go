package work

import (
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// What the country check's verdicts do (owner decision 2026-12-30: "Act on confirmed
// pings"): the providers whose verdict acts, from one derivation to the next. Which of
// them are in force, and what that changes, is the score export's
// (model/provider_country_verdict.go).
//
//   - Only a confirmed verdict begins to act (continueCountryVerdicts): the pings to at
//     least three proven extenders of two networks contradicted the listed country in
//     two runs in a row, seven hours apart, and named the same country or none both
//     times; three days apart when many providers came at once.
//   - One run makes at most so many verdicts act, those that stand the longest first. The
//     rest wait for the next run, a period of the job later, so that a mistake of the
//     check shows on a few providers.
//   - One run whose pings agree with the listed country ends it. The verdict starts over
//     from there, so a doubtful provider stays where it is listed.
//   - A verdict whose country is unproven (derive_location_country_check.go) is never
//     confirmed, so it moves nobody. It does not renew a move either.
//   - Pings that say nothing change nothing: the provider stopped pinging, or no place
//     explains its pings. After model.ProviderCountryVerdictMaxAge without a run that
//     contradicts the listed country, the verdict lapses.
//   - A verdict on another listed country is about another address: what acted ends, and
//     the new one waits until it is confirmed.

// What one run changed.
type deriveCountryActionChanges struct {
	// began to act, or act with another measured country
	moved   int
	dropped int
	// ended: the pings agree again, and those that lapsed or were about another
	// listed country
	returned int
	lapsed   int
	// confirmed, and left for the next run
	waiting int
}

// The label values of urnetwork_derive_country_verdict_changes_total.
const (
	deriveCountryActionMoved    = "moved"
	deriveCountryActionDropped  = "dropped"
	deriveCountryActionReturned = "returned"
	deriveCountryActionLapsed   = "lapsed"
)

var deriveCountryVerdictChanges = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_derive_country_verdict_changes_total",
	Help: "Providers whose country the derivations changed on the word of their pings, by change: moved and dropped when a confirmed verdict began to act, returned when the pings agreed with the listed country again, lapsed when no run found the verdict for days or the provider is listed elsewhere",
}, []string{"change"})

func init() {
	prometheus.MustRegister(deriveCountryVerdictChanges)
	for _, change := range []string{deriveCountryActionMoved, deriveCountryActionDropped, deriveCountryActionReturned, deriveCountryActionLapsed} {
		deriveCountryVerdictChanges.WithLabelValues(change)
	}
}

func (self *deriveCountryActionChanges) observe() {
	deriveCountryVerdictChanges.WithLabelValues(deriveCountryActionMoved).Add(float64(self.moved))
	deriveCountryVerdictChanges.WithLabelValues(deriveCountryActionDropped).Add(float64(self.dropped))
	deriveCountryVerdictChanges.WithLabelValues(deriveCountryActionReturned).Add(float64(self.returned))
	deriveCountryVerdictChanges.WithLabelValues(deriveCountryActionLapsed).Add(float64(self.lapsed))
}

// The verdicts that act after a run, ordered by client id, from those that acted before
// it, the run's own verdicts and the providers whose pings agreed in it. maxNew bounds
// what the run changes; none act when it is not positive. Pure.
func continueCountryActions(
	acting map[server.Id]*model.ProviderCountryVerdict,
	verdicts []*model.DeriveCountryVerdict,
	agreedClientIds map[server.Id]bool,
	runTime time.Time,
	maxNew int,
) ([]*model.ProviderCountryVerdict, *deriveCountryActionChanges) {
	changes := &deriveCountryActionChanges{}
	next := map[server.Id]*model.ProviderCountryVerdict{}
	if 0 < maxNew {
		clientIdVerdicts := map[server.Id]*model.DeriveCountryVerdict{}
		for _, verdict := range verdicts {
			clientIdVerdicts[verdict.ClientId] = verdict
		}
		for clientId, action := range acting {
			verdict := clientIdVerdicts[clientId]
			// what moved the provider is not proven any more
			unproven := verdict != nil && verdict.Unproven && action.MeasuredCountryCode != ""
			switch {
			case agreedClientIds[clientId]:
				changes.returned += 1
			case verdict != nil && verdict.Listed != action.ListedCountryCode:
				changes.lapsed += 1
			case verdict != nil && !unproven:
				// whatever country the pings name now, they contradict the listed one
				continued := *action
				continued.LastTime = runTime.UTC()
				next[clientId] = &continued
			case runTime.Sub(action.LastTime) < model.ProviderCountryVerdictMaxAge:
				next[clientId] = action
			default:
				changes.lapsed += 1
			}
		}

		// what a run may change: the confirmed verdicts that don't act as they stand
		changed := []*model.DeriveCountryVerdict{}
		for _, verdict := range verdicts {
			action := next[verdict.ClientId]
			if verdict.Confirmed && (action == nil || action.MeasuredCountryCode != verdict.Measured) {
				changed = append(changed, verdict)
			}
		}
		slices.SortFunc(changed, func(a *model.DeriveCountryVerdict, b *model.DeriveCountryVerdict) int {
			if d := a.FirstTime.Compare(b.FirstTime); d != 0 {
				return d
			}
			return a.ClientId.Cmp(b.ClientId)
		})
		for _, verdict := range changed[:min(maxNew, len(changed))] {
			next[verdict.ClientId] = &model.ProviderCountryVerdict{
				ClientId:            verdict.ClientId,
				ListedCountryCode:   verdict.Listed,
				MeasuredCountryCode: verdict.Measured,
				ActTime:             runTime.UTC(),
				LastTime:            runTime.UTC(),
			}
			if verdict.Measured == "" {
				changes.dropped += 1
			} else {
				changes.moved += 1
			}
		}
		changes.waiting = max(0, len(changed)-maxNew)
	} else {
		changes.returned = len(acting)
	}

	actions := make([]*model.ProviderCountryVerdict, 0, len(next))
	for _, action := range next {
		actions = append(actions, action)
	}
	slices.SortFunc(actions, func(a *model.ProviderCountryVerdict, b *model.ProviderCountryVerdict) int {
		return a.ClientId.Cmp(b.ClientId)
	})
	return actions, changes
}
