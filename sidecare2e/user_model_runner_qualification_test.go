//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	userModel6InitialConsent = "first signed consent after the baseline offline interval"
	userModel6RenewedConsent = "renewed signed consent after grace elapsed"
	userModel6Demotion       = "signed AdminSet removing Ana"
	userModel6ProjectionPath = "/network/config/projection"
)

type userModel6Stock struct {
	seed       string
	checkpoint string
	chaos      bool
	selected   bool
	completed  bool
	faults     int
}

func readUserModel6Stock(t testing.TB) *userModel6Stock {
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
		t.Fatal("MODEL-6 scheduling requires the default stack variant, an explicit chaos mode, and a canonical decimal seed")
	}
	checkpoints := [...]string{userModel6InitialConsent, userModel6RenewedConsent, userModel6Demotion}
	return &userModel6Stock{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

type userModel6ProjectionCut struct {
	stock   *userModel6Stock
	world   *directComputeWorld
	config  *sidecar.ConfigClient
	link    *userModelRunnerLink
	before  *bridge.AuthPin
	account *sidecar.ComputeClient
	balance *sidecar.ComputeBalance
	calls   int
	saw503  bool
}

// Only the tagged runner's projection read is unavailable. The ordinary
// signing device can still publish the real network change in the fixture.
func (run *userModel6Stock) begin(t testing.TB, ctx context.Context, world *directComputeWorld, owner *sidecart3.T3Device,
	link *userModelRunnerLink, config *sidecar.ConfigClient, checkpoint string, calls int,
) *userModel6ProjectionCut {
	t.Helper()
	if run == nil || run.checkpoint != checkpoint {
		return nil
	}
	if run.selected {
		t.Fatal("the seeded MODEL-6 checkpoint was selected twice")
	}
	run.selected = true
	if !run.chaos {
		return nil
	}
	requireUserDirectCalls(t, world, calls)
	account := world.client(owner)
	balance, err := account.Balance(ctx)
	if err != nil || balance == nil || balance.HeldNanoUsd != 0 ||
		link.projectionReads.Load() != 0 || !link.projectionDown.CompareAndSwap(false, true) {
		t.Fatalf("cannot start the private projection interruption at %s: %v", checkpoint, err)
	}
	return &userModel6ProjectionCut{stock: run, world: world, config: config, link: link, account: account, balance: balance, calls: calls}
}

// CatchUp takes the client's follow lock. Once this probe has hit the cut,
// no follow that started before the cut can still apply its earlier response.
func (cut *userModel6ProjectionCut) probe(t testing.TB, ctx context.Context) {
	t.Helper()
	if cut.link.offline.Load() || !cut.link.projectionDown.Load() {
		t.Fatal("the projection interruption requires an otherwise restored runner link")
	}
	reads := cut.link.projectionReads.Load()
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := cut.config.CatchUp(probe)
	var refused *sidecar.SidecarApiError
	if !errors.As(err, &refused) || refused.Route != "GET "+userModel6ProjectionPath || refused.Status != http.StatusServiceUnavailable ||
		cut.link.projectionReads.Load() <= reads {
		t.Fatalf("the runner did not see the planned projection 503: %v", err)
	}
}

func (cut *userModel6ProjectionCut) drain(t testing.TB, ctx context.Context) {
	t.Helper()
	if cut != nil {
		cut.probe(t, ctx)
		cut.before = cut.config.Pin()
		if cut.before.GetVersion() == 0 {
			t.Fatal("the isolated config reader had no verified pin before the cut")
		}
	}
}

func (cut *userModel6ProjectionCut) observe(t testing.TB, ctx context.Context, published *bridge.AuthPin) {
	t.Helper()
	if cut == nil {
		return
	}
	if cut.before == nil || published.GetVersion() <= cut.before.GetVersion() {
		t.Fatal("the projection interruption needs an actual newer signed pin")
	}
	cut.probe(t, ctx)
	retained := cut.config.Pin()
	if retained.GetVersion() != cut.before.GetVersion() || !bytes.Equal(retained.GetChain(), cut.before.GetChain()) {
		t.Fatal("the runner applied a new authorization pin while its projection read was unavailable")
	}
	requireUserDirectCalls(t, cut.world, cut.calls)
	cut.saw503 = true
	t.Logf("MODEL-6 seed %s observed the runner's projection 503 at %s with its verified pin unchanged", cut.stock.seed, cut.stock.checkpoint)
}

func (cut *userModel6ProjectionCut) restore() {
	if cut != nil {
		cut.link.projectionDown.Store(false)
	}
}

// Reads the opaque signed acknowledgment from the normal compiled policy. The
// existing network disclosure card assertion verifies its signature and signer.
func userModel6SignedConsent(t testing.TB, running *sidecar.Sidecar) string {
	t.Helper()
	policy, err := running.ComputePolicy()
	if err != nil {
		t.Fatalf("read the verified compute policy: %v", err)
	}
	for _, ack := range policy.Disclosures() {
		if ack.Id == directFixtureDisclosure && ack.Statement != "" {
			return ack.Statement
		}
	}
	t.Fatal("the verified network policy did not contain its signed model consent")
	return ""
}

func (cut *userModel6ProjectionCut) recovered(t testing.TB, ctx context.Context, runner, author *sidecar.Sidecar,
	published *bridge.AuthPin, member sidecar.Id, role bridge.MemberRole,
) {
	t.Helper()
	if cut == nil {
		return
	}
	if !cut.saw503 || cut.link.projectionDown.Load() || cut.stock.faults != 0 {
		t.Fatal("the runner did not complete exactly one observed private projection interruption")
	}
	state := runner.ConfigFollower().VerifiedState()
	if state == nil || !state.OnChain(published) {
		t.Fatal("the runner did not verify the original published authorization pin")
	}
	at, err := state.StateAt(published)
	if err != nil || at == nil || at.Member(member) == nil || at.Member(member).GetRole() != role {
		t.Fatalf("the runner did not verify Ana's signed role at the recovered pin: %v", err)
	}
	awaitUserModelRunnerPolicy(t, ctx, author, published.GetVersion())
	if userModel6SignedConsent(t, runner) != userModel6SignedConsent(t, author) {
		t.Fatal("the runner did not recover the signed consent bytes the author verified")
	}
	requireUserDirectCalls(t, cut.world, cut.calls)
	balance, err := cut.account.Balance(ctx)
	if err != nil || balance == nil || balance.BalanceNanoUsd != cut.balance.BalanceNanoUsd ||
		balance.AvailableNanoUsd != cut.balance.AvailableNanoUsd || balance.HeldNanoUsd != cut.balance.HeldNanoUsd {
		t.Fatalf("the projection interruption changed the private compute balance or holds: %v", err)
	}
	cut.stock.faults++
	t.Logf("MODEL-6 seed %s recovered the exact signed config pin, role, and consent at %s without a new authorization or hold", cut.stock.seed, cut.stock.checkpoint)
}

func (run *userModel6Stock) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if run.chaos {
		want = 1
	}
	if !run.selected || !run.completed || run.faults != want {
		t.Fatalf("MODEL-6 checkpoint selected=%t, journey completed=%t, verified added faults=%d, want %d", run.selected, run.completed, run.faults, want)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MODEL-6","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		run.seed, run.chaos, run.faults)
}
