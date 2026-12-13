package controller

// st_ledger_v2_payout_hold.go — the owner's payout holds on settlement v2
// provider rows. st.yml's payout_holds block names a network, the v2 epochs
// it covers, and the coldkey that receives those epochs' share of the
// network's rows instead of the coldkey its wallet selection picks: a wallet
// the owner holds until the network's rightful owner is confirmed, or that
// owner's wallet once it is. A network consent takes effect from its first
// epoch for good (a successor can only start later), so without a hold an
// unauthorized consent keeps that epoch.
//
// When the builder first builds a held epoch's rows, each row of a held
// network that has a coldkey pays the hold's pay_to instead. Its usage and
// head flag do not move, and a row without a coldkey stays without one, so
// the hold never pays a row that would not be paid. The network's extender
// census rows pay pay_to the same way, matched by extender id (owner decision
// 56, 2026-12-12, "Holds match extender ids"): the network's extenders now,
// and every one it had while a hold named it, which the settlement turn
// records (StLedgerV2KeepPayoutHoldExtenders) and the account deletion
// records before it stubs them (StPayoutHoldKeepDeletedNetworkExtendersInTx),
// as a stub names no network (model/st_payout_hold_extender.go). A deleted
// account's extenders so stay in its hold. Nothing else changes: the total
// usage, the allocation walk and every other row are as before, so the root
// is tight and audits as any other, and every other coldkey's share is the
// same. The retained wallet resolutions keep what the consent chains
// selected. Recorded rows are fixed inputs
// (VERSION2-FINAL.md §6.4), so a later root lists the held rows again
// whatever the block then says, and a hold must be configured before the
// first root that covers its epoch is built.
//
// Every application is logged at Warning with the rows, usage and coldkeys
// it moved, and counted (urnetwork_st_ledger_v2_payout_hold_rows_total); a
// build logs each held epoch's amount for pay_to; and the processes that
// install the builder log the configured holds at start and export their
// count (urnetwork_st_ledger_v2_payout_hold_network_epochs).
//
// An absent block, or an empty one, changes nothing: no rows move and the
// root is byte-identical. A malformed block refuses every epoch's new rows,
// and so every new root, rather than drop the hold it was meant to make
// (urnetwork_st_ledger_v2_payout_hold_refused). `sn25golive st-check` reports
// an edited st.yml's holds before it is delivered.
//
//	payout_holds:
//	  - network_id: <network id>
//	    epochs: [<epoch>, ...]   # v2 epochs, each named
//	    pay_to: <coldkey>        # ss58, or 0x and 64 hex digits as the
//	                             # database keeps it; receives the share
//	    reason: <one line>       # logged with every application
//
// with testnet-payout-holds for the testnet profile.

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Refuses every epoch's new rows while st.yml's payout_holds block is
// malformed.
var ErrStLedgerV2PayoutHoldsRefused = errors.New("st ledger v2: st.yml payout_holds is refused, so no epoch's new rows are built")

// The longest reason a hold may give.
const stPayoutHoldReasonMaxLength = 200

// The kinds of rows a hold moves, as the rows counter labels them.
const (
	stPayoutHoldKindProvider = "provider"
	stPayoutHoldKindCensus   = "census"
)

// The holds' metrics: epochs and kinds only, no network, client, coldkey or
// address in a label.
var (
	stLedgerV2PayoutHoldNetworkEpochs = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "payout_hold_network_epochs",
		Help: "The network epochs st.yml's payout_holds names, as this process read it at start; 0 without holds and while the block is refused.",
	})
	stLedgerV2PayoutHoldRefused = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "payout_hold_refused",
		Help: "1 while st.yml's payout_holds block is refused, which refuses every epoch's new provider rows; else 0.",
	})
	stLedgerV2PayoutHoldRows = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "payout_hold_rows_total",
		Help: "Rows of a held network whose payout coldkey a payout hold replaced with its pay_to, in builds that record rows, by epoch and kind (provider or census).",
	}, []string{"epoch", "kind"})
)

