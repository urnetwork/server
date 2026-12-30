package controller

// The pay-in sweep's entry points (payin_sweep.go): the taskworker's run, and
// the operator tools behind bringyourctl payins: the status, the approval hash
// of the config, the owner's release of a coin's held value, the owner's pause
// of the live sweep, and the settling of a send whose outcome the wallet's
// history never showed.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// payinSweepDbStore keeps the sweep's state and ledger in its tables and reads
// the rail's credited receipts.
type payinSweepDbStore struct{}

func (payinSweepDbStore) LoadState(ctx context.Context, mode string) ([]byte, uint64) {
	return model.GetPayinSweepState(ctx, mode)
}

func (payinSweepDbStore) SaveState(ctx context.Context, mode string, state []byte, version uint64) (uint64, bool) {
	return model.SavePayinSweepState(ctx, mode, state, version)
}

func (payinSweepDbStore) AddEvent(ctx context.Context, mode string, eventTime time.Time, kind string, data map[string]any) {
	model.AddPayinSweepEvent(ctx, mode, eventTime, kind, data)
}

func (payinSweepDbStore) CreditedTotals(ctx context.Context, assets []string, since time.Time, until time.Time) map[string]*model.PayinCreditedTotal {
	return model.GetPayinCreditedTotals(ctx, assets, since, until)
}

// payinSweepRailRates is the rail's rate for a coin the exchange does not
// sell: its configured sources (Kraken and CoinGecko for XMR), decided as a
// quote is.
type payinSweepRailRates struct{}

func (payinSweepRailRates) UsdPerUnit(ctx context.Context, asset string) (float64, error) {
	quote, refused := cryptoQuoteRate(ctx, cryptoPayConfigFunc(), asset)
	if quote == nil {
		return 0, fmt.Errorf("no %s rate: %s", asset, refused)
	}
	return quote.RateUsd, nil
}

// payinSweepDepsFor builds a run's dependencies from its config.
var payinSweepDepsFor = func(cfg *payinSweepConfig) payinSweepDeps {
	deps := payinSweepDeps{
		store:          payinSweepDbStore{},
		publicExchange: newPayinCoinbaseClient(nil),
		rates:          payinSweepRailRates{},
		random:         payinSweepCryptoRandom,
		usdcReceiver:   solanaPaymentRecipient,
	}
	if cfg.Coinbase != nil {
		deps.exchange = newPayinCoinbaseClient(cfg.Coinbase)
	}
	if cfg.ZecWallet != nil {
		deps.zecWallet = newPayinZcashWallet(cfg.ZecWallet)
	}
	if cfg.XmrWallet != nil {
		deps.xmrWallet = newPayinMoneroWallet(cfg.XmrWallet)
	}
	return deps
}

var payinSweepConfigFunc = payinSweepConfigFromVault

// RunPayinSweep is one run of the sweep. Without payins.yml it does nothing and
// says it is not configured, so the task backs off.
func RunPayinSweep(clientSession *session.ClientSession) (*PayinSweepResult, error) {
	cfg, err := payinSweepConfigFunc()
	if errors.Is(err, errPayinSweepNotConfigured) {
		return &PayinSweepResult{Configured: false}, nil
	}
	if err != nil {
		return &PayinSweepResult{Configured: false}, err
	}
	return runPayinSweep(clientSession.Ctx, cfg, defaultPayinSweepSettings(), payinSweepDepsFor(cfg), server.NowUtc())
}

// The status the operator tools print: no address, key or secret.
type PayinSweepStatus struct {
	Configured bool   `json:"configured"`
	Mode       string `json:"mode,omitempty"`
	Refused    string `json:"refused,omitempty"`
	Waiting    string `json:"waiting,omitempty"`
	Start      string `json:"start,omitempty"`
	// the start is the one the sweep set at its first run
	StartAutomatic bool                               `json:"start_automatic,omitempty"`
	Coins          []string                           `json:"coins,omitempty"`
	XmrVenue       string                             `json:"xmr_venue,omitempty"`
	ShadowWeek     string                             `json:"shadow_week,omitempty"`
	CapsMicro      map[string]int64                   `json:"caps_micro,omitempty"`
	States         map[string]*PayinSweepStateSummary `json:"states,omitempty"`
}

// The operator can look up the wallet transaction at the venue and check
// the recorded withdrawal without exposing either wallet address.
type PayinSweepSwapSummary struct {
	XmrTxId  string `json:"xmr_tx_id"`
	XmrBase8 uint64 `json:"xmr_base8"`
	BtcTxId  string `json:"btc_tx_id,omitempty"`
	BtcBase8 uint64 `json:"btc_base8,omitempty"`
	Status   string `json:"status"`
}

