package model

// The epoch 8 late-binding window (sn protocol/fleet_late_binding_epoch8.go)
// on the mirrored bindings: a binding signed from epoch 9 whose FleetBound
// event is in blocks 9,600,028 through 9,615,060 of the SN25 mainnet
// coordinator also counts for epoch 8. The mirrors keep each event's block, so
// they apply it exactly.
//
// Epoch 8's usage read for the window's provider pool credit (controller
// st_late_binding_epoch8.go) is here too: the epoch read once, cut at the time
// the SN25 validator release that carries the window went live.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// stDeploymentIdentity parses a deployment key, "<chain id>:<coordinator>"
// (controller StConfig.DeploymentKey).
func stDeploymentIdentity(deploymentKey StDeploymentKey) (chainId uint64, coordinator [20]byte, ok bool) {
	chain, address, found := strings.Cut(string(deploymentKey), ":")
	if !found {
		return 0, [20]byte{}, false
	}
	id, err := strconv.ParseUint(chain, 10, 64)
	if err != nil {
		return 0, [20]byte{}, false
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(address, "0x"))
	if err != nil || len(raw) != 20 || !strings.HasPrefix(address, "0x") {
		return 0, [20]byte{}, false
	}
	return id, [20]byte(raw), true
}

// GetStEpochAmendedUsageSplitInSlices reads an epoch's provider usage and
// extender pool as GetStEpochAmendedUsageInSlices does, to the same totals,
// and beside them before: each client's usage of the contracts that closed
// before split, a time in [startTime, endTime]. The epoch 8 late-binding
// window's provider pool credit reads epoch 8 so (controller
// st_late_binding_epoch8.go).
//
// The read is cut at split rather than read twice: [start, split) and [split,
// end) of the earning window are each read in one snapshot, or each in slices
// of slicing.Span, and every contract, whose terminal close time never
// changes, is read exactly once. The totals are the merge of the two, as a
// sliced read's are. An epoch the amendment does not cover is read as
// GetStEpochProviderUsageAtEpoch reads it, with its usage before split read
// again over [startTime, split), and has no pool.
//
// With checkpoints and a positive span, a root's build, the epoch is read
// through them with split as the cut (GetStEpochUsageCheckpointed): the same
// totals and usage before split, resumed from what an earlier attempt or the
// precompute read with the same split, and an epoch the amendment does not
// cover is read once, in slices.
func GetStEpochAmendedUsageSplitInSlices(
	ctx context.Context,
	epoch uint64,
	startTime time.Time,
	endTime time.Time,
	split time.Time,
	amendment StExtenderAmendment,
	measurementNetworkIds map[server.Id]bool,
	slicing StEpochUsageSlices,
) (usages []*StProviderUsage, before []*StProviderUsage, pool *StEpochExtenderPool, returnErr error) {
	if !startTime.Before(endTime) || split.Before(startTime) || endTime.Before(split) {
		return nil, nil, nil, fmt.Errorf("invalid subnet usage window [%s, %s) or split %s", startTime.UTC().Format(time.RFC3339), endTime.UTC().Format(time.RFC3339), split.UTC().Format(time.RFC3339))
	}
	if slicing.Checkpoints != nil && 0 < slicing.Span {
		read, err := GetStEpochUsageCheckpointed(ctx, &StEpochUsageSpec{Epoch: epoch, StartTime: startTime, Amendment: amendment, MeasurementNetworkIds: measurementNetworkIds, Split: &split}, endTime, slicing)
		if err != nil {
			return nil, nil, nil, err
		}
		return read.Usages, read.Before, read.Pool, nil
	}
	if !amendment.InForce(epoch) {
		if usages, returnErr = GetStEpochProviderUsageAtEpoch(ctx, epoch, startTime, endTime); returnErr != nil {
			return nil, nil, nil, returnErr
		}
		switch {
		case split.Equal(startTime):
			before = []*StProviderUsage{}
		case split.Equal(endTime):
			before = make([]*StProviderUsage, len(usages))
			for index, usage := range usages {
				copied := *usage
				before[index] = &copied
			}
		default:
			if before, returnErr = GetStEpochProviderUsageAtEpoch(ctx, epoch, startTime, split); returnErr != nil {
				return nil, nil, nil, returnErr
			}
		}
		return usages, before, nil, nil
	}
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	earningStart, earningEnd := transition.SnWindow(startTime, endTime)
	cut := split
	if cut.Before(earningStart) {
		cut = earningStart
	}
	if earningEnd.Before(cut) {
		cut = earningEnd
	}
	whole := newStEpochAmendedUsage(epoch, amendment, measurementNetworkIds)
	beforeCut := newStEpochAmendedUsage(epoch, amendment, measurementNetworkIds)
	readStart := time.Now()
	usageRows, snapshots := 0, 0
	for _, part := range []struct {
		start, end time.Time
		before     bool
	}{{earningStart, cut, true}, {cut, earningEnd, false}} {
		for sliceStart := part.start; sliceStart.Before(part.end); snapshots++ {
			sliceEnd := part.end
			if 0 < slicing.Span && sliceStart.Add(slicing.Span).Before(part.end) {
				sliceEnd = sliceStart.Add(slicing.Span)
			}
			reader, rows, err := readStEpochAmendedUsageSlice(ctx, epoch, amendment, measurementNetworkIds, sliceStart, sliceEnd, slicing)
			if err != nil {
				return nil, nil, nil, err
			}
			if err := whole.merge(reader); err != nil {
				return nil, nil, nil, err
			}
			if part.before {
				if err := beforeCut.merge(reader); err != nil {
					return nil, nil, nil, err
				}
			}
			usageRows += rows
			sliceStart = sliceEnd
		}
	}
	usages, pool = whole.result()
	before, _ = beforeCut.result()
	logStEpochAmendedUsage(epoch, usageRows, snapshots, usages, pool, time.Since(readStart))
	return usages, before, pool, nil
}

