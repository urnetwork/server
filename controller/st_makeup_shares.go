package controller

// st_makeup_shares.go — the measure of the automatic make-up (st_makeup.go). A
// pool deposit missed at an epoch's end is made up automatically, measured by the
// capture of an earlier epoch, the reference. Each of the two epochs is measured by
// the figures recorded for it: the terms in force (sn CAPTURETHEFLAG.md §2.1) and
// the payouts the chain holds.
//
//   - The reference captured C_ref in the payouts that weighted the pool. Each
//     was due the pool's share, under the reference's terms, of the providers'
//     incentive in it: beside fleets, or alone when none was weighted.
//   - Every payout of the epoch made up is due the pool's share, under that epoch's
//     terms, of the providers' incentive in it, beside fleets or alone.
//   - C_ref, times what that epoch is due over what the reference was due, is the
//     capture the epoch is held against.
//
// The providers' incentive in a payout is all of it but the reserve's. A payout that
// records none, because only the reserve was weighted, counts as the nearest one of
// its epoch that does.
//
// The payouts are read from the archive once and kept in the journal. Terms or
// payouts that can't be read are counted as a failure and tried again in the next
// run, and only the epoch they belong to waits.
//
// The first payouts of an epoch may still follow the weights of the epoch before,
// so a reference under other terms holds with a few payouts that don't show its
// share (shows).

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/urfoundation/sn/amendment"
	"github.com/urfoundation/sn/ctf"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/stmetagraph"
)

const (
	// The first epoch compared payout by payout. No entry covers one before it: sn
	// takes no entry for an epoch that has begun. Their terms are not read.
	stMakeupSharesFirstEpoch = 13
	// A channel is weighted in a payout from this part of the whole incentive on,
	// 1/100, so another validator's stray weight is none.
	stMakeupWeightedParts = 100
	// A payout shows the pool's share within this part of its terms' share, 1/50 ...
	stMakeupShareToleranceParts = 50
	// ... and a reference holds with at most this many payouts that don't, and at
	// most this part, 1/10, of those that weighted the pool.
	stMakeupShareMisfits      = 3
	stMakeupShareMisfitsParts = 10
	// The response bytes one epoch's payouts may read, metadata excluded: about
	// 3,000 a payout.
	stMakeupPayoutsBudget = 1_500_000
)

// The fleets' part of the providers' incentive with no entry in force: the
// steering theta of sn deploy/mainnet/policy-v1.yml.
var stMakeupTheta = big.NewRat(3, 10)

// The hotkeys the reserve's part of the incentive goes to, no part of the
// providers': recipient-1 and recipient-2 of sn mainnet/TREASURY-RECEIVE-SETUP.md.
var stMakeupReserveHotkeys = [][32]byte{
	common.HexToHash("0x586651027f9ee70206e36b5de704e7dfe63da194a1d955c07ee98e1d135ffb7a"),
	common.HexToHash("0x78f0d50a4ed012362a5783ef850da9deb1ff4630fde9a8dec8279f3dc520411c"),
}

// The pool's part of the providers' incentive in a payout, by an epoch's terms.
type stMakeupShares struct {
	// beside weighted fleets
	Beside *big.Rat
	// with no fleet weighted
	Alone *big.Rat
	// the flag pool's own part of every payout that weights the pool; zero
	// without one
	Flag *big.Rat
}

func (self *stMakeupShares) String() string {
	return fmt.Sprintf("%s beside fleets, %s alone", self.Beside.RatString(), self.Alone.RatString())
}

func (self *stMakeupShares) equal(other *stMakeupShares) bool {
	return other != nil && self.Beside.Cmp(other.Beside) == 0 && self.Alone.Cmp(other.Alone) == 0
}

