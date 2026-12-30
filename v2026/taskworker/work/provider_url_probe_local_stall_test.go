// A URL pass watches its own process for stalls while its turns run.
package work

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/fleetprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
	"github.com/urnetwork/server/v2026/qualityprobe/prober"
)

// Every turn of a pass runs with the pass's stall source, which judges a
// process that ran on time as not stalled, and stops with the pass: the
// bubble ends with no detector timer left running.
func TestUrlProbeTurnsRunWithThePassStallSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pass, args, _ := testUrlProbePass()
		args.UrlProbe.Limit, args.UrlProbe.Concurrency = 2, 2
		selected := false
		pass.fullDue = func(context.Context, int) ([]ingest.DueProvider, error) {
			if selected {
				return nil, nil
			}
			selected = true
			return testDueProviders("first-provider", "second-provider"), nil
		}
		start := time.Now()
		var stallLock sync.Mutex
		sources, stalled := 0, 0
		pass.runFull = func(ctx context.Context, providers []prober.Provider, options fleetprobe.FullOptions) (prober.Summary, error) {
			// a turn's load runs a while on a process that is never late
			time.Sleep(5 * time.Second)
			func() {
				stallLock.Lock()
				defer stallLock.Unlock()
				if options.LocalStall != nil {
					sources++
					if options.LocalStall(start, time.Now()) {
						stalled++
					}
				}
			}()
			for _, provider := range providers {
				if err := options.HealthResults.SubmitEgressHealth(ctx, provider.ClientId, testHealthRun(1, 0)); err != nil {
					return prober.Summary{}, err
				}
				if err := options.Attempts.ReportAttempt(ctx, provider.ClientId, ""); err != nil {
					return prober.Summary{}, err
				}
			}
			return prober.Summary{Attempted: len(providers), Submitted: len(providers)}, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		if result, err := pass.run(ctx, args); err != nil || result.Submitted != 2 {
			t.Fatalf("URL pass: result=%+v error=%v", result, err)
		}
		if sources != 2 || stalled != 0 {
			t.Fatalf("turns with a stall source: %d of 2, judged stalled: %d", sources, stalled)
		}
	})
}