func init() {
	prometheus.MustRegister(stLedgerV2PayoutHoldNetworkEpochs, stLedgerV2PayoutHoldRefused, stLedgerV2PayoutHoldRows)
}

// One payout_holds entry as st.yml writes it.
type stPayoutHoldEntry struct {
	NetworkId string   `yaml:"network_id"`
	Epochs    []uint64 `yaml:"epochs"`
	PayTo     string   `yaml:"pay_to"`
	Reason    string   `yaml:"reason"`
}

// One held network epoch: the network's provider rows in Epoch pay PayTo
// instead of the coldkey their wallet selection picks.
type StPayoutHold struct {
	NetworkId server.Id
	Epoch     uint64
	PayTo     [32]byte
	Reason    string
}

// PayTo as a Bittensor ss58 address.
func (self *StPayoutHold) PayToSs58() string {
	return stPayoutHoldSs58(self.PayTo)
}

func stPayoutHoldSs58(coldkey [32]byte) string {
	address, err := ss58.Encode(coldkey, ss58.BittensorPrefix)
	if err != nil {
		return fmt.Sprintf("0x%x", coldkey)
	}
	return address
}

type stPayoutHoldKey struct {
	networkId server.Id
	epoch     uint64
}

// st.yml's payout holds by network and epoch. The nil and empty holds hold
// nothing.
type stPayoutHolds struct {
	byKey  map[stPayoutHoldKey]*StPayoutHold
	epochs map[uint64]bool
}

// Reports whether a hold names epoch.
func (self *stPayoutHolds) covers(epoch uint64) bool {
	return self != nil && self.epochs[epoch]
}

// The hold of a network's rows in epoch, nil for none.
func (self *stPayoutHolds) at(networkId server.Id, epoch uint64) *StPayoutHold {
	if self == nil {
		return nil
	}
	return self.byKey[stPayoutHoldKey{networkId: networkId, epoch: epoch}]
}

// The networks held in epoch, in network order.
func (self *stPayoutHolds) networks(epoch uint64) []server.Id {
	networkIds := []server.Id{}
	for _, hold := range self.list() {
		if hold.Epoch == epoch {
			networkIds = append(networkIds, hold.NetworkId)
		}
	}
	return networkIds
}

// The networks a hold names in any epoch, in network order.
func (self *stPayoutHolds) heldNetworks() []server.Id {
	networkIds := []server.Id{}
	for _, hold := range self.list() {
		if len(networkIds) == 0 || networkIds[len(networkIds)-1] != hold.NetworkId {
			networkIds = append(networkIds, hold.NetworkId)
		}
	}
	return networkIds
}

// The holds in network then epoch order.
func (self *stPayoutHolds) list() []*StPayoutHold {
	if self == nil {
		return nil
	}
	holds := slices.Collect(maps.Values(self.byKey))
	slices.SortFunc(holds, func(a *StPayoutHold, b *StPayoutHold) int {
		if c := a.NetworkId.Cmp(b.NetworkId); c != 0 {
			return c
		}
		return cmp.Compare(a.Epoch, b.Epoch)
	})
	return holds
}

