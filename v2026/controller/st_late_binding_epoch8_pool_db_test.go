package controller

// Epoch 8's provider rows under the epoch 8 late-binding window's provider
// pool credit (owner 2026-11-29, st_late_binding_epoch8.go), on a real
// database and the release client's own bindingAt reads of a simulated SN25
// mainnet coordinator: a device bound only through the window keeps its pool
// share for the contracts that closed before the validator release, and
// nothing after; an ordinary bound device, an unbound device and epoch 9 are
// as before; and epoch 8 refuses while the release block is unset.
//
// The defect: epoch 8's rows head-excluded a window device for all of epoch
// 8, with its whole usage, while its fleet's head score counts only from the
// validator release, so the device earned in neither tier until then.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/urfoundation/sn/v2026/stabi"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// stEpoch8CreditRowsChain is the SN25 mainnet coordinator for the rows: the
// release client's own BindingsAt over a coordinator that answers bindingAt
// from each client's binding versions (stLateBindingRPC), with the epoch 8
// window applied; FleetBound logs for those versions; epochs 8 and 9's
// authenticated windows; and block times as the builder tests time blocks.
type stEpoch8CreditRowsChain struct {
	*CoreStClient
	versions  map[[16]byte][]stLateBindingVersion
	finalized uint64
}

func newStEpoch8CreditRowsChain(t *testing.T, finalized uint64, versions map[[16]byte][]stLateBindingVersion) *stEpoch8CreditRowsChain {
	client := newStBlockBatchClient(t, &stLateBindingRPC{t: t, finalized: finalized, versions: versions})
	client.cfg.ChainId, client.cfg.ContractAddress = 964, stLateBindingCoordinator
	client.coordinator = stabi.NewSTCoordinator()
	return &stEpoch8CreditRowsChain{CoreStClient: client, versions: versions, finalized: finalized}
}

func (self *stEpoch8CreditRowsChain) PayoutEpochAuthority(ctx context.Context, epoch uint64) (*StPayoutEpochAuthority, error) {
	if epoch != 8 && epoch != 9 {
		return nil, fmt.Errorf("no authority for epoch %d", epoch)
	}
	return stEpoch8CreditAuthority(epoch), nil
}

func (self *stEpoch8CreditRowsChain) BlockTime(ctx context.Context, block uint64) (time.Time, error) {
	return ledgerV2BuildTime(block), nil
}

func (self *stEpoch8CreditRowsChain) FinalizedHead(ctx context.Context) (uint64, [32]byte, time.Time, error) {
	return self.finalized, [32]byte{1}, ledgerV2BuildTime(self.finalized), nil
}

func (self *stEpoch8CreditRowsChain) BlockHashes(ctx context.Context, blocks []uint64) ([][32]byte, error) {
	hashes := make([][32]byte, len(blocks))
	for index := range hashes {
		hashes[index] = [32]byte{1}
	}
	return hashes, nil
}

func (self *stEpoch8CreditRowsChain) FleetBoundEvents(ctx context.Context, fromBlock uint64, toBlock uint64) ([]*model.StChainEvent, error) {
	events := []*model.StChainEvent{}
	for clientId, versions := range self.versions {
		for _, version := range versions {
			if version.landed < fromBlock || toBlock < version.landed {
				continue
			}
			data, err := json.Marshal(model.StFleetBoundEventData{ClientId: fmt.Sprintf("0x%x", clientId), Generation: fmt.Sprintf("%d", version.generation),
				ValidFromEpoch: fmt.Sprintf("%d", version.validFrom), ValidToEpoch: fmt.Sprintf("%d", version.validTo)})
			if err != nil {
				return nil, err
			}
			events = append(events, &model.StChainEvent{BlockNumber: version.landed, BlockHash: common.Hash{1}.Hex(), TxHash: common.Hash{2, clientId[0]}.Hex(), Kind: model.StFleetBoundEventKind, DataJson: string(data)})
		}
	}
	slices.SortFunc(events, func(a, b *model.StChainEvent) int {
		if a.BlockNumber != b.BlockNumber {
			return int(a.BlockNumber) - int(b.BlockNumber)
		}
		return strings.Compare(a.DataJson, b.DataJson)
	})
	for index := range events {
		events[index].LogIndex = index
	}
	return events, nil
}