// stMakeupSharesOf is the pool's share under an entry, nil for none, as sn's
// BuildWeightVectorCtf divides a row. Without a flag pool its channel is empty,
// and the pool and the fleets divide the whole.
func stMakeupSharesOf(entry *amendment.Entry, flagPool bool) (*stMakeupShares, error) {
	one := big.NewRat(1, 1)
	if entry == nil {
		return &stMakeupShares{Beside: new(big.Rat).Sub(one, stMakeupTheta), Alone: one, Flag: new(big.Rat)}, nil
	}
	terms := entry.Ctf
	if terms == nil || !terms.HeadCedesToPool {
		return nil, fmt.Errorf("%w: the pool's share does not follow from them", errStCtfTerms)
	}
	parts := make([]*big.Rat, 0, 3)
	for _, ratio := range []amendment.Ratio{terms.Shares.Pool, terms.Shares.Ctf, terms.Shares.Head} {
		if ratio.Num == 0 || ratio.Den <= ratio.Num {
			return nil, fmt.Errorf("%w: a share of %d/%d", errStCtfTerms, ratio.Num, ratio.Den)
		}
		parts = append(parts, new(big.Rat).SetFrac(new(big.Int).SetUint64(ratio.Num), new(big.Int).SetUint64(ratio.Den)))
	}
	pool, flag, head := parts[0], parts[1], parts[2]
	both := new(big.Rat).Add(pool, head)
	if new(big.Rat).Add(both, flag).Cmp(one) != 0 {
		return nil, fmt.Errorf("%w: shares that do not sum to one", errStCtfTerms)
	}
	if !flagPool {
		return &stMakeupShares{Beside: new(big.Rat).Quo(pool, both), Alone: one, Flag: new(big.Rat)}, nil
	}
	return &stMakeupShares{Beside: pool, Alone: both, Flag: flag}, nil
}

// An epoch's payouts by who was weighted, and how many of those that weighted
// the pool don't show its share. A payout that paid nobody is in none.
type stMakeupPayouts struct {
	Epoch uint64
	// the terms the misfits were counted against
	Shares     string
	PoolFleets int64
	PoolOnly   int64
	FleetsOnly int64
	Neither    int64
	// the providers' incentive recorded in the payouts of each kind, summed, in
	// millionths of one payout
	PoolFleetsPpm int64
	PoolOnlyPpm   int64
	FleetsOnlyPpm int64
	NeitherPpm    int64
	Misfits       int64
	// the pool's share in the payout furthest from its terms, in millionths
	FurthestPpm int64
}

// shows is whether the payouts that weighted the pool show its terms' share.
func (self *stMakeupPayouts) shows() bool {
	return self.Misfits <= stMakeupShareMisfits && self.Misfits*stMakeupShareMisfitsParts <= self.PoolFleets+self.PoolOnly
}

// hidden is an epoch with payouts none of which records the providers' incentive.
func (self *stMakeupPayouts) hidden() bool {
	return self.Neither > 0 && self.NeitherPpm == 0
}

// Held is what the payouts that weighted the pool were due it, in millionths of
// a payout.
func (self *stMakeupPayouts) Held(shares *stMakeupShares) *big.Rat {
	return stMakeupUnits(shares, self.PoolFleetsPpm, self.PoolOnlyPpm)
}

// Due is what every payout is due the pool, weighted or not.
func (self *stMakeupPayouts) Due(shares *stMakeupShares) *big.Rat {
	return stMakeupUnits(shares, self.PoolFleetsPpm+self.FleetsOnlyPpm, self.PoolOnlyPpm+self.NeitherPpm)
}

// FlagHeld and FlagDue are the same of the flag pool, whose share is one beside
// fleets and alone.
func (self *stMakeupPayouts) FlagHeld(shares *stMakeupShares) *big.Rat {
	return new(big.Rat).Mul(shares.Flag, new(big.Rat).SetInt64(self.PoolFleetsPpm+self.PoolOnlyPpm))
}

func (self *stMakeupPayouts) FlagDue(shares *stMakeupShares) *big.Rat {
	return new(big.Rat).Mul(shares.Flag, new(big.Rat).SetInt64(self.PoolFleetsPpm+self.PoolOnlyPpm+self.FleetsOnlyPpm+self.NeitherPpm))
}