// Parses cfg's payout_holds block: no holds without the block or with an
// empty list. An entry whose network id does not parse or is
// zero, that names no epoch, epoch 0 or an epoch its network already holds,
// whose pay_to is not a nonzero coldkey (a Bittensor ss58 address, or 0x and
// 64 hex digits), or whose reason is not one printable line, refuses the whole
// block (ErrStLedgerV2PayoutHoldsRefused), never only the entry: a dropped
// entry would pay the coldkey it was meant to hold.
func stLedgerV2PayoutHolds(cfg *StConfig) (*stPayoutHolds, error) {
	holds := &stPayoutHolds{byKey: map[stPayoutHoldKey]*StPayoutHold{}, epochs: map[uint64]bool{}}
	if cfg == nil || cfg.PayoutHolds.IsZero() {
		return holds, nil
	}
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrStLedgerV2PayoutHoldsRefused, fmt.Sprintf(format, args...))
	}
	var entries []stPayoutHoldEntry
	if err := cfg.PayoutHolds.Decode(&entries); err != nil {
		return nil, refuse("st.yml %s payout_holds is not a list of holds: %s", cfg.Profile, err)
	}
	for i, entry := range entries {
		networkId, err := server.ParseId(strings.TrimSpace(entry.NetworkId))
		if err != nil || networkId == (server.Id{}) {
			return nil, refuse("entry %d: network_id %q is not a network id", i, entry.NetworkId)
		}
		if len(entry.Epochs) == 0 {
			return nil, refuse("entry %d: names no epochs", i)
		}
		payTo, err := stPayoutHoldColdkey(entry.PayTo)
		if err != nil || payTo == ([32]byte{}) {
			return nil, refuse("entry %d: pay_to %q is not a nonzero coldkey, as a Bittensor ss58 address or 0x and 64 hex digits", i, entry.PayTo)
		}
		reason := strings.TrimSpace(entry.Reason)
		if reason == "" || stPayoutHoldReasonMaxLength < len(reason) || strings.ContainsFunc(reason, func(r rune) bool { return !unicode.IsPrint(r) }) {
			return nil, refuse("entry %d: reason must be one printable line of 1 to %d bytes", i, stPayoutHoldReasonMaxLength)
		}
		for _, epoch := range entry.Epochs {
			key := stPayoutHoldKey{networkId: networkId, epoch: epoch}
			if epoch == 0 {
				return nil, refuse("entry %d: epoch 0 is not a v2 epoch", i)
			}
			if holds.byKey[key] != nil {
				return nil, refuse("entry %d: network %s epoch %d is held twice", i, networkId, epoch)
			}
			holds.byKey[key] = &StPayoutHold{NetworkId: networkId, Epoch: epoch, PayTo: payTo, Reason: reason}
			holds.epochs[epoch] = true
		}
	}
	return holds, nil
}

// A coldkey as a Bittensor ss58 address, or as 0x and 64 hex digits.
func stPayoutHoldColdkey(value string) ([32]byte, error) {
	value = strings.TrimSpace(value)
	if digits, ok := strings.CutPrefix(value, "0x"); ok {
		var coldkey [32]byte
		decoded, err := hex.DecodeString(digits)
		if err != nil || len(decoded) != len(coldkey) {
			return coldkey, errors.New("not 32 bytes of hex")
		}
		copy(coldkey[:], decoded)
		return coldkey, nil
	}
	return ss58.DecodeWithPrefix(value, ss58.BittensorPrefix)
}

// cfg's payout holds, in network then epoch order, or the block's refusal.
func StLedgerV2PayoutHolds(cfg *StConfig) ([]*StPayoutHold, error) {
	holds, err := stLedgerV2PayoutHolds(cfg)
	if err != nil {
		return nil, err
	}
	return holds.list(), nil
}

// What one hold did to one epoch's rows.
type stPayoutHoldTally struct {
	hold *StPayoutHold
	// rows whose coldkey the hold replaced; for provider rows, their usage and
	// the usage of those not head excluded
	rows, bytes, eligibleBytes uint64
	// the network's rows without a coldkey, which stay without one
	unpaidRows uint64
	// the coldkeys the replaced rows named
	replaced map[[32]byte]bool
	// for provider rows, the epoch's rows outside every hold that name
	// pay_to: with none, pay_to's amount in the epoch is the held share
	payToRows uint64
}

func (self *stPayoutHoldTally) replacedSs58() string {
	if len(self.replaced) == 0 {
		return "none"
	}
	coldkeys := slices.SortedFunc(maps.Keys(self.replaced), func(a [32]byte, b [32]byte) int {
		return strings.Compare(string(a[:]), string(b[:]))
	})
	addresses := make([]string, len(coldkeys))
	for i, coldkey := range coldkeys {
		addresses[i] = stPayoutHoldSs58(coldkey)
	}
	return strings.Join(addresses, ", ")
}

// The tallies of an epoch's holds by network, in network order.
type stPayoutHoldTallies map[server.Id]*stPayoutHoldTally