// Reads the amended usage of the contracts that closed in [sliceStart,
// sliceEnd) into a reader of its own, as GetStEpochAmendedUsageInSlices reads
// one slice: retried from nothing up to slicing.Attempts times, a refused row
// failing at once. A non-positive span reads it once, as
// GetStEpochAmendedUsageAtEpoch reads its window, past the role's
// transaction_timeout.
func readStEpochAmendedUsageSlice(
	ctx context.Context,
	epoch uint64,
	amendment StExtenderAmendment,
	measurementNetworkIds map[server.Id]bool,
	sliceStart time.Time,
	sliceEnd time.Time,
	slicing StEpochUsageSlices,
) (*stEpochAmendedUsage, int, error) {
	once := slicing.Span <= 0
	for attempt := 1; ; attempt++ {
		reader := newStEpochAmendedUsage(epoch, amendment, measurementNetworkIds)
		rows, err := func() (int, error) {
			if hook := stEpochUsageSliceHook; hook != nil && !once {
				if err := hook(sliceStart, attempt, false); err != nil {
					return 0, err
				}
			}
			rows, err := readStEpochAmendedUsageWindow(ctx, reader, sliceStart, sliceEnd, once)
			if err != nil {
				return 0, err
			}
			if hook := stEpochUsageSliceHook; hook != nil && !once {
				if err := hook(sliceStart, attempt, true); err != nil {
					return 0, err
				}
			}
			return rows, nil
		}()
		if err == nil {
			return reader, rows, nil
		}
		var refusal *stEpochUsageRefusal
		if once || errors.As(err, &refusal) || ctx.Err() != nil || max(1, slicing.Attempts) <= attempt {
			return nil, 0, fmt.Errorf("epoch %d usage slice from %s: %w", epoch, sliceStart.UTC().Format(time.RFC3339), err)
		}
		glog.Infof("[st]epoch %d amended usage slice from %s failed on attempt %d, read again: %s\n", epoch, sliceStart.UTC().Format(time.RFC3339), attempt, err)
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(slicing.RetryDelay):
		}
	}
}
