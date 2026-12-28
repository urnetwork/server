package controller

// The epoch 8 late-binding window's provider pool credit (owner 2026-11-29,
// st_late_binding_epoch8.go) without a database: the release client marks
// the bindings the window adds, the credit refuses epoch 8 while the
// validator release block is unset and leaves every other epoch and
// deployment alone, and epoch 8's rows give a window device its usage
// before the release.
//
// The defect: epoch 8's rows head-excluded a device bound only through the
// window for all of epoch 8, while its fleet's head score counts only from
// the validator release that carries the window, so the device earned in
// neither tier from its landing until that release.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The bindings the window adds are marked, and only they: an ordinary binding
// in force for epoch 8 is not, nor is any binding read for epoch 9.
func TestCoreStClientBindingsAtMarksEpoch8WindowBindings(t *testing.T) {
	client := newStLateBindingClient(t, 9_650_500)
	clients := [][16]byte{stLateBindingLate, stLateBindingLast, stLateBindingBefore, stLateBindingAfter, stLateBindingNormal}
	bindings, err := client.BindingsAt(t.Context(), clients, 8, 9_600_028, 9_650_428)
	if err != nil {
		t.Fatal(err)
	}
	want := []bool{true, true, false, false, false}
	for index, binding := range bindings {
		if binding.Epoch8Window != want[index] || binding.Epoch8Window && !binding.Active {
			t.Fatalf("client %x at epoch 8: window %t, want %t (%+v)", clients[index][0], binding.Epoch8Window, want[index], binding)
		}
	}
	if !bindings[4].Active {
		t.Fatalf("the ordinary binding is not active for epoch 8: %+v", bindings[4])
	}
	nine, err := client.BindingsAt(t.Context(), clients, 9, 9_650_428, 9_650_428)
	if err != nil {
		t.Fatal(err)
	}
	for index, binding := range nine {
		if !binding.Active || binding.Epoch8Window {
			t.Fatalf("client %x at epoch 9: %+v", clients[index][0], binding)
		}
	}
}

// stEpoch8CreditChain answers the credit's one chain read, a block's
// timestamp, as the builder tests do, and counts it.
type stEpoch8CreditChain struct {
	*stubStClient
	blockTimeCalls int
}

func (self *stEpoch8CreditChain) BlockTime(ctx context.Context, block uint64) (time.Time, error) {
	self.blockTimeCalls++
	return ledgerV2BuildTime(block), nil
}

// The SN25 mainnet deployment, whose epoch 8 has the window.
func stEpoch8CreditConfig() *StConfig {
	cfg := ledgerV2TestConfig()
	cfg.ChainId, cfg.ContractAddress = 964, stLateBindingCoordinator
	return cfg
}

// Epoch 8 of the mainnet coordinator, blocks 9,600,028 to 9,650,428, and
// epoch 9 after it, timed as the builder tests time blocks.
func stEpoch8CreditAuthority(epoch uint64) *StPayoutEpochAuthority {
	start, end := uint64(9_600_028), uint64(9_650_428)
	if epoch == 9 {
		start, end = 9_650_428, 9_700_828
	}
	return &StPayoutEpochAuthority{Epoch: epoch, PolicyHash: ledgerV2BuildPolicy,
		Start:     protocol.ClientKeyEffectiveBoundary{Block: start, Hash: [32]byte{1}, Epoch: epoch},
		End:       protocol.ClientKeyEffectiveBoundary{Block: end, Hash: [32]byte{1}, Epoch: epoch + 1},
		StartTime: ledgerV2BuildTime(start), EndTime: ledgerV2BuildTime(end)}
}

