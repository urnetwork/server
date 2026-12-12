// The pass's stall source reaches every URL load it runs.
package fleetprobe

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The health run of a probe asks the pass's stall source, with or without the
// probe's claim state; a pass without one judges no stall.
func TestLocalStallReachesTheLoads(t *testing.T) {
	asked := 0
	stall := func(from time.Time, to time.Time) bool {
		asked++
		return true
	}
	pool := smallPool()
	options := FullOptions{UrlProbe: true, ProbeTimeout: time.Minute, Pool: func() *egresshealth.Pool { return pool }, LocalStall: stall}
	for _, state := range []*probeState{nil, {pool: pool}} {
		opts, err := fullHealthOptions(options, state, egresshealth.Place{Country: "de"})
		if err != nil {
			t.Fatal(err)
		}
		if opts.LocalStall == nil || !opts.LocalStall(time.Unix(1, 0), time.Unix(2, 0)) {
			t.Fatalf("the stall source did not reach the load options (state %v)", state != nil)
		}
	}
	if asked != 2 {
		t.Fatalf("stall source asked %d times", asked)
	}
	options.LocalStall = nil
	if opts, err := fullHealthOptions(options, nil, egresshealth.Place{}); err != nil || opts.LocalStall != nil {
		t.Fatalf("a pass without a stall source judged stalls: %v", err)
	}
}