func (self stPayoutHoldTallies) of(hold *StPayoutHold) *stPayoutHoldTally {
	tally := self[hold.NetworkId]
	if tally == nil {
		tally = &stPayoutHoldTally{hold: hold, replaced: map[[32]byte]bool{}}
		self[hold.NetworkId] = tally
	}
	return tally
}

func (self stPayoutHoldTallies) sorted() []*stPayoutHoldTally {
	tallies := slices.Collect(maps.Values(self))
	slices.SortFunc(tallies, func(a *stPayoutHoldTally, b *stPayoutHoldTally) int {
		return a.hold.NetworkId.Cmp(b.hold.NetworkId)
	})
	return tallies
}

// Replaces, in one epoch's provider rows, the coldkey of each row whose client
// networkIds places in a network held for the epoch, and that has a coldkey,
// with the hold's pay_to. Usage and head flags never move and a row without a
// coldkey keeps none, so the epoch's total usage and every other row are
// unchanged. It returns the tally of each hold that names a row's network, in
// network order, and nothing when no hold names the epoch.
func stLedgerV2HoldRows(epoch uint64, holds *stPayoutHolds, networkIds map[server.Id]server.Id, rows []protocol.LedgerUsageRow) []*stPayoutHoldTally {
	if !holds.covers(epoch) {
		return nil
	}
	tallies := stPayoutHoldTallies{}
	payToRows := map[[32]byte]uint64{}
	for i := range rows {
		row := &rows[i]
		var hold *StPayoutHold
		if networkId, ok := networkIds[server.Id(row.ClientID)]; ok {
			hold = holds.at(networkId, epoch)
		}
		if hold == nil {
			payToRows[row.Coldkey]++
			continue
		}
		tally := tallies.of(hold)
		if row.Coldkey == ([32]byte{}) {
			tally.unpaidRows++
			continue
		}
		tally.replaced[row.Coldkey] = true
		row.Coldkey = hold.PayTo
		tally.rows++
		tally.bytes += row.UsageBytes
		if !row.HeadExcluded {
			tally.eligibleBytes += row.UsageBytes
		}
	}
	sorted := tallies.sorted()
	for _, tally := range sorted {
		tally.payToRows = payToRows[tally.hold.PayTo]
	}
	return sorted
}

// A copy of an epoch's extender census in which every row of a client with a
// row whose extender id extenderNetworkIds places in a network held for the
// epoch, and that has a coldkey, names the hold's pay_to. Flags, units and
// every other row are unchanged, and a client's rows still name one coldkey
// (ledger.CheckCensusRows). A client with rows in two held networks that pay
// different coldkeys is refused. With no hold naming the epoch the census is
// returned as it is.
func stLedgerV2HoldCensusRows(epoch uint64, holds *stPayoutHolds, extenderNetworkIds map[server.Id]server.Id, census []ledger.CensusRow) ([]ledger.CensusRow, []*stPayoutHoldTally, error) {
	if !holds.covers(epoch) {
		return census, nil, nil
	}
	clientHolds := map[[16]byte]*StPayoutHold{}
	for i := range census {
		networkId, ok := extenderNetworkIds[server.Id(census[i].ExtenderID)]
		if !ok {
			continue
		}
		hold := holds.at(networkId, epoch)
		if hold == nil {
			continue
		}
		if held := clientHolds[census[i].ClientID]; held != nil && held.PayTo != hold.PayTo {
			return nil, nil, fmt.Errorf("st ledger v2: epoch %d: census client %s has extender records in networks %s and %s, whose payout holds pay different coldkeys", epoch, server.Id(census[i].ClientID), held.NetworkId, hold.NetworkId)
		}
		clientHolds[census[i].ClientID] = hold
	}
	held := slices.Clone(census)
	tallies := stPayoutHoldTallies{}
	for i := range held {
		row := &held[i]
		hold := clientHolds[row.ClientID]
		if hold == nil {
			continue
		}
		tally := tallies.of(hold)
		if row.Coldkey == ([32]byte{}) {
			tally.unpaidRows++
			continue
		}
		tally.replaced[row.Coldkey] = true
		row.Coldkey = hold.PayTo
		tally.rows++
	}
	return held, tallies.sorted(), nil
}

