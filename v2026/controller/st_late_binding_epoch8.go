package controller

// The epoch 8 late-binding window (sn protocol/fleet_late_binding_epoch8.go)
// on the coordinator's bindingAt reads: a binding signed from epoch 9 that
// landed in blocks 9,600,028 through 9,615,060 also counts for epoch 8. The
// release client applies it to every bindingAt it reads, through sn's
// stabi.Epoch8BindingsAt, so head exclusion, the extender and capture the flag
// censuses, the capture the flag draw and GET /sn/head answer as the SN25
// validator does. It marks the bindings the window adds (Epoch8Window).
//
// Epoch 8's provider rows treat those bindings apart (owner, 2026-11-29: credit
// pool share until release). A device bound for epoch 8 only through the
// window keeps its epoch 8 provider pool share for the work measured before
// the SN25 validator release that carries the window went live, and its
// fleet's head score counts from then on: its row holds its usage of the
// contracts that closed before that block's timestamp, not head excluded,
// and none of its later work, which its fleet's head score pays. The releases
// went live about a day later than planned, and without this a window device
// earned in neither tier until they did. Every other device, every other
// epoch and every other deployment is unchanged. The validator's audit holds
// epoch 8's provider rows to the coordinator's own bindingAt answers for the
// same reason (sn validator ProviderHeadBindings), and the extender and
// capture the flag censuses and the draw still leave a window device out of
// epoch 8.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/stabi"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// StEpoch8LateBindingValidatorReleaseBlock is the block at which the SN25
// validator release that carries the epoch 8 late-binding window went live
// on mainnet: the first block whose measured work the validator could score
// with the window, so a window device's fleet earns head score for its work
// from this block on. Epoch 8's provider rows count a window device's
// contracts that closed before this block's timestamp, and none from it on
// (stEpoch8LateBindingPoolCreditAt).
//
// It is one fixed block of the SN25 mainnet chain, for epoch 8 only, like the
// window's own blocks: there is no setting, and no other epoch or deployment
// has one. It is unknown until the release is live, so it is 0, unset, and
// while it is unset epoch 8's provider rows refuse to build
// (ErrStEpoch8LateBindingValidatorReleaseBlockUnset): a payout never runs on
// a guessed boundary. A one-line commit sets it once the release is live.
const StEpoch8LateBindingValidatorReleaseBlock uint64 = 9_617_575

// ErrStEpoch8LateBindingValidatorReleaseBlockUnset refuses epoch 8's provider
// rows on the SN25 mainnet coordinator while
// StEpoch8LateBindingValidatorReleaseBlock is unset.
var ErrStEpoch8LateBindingValidatorReleaseBlockUnset = errors.New("st ledger v2: epoch 8's provider rows need controller.StEpoch8LateBindingValidatorReleaseBlock, the block at which the SN25 validator release that carries the epoch 8 late-binding window went live, and it is unset (0); set it to that block before epoch 8's rows are built")

func stBindingAtOutput(binding *StFleetBindingState) stabi.BindingAtOutput {
	return stabi.BindingAtOutput{Active: binding.Active, Record: stabi.STCoordinatorBindingRecord{
		FleetId: binding.FleetId, Hotkey: binding.Hotkey, ClientKey: binding.ClientKey, CommitmentHash: binding.CommitmentHash,
		Generation: binding.Generation, ValidFromEpoch: binding.ValidFrom, ValidToEpoch: binding.ValidTo,
		CleanedAtEpoch: binding.CleanedAtEpoch, Uid: binding.Uid, Cleaned: binding.Cleaned,
	}}
}

func stFleetBindingStateOf(out stabi.BindingAtOutput) *StFleetBindingState {
	return &StFleetBindingState{
		Active: out.Active, FleetId: out.Record.FleetId, Hotkey: out.Record.Hotkey,
		ClientKey: out.Record.ClientKey, CommitmentHash: out.Record.CommitmentHash,
		Generation: out.Record.Generation, ValidFrom: out.Record.ValidFromEpoch,
		ValidTo: out.Record.ValidToEpoch, CleanedAtEpoch: out.Record.CleanedAtEpoch,
		Uid: out.Record.Uid, Cleaned: out.Record.Cleaned,
	}
}

// stEpoch8BindingsAt applies the window to bindings, bindingAt(clientIds[i],
// epoch) read at block through client. The window's own reads go through the
// same client: bindingAt(client, 9) at block and at the window's two fixed
// blocks. Outside the window it returns bindings unchanged and reads nothing.
// The window only ever turns an unbound answer into its window binding, which
// is marked Epoch8Window.
func (self *CoreStClient) stEpoch8BindingsAt(ctx context.Context, client *ethclient.Client, block uint64, clientIds [][16]byte, epoch uint64, bindings []*StFleetBindingState) ([]*StFleetBindingState, error) {
	answers := make([]stabi.BindingAtOutput, len(bindings))
	for index, binding := range bindings {
		if binding == nil {
			return bindings, nil
		}
		answers[index] = stBindingAtOutput(binding)
	}
	read := func(ctx context.Context, at uint64, ids [][16]byte, epoch uint64) ([]stabi.BindingAtOutput, error) {
		states, err := stReadBindingsAt(ctx, client, self.coordinator, self.cfg.ContractAddress, at, ids, epoch)
		if err != nil {
			return nil, err
		}
		out := make([]stabi.BindingAtOutput, len(states))
		for index, state := range states {
			out[index] = stBindingAtOutput(state)
		}
		return out, nil
	}
	windowed, err := stabi.Epoch8BindingsAt(ctx, self.cfg.ChainId, self.cfg.ContractAddress, epoch, block, clientIds, answers, read)
	if err != nil {
		return nil, err
	}
	out := make([]*StFleetBindingState, len(windowed))
	for index := range windowed {
		if windowed[index] == answers[index] {
			out[index] = bindings[index]
		} else {
			out[index] = stFleetBindingStateOf(windowed[index])
			out[index].Epoch8Window = true
		}
	}
	return out, nil
}

