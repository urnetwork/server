//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The closing checks of CACHE-11 to 15 (INTEGRATION.md 10.3): the shared close, and the money and the record they make
// themselves.
package sidecare2e

import (
	"context"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's devices beside her laptop, and what they show.
const (
	cacheStackOther    = "Dana's other device"
	cacheStackPhone    = "Dana's phone"
	cacheStackRecorded = "the recorded runs"
)

// The case's shared close, made before its environment, its world and every folder of its own. The qualification line
// follows what the close finds, and is withheld by any of it.
func (self *cacheStackRun) close(t *testing.T) *caseClose {
	t.Helper()
	t.Cleanup(func() { self.report(t) })
	closing := newCaseClose(t, self.name, nil)
	closing.leaveOut("the case holds each call a provider took to its runs' own, one for one, and to one charge (checkCacheStackMoney)",
		sidecartest.CaseCheckOnce)
	closing.leaveOut("the case holds each charge to its call's usage at the listed prices, and the balance to their sum, to the nano-USD (checkCacheStackMoney)",
		sidecartest.CaseCheckMoney)
	closing.leaveOut("another of Dana's devices rebuilds every signed call, exact and verified (requireUserCacheRecord, checkCache11Record)",
		sidecartest.CaseCheckRecord)
	return closing
}

// Gives the lines an app of Dana's shows to the case's close.
type cacheStackScreen struct {
	device string
}

// See sdk.SidecarHarnessListener.
func (self *cacheStackScreen) OnEvent(line string) {
	caseCloseRunning.Load().Screens().Showed(self.device, cache21DeskView, line)
}

// What the providers counted of every call they took, each of which was answered.
func (self *cacheStackWorld) usages() []*computetest.FakeInferenceUsage {
	self.t.Helper()
	usages := []*computetest.FakeInferenceUsage{}
	for index, call := range self.provider.Calls() {
		if call.State != computetest.FakeInferenceCallFinished || call.Usage == nil {
			self.t.Fatalf("the provider ended call %d as %s", index+1, call.State)
		}
		usages = append(usages, call.Usage)
	}
	if self.tee != nil {
		usages = append(usages, cacheTeeUsages(self.t, self.tee)...)
	}
	return usages
}

// What each call inside verified hardware used. A call without an answer fails the case.
func cacheTeeUsages(t testing.TB, world *teeComputeWorld) []*computetest.FakeInferenceUsage {
	t.Helper()
	usages := []*computetest.FakeInferenceUsage{}
	for index, call := range world.chutes.Calls() {
		if call.Err != nil || call.Usage == nil {
			t.Fatalf("call %d inside verified hardware was not answered: %v", index+1, call.Err)
		}
		usages = append(usages, call.Usage)
	}
	return usages
}

// Each call a provider took is one charge that Dana's device shows, at the listed prices for what the provider counted of
// it, and her network's balance holds the rest of what it was given.
func checkCacheStackMoney(t testing.TB, ctx context.Context, client *sidecar.ComputeClient, prices *cacheStackSettings, usages []*computetest.FakeInferenceUsage) {
	t.Helper()
	want, spent := []int64{}, int64(0)
	for _, usage := range usages {
		amount := cache12Amount(prices, usage)
		want = append(want, amount)
		spent += amount
	}
	got, charged := []int64{}, map[sidecar.Id]bool{}
	for cursor := ""; ; {
		page, err := client.Charges(ctx, cursor)
		if err != nil {
			t.Fatalf("read Dana's charges: %v", err)
		}
		for _, row := range page.Charges {
			if charged[row.Charge.ChargeId] || row.Charge.Kind != sidecar.ComputeChargeKindInference || row.Charge.AbsorbedNanoUsd != 0 {
				t.Fatalf("a charge shown twice, of another kind, or partly absorbed: %+v", row.Charge)
			}
			charged[row.Charge.ChargeId] = true
			got = append(got, row.Charge.AmountNanoUsd)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("Dana's network paid %v for calls worth %v", got, want)
	}
	balance, err := client.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != prices.FundingNanoUsd-spent || balance.HeldNanoUsd != 0 {
		t.Fatalf("the balance after %d spent of %d: %+v, %v", spent, prices.FundingNanoUsd, balance, err)
	}
}

// Reads the count calls signed in Dana's vault on witness, another of her devices, and gives the case's close what it
// shows there.
func showCacheStackRecord(t testing.TB, ctx context.Context, writer *sidecar.SidecarRecord, witness *sidecar.SidecarRecord, count int) {
	t.Helper()
	vaultId, err := writer.SessionReader().VaultId()
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range requireUserCacheRecord(t, ctx, vaultId, writer, witness, count) {
		caseCloseRunning.Load().Screens().Showed(cacheStackOther, cacheStackRecorded, text)
	}
}