// Applies cfg's payout holds to an epoch's captured census as
// stLedgerV2HoldCensusRows does, with the extender ids of each network held in
// the epoch, recorded while a hold named it or its now, read only when a hold
// names the epoch (model.GetStPayoutHoldExtenderNetworks). A refused
// payout_holds block refuses the census.
func stLedgerV2HoldCensus(ctx context.Context, cfg *StConfig, epoch uint64, census []ledger.CensusRow) ([]ledger.CensusRow, error) {
	holds, err := stLedgerV2PayoutHolds(cfg)
	if err != nil {
		return nil, err
	}
	if !holds.covers(epoch) {
		return census, nil
	}
	held, tallies, err := stLedgerV2HoldCensusRows(epoch, holds, model.GetStPayoutHoldExtenderNetworks(ctx, holds.networks(epoch)), census)
	if err != nil {
		return nil, err
	}
	stLedgerV2ReportHeldRows(epoch, stPayoutHoldKindCensus, tallies, true)
	return held, nil
}

// Logs each tally at Warning and, for rows a build records, counts them.
func stLedgerV2ReportHeldRows(epoch uint64, kind string, tallies []*stPayoutHoldTally, counted bool) {
	for _, tally := range tallies {
		hold := tally.hold
		switch kind {
		case stPayoutHoldKindProvider:
			glog.Warningf("[st]v2 epoch %d payout hold of network %s (%s): %d provider rows, %d bytes (%d not head excluded), pay %s instead of %s; %d of its rows have no coldkey and stay unpaid; %d other rows of the epoch name %s (recorded %t)\n",
				epoch, hold.NetworkId, hold.Reason, tally.rows, tally.bytes, tally.eligibleBytes, hold.PayToSs58(), tally.replacedSs58(), tally.unpaidRows, tally.payToRows, hold.PayToSs58(), counted)
		default:
			glog.Warningf("[st]v2 epoch %d payout hold of network %s (%s): %d extender census rows pay %s instead of %s; %d have no coldkey\n",
				epoch, hold.NetworkId, hold.Reason, tally.rows, hold.PayToSs58(), tally.replacedSs58(), tally.unpaidRows)
		}
		if counted && 0 < tally.rows {
			stLedgerV2PayoutHoldRows.WithLabelValues(fmt.Sprintf("%d", epoch), kind).Add(float64(tally.rows))
		}
	}
}

// Logs, for a root's covered epoch that a hold names, the amount the root
// gives each pay_to in the epoch, and the held networks that pay it: the held
// share, when no other row of the epoch names pay_to (the rows' log says).
func stLedgerV2ReportHeldAmounts(holds *stPayoutHolds, rootEpoch uint64, epoch uint64, amounts []*model.StLedgerV2Amount) {
	if !holds.covers(epoch) {
		return
	}
	payToNetworks := map[[32]byte][]string{}
	payTos := [][32]byte{}
	for _, hold := range holds.list() {
		if hold.Epoch != epoch {
			continue
		}
		if _, ok := payToNetworks[hold.PayTo]; !ok {
			payTos = append(payTos, hold.PayTo)
		}
		payToNetworks[hold.PayTo] = append(payToNetworks[hold.PayTo], hold.NetworkId.String())
	}
	for _, payTo := range payTos {
		amount := "0"
		for _, candidate := range amounts {
			if candidate.Epoch == epoch && candidate.Coldkey == payTo {
				amount = candidate.Amount.Dec()
			}
		}
		glog.Warningf("[st]v2 the root of epoch %d gives %s %s rao for epoch %d, its whole amount in the epoch; payout holds pay it the rows of networks %s\n", rootEpoch, stPayoutHoldSs58(payTo), amount, epoch, strings.Join(payToNetworks[payTo], ", "))
	}
}

