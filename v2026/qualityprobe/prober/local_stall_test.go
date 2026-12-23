// A URL turn whose load failed while the probing process itself stalled is a
// probe miss: ProbeOne completes its claim as run_not_measured and submits no
// health, where the same failure without a stall is the provider's measured
// failure.
package prober

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A provider path whose DNS phase never answers.
type localStallTestDnsTimeout struct{}

func (localStallTestDnsTimeout) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, localStallTestStageError{}
}

type localStallTestStageError struct{}

func (localStallTestStageError) Error() string             { return "synthetic provider URL resolution timed out" }
func (localStallTestStageError) ProviderHttpStage() string { return "dial_dns" }

// One claimed URL turn over the failing path, its health run by the real
// check with the stall source given, and what it completed and submitted.
func localStallTestTurn(t *testing.T, stalled bool) (*testingUrlCompletionReporter, *stubHealthReporter, error) {
	t.Helper()
	completions := &testingUrlCompletionReporter{}
	health := &stubHealthReporter{}
	probe := &Prober{
		Open: func(context.Context, string) (*http.Client, func() error, error) {
			return &http.Client{Transport: localStallTestDnsTimeout{}}, func() error { return nil }, nil
		},
		Health: func(ctx context.Context, client *http.Client, place egresshealth.Place) (*egresshealth.Result, error) {
			return egresshealth.Check(ctx, client, egresshealth.Options{
				UrlProbe:      true,
				Destinations:  []egresshealth.Destination{{Name: "synthetic-site", Class: egresshealth.ClassSite, Url: "https://site.example/", Expect: egresshealth.ExpectBody}},
				ProviderPlace: place,
				Rand:          rand.New(rand.NewPCG(5, 0)),
				LocalStall:    func(from time.Time, to time.Time) bool { return stalled },
			})
		},
		HealthResults: health,
		Attempts:      completions,
	}
	err := probe.ProbeOne(t.Context(), Provider{ClientId: "synthetic-provider", ClaimOrdinal: 23, CycleStartedAt: time.Unix(10, 0)})
	if len(completions.completions) != 1 || completions.legacy != 0 {
		t.Fatalf("turn completed %d times, legacy %d", len(completions.completions), completions.legacy)
	}
	return completions, health, err
}

// The 2026-12-06 dial_dns failure, through the prober's own entry point.
func TestUrlTurnFailedAcrossALocalStallCompletesAsNotMeasured(t *testing.T) {
	completions, health, err := localStallTestTurn(t, true)
	completion := completions.completions[0]
	if !errors.Is(err, ErrNotMeasured) || completion.ProbeFailure != FailureNotMeasured || !completion.AllowPacing || completion.ClaimOrdinal != 23 {
		t.Fatalf("a stalled turn was not a probe miss: err=%v completion=%+v", err, completion)
	}
	if health.calls != 0 {
		t.Fatalf("a stalled turn submitted health: %+v", health.last)
	}

	// the same failure without a stall is the provider's: measured, submitted,
	// and the turn completes without a probe failure class
	completions, health, err = localStallTestTurn(t, false)
	completion = completions.completions[0]
	if err != nil || completion.ProbeFailure != "" || health.calls != 1 || health.last.Total != 1 || health.last.OkCount != 0 {
		t.Fatalf("the unstalled failure was not measured: err=%v completion=%+v health=%+v", err, completion, health.last)
	}
}