func stMakeupUnits(shares *stMakeupShares, beside int64, alone int64) *big.Rat {
	units := new(big.Rat).Mul(shares.Beside, new(big.Rat).SetInt64(beside))
	return units.Add(units, new(big.Rat).Mul(shares.Alone, new(big.Rat).SetInt64(alone)))
}

// stMakeupComparable is the capture an epoch is held against by its own payouts
// and terms: observed × due(epoch) / held(reference), rounded down.
func stMakeupComparable(observed *big.Int, ref *stMakeupPayouts, refShares *stMakeupShares, count *stMakeupPayouts, shares *stMakeupShares) (*big.Int, bool) {
	held := ref.Held(refShares)
	if held.Sign() <= 0 {
		return nil, false
	}
	value := new(big.Rat).SetInt(observed)
	value.Mul(value, count.Due(shares)).Quo(value, held)
	return new(big.Int).Quo(value.Num(), value.Denom()), true
}

// stMakeupCountPayouts counts an epoch's payouts, oldest first. The pool, the flag
// pool and the reserve are found by the UIDs their hotkeys held at each payout;
// every other UID's incentive is the fleets'.
func stMakeupCountPayouts(epoch uint64, shares *stMakeupShares, payouts []stmetagraph.Payout, pool [32]byte, others ...[32]byte) *stMakeupPayouts {
	count := &stMakeupPayouts{Epoch: epoch, Shares: shares.String()}
	furthest := new(big.Rat)
	tolerance := big.NewRat(1, stMakeupShareToleranceParts)
	// the providers' incentive of the newest payout that records it, and the payouts
	// before the first that does
	shownPpm, before := int64(0), int64(0)
	for _, payout := range payouts {
		at := func(hotkey [32]byte) int64 {
			if uid, ok := payout.Uids[hotkey]; ok {
				return int64(payout.Incentive[uid])
			}
			return 0
		}
		whole := int64(0)
		for _, value := range payout.Incentive {
			whole += int64(value)
		}
		if whole == 0 {
			continue
		}
		poolPart, reserve, flag := at(pool), int64(0), int64(0)
		for _, hotkey := range stMakeupReserveHotkeys {
			reserve += at(hotkey)
		}
		for _, hotkey := range others {
			flag += at(hotkey)
		}
		weighted := func(part int64) bool { return whole <= part*stMakeupWeightedParts }
		fleets := weighted(whole - reserve - flag - poolPart)
		if !weighted(poolPart) && !fleets {
			count.Neither++
			count.NeitherPpm += shownPpm
			if shownPpm == 0 {
				before++
			}
			continue
		}
		shownPpm = (whole - reserve) * 1_000_000 / whole
		count.NeitherPpm += before * shownPpm
		before = 0
		if !weighted(poolPart) {
			count.FleetsOnly++
			count.FleetsOnlyPpm += shownPpm
			continue
		}
		expected := shares.Alone
		if fleets {
			expected = shares.Beside
			count.PoolFleets++
			count.PoolFleetsPpm += shownPpm
		} else {
			count.PoolOnly++
			count.PoolOnlyPpm += shownPpm
		}
		shown := big.NewRat(poolPart, whole-reserve)
		off := new(big.Rat).Sub(shown, expected)
		if off.Abs(off).Cmp(tolerance) > 0 {
			count.Misfits++
		}
		if count.FurthestPpm == 0 || off.Cmp(furthest) > 0 {
			furthest.Set(off)
			ppm := new(big.Rat).Mul(shown, big.NewRat(1_000_000, 1))
			count.FurthestPpm = new(big.Int).Quo(ppm.Num(), ppm.Denom()).Int64()
		}
	}
	return count
}

func (self *stMakeupPayouts) data(epoch uint64) map[string]any {
	return map[string]any{
		"missed_epoch": fmt.Sprint(epoch), "counted_epoch": fmt.Sprint(self.Epoch), "shares": self.Shares,
		"pool_fleets": fmt.Sprint(self.PoolFleets), "pool_only": fmt.Sprint(self.PoolOnly), "fleets_only": fmt.Sprint(self.FleetsOnly), "neither": fmt.Sprint(self.Neither),
		"pool_fleets_ppm": fmt.Sprint(self.PoolFleetsPpm), "pool_only_ppm": fmt.Sprint(self.PoolOnlyPpm), "fleets_only_ppm": fmt.Sprint(self.FleetsOnlyPpm), "neither_ppm": fmt.Sprint(self.NeitherPpm),
		"misfits": fmt.Sprint(self.Misfits), "furthest_ppm": fmt.Sprint(self.FurthestPpm),
	}
}