// Logs st.yml's payout holds as this process read them and exports their
// count, or logs and exports the block's refusal.
func stLedgerV2ObservePayoutHolds(cfg *StConfig) {
	holds, err := stLedgerV2PayoutHolds(cfg)
	if err != nil {
		glog.Errorf("[st]v2 %s\n", err)
		stLedgerV2PayoutHoldNetworkEpochs.Set(0)
		stLedgerV2PayoutHoldRefused.Set(1)
		return
	}
	stLedgerV2PayoutHoldRefused.Set(0)
	list := holds.list()
	stLedgerV2PayoutHoldNetworkEpochs.Set(float64(len(list)))
	for _, hold := range list {
		glog.Warningf("[st]v2 payout hold configured: network %s epoch %d pays %s instead of its selected wallet (%s)\n", hold.NetworkId, hold.Epoch, hold.PayToSs58(), hold.Reason)
	}
}

// How often the settlement turn records the held networks' extenders: the
// turn runs every few seconds, and the account deletion records a held
// network's extenders itself before it stubs them.
const stPayoutHoldExtendersKeepInterval = 5 * time.Minute

// When this process last recorded the held networks' extenders, in unix
// nanoseconds.
var stPayoutHoldExtendersKeptAt atomic.Int64

// StLedgerV2KeepPayoutHoldExtenders is the settlement turn's record of the
// held networks' extenders (owner decision 56), at most once every
// stPayoutHoldExtendersKeepInterval in this process: each network st.yml's
// payout_holds names has its extenders recorded and every recorded one marked
// held now, so a hold placed or extended records them from the next turn and
// keeps them while it lasts. A network no hold names for
// model.StPayoutHoldExtenderRetention loses its record. A refused block
// records and removes nothing, and is returned.
func StLedgerV2KeepPayoutHoldExtenders(ctx context.Context) error {
	now := server.NowUtc()
	if keptAt := stPayoutHoldExtendersKeptAt.Load(); keptAt != 0 && now.Sub(time.Unix(0, keptAt)) < stPayoutHoldExtendersKeepInterval {
		return nil
	}
	cfg := stConfig()
	if cfg == nil {
		return nil
	}
	if err := stLedgerV2KeepPayoutHoldExtenders(ctx, cfg, now); err != nil {
		return err
	}
	stPayoutHoldExtendersKeptAt.Store(now.UnixNano())
	return nil
}

func stLedgerV2KeepPayoutHoldExtenders(ctx context.Context, cfg *StConfig, now time.Time) error {
	holds, err := stLedgerV2PayoutHolds(cfg)
	if err != nil {
		return err
	}
	recorded, removed := model.KeepStPayoutHoldExtenders(ctx, holds.heldNetworks(), now)
	if 0 < recorded || 0 < removed {
		glog.Infof("[st]v2 payout holds: recorded %d extenders of held networks, removed %d of networks no longer held\n", recorded, removed)
	}
	return nil
}

// StPayoutHoldKeepDeletedNetworkExtendersInTx is the account deletion's record
// of a held network's extenders (model.DeletedNetworkCleanupSettings
// KeepHeldExtenders), in the transaction that stubs them: when st.yml's
// payout_holds names the network in any epoch, the hold keeps matching their
// census rows by these ids once the stubs name no network (owner decision
// 56). Without settlement configured there is no hold. A refused block cannot
// tell which networks are held, so it refuses the run, which is retried,
// rather than stub extenders a hold may name.
func StPayoutHoldKeepDeletedNetworkExtendersInTx(ctx context.Context, tx server.PgTx, networkId server.Id, extenderIds []server.Id) {
	cfg := stConfig()
	if cfg == nil {
		return
	}
	holds, err := stLedgerV2PayoutHolds(cfg)
	if err != nil {
		panic(err)
	}
	if !slices.Contains(holds.heldNetworks(), networkId) {
		return
	}
	model.KeepStPayoutHoldExtendersInTx(ctx, tx, networkId, extenderIds, server.NowUtc())
}
