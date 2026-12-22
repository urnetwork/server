//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What CACHE-7, 8 and 9 share on the TEE path: the world of user_tee_world_test.go, whose machines each keep a prompt
// cache of their own, under a cache case's name.
package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a slow machine adds to its first token, on the clock the device measures by. A loopback call's own time is far
// below it.
const userCacheTeeSlow = 20 * time.Second

// Runs a case in a world of args.
func runUserCacheTeeCase(t *testing.T, args *userTeeWorldArgs, run func(context.Context, *userCacheTeeWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		seller := newUserTeeSeller(t, args)
		ingress := newUserTeeIngress(t, seller)
		ledger := newComputeLedgerWorldOnDomain(t, ingress.domain)
		defer ledger.Close()
		ingress.start(ledger)
		defer ingress.server.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 285*time.Second)
		defer cancel()
		run(ctx, &userCacheTeeWorld{userTeeWorld: newUserTeeWorld(ctx, t, ledger, seller, ingress, args), slow: map[string]time.Duration{}})
	})
}

// See the file header. Each machine in slow holds its first token that long.
type userCacheTeeWorld struct {
	*userTeeWorld
	slow map[string]time.Duration
}

// Scripts the machines' next answer. The machine that takes it holds it as long as it is slow then.
func (self *userCacheTeeWorld) answer(turn *computetest.FakeTeeTurn) {
	self.t.Helper()
	turn.Usage = &computetest.FakeInferenceUsage{OutputTokens: 16}
	open := turn.OnOpen
	turn.OnOpen = func(body []byte) {
		if open != nil {
			open(body)
		}
		if len(self.slow) == 0 {
			return
		}
		calls := self.seller.service.Calls()
		self.seller.clock.Advance(self.slow[calls[len(calls)-1].InstanceId])
	}
	self.scriptTurn(turn)
}

// The call the machines answered last, which must have ended well.
func (self *userCacheTeeWorld) last() *computetest.FakeTeeCall {
	self.t.Helper()
	calls := self.seller.service.Calls()
	if len(calls) == 0 {
		self.t.Fatal("no call reached a machine")
	}
	call := calls[len(calls)-1]
	if call.Err != nil || call.Usage == nil {
		self.t.Fatalf("the last call to %s: %v", call.InstanceId, call.Err)
	}
	return call
}
