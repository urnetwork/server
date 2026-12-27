package work

import (
	"testing"
	"time"
)

// The chain runs at the run's interval while configured, and backs off,
// doubling up to the cap, while the sweep is not configured.
func TestPayinSweepNextBacksOffWhileNotConfigured(t *testing.T) {
	next, delay := payinSweepNext(&PayinSweepArgs{Idle: 3}, &PayinSweepResult{Configured: true, Interval: 30 * time.Second})
	if next.Idle != 0 || delay != 30*time.Second {
		t.Fatalf("configured: idle %d, delay %s", next.Idle, delay)
	}
	args := &PayinSweepArgs{}
	delays := []time.Duration{}
	for i := 0; i < 4; i += 1 {
		args, delay = payinSweepNext(args, &PayinSweepResult{Configured: false})
		delays = append(delays, delay)
	}
	if delays[0] != 2*payinSweepDefaultDelay || delays[3] != cryptoPayIdleMaxDelay || args.Idle != 4 {
		t.Fatalf("not configured: delays %v, idle %d", delays, args.Idle)
	}
	if _, delay := payinSweepNext(&PayinSweepArgs{}, nil); delay != 2*payinSweepDefaultDelay {
		t.Fatalf("a failed run: delay %s", delay)
	}
}
