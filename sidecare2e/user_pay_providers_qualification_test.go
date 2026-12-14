//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

type userPay5StockRun struct {
	seed                                  string
	checkpoint, faults, initialBrokerRuns int
	chaos, checked, completed             bool
}

func readUserPay5StockRun(t testing.TB) *userPay5StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("PAY-5 requires the default stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]int{2, 4, 6}
	return &userPay5StockRun{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// Each paid call authorizes one signed inference request, then the original
// receipt check makes one separately signed usage lookup for its exact nonce.
// Re-verifying either receipt needs no signature from the fixture hotkey.
func requireUserPay5Traffic(world *directComputeWorld, want int) {
	t := world.t
	t.Helper()
	calls, authorized, signed := len(world.provider.Calls()), world.authorizeCount.Load(), world.signer.sign.Load()
	if calls != want || authorized != int64(want) || signed != 2*int64(want) {
		t.Fatalf("PAY-5 traffic counted %d inference calls, %d broker authorizations and %d hotkey signatures, want %d/%d/%d (one inference and one usage signature per paid call)",
			calls, authorized, signed, want, want, 2*int64(want))
	}
}

// The broker cut follows both signed calls for one day and precedes further
// paid requests. The enrolled caller still has its normal wallet API, and the
// replacement broker verifies the original receipts with the same fixture key.
func (stock *userPay5StockRun) verifyDay(parent context.Context, world *directComputeWorld, caller *directComputeCaller, day int) {
	if stock == nil || stock.checkpoint != day {
		return
	}
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, userPay5PhaseLimit)
	defer cancel()
	broker, evs, gkm := world.Block(worldBlockComputeLedger), world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if stock.checked || stock.initialBrokerRuns == 0 || broker.RunCount() != stock.initialBrokerRuns ||
		evs.RunCount() != 1 || gkm.RunCount() != 1 {
		t.Fatal("PAY-5 did not reach its selected day on the original private blocks")
	}
	const catalogPath = "/v1/catalog"
	catalog := func() (*protocol.InferCatalogAnswer, error) {
		answer := new(protocol.InferCatalogAnswer)
		err := caller.Broker.Get(ctx, catalogPath, answer, 0)
		return answer, err
	}
	wallet := func() *sidecar.ComputeBalance {
		t.Helper()
		balance, err := world.client(caller.device).Balance(ctx)
		want := int64(directFixtureFunding - day*userPay5EngyCost)
		if err != nil || balance == nil || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want ||
			balance.HeldNanoUsd != 0 || balance.PromoNanoUsd != 0 || balance.Version == 0 {
			t.Fatalf("PAY-5 day %d wallet did not reflect the signed calls with no remaining hold: %+v, %v", day, balance, err)
		}
		return balance
	}
	type signedCall struct {
		opKey   sidecar.Id
		nonce   int64
		receipt [sha256.Size]byte
		usage   computeservice.ComputeUsage
	}
	signedCalls := func() (result [2]signedCall) {
		t.Helper()
		requireUserPay5Traffic(world, 2*day)
		kept, _ := caller.keeps.snapshot()
		if len(kept) != 2*day {
			t.Fatalf("PAY-5 day %d retained %d of %d paid calls", day, len(kept), 2*day)
		}
		adapter := world.directAdapter(ctx)
		for i, call := range kept[len(kept)-2:] {
			verified, err := adapter.VerifyReceipt(call.Receipt, call.BodySha256)
			if err != nil || verified == nil || verified.State != computeservice.ComputeUsageFinished ||
				verified.ModelId != directFixtureModelPart || verified.InputTokens != 70 || verified.OutputTokens != 20 ||
				!call.Complete || call.OpKey == (sidecar.Id{}) || call.Nonce <= 0 {
				t.Fatalf("PAY-5 day %d retained call %d did not verify against its original request: %v", day, i+1, err)
			}
			result[i] = signedCall{call.OpKey, call.Nonce, sha256.Sum256(call.Receipt), *verified}
		}
		if result[0].opKey == result[1].opKey || result[0].nonce == result[1].nonce || result[0].receipt == result[1].receipt {
			t.Fatalf("PAY-5 day %d native Harness and gateway did not retain distinct signed calls", day)
		}
		return
	}
	before, err := catalog()
	if err != nil || before.GetVersion() == 0 || len(before.GetModels()) == 0 {
		t.Fatalf("PAY-5 day %d enrolled broker catalog was not ready: %v", day, err)
	}
	priorWallet, priorCalls := wallet(), signedCalls()
	stock.checked = true
	if !stock.chaos {
		t.Logf("PAY-5 stock day %d verified the enrolled catalog, both signed calls and the expected wallet with zero holds", day)
		return
	}

	priorEngine := world.engine
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		t.Fatalf("stop the private PAY-5 broker on day %d: %v", day, err)
	}
	unavailable, err := catalog()
	var refusal *sidecar.ComputeServiceError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusServiceUnavailable || refusal.Code != "unavailable" ||
		!proto.Equal(unavailable, new(protocol.InferCatalogAnswer)) {
		t.Fatalf("PAY-5 day %d did not observe a typed broker 503 with no catalog: %v", day, err)
	}
	if _, up := broker.Status(); up || broker.RunCount() != stock.initialBrokerRuns || evs.RunCount() != 1 || gkm.RunCount() != 1 {
		t.Fatal("the added PAY-5 fault did not stay confined to the private broker")
	}
	if downWallet := wallet(); !reflect.DeepEqual(priorWallet, downWallet) {
		t.Fatal("the enrolled wallet changed with the private PAY-5 broker stopped")
	}
	t.Logf("PAY-5 stock day %d enrolled caller observed broker HTTP 503 with no catalog and an unchanged wallet", day)
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("restart the private PAY-5 broker on day %d: %v", day, err)
	}
	world.awaitBroker(ctx)
	world.awaitCaller(ctx, caller.device)
	if world.engine == priorEngine || broker.RunCount() != stock.initialBrokerRuns+1 {
		t.Fatal("the private PAY-5 broker did not start exactly one replacement engine")
	}
	after, err := catalog()
	// Only the broker's current time may change across reads.
	before.BrokerTimeMs, after.BrokerTimeMs = 0, 0
	if err != nil || !proto.Equal(before, after) || signedCalls() != priorCalls || !reflect.DeepEqual(priorWallet, wallet()) {
		t.Fatalf("PAY-5 day %d did not recover the same catalog, original signed calls and wallet: %v", day, err)
	}
	stock.faults++
	t.Logf("PAY-5 stock day %d recovered the same catalog, two exact signed calls and wallet after one broker restart", day)
}

func (stock *userPay5StockRun) finish(world *directComputeWorld) {
	if stock == nil {
		return
	}
	t := world.t
	t.Helper()
	want := 0
	if stock.chaos {
		want = 1
	}
	if !stock.checked || stock.faults != want || world.Block(worldBlockComputeLedger).RunCount() != stock.initialBrokerRuns+want ||
		world.Block(WorldBlockEvs).RunCount() != 1 || world.Block(WorldBlockGkm).RunCount() != 1 {
		t.Fatalf("PAY-5 selected day verified=%t, private broker outages=%d, want %d", stock.checked, stock.faults, want)
	}
	requireUserPay5Traffic(world, 2*userPay5DayCount)
	stock.completed = true
}

func (stock *userPay5StockRun) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !stock.completed {
		t.Fatal("PAY-5 did not finish the seven-day reconciliation and the selected checkpoint")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"PAY-5","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, stock.chaos, stock.faults)
}