func stMakeupPayoutsFromData(data map[string]any) (*stMakeupPayouts, bool) {
	count := &stMakeupPayouts{Shares: fmt.Sprint(data["shares"])}
	epoch, ok := stMakeupEventUint(data, "counted_epoch")
	count.Epoch = epoch
	for key, value := range map[string]*int64{"pool_fleets": &count.PoolFleets, "pool_only": &count.PoolOnly, "fleets_only": &count.FleetsOnly, "neither": &count.Neither,
		"pool_fleets_ppm": &count.PoolFleetsPpm, "pool_only_ppm": &count.PoolOnlyPpm, "fleets_only_ppm": &count.FleetsOnlyPpm, "neither_ppm": &count.NeitherPpm, "misfits": &count.Misfits, "furthest_ppm": &count.FurthestPpm} {
		read, valueOk := stMakeupEventRao(data, key)
		if ok = ok && valueOk && read.IsInt64(); ok {
			*value = read.Int64()
		}
	}
	return count, ok
}

// judgeShares measures the reference's capture for epoch e's payouts: the full
// capture to hold e's against, or a verdict on e. Before stMakeupSharesFirstEpoch
// the reference's own capture is the measure.
func (self *stMakeupFacts) judgeShares(item *stMakeupItem, f *stMakeupEpochFacts, ref *stMakeupEpochFacts, lastChance bool) (full *big.Int, verdict string, reason string) {
	unread := func(format string, args ...any) (*big.Int, string, string) {
		item.Unread = true
		reason := fmt.Sprintf(format, args...)
		if lastChance {
			return nil, stMakeupOwner, fmt.Sprintf("%s when epoch %d left the %d-epoch window", reason, f.Epoch, stMakeupLookbackEpochs)
		}
		return nil, stMakeupWait, reason
	}
	if f.Epoch < stMakeupSharesFirstEpoch {
		return ref.ObservedRao, "", ""
	}
	if f.Shares == nil || ref.Shares == nil {
		return unread("the terms in force for epoch %d or its reference epoch %d are unread", f.Epoch, ref.Epoch)
	}
	counted := func(g *stMakeupEpochFacts) *stMakeupPayouts {
		if count := self.Payouts[g.Epoch]; count != nil && count.Shares == g.Shares.String() {
			return count
		}
		item.Uncounted = append(item.Uncounted, g.Epoch)
		return nil
	}
	refCount, count := counted(ref), counted(f)
	if refCount == nil || count == nil {
		return unread("the payouts of %v, which epoch %d is measured by, are not counted", item.Uncounted, f.Epoch)
	}
	item.RefPayouts, item.Payouts = refCount, count
	if count.hidden() {
		return nil, stMakeupOwner, fmt.Sprintf("no payout of epoch %d records the providers' incentive to measure the pool's share by", f.Epoch)
	}
	if !f.Shares.equal(ref.Shares) && !refCount.shows() {
		return nil, stMakeupOwner, fmt.Sprintf("epoch %d, which epoch %d is measured by, has terms of its own, and %d of its payouts don't show their share, %s: furthest %d millionths",
			ref.Epoch, f.Epoch, refCount.Misfits, refCount.Shares, refCount.FurthestPpm)
	}
	full, ok := stMakeupComparable(ref.ObservedRao, refCount, ref.Shares, count, f.Shares)
	if !ok {
		return nil, stMakeupOwner, fmt.Sprintf("no payout of epoch %d, which epoch %d is measured by, weighted the pool", ref.Epoch, f.Epoch)
	}
	item.ComparableRao = full
	return full, "", ""
}

