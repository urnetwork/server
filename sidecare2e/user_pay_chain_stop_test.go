//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// PAY-7 uses the primary incident row with ephemeral operator keys and
// in-memory venue steps. No credential, real signer or chain is configured.
package sidecare2e

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

// Reserve all three kinds of work before interrupting the top-up. Paid
// work already accepted can finish. A fresh admission cannot reach a VM.
func runUserPayChainStop(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	stop := computeservice.NewComputeChainStop(db)
	before, err := stop.Status(ctx)
	if err != nil || before == nil || before.Revision%2 != 0 {
		t.Fatalf("private payment stop: %+v, %v", before, err)
	}
	config := userPayGammaConfig(t)
	buyer := world.buyer(ctx, "dana-chain")
	device := buyer.Owner()
	identity := device.Sidecar().Identity()
	id := identity.NetworkId
	client := world.client(device)
	computeledger.RegisterComputeSpendableService("dana-chain", computeLedgerStripeBuyer{networkId: id})
	const paid = 10 * computeLedgerCredit
	const inference = computeLedgerCredit
	const searchAmount = 2 * computeLedgerCredit
	intent, lot := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: 10})
	world.clock.AdvanceTo(world.clock.Now().Truncate(world.settings.EnclaveInterval).Add(world.settings.EnclaveInterval))
	enclaves := newPayEnclaves(world.computeLedgerWorld, device, userPayRoomHourly)
	running := enclaves.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
	call, err := world.prepareInference(ctx, device, inference)
	if err != nil {
		t.Fatal(err)
	}
	search := computeservice.NewComputeSearchLedger(world.env, world.settings)
	requestId := sidecar.NewId()
	op, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, id, requestId, 1, world.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	hold, err := search.Hold(ctx, &computeservice.ComputeSearchHoldRequest{
		NetworkId: id, RequestId: requestId, Attempt: 1, OpKey: op, Minute: minute,
		SidecarId: identity.SidecarId, MemberId: &device.MemberId, CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: searchAmount,
	})
	if err != nil || hold == nil || !hold.Admitted || hold.OpKey != op {
		t.Fatalf("reserve the simulated search: %+v, %v", hold, err)
	}
	funded, err := client.Balance(ctx)
	if err != nil || funded == nil || funded.BalanceNanoUsd != paid || funded.HeldNanoUsd <= inference+searchAmount {
		t.Fatalf("missing an in-flight reservation: %+v, %v", funded, err)
	}
	incident := interruptUserPayTopup(ctx, t, stop, config)
	if incident.Revision != before.Revision+1 {
		t.Fatal("the manual incident did not advance exactly once")
	}
	after, err := client.Balance(ctx)
	if err != nil || after == nil || after.BalanceNanoUsd != funded.BalanceNanoUsd || after.AvailableNanoUsd != funded.AvailableNanoUsd ||
		after.HeldNanoUsd != funded.HeldNanoUsd || after.Version != funded.Version {
		t.Fatalf("payment stop mutated the wallet: %+v, %v", after, err)
	}
	enclaves.refuseCreation(ctx)
	if err := world.reportInference(ctx, call, true); err != nil {
		t.Fatal(err)
	}
	state, err := search.Settle(ctx, &computeservice.ComputeSearchSettleRequest{
		NetworkId: id, OpKey: op, Outcome: &computemodel.ComputeOpOutcome{AmountNanoUsd: searchAmount, CostNanoUsd: searchAmount / 2,
			Units: computemodel.ComputeUnits{Searches: 1}, EndTime: world.clock.Now(), SettleTime: world.clock.Now()},
	})
	if err != nil || state != computeledger.ComputeSettleSettled {
		t.Fatalf("settle the accepted search: %v, %v", state, err)
	}
	key := enclaves.closeFirstSlot(ctx, running, userPayRoomSeconds*time.Second)
	world.book(ctx, id, 3)
	world.book(ctx, id, 0)
	readUserPaySpend(ctx, t, client, map[sidecar.Id]userPayCharge{
		call.OpKey: {kind: sidecar.ComputeChargeKindInference, member: device.MemberId, amount: inference, units: sidecar.ComputeUnits{InputTokens: 100, OutputTokens: 20}},
		op:         {kind: sidecar.ComputeChargeKindWebSearch, member: device.MemberId, amount: searchAmount, units: sidecar.ComputeUnits{Searches: 1}},
		key:        {kind: sidecar.ComputeChargeKindEnclaveRun, member: device.MemberId, amount: userPayRoomDebit, units: sidecar.ComputeUnits{Seconds: userPayRoomSeconds}},
	})
	const rest = paid - inference - searchAmount - userPayRoomDebit
	checkUserPayWallet(ctx, world, client, rest, 0)
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	if err := world.clearLedgerProjection(ctx, buyer); err != nil {
		t.Fatal(err)
	}
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	if _, err := computeledger.ComputeRebuild(world.env, ctx, world.settings, id, world.inferenceBudgets); err != nil {
		t.Fatal(err)
	}
	stop = computeservice.NewComputeChainStop(db)
	requireUserPayStopped(ctx, t, stop, config, incident)
	enclaves.refuseCreation(ctx)
	checkUserPayWallet(ctx, world, client, rest, 0)
	returnUserPayCredit(ctx, world, client, client, intent, lot.LotId, paid, rest)
	checkUserPayWallet(ctx, world, client, 0, 0)

	// Advance the private billing clock only. Approval validity uses the
	// primary's independent wall clock and real signature checks.
	world.clock.Advance(24 * time.Hour)
	keys, proof := clearUserPayIncident(ctx, t, stop, incident)
	checkUserPayWallet(ctx, world, client, 0, 0)
	pages := []string{}
	external := uint32(0)
	watch, err := computeservice.NewComputeChainWatch(db, config, func(ctx context.Context, wallets [][32]byte) (int64, []uint32, error) {
		if len(wallets) != 2 || wallets[0] != [32]byte{1} || wallets[1] != [32]byte{3} {
			t.Fatal("watcher selected an unexpected account")
		}
		return 100, []uint32{0, external}, ctx.Err()
	}, 1, func(kind string) { pages = append(pages, kind) })
	if err != nil {
		t.Fatal(err)
	}
	if err := watch.Run(ctx); err != nil || len(pages) != 0 {
		t.Fatalf("unexpected quiet-watch page: %v, %v", pages, err)
	}
	external++
	if err := watch.Run(ctx); err != nil || len(pages) != 1 || pages[0] != computeservice.ComputeAlarmChainStopped {
		t.Fatalf("unrecorded transfer did not page: %v, %v", pages, err)
	}
	automatic, err := stop.Status(ctx)
	if err != nil || automatic == nil || automatic.Revision != incident.Revision+2 || automatic.RecordedBy != "compute_chain_stop_watch" ||
		automatic.IncidentId == incident.IncidentId {
		t.Fatalf("missing the new incident: %+v, %v", automatic, err)
	}
	if _, err := stop.Clear(ctx, keys, proof); err == nil {
		t.Fatal("a stale signature cleared a later incident")
	}
	requireUserPayStopped(ctx, t, stop, config, automatic)
	checkUserPayWallet(ctx, world, client, 0, 0)
}

