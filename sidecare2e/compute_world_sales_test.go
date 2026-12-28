//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// How a compute world's api asks its broker whether credit and the Compute plans are on sale (DESIGN-COMPUTE §9.5 and
// §48.5; computeservice's sales_ask.go), which it does for each balance and each list of plans it answers. The question
// and the answer go through Redis: api waits for the answer on its Env's clock and tells the answer's age by it.
//
// A compute world's ledger stands on a clock that only its case moves, while its broker runs on real time or on a clock
// of its own. On such a pair a wait of api's would end only with its request, half a minute later, and an answer dated by
// the broker would lie in api's future or days behind it. So here a wait of api's passes in real time, and api reads the
// broker's times as far from its own now as they are from the broker's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/core"
)

// The Env of the world's api, whose operations wait in real time.
type computeApiEnv struct {
	*core.Env
	clock *sidecartest.FakeClock
}

// A clock for one operation: what one waits moves no other's time.
func (self *computeApiEnv) Clock() (operator.Clock, error) {
	return &computeApiClock{FakeClock: self.clock}, nil
}

// The ledger's clock as one operation of api's reads it: the world's time and what the operation itself has waited.
type computeApiClock struct {
	*sidecartest.FakeClock
	waited atomic.Int64
}

// The world's time, later by the operation's own waits.
func (self *computeApiClock) Now() time.Time {
	return self.FakeClock.Now().Add(time.Duration(self.waited.Load()))
}

// Fires once timeout has passed in real time, and not when the case moves the world's clock.
func (self *computeApiClock) After(timeout time.Duration) <-chan time.Time {
	passed := make(chan time.Time, 1)
	time.AfterFunc(timeout, func() {
		self.waited.Add(int64(max(timeout, 0)))
		passed <- self.Now()
	})
	return passed
}

// Says which clock this world's broker dates its answers by, where that is not real time. Called before the broker runs.
func (self *computeLedgerWorld) brokerRunsOn(clock operator.Clock) {
	self.redis.broker.Store(&clock)
}

// Reads a broker's answer about sales in api's time (see the file header), and every other value as it is kept.
func (self *computeLedgerRedis) Get(ctx context.Context, key string) ([]byte, bool, error) {
	value, found, err := self.Redis.Get(ctx, key)
	if err != nil || !found || !strings.HasPrefix(key, "{cmp_") || !strings.HasSuffix(key, "}:sales") {
		return value, found, err
	}
	answer := struct {
		AtMs    int64            `json:"at_ms"`
		UntilMs map[string]int64 `json:"until_ms"`
	}{}
	if err := json.Unmarshal(value, &answer); err != nil {
		return nil, false, err
	}
	brokerNow := time.Now()
	if clock := self.broker.Load(); clock != nil {
		brokerNow = (*clock).Now()
	}
	apart := self.clock.Now().UnixMilli() - brokerNow.UnixMilli()
	answer.AtMs += apart
	for name := range answer.UntilMs {
		answer.UntilMs[name] += apart
	}
	value, err = json.Marshal(&answer)
	return value, err == nil, err
}