// countPayouts counts the payouts the plan's items lack, keeps each count in the
// journal, and reports whether the plan has any new one. An epoch that can't be
// counted fails only the item that needs it.
func (self *stMakeupRun) countPayouts(ctx context.Context, facts *stMakeupFacts, plan *stMakeupPlan) bool {
	counted := false
	failed := map[uint64]bool{}
	for _, item := range plan.Items {
		for _, epoch := range item.Uncounted {
			f := facts.Epochs[epoch]
			if count := facts.Payouts[epoch]; failed[epoch] || count != nil && count.Shares == f.Shares.String() {
				continue
			}
			count, err := self.payouts(ctx, epoch, f.Shares)
			if err != nil {
				failed[epoch] = true
				glog.Errorf("[st]makeup epoch %d waits: the payouts of epoch %d can't be counted: %s\n", item.Epoch, epoch, stDemandScrubbed(err))
				continue
			}
			facts.Payouts[epoch], counted = count, true
			if err := self.record(ctx, item.Epoch, StMakeupEventCounted, count.data(item.Epoch)); err != nil {
				// this run goes on with the count, and the next counts again
				stMakeupFailures.WithLabelValues("journal").Inc()
				glog.Errorf("[st]makeup epoch %d: the count of epoch %d's payouts is not recorded: %s\n", item.Epoch, epoch, stDemandScrubbed(err))
			}
		}
	}
	return counted
}

// makeupShares is the pool's share in an epoch.
func (self *CoreStClient) makeupShares(ctx context.Context, epoch uint64, flagPoolEpoch uint64) (*stMakeupShares, error) {
	if epoch < stMakeupSharesFirstEpoch {
		return stMakeupSharesOf(nil, false)
	}
	entry, err := stCtfEntryAt(ctx, self.cfg, epoch)
	if err != nil {
		return nil, err
	}
	return stMakeupSharesOf(entry, flagPoolEpoch != 0 && flagPoolEpoch <= epoch)
}

// makeupPayouts counts an epoch's payouts at the archive.
func (self *CoreStClient) makeupPayouts(ctx context.Context, epoch uint64, shares *stMakeupShares) (*stMakeupPayouts, error) {
	cfg := self.cfg
	if epoch == 0 || cfg.Netuid == 0 || 65535 < cfg.Netuid {
		return nil, errors.New("st makeup: no epoch or subnet to count")
	}
	// an epoch's blocks end at its epochEndBlock, which begins the next
	start, _, err := self.LedgerV2EpochWindow(ctx, epoch-1)
	if err != nil {
		return nil, err
	}
	end, _, err := self.LedgerV2EpochWindow(ctx, epoch)
	if err != nil {
		return nil, err
	}
	pools := make([][32]byte, 0, 2)
	for _, noId := range []uint64{cfg.NoId, ctf.PoolID(cfg.NoId)} {
		pool, err := stViewAt(self, ctx, cfg.VaultV2, stLedgerV2VaultAbi.PackPools(stBig(noId)), stLedgerV2VaultAbi.UnpackPools)
		if err != nil {
			return nil, fmt.Errorf("vault2 pools(%d): %w", noId, err)
		}
		if pool.Registered {
			pools = append(pools, pool.Hotkey)
		} else if noId == cfg.NoId {
			return nil, fmt.Errorf("vault2 pools(%d) is not registered", noId)
		}
	}
	hotkeys := slices.Concat(pools, stMakeupReserveHotkeys)
	var payouts []stmetagraph.Payout
	if err := self.nativeRead(ctx, func(ctx context.Context, rpc stmetagraph.Rpc) (err error) {
		payouts, _, err = snIncentiveReader.reader.ReadPayouts(ctx, rpc, common.Hash(cfg.GenesisHash), uint16(cfg.Netuid), start, end, hotkeys, stMakeupPayoutsBudget)
		return err
	}); err != nil {
		return nil, fmt.Errorf("the payouts of blocks %d to %d (pool %s): %w", start, end, hex.EncodeToString(pools[0][:]), err)
	}
	return stMakeupCountPayouts(epoch, shares, payouts, pools[0], pools[1:]...), nil
}
