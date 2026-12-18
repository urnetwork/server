// Exercise renewal when the broker cannot open its price catalog.
package controller

import (
	"context"
	"errors"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
)

// The plan's catalog and the store's renewal must fail together on a
// missing ledger rather than settling a smaller grant.
type testTierPricesUnavailable struct {
	operator.Env
	err error
}

// Simulate failure before the price lookup can read the ledger.
func (self *testTierPricesUnavailable) Db() (operator.Db, error) {
	return nil, self.err
}

// Defer renewal when prices cannot be read.
func TestComputeTierPriceUnavailableDefersRenewal(t *testing.T) {
	env := &testTierPricesUnavailable{err: errors.New("unavailable price store")}
	if _, err := ComputeTierPriceListSource(env); !errors.Is(err, env.err) {
		t.Fatalf("tier list read %v", err)
	}
	product := &sidecar.ComputeStoreProduct{Tier: sidecar.ComputeTierMini}
	grant, err := sidecarcontroller.ComputeTierGrant(env, context.Background(), nil, nil, computeServerTierEnclavePrice{}, product)
	if grant != nil || !errors.Is(err, env.err) || !errors.Is(err, sidecarcontroller.ErrComputeTierGrant) {
		t.Fatalf("failed price lookup yielded %+v, %v", grant, err)
	}
}