// While the validator release block is unset, epoch 8 of the mainnet
// coordinator refuses, naming the constant; epoch 9, and epoch 8 of any other
// deployment, take no credit and read nothing. A set block cuts epoch 8 at
// its timestamp, a block past the epoch at its end, and a block before the
// epoch refuses.
func TestStEpoch8LateBindingPoolCreditRefusesAnUnsetReleaseBlock(t *testing.T) {
	ctx := t.Context()
	cfg := stEpoch8CreditConfig()
	chain := &stEpoch8CreditChain{stubStClient: newStubStClient(&StEpochState{})}
	eight := stEpoch8CreditAuthority(8)

	credit, err := stEpoch8LateBindingPoolCreditAt(ctx, cfg, chain, 8, eight, 0)
	if !errors.Is(err, ErrStEpoch8LateBindingValidatorReleaseBlockUnset) || credit != nil || !strings.Contains(err.Error(), "StEpoch8LateBindingValidatorReleaseBlock") {
		t.Fatalf("epoch 8 with the release block unset: %+v %v", credit, err)
	}
	if credit, err := stEpoch8LateBindingPoolCreditAt(ctx, cfg, chain, 9, stEpoch8CreditAuthority(9), 0); credit != nil || err != nil {
		t.Fatalf("epoch 9: %+v %v", credit, err)
	}
	testnet := ledgerV2TestConfig()
	if credit, err := stEpoch8LateBindingPoolCreditAt(ctx, testnet, chain, 8, eight, 0); credit != nil || err != nil {
		t.Fatalf("epoch 8 of another deployment: %+v %v", credit, err)
	}
	if chain.blockTimeCalls != 0 {
		t.Fatalf("read %d block times without a credit", chain.blockTimeCalls)
	}

	credit, err = stEpoch8LateBindingPoolCreditAt(ctx, cfg, chain, 8, eight, 9_612_000)
	if err != nil || credit == nil || !credit.Split.Equal(ledgerV2BuildTime(9_612_000)) || chain.blockTimeCalls != 1 {
		t.Fatalf("epoch 8 released at block 9,612,000: %+v %v", credit, err)
	}
	credit, err = stEpoch8LateBindingPoolCreditAt(ctx, cfg, chain, 8, eight, 9_650_428)
	if err != nil || credit == nil || !credit.Split.Equal(eight.EndTime) || chain.blockTimeCalls != 1 {
		t.Fatalf("epoch 8 released at its close: %+v %v", credit, err)
	}
	if _, err := stEpoch8LateBindingPoolCreditAt(ctx, cfg, chain, 8, eight, 9_600_027); err == nil {
		t.Fatal("a release block before epoch 8 is accepted")
	}

	// the rows builder refuses epoch 8 before it reads anything
	previousCfg, previousClient := stConfigInstance, stClientInstance
	t.Cleanup(func() { stConfigInstance, stClientInstance = previousCfg, previousClient })
	builder := &ledgerV2BuildChain{stubStClient: newStubStClient(&StEpochState{}), authorities: map[uint64]*StPayoutEpochAuthority{8: eight}}
	cfg.PolicyHash = ledgerV2BuildPolicy
	SetStConfig(cfg)
	SetStClient(builder)
	rows, _, _, err := stLedgerV2AmendedEpochRowsAt(ctx, 8, model.StExtenderAmendment{}, nil, false, model.StEpochUsageSlices{}, nil, 0)
	if !errors.Is(err, ErrStEpoch8LateBindingValidatorReleaseBlockUnset) || rows != nil {
		t.Fatalf("epoch 8's rows with the release block unset: %d rows, %v", len(rows), err)
	}
}

// A device bound only through the window keeps a row for its usage before the
// release, not head excluded, and none when it had none; a device bound by an
// ordinary binding stays head excluded with its whole usage, and an unbound
// device keeps its whole usage. The rows stay in client id order.
func TestStEpoch8LateBindingPoolRows(t *testing.T) {
	window, idle, normal, unbound := server.Id{0x01}, server.Id{0x02}, server.Id{0x03}, server.Id{0x04}
	rows := []protocol.LedgerUsageRow{
		{ClientID: [16]byte(window), Coldkey: [32]byte{0xa1}, UsageBytes: 147},
		{ClientID: [16]byte(idle), Coldkey: [32]byte{0xa2}, UsageBytes: 30},
		{ClientID: [16]byte(normal), Coldkey: [32]byte{0xa3}, UsageBytes: 260},
		{ClientID: [16]byte(unbound), Coldkey: [32]byte{0xa4}, UsageBytes: 75},
	}
	before := []*model.StProviderUsage{
		{ClientId: window, NetworkId: server.Id{0x11}, PayoutByteCount: 100},
		{ClientId: normal, NetworkId: server.Id{0x13}, PayoutByteCount: 200},
		{ClientId: unbound, NetworkId: server.Id{0x14}, PayoutByteCount: 50},
	}
	excluded := map[[16]byte]*StFleetBindingState{
		[16]byte(window): {Active: true, Generation: 1, ValidFrom: 8, ValidTo: 20, Epoch8Window: true},
		[16]byte(idle):   {Active: true, Generation: 1, ValidFrom: 8, ValidTo: 20, Epoch8Window: true},
		[16]byte(normal): {Active: true, Generation: 1, ValidFrom: 8, ValidTo: 19},
	}
	out, err := stEpoch8LateBindingPoolRows(slices.Clone(rows), before, excluded)
	if err != nil {
		t.Fatal(err)
	}
	want := []protocol.LedgerUsageRow{
		{ClientID: [16]byte(window), Coldkey: [32]byte{0xa1}, UsageBytes: 100},
		{ClientID: [16]byte(normal), Coldkey: [32]byte{0xa3}, UsageBytes: 260, HeadExcluded: true},
		{ClientID: [16]byte(unbound), Coldkey: [32]byte{0xa4}, UsageBytes: 75},
	}
	if !slices.Equal(out, want) {
		t.Fatalf("rows %+v, want %+v", out, want)
	}
	// usage before the release can't exceed the epoch's
	before[0].PayoutByteCount = 148
	if _, err := stEpoch8LateBindingPoolRows(slices.Clone(rows), before, excluded); err == nil {
		t.Fatal("more usage before the release than in the epoch is accepted")
	}
	// the same rows without the window's bindings are head excluded as before
	plain := map[[16]byte]*StFleetBindingState{[16]byte(normal): excluded[[16]byte(normal)]}
	out, err = stEpoch8LateBindingPoolRows(slices.Clone(rows), nil, plain)
	if err != nil || len(out) != 4 || out[2].UsageBytes != 260 || !out[2].HeadExcluded || out[0].HeadExcluded || out[0].UsageBytes != 147 {
		t.Fatalf("rows without window bindings %+v %v", out, err)
	}
}