// Epoch 8's rows with the validator release live from block 9,612,000.
//
//   - window: bound in the window at 9,600,029. 60 + 40 bytes closed before the
//     release, 7 closed in the release block's second and 40 after: a row of
//     100, not head excluded.
//   - idle: bound in the window, with work only after the release: no row.
//   - late: bound in the window at 9,614,000, after the release: its 100 bytes
//     before the release count; the 20 between the release and its landing
//     and the 30 after do not.
//   - normal: bound in epoch 7 from epoch 8: head excluded with all 260 bytes.
//   - after: signed from epoch 9, landed past the window: unbound for epoch 8,
//     all 75 bytes.
//   - unbound: never bound: all 75 bytes.
//
// The same rows come from the read in slices and, with the extender amendment
// out of force, from the reader before it. Unset, the release block refuses
// epoch 8. Epoch 9 is read as before, with the release block unset too: the
// window device is bound from epoch 9 and head excluded with its epoch 9
// usage.
func TestStLedgerV2Epoch8RowsCreditAWindowDeviceUntilTheValidatorRelease(t *testing.T) {
	outer := t
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2BuildFixture(t)
		f.cfg.ChainId, f.cfg.ContractAddress, f.cfg.DeployBlock = 964, stLateBindingCoordinator, 9_559_001
		window, idle, late, normal, after, unbound := server.Id{0x01}, server.Id{0x02}, server.Id{0x03}, server.Id{0x04}, server.Id{0x05}, server.Id{0x06}
		chain := newStEpoch8CreditRowsChain(outer, 9_700_900, map[[16]byte][]stLateBindingVersion{
			[16]byte(window): {{landed: 9_600_029, generation: 1, validFrom: 9, validTo: 20}},
			[16]byte(idle):   {{landed: 9_605_000, generation: 1, validFrom: 9, validTo: 20}},
			[16]byte(late):   {{landed: 9_614_000, generation: 1, validFrom: 9, validTo: 20}},
			[16]byte(normal): {{landed: 9_560_000, generation: 1, validFrom: 8, validTo: 19}},
			[16]byte(after):  {{landed: 9_615_061, generation: 1, validFrom: 9, validTo: 20}},
		})
		SetStClient(chain)

		release := uint64(9_612_000)
		released := ledgerV2BuildTime(release)
		at := ledgerV2BuildTime
		network := map[server.Id]server.Id{}
		usage := func(clientId server.Id, bytes int64) ledgerV2BuildUsage {
			if network[clientId] == (server.Id{}) {
				network[clientId] = server.NewId()
			}
			return ledgerV2BuildUsage{clientId, network[clientId], bytes}
		}
		f.contract(at(9_600_100), usage(window, 60))
		f.contract(released.Add(-time.Microsecond), usage(window, 40))
		f.contract(released, usage(window, 7))
		f.contract(at(9_640_000), usage(window, 40))
		f.contract(at(9_630_000), usage(idle, 30))
		f.contract(at(9_601_000), usage(late, 100))
		f.contract(at(9_613_000), usage(late, 20))
		f.contract(at(9_620_000), usage(late, 30))
		f.contract(at(9_601_000), usage(normal, 200))
		f.contract(at(9_640_000), usage(normal, 60))
		f.contract(at(9_601_000), usage(after, 70))
		f.contract(at(9_640_000), usage(after, 5))
		f.contract(at(9_601_000), usage(unbound, 50))
		f.contract(at(9_640_000), usage(unbound, 25))
		// epoch 9
		f.contract(at(9_660_000), usage(window, 80))
		f.contract(at(9_660_000), usage(unbound, 10))

		want := ledgerV2SortedRows(
			ledgerV2Row(window, [32]byte{}, 100, false),
			ledgerV2Row(late, [32]byte{}, 100, false),
			ledgerV2Row(normal, [32]byte{}, 260, true),
			ledgerV2Row(after, [32]byte{}, 75, false),
			ledgerV2Row(unbound, [32]byte{}, 75, false),
		)
		amended := model.StExtenderAmendment{FirstEpoch: 8, PlatformEndpoints: model.StPlatformEndpointSet{}}
		// a root's build reads through checkpoints (st_ledger_v2_epoch_read.go)
		checkpointed := model.StEpochUsageSlices{Span: 6 * time.Hour, Attempts: 1, Checkpoints: &model.StEpochUsageCheckpoints{Store: stLedgerV2CheckpointStore{}, Scope: stLedgerV2CheckpointScope(f.cfg)}}
		for _, c := range []struct {
			name      string
			amendment model.StExtenderAmendment
			pool      *stExtenderPoolConfig
			slicing   model.StEpochUsageSlices
		}{
			{"amended, one read", amended, &stExtenderPoolConfig{}, model.StEpochUsageSlices{}},
			{"amended, in slices", amended, &stExtenderPoolConfig{}, model.StEpochUsageSlices{Span: 6 * time.Hour, Attempts: 1}},
			{"amended, through checkpoints", amended, &stExtenderPoolConfig{}, checkpointed},
			{"before the amendment", model.StExtenderAmendment{}, nil, model.StEpochUsageSlices{}},
			{"before the amendment, through checkpoints", model.StExtenderAmendment{}, nil, checkpointed},
		} {
			rows, _, _, err := stLedgerV2AmendedEpochRowsAt(f.ctx, 8, c.amendment, c.pool, false, c.slicing, nil, release)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if !slices.Equal(rows, want) {
				t.Fatalf("%s: epoch 8 rows\n%+v\nwant\n%+v", c.name, rows, want)
			}
		}

		// The precompute cuts epoch 8 where its build does, at the release's
		// time, ended or running, and leaves the epoch to the build while the
		// release block is unset; epoch 9 has no cut.
		eight := stEpoch8CreditAuthority(8)
		if split, read, err := stLedgerV2PrecomputeSplit(f.ctx, f.cfg, chain, &StEpochState{Epoch: 9}, 8, eight, false, release); err != nil || !read || split == nil || !split.Equal(released) {
			t.Fatalf("epoch 8's precompute split %v (%v): %v", split, read, err)
		}
		runningState := &StEpochState{Epoch: 8, EpochStartBlock: eight.Start.Block, TEpochBlocks: eight.End.Block - eight.Start.Block, HeadBlock: 9_620_000, HeadBlockTime: ledgerV2BuildTime(9_620_000)}
		runningEight := &StPayoutEpochAuthority{Epoch: 8, PolicyHash: eight.PolicyHash, Start: eight.Start, StartTime: eight.StartTime}
		if split, read, err := stLedgerV2PrecomputeSplit(f.ctx, f.cfg, chain, runningState, 8, runningEight, true, release); err != nil || !read || split == nil || !split.Equal(released) {
			t.Fatalf("the running epoch 8's precompute split %v (%v): %v", split, read, err)
		}
		if split, read, err := stLedgerV2PrecomputeSplit(f.ctx, f.cfg, chain, &StEpochState{Epoch: 9}, 8, eight, false, 0); err != nil || read || split != nil {
			t.Fatalf("epoch 8's precompute with the release block unset: %v (%v): %v", split, read, err)
		}
		if split, read, err := stLedgerV2PrecomputeSplit(f.ctx, f.cfg, chain, &StEpochState{Epoch: 10}, 9, stEpoch8CreditAuthority(9), false, release); err != nil || !read || split != nil {
			t.Fatalf("epoch 9's precompute split %v (%v): %v", split, read, err)
		}

		// What a precompute reads with that cut, the build resumes: from a
		// fresh store, the precompute reads epoch 8 through its end, and the
		// build then reads no slice and gives the same rows.
		SetStLedgerV2ObjectStore(server.NewLocalBlobStore(t.TempDir(), "test"))
		split := released
		spec := &model.StEpochUsageSpec{Epoch: 8, StartTime: eight.StartTime, Amendment: amended, MeasurementNetworkIds: stExtenderPoolMeasurementNetworks(f.ctx, &stExtenderPoolConfig{}), Split: &split}
		end := eight.EndTime
		if through, done, err := model.AdvanceStEpochUsageCheckpoint(f.ctx, spec, &end, end.Add(time.Hour), checkpointed); err != nil || !done || !through.Equal(end) {
			t.Fatalf("epoch 8 precompute: through %s, done %v: %v", through, done, err)
		}
		slicesRead := 0
		restoreHook := model.Testing_SetStEpochUsageSliceHook(func(sliceStart time.Time, attempt int, read bool) error {
			if !read {
				slicesRead++
			}
			return nil
		})
		rows, _, _, err := stLedgerV2AmendedEpochRowsAt(f.ctx, 8, amended, &stExtenderPoolConfig{}, false, checkpointed, nil, release)
		restoreHook()
		if err != nil || !slices.Equal(rows, want) || slicesRead != 0 {
			t.Fatalf("epoch 8 after its precompute: %d slices read, rows %+v: %v", slicesRead, rows, err)
		}

		// unset, the release block refuses epoch 8
		if rows, _, _, err := stLedgerV2AmendedEpochRowsAt(f.ctx, 8, amended, &stExtenderPoolConfig{}, false, model.StEpochUsageSlices{}, nil, 0); !errors.Is(err, ErrStEpoch8LateBindingValidatorReleaseBlockUnset) || rows != nil {
			t.Fatalf("epoch 8 with the release block unset: %d rows, %v", len(rows), err)
		}

		// epoch 9 is read as before, whatever the release block
		for _, releaseBlock := range []uint64{0, release} {
			rows, _, _, err := stLedgerV2AmendedEpochRowsAt(f.ctx, 9, amended, &stExtenderPoolConfig{}, false, model.StEpochUsageSlices{}, nil, releaseBlock)
			if err != nil {
				t.Fatalf("epoch 9 with release block %d: %v", releaseBlock, err)
			}
			if want := ledgerV2SortedRows(ledgerV2Row(window, [32]byte{}, 80, true), ledgerV2Row(unbound, [32]byte{}, 10, false)); !slices.Equal(rows, want) {
				t.Fatalf("epoch 9 rows with release block %d: %+v, want %+v", releaseBlock, rows, want)
			}
		}
	})
}