func (self *payEnclaves) refuseCreation(ctx context.Context) {
	t := self.world.t
	t.Helper()
	ref := computeservice.EnclaveIncarnation{NetworkId: self.device.Sidecar().Identity().NetworkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
	req, err := self.request(ref, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
	if err != nil {
		t.Fatal(err)
	}
	before := len(self.provider.Calls())
	got, err := self.rooms.Create(ctx, req)
	if got != nil || !errors.Is(err, computeservice.ErrEnclavePaused) || len(self.provider.Calls()) != before {
		t.Fatalf("a stopped admission reached the provider: %+v, %v", got, err)
	}
	if room, err := self.rooms.Read(ctx, ref); room != nil || !errors.Is(err, computeservice.ErrEnclaveNotFound) {
		t.Fatalf("a refused admission reached the room journal: %+v, %v", room, err)
	}
}

// Public identities from the private fixture. There is no provider URL.
func userPayGammaConfig(t testing.TB) *computeservice.GammaTreasuryConfig {
	t.Helper()
	a, b, c := computeservice.GammaAccountId{1}, computeservice.GammaAccountId{2}, computeservice.GammaAccountId{3}
	text := fmt.Sprintf("mint_coldkey: %s\nproviders:\n  engy:\n    method: gamma\n    netuid: 53\n    service_hotkey: %s\n    api_key_hotkey: %s\n    floor_usd: 200\n  chutes:\n    method: manual\n    netuid: 64\n    floor_usd: 500\n", a.Ss58(), b.Ss58(), c.Ss58())
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// Stop during the first synthetic action. Its receipt must survive, and
// no withdrawal, mint or spend can even be prepared.
func interruptUserPayTopup(ctx context.Context, t testing.TB, stop *computeservice.ComputeChainStop, config *computeservice.GammaTreasuryConfig) *computemodel.ComputeChainStopState {
	t.Helper()
	var incident *computemodel.ComputeChainStopState
	prepared, signed, recorded := 0, 0, 0
	prepare := func(ctx context.Context, triple computeservice.GammaProviderTriple, amount int64, kind computemodel.ComputeGammaOpKind) (*computeservice.GammaPreparedStep, error) {
		prepared++
		if kind != computemodel.ComputeGammaOpBuy || amount != computeLedgerCredit {
			t.Fatal("prepared a second action")
		}
		return &computeservice.GammaPreparedStep{
			Triple: triple, Kind: kind, Quote: &computeservice.GammaMintQuote{Head: 1, FeedBlock: 1},
			Sign: func(ctx context.Context) (*computemodel.ComputeGammaOp, error) {
				signed++
				var err error
				incident, err = stop.Set(ctx, "operator-one", "private chain alarm")
				return &computemodel.ComputeGammaOp{Kind: kind}, err
			},
		}, nil
	}
	record := func(row *computemodel.ComputeGammaOp) error {
		if row == nil || row.Kind != computemodel.ComputeGammaOpBuy {
			t.Fatal("unrecognized receipt")
		}
		recorded++
		return nil
	}
	err := computeservice.GammaOperatorTopup(ctx, stop, config, computeservice.DefaultGammaTreasurySettings(), computeservice.ComputeProviderIdEngy, computeLedgerCredit, prepare, record)
	if !errors.Is(err, computeservice.ErrGammaPaymentPaused) || prepared != 1 || signed != 1 || recorded != 1 || incident == nil ||
		incident.SetTime == nil || incident.Revision%2 != 1 {
		t.Fatalf("top-up interruption: %d prepared, %d signed, %d recorded, %v", prepared, signed, recorded, err)
	}
	requireUserPayStopped(ctx, t, stop, config, incident)
	return incident
}

func requireUserPayStopped(ctx context.Context, t testing.TB, stop *computeservice.ComputeChainStop, config *computeservice.GammaTreasuryConfig, incident *computemodel.ComputeChainStopState) {
	t.Helper()
	if standing, err := stop.Standing(ctx); err != nil || !standing {
		t.Fatalf("expected the primary stop: %t, %v", standing, err)
	}
	got, err := stop.Set(ctx, "another-reader", "retry the standing stop")
	if err != nil || got == nil || got.IncidentId != incident.IncidentId || got.Revision != incident.Revision {
		t.Fatalf("a retry replaced the stop: %+v, %v", got, err)
	}
	prepared := false
	err = computeservice.GammaOperatorTopup(ctx, stop, config, computeservice.DefaultGammaTreasurySettings(), computeservice.ComputeProviderIdEngy, computeLedgerCredit,
		func(context.Context, computeservice.GammaProviderTriple, int64, computemodel.ComputeGammaOpKind) (*computeservice.GammaPreparedStep, error) {
			prepared = true
			return nil, errors.New("unexpected venue contact")
		}, func(*computemodel.ComputeGammaOp) error { return errors.New("unexpected chain receipt") })
	if !errors.Is(err, computeservice.ErrGammaPaymentPaused) || prepared {
		t.Fatal("a stopped retry reached the venue")
	}
}

// Sign only the local incident challenge. The fixture generates both
// operators' keys in memory and passes only public keys to the parser.
func clearUserPayIncident(ctx context.Context, t testing.TB, stop *computeservice.ComputeChainStop, incident *computemodel.ComputeChainStopState) (*computeservice.ComputeChainOperators, *computeservice.ComputeChainClear) {
	t.Helper()
	var file strings.Builder
	file.WriteString("operators:\n")
	var proofs []*computeservice.ComputeChainClear
	for _, by := range []string{"operator-one", "operator-two"} {
		private, err := rsa.GenerateKey(rand.Reader, 4096)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		postQuantum, err := mldsa.GenerateKey(mldsa.MLDSA87())
		if err != nil {
			t.Fatal(err)
		}
		format := base64.StdEncoding
		public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
		fmt.Fprintf(&file, "  %s:\n    rsa: %q\n    mldsa: %q\n", by, public, "ml-dsa-87 "+format.EncodeToString(postQuantum.PublicKey().Bytes()))
		proof := &computeservice.ComputeChainClear{By: by, Env: "private-pay", IncidentId: incident.IncidentId, Signed: *incident.SetTime}
		proof.SshSignature, err = sidecar.ComputeSshsigSign(rand.Reader, signer, "ur-release", proof.Message())
		if err != nil {
			t.Fatal(err)
		}
		signature, err := postQuantum.Sign(nil, proof.Message(), &mldsa.Options{Context: "ur-release"})
		if err != nil {
			t.Fatal(err)
		}
		proof.MldsaSignature = []byte("ml-dsa-87 ur-release " + format.EncodeToString(signature) + "\n")
		proofs = append(proofs, proof)
	}
	keys, err := computeservice.ParseComputeChainOperators([]byte(file.String()))
	if err != nil {
		t.Fatal(err)
	}
	first, err := stop.Clear(ctx, keys, proofs[0])
	if err != nil || first == nil || first.Revision != incident.Revision || first.FirstBy != proofs[0].By {
		t.Fatalf("first approval: %+v, %v", first, err)
	}
	if _, err := stop.Clear(ctx, keys, proofs[0]); err == nil {
		t.Fatal("one operator supplied both approvals")
	}
	partial := *proofs[1]
	partial.MldsaSignature = nil
	if _, err := stop.Clear(ctx, keys, &partial); err == nil {
		t.Fatal("an incomplete second approval was accepted")
	}
	if standing, err := stop.Standing(ctx); err != nil || !standing {
		t.Fatal("cleared before the second valid approval")
	}
	second, err := stop.Clear(ctx, keys, proofs[1])
	if err != nil || second == nil || second.Revision != incident.Revision+1 || second.SecondBy != proofs[1].By {
		t.Fatalf("independent second approval: %+v, %v", second, err)
	}
	if err := computeservice.GammaCheckPayment(ctx, stop); err != nil {
		t.Fatalf("payment gate stayed closed after two approvals: %v", err)
	}
	return keys, proofs[0]
}
