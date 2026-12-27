//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_bill_test.go -- the account that our server pays the private model's provider from, in the server of the
// journeys: each call is billed by the counts the broker read in the answer's own stream.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

type aloneChutesBill struct {
	stateLock sync.Mutex
	bills     map[sidecar.Id]computeservice.ComputeTeeBill
}

var _ computeservice.ComputeTeeAuthority = (*aloneChutesBill)(nil)
var _ computeservice.ComputeTeeServedAuthority = (*aloneChutesBill)(nil)

// Until when the account and a price stand: the broker asks for both more than once during a call, and refuses it as out of
// capacity where an answer moved with the clock.
func aloneBillUntil(now time.Time) time.Time {
	return now.UTC().Truncate(24 * time.Hour).Add(48 * time.Hour)
}

func (self *aloneChutesBill) eligibility(now time.Time) computeservice.ComputeTeeEligibility {
	return computeservice.ComputeTeeEligibility{AccountId: aloneChutesAccount, UnitId: aloneChutesUnit, Until: aloneBillUntil(now)}
}

func (self *aloneChutesBill) CheckAccount(_ context.Context, now time.Time) (computeservice.ComputeTeeEligibility, error) {
	return self.eligibility(now), nil
}

func (self *aloneChutesBill) CheckTechnical(_ context.Context, _ *sidecar.ComputePolicyProvider, now time.Time) (computeservice.ComputeTeeEligibility, error) {
	return self.eligibility(now), nil
}

// A cent a call at most.
func (self *aloneChutesBill) Quote(context.Context, string, uint64) (computeservice.ComputeTeeQuote, error) {
	return computeservice.ComputeTeeQuote{ContractId: "journeys-prices", BillingScope: "journeys", Until: aloneBillUntil(time.Now()), ReserveUnits: 10_000_000, NanoUsdPerUnit: 1}, nil
}

func (self *aloneChutesBill) Bind(_ context.Context, lookup computeservice.ComputeTeeLookup) (computeservice.ComputeTeeLookup, error) {
	return lookup, nil
}

func (self *aloneChutesBill) Served(ctx context.Context, lookup computeservice.ComputeTeeLookup, usage computeservice.ComputeUsage) error {
	units, err := self.Price(ctx, lookup.ContractId, usage)
	if err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.bills[lookup.OpKey] = computeservice.ComputeTeeBill{Lookup: lookup, Usage: usage, Units: units}
	return nil
}

func (self *aloneChutesBill) Lookup(_ context.Context, lookup computeservice.ComputeTeeLookup) (computeservice.ComputeTeeBill, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	bill, ok := self.bills[lookup.OpKey]
	if !ok || bill.Lookup != lookup {
		return computeservice.ComputeTeeBill{}, errors.New("the call was not served yet")
	}
	return bill, nil
}

func (self *aloneChutesBill) Price(_ context.Context, _ string, usage computeservice.ComputeUsage) (int64, error) {
	return int64(usage.InputTokens)*90/1000 + int64(usage.OutputTokens)*360/1000 + 1, nil
}

func (self *aloneChutesBill) Usage(context.Context, string) (*computeservice.ComputeUsage, error) {
	return nil, errors.New("the counts stand in the answer's stream")
}