// Per-mode balances and unsettled operations.
type PayinSweepStateSummary struct {
	PendingBase8     map[string]uint64 `json:"pending_base8"`
	WalletBase8      map[string]uint64 `json:"wallet_base8"`
	UsdcPendingMicro int64             `json:"usdc_pending_micro"`
	// what was sold or sent of pay-ins no longer credited, by coin
	ShortfallBase8     map[string]uint64 `json:"shortfall_base8,omitempty"`
	ProceedsMicro      int64             `json:"proceeds_micro"`
	UsdcPayinMicro     int64             `json:"usdc_payin_micro"`
	UsdcInPlaceMicro   int64             `json:"usdc_in_place_micro"`
	SentMicro          int64             `json:"sent_micro"`
	OwedMicro          int64             `json:"owed_micro"`
	CanceledSendsMicro map[string]int64  `json:"canceled_sends_micro,omitempty"`
	// Xmr wallet send ids and their venue withdrawal status.
	PendingSwaps   map[string]*PayinSweepSwapSummary `json:"pending_swaps,omitempty"`
	ReviewBtcBase8 uint64                            `json:"review_btc_base8,omitempty"`
	ReviewSlices   []string                          `json:"review_slices,omitempty"`
	OpenSlices     int                               `json:"open_slices"`
	// why a slice that is due sells nothing now, by its id
	PriceWaits map[string]string `json:"price_waits,omitempty"`
	// slices whose last order may have been taken, but is not listed at the
	// exchange: the next slices of their coin wait for them
	UnlistedOrders []string          `json:"unlisted_orders,omitempty"`
	HeldMicro      map[string]int64  `json:"held_micro"`
	ReleasedBase8  map[string]uint64 `json:"released_base8,omitempty"`
	Stopped        map[string]string `json:"stopped,omitempty"`
	// payins pause: nothing starts
	Paused bool `json:"paused,omitempty"`
	// orders and USDC sends that are out, or may be, and not over yet: paused,
	// both come to 0, and then the exchange has nothing left to follow
	OpenOrders int `json:"open_orders"`
	OpenSends  int `json:"open_sends"`
	// the last look at the pay-ins key
	KeyCheck *PayinSweepKeyCheck `json:"key_check,omitempty"`
}

// GetPayinSweepStatus is the sweep's state in both modes and what the config
// decides now.
func GetPayinSweepStatus(ctx context.Context) (*PayinSweepStatus, error) {
	cfg, err := payinSweepConfigFunc()
	if errors.Is(err, errPayinSweepNotConfigured) {
		return &PayinSweepStatus{Configured: false}, nil
	}
	if err != nil {
		return nil, err
	}
	now := server.NowUtc()
	if err := payinSweepResolveStart(ctx, cfg, payinSweepDbStore{}, nil, now, false); err != nil {
		return nil, err
	}
	mode, refused, waiting := decidePayinSweepMode(cfg, now)
	status := &PayinSweepStatus{Configured: true, Mode: mode, Refused: refused, Waiting: waiting, States: map[string]*PayinSweepStateSummary{}}
	for name := range cfg.Enabled {
		status.Coins = append(status.Coins, name)
	}
	sort.Strings(status.Coins)
	switch {
	case !cfg.Enabled["xmr"]:
	case cfg.XmrAsb == nil:
		status.XmrVenue = "not configured: XMR is held"
	default:
		status.XmrVenue = "asb"
	}
	if cfg.Start.IsZero() {
		status.ShadowWeek = "the first full week from the sweep's first run, which sets the start"
	} else {
		status.Start, status.StartAutomatic = cfg.Start.Format(time.RFC3339), cfg.StartAutomatic
		shadowStart, shadowEnd := payinSweepShadowWeek(cfg.Start)
		status.ShadowWeek = shadowStart.Format(time.RFC3339) + " to " + shadowEnd.Format(time.RFC3339)
		job := &payinSweepJob{cfg: cfg, settings: defaultPayinSweepSettings(), mode: model.PayinSweepModeLive, deps: payinSweepDeps{store: payinSweepDbStore{}}}
		job.loadCaps(ctx, now)
		status.CapsMicro = job.caps
	}
	for _, m := range []string{model.PayinSweepModeShadow, model.PayinSweepModeLive} {
		raw, _ := model.GetPayinSweepState(ctx, m)
		if raw == nil {
			continue
		}
		state, err := decodePayinSweepState(raw, m)
		if err != nil {
			return nil, err
		}
		status.States[m] = state.summary()
	}
	return status, nil
}