// stEpoch8LateBindingPoolCredit is the provider pool credit an epoch's rows
// take: Split is the time epoch 8's read is cut at, before which a window
// device's contracts count.
type stEpoch8LateBindingPoolCredit struct {
	ReleaseBlock uint64
	Split        time.Time
}

// stEpoch8LateBindingPoolCreditAt is the provider pool credit of epoch's rows
// under cfg's deployment, for a validator release live from releaseBlock
// (StEpoch8LateBindingValidatorReleaseBlock): nil, no credit and no read, for
// every epoch but epoch 8 and every deployment but the SN25 mainnet
// coordinator. For epoch 8 there, an unset releaseBlock refuses, as does one
// before the epoch's first block. The cut is releaseBlock's timestamp, or the
// epoch's end when the release went live after the epoch closed.
func stEpoch8LateBindingPoolCreditAt(ctx context.Context, cfg *StConfig, client StClient, epoch uint64, authority *StPayoutEpochAuthority, releaseBlock uint64) (*stEpoch8LateBindingPoolCredit, error) {
	if epoch != protocol.Epoch8LateBindingEpoch || !protocol.Epoch8LateBindingDeployment(cfg.ChainId, [20]byte(cfg.ContractAddress)) {
		return nil, nil
	}
	if releaseBlock == 0 {
		return nil, ErrStEpoch8LateBindingValidatorReleaseBlockUnset
	}
	if authority == nil || authority.Epoch != epoch || !authority.StartTime.Before(authority.EndTime) {
		return nil, fmt.Errorf("st ledger v2: epoch %d's provider pool credit needs the epoch's authenticated window", epoch)
	}
	if releaseBlock < authority.Start.Block {
		return nil, fmt.Errorf("st ledger v2: StEpoch8LateBindingValidatorReleaseBlock %d is before epoch %d's first block %d", releaseBlock, epoch, authority.Start.Block)
	}
	credit := &stEpoch8LateBindingPoolCredit{ReleaseBlock: releaseBlock, Split: authority.EndTime}
	if releaseBlock < authority.End.Block {
		at, err := client.BlockTime(ctx, releaseBlock)
		if err != nil {
			return nil, fmt.Errorf("st ledger v2: the timestamp of StEpoch8LateBindingValidatorReleaseBlock %d: %w", releaseBlock, err)
		}
		if at.Before(authority.StartTime) || authority.EndTime.Before(at) {
			return nil, fmt.Errorf("st ledger v2: StEpoch8LateBindingValidatorReleaseBlock %d's timestamp %s is outside epoch %d's window [%s, %s)", releaseBlock, at.UTC().Format(time.RFC3339), epoch, authority.StartTime.UTC().Format(time.RFC3339), authority.EndTime.UTC().Format(time.RFC3339))
		}
		credit.Split = at
	}
	return credit, nil
}

// stEpoch8LateBindingPoolRows sets the head flags of epoch 8's rows under the
// provider pool credit: excluded maps the rows' clients with an active binding
// at either boundary to it (stHeadExcludedClients), and before is each
// client's usage of the contracts that closed before the credit's cut. A row
// bound only through the window holds its usage before the cut, not head
// excluded, and is dropped when it had none; every other row is head excluded
// exactly when it is bound, with its usage unchanged. The order is kept.
func stEpoch8LateBindingPoolRows(rows []protocol.LedgerUsageRow, before []*model.StProviderUsage, excluded map[[16]byte]*StFleetBindingState) ([]protocol.LedgerUsageRow, error) {
	beforeBytes := make(map[[16]byte]uint64, len(before))
	for _, usage := range before {
		if usage.PayoutByteCount > 0 {
			beforeBytes[stId16(usage.ClientId)] = uint64(usage.PayoutByteCount)
		}
	}
	out := make([]protocol.LedgerUsageRow, 0, len(rows))
	for _, row := range rows {
		binding := excluded[row.ClientID]
		row.HeadExcluded = binding != nil
		if binding != nil && binding.Epoch8Window {
			usage := beforeBytes[row.ClientID]
			if row.UsageBytes < usage {
				// the provider as its canonical id, the shape the log scrubber
				// hashes (server scrub.go)
				return nil, fmt.Errorf("st ledger v2: provider %s has %d bytes before the validator release of its %d in epoch %d", server.Id(row.ClientID), usage, row.UsageBytes, protocol.Epoch8LateBindingEpoch)
			}
			row.UsageBytes, row.HeadExcluded = usage, false
			if usage == 0 {
				continue
			}
		}
		out = append(out, row)
	}
	return out, nil
}
