// Exercises ping pricing on a block with terms in both directions and a trial containment callback.
package solve

import (
	"fmt"
	"testing"
)

// Can change the caller's settings when the block evaluates trial containment.
type gnPricingContainment struct {
	onTrial func()
}

// Runs the callback after setup has finished.
func (self *gnPricingContainment) RegionHinge(_ LatLon, _ string) float64 {
	if self.onTrial != nil {
		self.onTrial()
	}
	return 0
}

// The fixture prices no country term.
func (self *gnPricingContainment) CountryHinge(_ LatLon, _ string) float64 {
	return 0
}

const gnPricingTermCount = 32

// Places one flexible node on the equator with anchored peers, half of its terms in each direction.
func newGnPricingTestProblem(t *testing.T, settings *Settings, gapKm float64) (*problem, *gnPricingContainment, uint32) {
	t.Helper()
	settings.Workers = 1
	settings.GenesisMinRadiusKm = 0
	const nodeId = "site"
	nodes := []Node{{Id: nodeId, Genesis: onEquator(0), RadiusKm: 180, RegionKey: "site_region"}}
	var terms []Term
	for peer := range gnPricingTermCount {
		peerId := fmt.Sprintf("anchor_%02d", peer)
		peerDistanceKm := float64(1000 + 10*peer)
		nodes = append(nodes, Node{Id: peerId, Genesis: onEquator(peerDistanceKm)})
		source, target := nodeId, peerId
		if peer%2 == 0 {
			source, target = peerId, nodeId
		}
		terms = append(terms, Term{
			Source:  source,
			Target:  target,
			RttMs:   rttFor(settings, peerDistanceKm-gapKm),
			Samples: 4,
		})
	}
	containment := &gnPricingContainment{}
	problem := newProblem(nodes, terms, nil, containment, settings)
	i := problem.nodeIdIndexes[nodeId]
	problem.damping[i] = settings.InitialDamping
	outgoing := problem.sourceStarts[i+1] - problem.sourceStarts[i]
	incoming := problem.incomingStarts[i+1] - problem.incomingStarts[i]
	if len(problem.terms) != gnPricingTermCount || incoming != gnPricingTermCount/2 ||
		outgoing != gnPricingTermCount/2 || !problem.regionEnabled[i] || problem.fixedTermDistances {
		t.Fatalf("fixture has %d terms, %d incoming, %d outgoing, callback=%t, fixed distances=%t",
			len(problem.terms), incoming, outgoing, problem.regionEnabled[i], problem.fixedTermDistances)
	}
	for _, term := range problem.terms {
		if !(0 < term.weight) {
			t.Fatalf("fixture term has no weight: %+v", term)
		}
	}
	return problem, containment, i
}

// Refreshes the ping coefficients at trial pricing after a custom containment callback.
func TestStepRefreshesPingPricingAfterContainment(t *testing.T) {
	for _, test := range []struct {
		name   string
		gapKm  float64
		before func(*Settings)
		trial  func(*Settings)
	}{
		{
			name:  "round_trip_calibration",
			gapKm: 50,
			// the symmetric squares, under which the longer distances of
			// the changed calibration price the trial higher; the
			// upper-bound loss would read them as slack
			before: func(settings *Settings) { settings.Asymmetric = false },
			trial:  func(settings *Settings) { settings.KmPerMs = 125 },
		},
		{
			name:  "asymmetric_loss",
			gapKm: -50,
			before: func(settings *Settings) {
				settings.Asymmetric = true
				settings.AsymmetricSlackWeight = 0.01
			},
			trial: func(settings *Settings) { settings.Asymmetric = false },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := DefaultSettings()
			test.before(settings)
			withoutUpdate, baselineContainment, i := newGnPricingTestProblem(t, settings, test.gapKm)
			acceptedCalls := 0
			baselineContainment.onTrial = func() { acceptedCalls += 1 }
			withoutUpdate.step(int(i))
			acceptedStep := withoutUpdate.corrections[i]
			if acceptedCalls != 1 || acceptedStep.EastKm*test.gapKm <= 0 || acceptedStep.LengthKm() <= settings.MinStepKm {
				t.Fatalf("unchanged settings callback count=%d correction=%+v", acceptedCalls, acceptedStep)
			}

			withUpdate, containment, i := newGnPricingTestProblem(t, settings, test.gapKm)
			refusedCalls := 0
			containment.onTrial = func() {
				refusedCalls += 1
				test.trial(settings)
			}
			withUpdate.step(int(i))
			if refusedCalls != 2 || withUpdate.corrections[i] != (Offset{}) ||
				withUpdate.damping[i] != settings.InitialDamping*settings.DampingIncrease ||
				withUpdate.stepLengths[i] <= settings.MinStepKm {
				t.Fatalf("changed settings callback count=%d correction=%+v damping=%g proposed step length=%g",
					refusedCalls, withUpdate.corrections[i], withUpdate.damping[i], withUpdate.stepLengths[i])
			}
			t.Logf("unchanged settings accepted %+v; refreshed pricing refused two trials", acceptedStep)
		})
	}
}