// Keep cancellations and unverified swap proceeds visible after restart.
func (self *payinSweepState) summary() *PayinSweepStateSummary {
	summary := &PayinSweepStateSummary{
		PendingBase8: self.PendingBase8, WalletBase8: self.WalletBase8, UsdcPendingMicro: self.UsdcPendingMicro, ShortfallBase8: self.ShortfallBase8,
		ProceedsMicro: self.ProceedsMicro, UsdcPayinMicro: self.UsdcPayinMicro, UsdcInPlaceMicro: self.UsdcInPlaceMicro, SentMicro: self.SentMicro,
		HeldMicro: self.HeldMicro, ReleasedBase8: self.ReleasedBase8, Stopped: self.Stopped, Paused: self.Paused, KeyCheck: self.KeyCheck,
		OwedMicro: (&payinSweepJob{state: self}).owedMicro(), CanceledSendsMicro: map[string]int64{},
		PendingSwaps: map[string]*PayinSweepSwapSummary{}, PriceWaits: map[string]string{}, ReviewBtcBase8: self.ReviewBtcBase8,
	}
	for _, send := range self.Sends {
		if send.Stage == payinSweepSendCanceled {
			summary.CanceledSendsMicro[send.Week] = send.Micro
		}
		if send.Stage == payinSweepSendSending || send.Stage == payinSweepSendSent {
			summary.OpenSends++
		}
	}
	for _, transfer := range self.Transfers {
		if transfer.Coin == "xmr" && transfer.Stage == payinSweepTransferSent {
			swap := &PayinSweepSwapSummary{XmrTxId: transfer.TxId, XmrBase8: transfer.Base8, BtcTxId: transfer.SwapTxId, BtcBase8: transfer.SwapBase8}
			if transfer.SwapTxId == "" {
				swap.Status = "verify the venue withdrawal and record it with payins settle-swap"
			} else {
				swap.Status = "waiting for the matching btc deposit"
			}
			summary.PendingSwaps[transfer.Id] = swap
		}
	}
	for _, slice := range self.Slices {
		for _, order := range slice.Orders {
			if !order.Settled {
				summary.OpenOrders++
			}
		}
		if slice.Review {
			summary.ReviewSlices = append(summary.ReviewSlices, slice.Id)
		}
		if slice.Stage != payinSweepSliceSold && slice.Stage != payinSweepSliceReview {
			summary.OpenSlices++
			if slice.PriceWait != "" {
				summary.PriceWaits[slice.Id] = slice.PriceWait
			}
			if slice.Unlisted {
				summary.UnlistedOrders = append(summary.UnlistedOrders, slice.Id)
			}
		}
	}
	return summary
}

// The approval of the config as it reads now.
type PayinSweepApproval struct {
	// what a live run needs in approved_config_sha256 after the config is
	// reviewed
	Hash  string
	Start time.Time
	// the start is the one the sweep set at its first run
	StartAutomatic bool
	// the coins, each with the cap its block names, 0 for the shadow week's
	Coins          []string
	WeeklyCapMicro map[string]int64
	// where the week's USDC goes: a public address, which the approver compares
	Destination string
	// a pay-ins key is there; its name is in the hash, so an approval made
	// without it ends when it comes
	Key bool
}

// GetPayinSweepApproval is the hash of the config as it reads now, its start
// included. A config that names no start has none before the sweep's first
// run, and is refused until then.
func GetPayinSweepApproval(ctx context.Context) (*PayinSweepApproval, error) {
	cfg, err := payinSweepConfigFunc()
	if err != nil {
		return nil, err
	}
	if err := payinSweepResolveStart(ctx, cfg, payinSweepDbStore{}, nil, server.NowUtc(), false); err != nil {
		return nil, err
	}
	if cfg.Start.IsZero() {
		return nil, errors.New("the sweep has not run since payins.yml appeared, so its start is not set yet; approve after its first run")
	}
	return payinSweepApprovalOf(cfg), nil
}

func payinSweepApprovalOf(cfg *payinSweepConfig) *PayinSweepApproval {
	approval := &PayinSweepApproval{
		Hash: cfg.approvalHash(), Start: cfg.Start, StartAutomatic: cfg.StartAutomatic,
		WeeklyCapMicro: cfg.WeeklyCapMicro, Destination: cfg.Destination, Key: cfg.Coinbase != nil,
	}
	for name := range cfg.Enabled {
		approval.Coins = append(approval.Coins, name)
	}
	sort.Strings(approval.Coins)
	return approval
}

// GetPayinSweepEvents is the ledger of one mode, its newest limit events,
// newest first.
func GetPayinSweepEvents(ctx context.Context, live bool, limit int) []*model.PayinSweepEvent {
	mode := model.PayinSweepModeShadow
	if live {
		mode = model.PayinSweepModeLive
	}
	return model.GetPayinSweepEvents(ctx, mode, limit)
}

// SettlePayinSweepTransfer is an operator's settling of a live send whose
// outcome stayed unknown because the wallet's history never showed it: sent,
// with the transaction id the wallet shows, or never sent, its amount then
// going with the next week's transfer.
func SettlePayinSweepTransfer(ctx context.Context, transferId string, txId string, notSent bool) error {
	return updatePayinSweepSettlement(ctx, func(state *payinSweepState, now time.Time) error {
		return settlePayinSweepTransferById(state, transferId, txId, notSent, now)
	}, "transfer_settled", map[string]any{"transfer": transferId, "by": "operator", "sent": !notSent, "tx_id": txId})
}

// Record the venue withdrawal independently verified for this live send.
// The sweep checks the deposit at the approved address before any sale.
func SettlePayinSweepSwap(ctx context.Context, transferId string, txId string, amount string) error {
	return updatePayinSweepSettlement(ctx, func(state *payinSweepState, now time.Time) error {
		return settlePayinSweepSwap(state, transferId, txId, amount, now)
	}, "swap_settled", map[string]any{"transfer": transferId, "by": "operator", "btc_tx_id": txId, "btc": amount})
}

// SetPayinSweepPaused is the owner's stop of the live sweep, and its end. It
// is in the state itself, so the next run sees it, within the run interval, and
// a run that is under way cannot save over it. False when it changes nothing.
func SetPayinSweepPaused(ctx context.Context, paused bool) (changed bool, returnErr error) {
	kind := "resumed"
	if paused {
		kind = "paused"
	}
	returnErr = updatePayinSweepSettlement(ctx, func(state *payinSweepState, now time.Time) error {
		if state.Paused == paused {
			return errPayinSweepUnchanged
		}
		state.Paused = paused
		return nil
	}, kind, map[string]any{"by": "operator"})
	if errors.Is(returnErr, errPayinSweepUnchanged) {
		return false, nil
	}
	return returnErr == nil, returnErr
}

// errPayinSweepUnchanged: an update that had nothing to write.
var errPayinSweepUnchanged = errors.New("the live sweep's state is so already")

// Recheck the settlement against each new journal version on contention.
func updatePayinSweepSettlement(ctx context.Context, update func(*payinSweepState, time.Time) error, kind string, data map[string]any) error {
	for range defaultPayinSweepSettings().StateWriteAttempts {
		raw, version := model.GetPayinSweepState(ctx, model.PayinSweepModeLive)
		if raw == nil {
			return errors.New("the live sweep has no state yet")
		}
		state, err := decodePayinSweepState(raw, model.PayinSweepModeLive)
		if err != nil {
			return err
		}
		now := server.NowUtc()
		if err := update(state, now); err != nil {
			return err
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if _, ok := model.SavePayinSweepState(ctx, model.PayinSweepModeLive, encoded, version); ok {
			model.AddPayinSweepEvent(ctx, model.PayinSweepModeLive, now, kind, data)
			return nil
		}
	}
	return errors.New("the live sweep's state kept changing; try again")
}

// ReleasePayinSweepHeld is the owner's go for what a coin's week held over its
// cap in the live sweep: the next run takes it uncapped. It returns the value
// released, micro-USD when held; zero when the week holds nothing of the coin.
func ReleasePayinSweepHeld(ctx context.Context, week string, coin string) (int64, error) {
	if _, ok := payinSweepCoinNamed(coin); !ok {
		return 0, fmt.Errorf("%q is not a coin the sweep knows", coin)
	}
	if start, err := time.Parse("2006-01-02", week); err != nil || start.Weekday() != time.Monday {
		return 0, errors.New("the week is its Monday, as YYYY-MM-DD")
	}
	for range defaultPayinSweepSettings().StateWriteAttempts {
		raw, version := model.GetPayinSweepState(ctx, model.PayinSweepModeLive)
		if raw == nil {
			return 0, errors.New("the live sweep has no state yet")
		}
		state, err := decodePayinSweepState(raw, model.PayinSweepModeLive)
		if err != nil {
			return 0, err
		}
		now := server.NowUtc()
		release := releasePayinSweepHeld(state, week, coin, now)
		if release == nil {
			return 0, nil
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return 0, err
		}
		if _, ok := model.SavePayinSweepState(ctx, model.PayinSweepModeLive, encoded, version); ok {
			model.AddPayinSweepEvent(ctx, model.PayinSweepModeLive, now, "released", map[string]any{"week": week, "coin": coin, "units": payinSweepDecimal(release.Base8), "value_micro": release.Micro})
			return release.Micro, nil
		}
	}
	return 0, errors.New("the live sweep's state kept changing; try again")
}
