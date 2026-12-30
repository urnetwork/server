package controller

// The weekly pay-in sweep: our crypto pay-ins become USDC with the liquidator's
// approach, and the week's USDC goes to the demand USDC wallet.
//
//   - A pay-in is a credited payment of the pay-in rail at or after the
//     config's start: the one payins.yml names (midnight UTC), else the first
//     Monday 00:00 UTC at or after the sweep's first run. A coin's is a
//     credited receipt (crypto_payment_receipt in state credited) by when it
//     was first seen; USDC's is a credited USDC invoice by its credit, since
//     the rail records a USDC payment (credited by the Helius webhook, the
//     reconcile or an operator) on its invoice and keeps no receipt of it
//     (model.GetPayinCreditedTotals). The invoice was made at or after the
//     start too. Nothing else is sold: older balances and anything else the
//     accounts hold stay.
//   - BTC, ETH, SOL and TAO are received into the exchange account and sold
//     there. USDC pay-ins land at the rail's Solana Pay receiver: when that is
//     the destination they are delivered in place; when it is one of the
//     exchange's USDC deposit addresses they go with the week's send; anywhere
//     else the sweep cannot send them, holds them and says so. ZEC and XMR are received into our own wallets: each week the
//     sweep sends the week's ZEC to its pinned exchange deposit address, and
//     the week's XMR to the swap venue, which sells it for BTC over the
//     trustless XMR-BTC swap; that BTC is withdrawn to a pinned exchange
//     deposit address. Only a withdrawal the operator matched to a sent
//     transfer with payins settle-swap sells as XMR proceeds. USDC pay-ins are
//     credited, not sold.
//   - Each coin's week, cut off at Monday 00:00 UTC, is sold in even slices
//     over the next week. Each slice starts at a point of its share drawn with
//     crypto/rand, rests as a post-only limit one tick inside the ask, repriced
//     as the ask moves, and after the maker timeout at most a few IOCs at the
//     bid less a tolerance take the rest; what they leave waits for the next
//     week. There is no price floor: a falling market is sold at pace. But an
//     order goes out only while the exchange's bid is near the rail's rate for
//     the coin, which takes several sources that agree, so a thin or broken
//     book waits.
//   - The week's USDC goes out in one send keyed by the week, so an unknown
//     outcome is looked up and never sent twice. A wallet coin's send whose
//     outcome is unknown is looked up in the wallet's own history the same
//     way, and settles itself when it shows.
//   - Every write is journaled in the state, saved, before it is made: orders
//     carry a UUIDv5 client order id from the slice, sends a key from the week.
//   - Caps (owner 2026-12-10): the first full week from the start is the shadow
//     week, whatever the mode. A coin's weekly cap is the one its block in
//     payins.yml names, else CapMultiple times the credited value of its
//     pay-ins in that week. A coin with few pay-ins needs a named one: after a
//     shadow week with none its cap is zero, and one below a slice's minimum
//     never sells. Live, a coin's week commits
//     (a batch, a wallet transfer, a USDC credit) at most its cap; the rest is
//     held, and later weeks never take it in: it moves only when the owner
//     releases it (bringyourctl payins release), and then goes uncapped.
//   - Shadow mode is the default: the reads that need no key are live, writes
//     are refused before they leave (payinSweepReadOnly), fills are taken at
//     the bid, and every row and event is marked shadow. A live run needs mode
//     live, an approved config whose hash is the config's own, the shadow week
//     behind it and the pay-ins key.
//
//   - The pay-ins key, once it is there, is looked at in either mode, about once
//     a day and with reads alone: what it may do, and whether its account is the
//     one the pay-ins arrive at. The status shows the answer, so a wrong key
//     shows before live needs it.
//   - Paused (bringyourctl payins pause), the live sweep starts nothing: no
//     batch, order, transfer or send. It cancels the order that rests and
//     follows what is already out to its end. Pay-ins are still counted, and
//     payins resume goes on from there.
//
// One task chain (RunOnce "payin_sweep") drives the sweep; its state is not
// safe for concurrent use. The state's version guards against a second writer.

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Older workers must refuse the new journal. Version 2 came with the swap
// attribution: before it, every deposit at the swap address was taken for
// approved proceeds. Version 3 books the network fees of the sends and holds
// the pause: an older worker would drop the fees and sell through a pause.
const payinSweepStateVersion = 3

// What the exchange tells about a product.
type payinSweepProduct struct {
	BaseIncrement  string
	BaseMinSize    string
	PriceIncrement string
}

type payinSweepBook struct {
	Bid string
	Ask string
}

type payinSweepOrder struct {
	OrderId       string
	ClientOrderId string
	Status        string
	FilledSize    string
	FilledValue   string
	TotalFees     string
}

// A deposit the exchange credited to one of our deposit addresses.
type payinSweepDeposit struct {
	Id          string
	NetworkHash string
	CreatedAt   time.Time
	// the amount, a decimal of the currency
	Amount    string
	Completed bool
}

type payinSweepSendResult struct {
	Id          string
	Status      string
	NetworkHash string
	// what the exchange charged on top of the amount, micro-USDC; zero until
	// it tells
	FeeMicro int64
}

// errPayinSweepSendRefused: the exchange answered a send with a refusal, so
// that request sent nothing. An earlier request under the same key may have.
type errPayinSweepSendRefused struct {
	Reason string
}

func (self *errPayinSweepSendRefused) Error() string {
	return "send refused: " + self.Reason
}

// errPayinSweepWalletRefused: the wallet answered a send with an error, so
// nothing was sent. Any other failure of a send leaves its outcome unknown.
type errPayinSweepWalletRefused struct {
	Reason string
}

func (self *errPayinSweepWalletRefused) Error() string {
	return "wallet refused the send: " + self.Reason
}

// errPayinSweepOrderRefused: the exchange refused an order; nothing rests.
type errPayinSweepOrderRefused struct {
	Reason string
}

func (self *errPayinSweepOrderRefused) Error() string {
	return "order refused: " + self.Reason
}

// What the exchange says the pay-ins key may do.
type payinSweepKeyPermissions struct {
	View     bool
	Trade    bool
	Transfer bool
}

// The exchange calls the sweep makes. Its writes are made only live.
type payinSweepExchange interface {
	KeyPermissions(ctx context.Context) (*payinSweepKeyPermissions, error)
	Product(ctx context.Context, productId string) (*payinSweepProduct, error)
	Book(ctx context.Context, productId string) (*payinSweepBook, error)
	// the currency's available balance, a decimal
	Available(ctx context.Context, currency string) (string, error)
	// the deposits credited to one of our deposit addresses, newest first
	Deposits(ctx context.Context, currency string, address string) ([]*payinSweepDeposit, error)
	// whether the address is one of the currency's deposit addresses
	OwnsAddress(ctx context.Context, currency string, address string) (bool, error)
	GetOrder(ctx context.Context, orderId string) (*payinSweepOrder, error)
	// nil when the exchange has no order with the client order id
	FindOrder(ctx context.Context, productId string, clientOrderId string, since time.Time) (*payinSweepOrder, error)
	CreateLimitGtc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error)
	CreateLimitIoc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error)
	EditOrder(ctx context.Context, orderId string, price string, size string) error
	CancelOrder(ctx context.Context, orderId string) error
	SendUsdc(ctx context.Context, to string, amount string, idem string) (*payinSweepSendResult, error)
	// nil when no send carries the key
	FindSend(ctx context.Context, idem string) (*payinSweepSendResult, error)
	// a made send, by its id
	SendStatus(ctx context.Context, sendId string) (*payinSweepSendResult, error)
}

// A wallet the sweep spends from: the spending zecd, the spending
// monero-wallet-rpc. Amounts are in units of 1e-8 of the coin.
type payinSweepWallet interface {
	// what one send can carry now, its network fee paid
	Spendable(ctx context.Context) (uint64, error)
	Send(ctx context.Context, to string, base8 uint64) (string, error)
	// FindSend looks in the wallet's own history for a send of base8 units to
	// to made at or after since: nil when the history shows none
	FindSend(ctx context.Context, to string, base8 uint64, since time.Time) (*payinSweepWalletSend, error)
}

// What a wallet's history says of a send.
type payinSweepWalletSend struct {
	TxId string
	// the wallet reports the send failed, so nothing left
	Failed bool
}

// The rate source for a coin the exchange does not sell (XMR), in USD per coin.
type payinSweepRates interface {
	UsdPerUnit(ctx context.Context, asset string) (float64, error)
}

// Where the sweep keeps its state and ledger, and reads its pay-ins.
type payinSweepStore interface {
	LoadState(ctx context.Context, mode string) ([]byte, uint64)
	SaveState(ctx context.Context, mode string, state []byte, version uint64) (uint64, bool)
	AddEvent(ctx context.Context, mode string, eventTime time.Time, kind string, data map[string]any)
	CreditedTotals(ctx context.Context, assets []string, since time.Time, until time.Time) map[string]*model.PayinCreditedTotal
}

var errPayinSweepShadowWrite = errors.New("payin sweep: a write in shadow mode")

// payinSweepReadOnly is shadow mode's exchange: reads pass through, and every
// write is refused before it leaves.
type payinSweepReadOnly struct {
	payinSweepExchange
}

func (self payinSweepReadOnly) CreateLimitGtc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error) {
	return "", errPayinSweepShadowWrite
}

func (self payinSweepReadOnly) CreateLimitIoc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error) {
	return "", errPayinSweepShadowWrite
}

func (self payinSweepReadOnly) EditOrder(ctx context.Context, orderId string, price string, size string) error {
	return errPayinSweepShadowWrite
}

func (self payinSweepReadOnly) CancelOrder(ctx context.Context, orderId string) error {
	return errPayinSweepShadowWrite
}

func (self payinSweepReadOnly) SendUsdc(ctx context.Context, to string, amount string, idem string) (*payinSweepSendResult, error) {
	return nil, errPayinSweepShadowWrite
}

// payinSweepReadOnlyWallet is shadow mode's wallet: it refuses every send.
type payinSweepReadOnlyWallet struct {
	payinSweepWallet
}

func (self payinSweepReadOnlyWallet) Send(ctx context.Context, to string, base8 uint64) (string, error) {
	return "", errPayinSweepShadowWrite
}

const (
	payinSweepSlicePlanned = "planned"
	payinSweepSliceSelling = "selling"
	payinSweepSliceSold    = "sold"
	payinSweepSliceReview  = "review"
)

// One order of a slice.
type payinSweepOrderRecord struct {
	Kind          string    `json:"kind"`
	ClientOrderId string    `json:"client_order_id"`
	OrderId       string    `json:"order_id,omitempty"`
	Size          string    `json:"size"`
	LimitPrice    string    `json:"limit_price"`
	Status        string    `json:"status,omitempty"`
	FilledSize    string    `json:"filled_size,omitempty"`
	FilledValue   string    `json:"filled_value,omitempty"`
	Fees          string    `json:"fees,omitempty"`
	Cancelling    bool      `json:"cancelling,omitempty"`
	CancelAskedAt time.Time `json:"cancel_asked_at,omitzero"`
	Settled       bool      `json:"settled,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	RepricedAt    time.Time `json:"repriced_at,omitzero"`
}

// One sale of part of a coin's batch, in units of 1e-8 of what is sold.
type payinSweepSlice struct {
	Id          string                   `json:"id"`
	Coin        string                   `json:"coin"`
	Product     string                   `json:"product"`
	Week        string                   `json:"week"`
	DueAt       time.Time                `json:"due_at"`
	SizeBase8   uint64                   `json:"size_base8"`
	Stage       string                   `json:"stage"`
	Orders      []*payinSweepOrderRecord `json:"orders,omitempty"`
	IocAttempts int                      `json:"ioc_attempts,omitempty"`
	// maker orders the exchange refused
	Refusals int `json:"refusals,omitempty"`
	// why its next order waits: the price is not one to sell at (fairBid)
	PriceWait string `json:"price_wait,omitempty"`
	// its last order may have been taken, but the exchange does not list it
	Unlisted    bool      `json:"unlisted,omitempty"`
	SoldBase8   uint64    `json:"sold_base8,omitempty"`
	GrossMicro  int64     `json:"gross_micro,omitempty"`
	FeesMicro   int64     `json:"fees_micro,omitempty"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
	// An open order inherited from a journal without swap attribution.
	Review bool `json:"review,omitempty"`
}

const (
	payinSweepTransferSending = "sending"
	payinSweepTransferSent    = "sent"
	payinSweepTransferArrived = "arrived"
	// the wallet refused the send: nothing was sent
	payinSweepTransferRefused = "refused"
	// a send whose outcome the wallet did not tell: never sent again; the
	// wallet's history settles it (settleUnknown), else an operator does
	payinSweepTransferUnknown = "unknown"
)

// One week's send of a wallet coin: ZEC to its exchange deposit address, XMR
// to the swap venue.
type payinSweepTransfer struct {
	Id         string `json:"id"`
	Coin       string `json:"coin"`
	Week       string `json:"week"`
	To         string `json:"to"`
	Base8      uint64 `json:"base8"`
	ValueMicro int64  `json:"value_micro"`
	Stage      string `json:"stage"`
	TxId       string `json:"tx_id,omitempty"`
	// The venue's withdrawal attested by the operator, and the exchange
	// deposit that actually matched it once the transfer arrived.
	SwapTxId      string    `json:"swap_tx_id,omitempty"`
	SwapBase8     uint64    `json:"swap_base8,omitempty"`
	SwapDepositId string    `json:"swap_deposit_id,omitempty"`
	Error         string    `json:"error,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// The sends are whole cents.
const payinSweepCentMicro = 10_000

const (
	payinSweepSendSending   = "sending"
	payinSweepSendSent      = "sent"
	payinSweepSendCompleted = "completed"
	// ended without sending: canceled, failed, expired or refused. Its amount
	// goes with the next week's send, under that week's key
	payinSweepSendCanceled = "canceled"
)

// The status of a send the exchange refused, beside the exchange's own.
const payinSweepSendStatusRefused = "refused"

// One week's send of USDC to the destination.
type payinSweepSend struct {
	Week        string    `json:"week"`
	To          string    `json:"to"`
	Micro       int64     `json:"micro"`
	Idem        string    `json:"idem"`
	Stage       string    `json:"stage"`
	Id          string    `json:"id,omitempty"`
	NetworkHash string    `json:"network_hash,omitempty"`
	Status      string    `json:"status,omitempty"`
	FeeMicro    int64     `json:"fee_micro,omitempty"`
	Error       string    `json:"error,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// One look at the pay-ins key (checkKey).
type PayinSweepKeyCheck struct {
	At time.Time `json:"at"`
	// a digest of the key's name: another key is looked at right away
	Key      string   `json:"key"`
	Ok       bool     `json:"ok"`
	Problems []string `json:"problems,omitempty"`
}

// An owner's release of what a coin's week held over its cap.
type payinSweepRelease struct {
	Week  string    `json:"week"`
	Coin  string    `json:"coin"`
	Base8 uint64    `json:"base8"`
	Micro int64     `json:"micro"`
	At    time.Time `json:"at"`
}

type payinSweepState struct {
	Version  int    `json:"version"`
	Mode     string `json:"mode"`
	Instance string `json:"instance"`
	// each coin's credited pay-ins already taken in, atomic units of its asset
	AttributedAtomic map[string]string `json:"attributed_atomic"`
	// what waits at the exchange for a batch, 1e-8 units (xmr: its BTC)
	PendingBase8 map[string]uint64 `json:"pending_base8"`
	// what waits in our own wallet for its weekly transfer, 1e-8 units
	WalletBase8 map[string]uint64 `json:"wallet_base8"`
	// USDC pay-ins credited but not yet committed, micro-USDC
	UsdcPendingMicro int64 `json:"usdc_pending_micro"`
	// pay-ins that stopped being credited after they were sold or sent, by
	// coin, in the units of what waits: the coin's next pay-ins cover them
	ShortfallBase8 map[string]uint64     `json:"shortfall_base8,omitempty"`
	Transfers      []*payinSweepTransfer `json:"transfers"`
	// exchange deposits taken in already, by their id
	CountedDeposits map[string]bool `json:"counted_deposits"`
	// Unattributed btc from the old journal, outside the sale plan.
	ReviewBtcBase8 uint64 `json:"review_btc_base8,omitempty"`
	// the week each batch last ran; for a wallet coin's transfer
	// (key coin/transfer), its last period (payinSweepTransferPeriod)
	BatchedWeek    map[string]string    `json:"batched_week"`
	LastSliceStart map[string]time.Time `json:"last_slice_start"`
	Slices         []*payinSweepSlice   `json:"slices"`
	Sends          []*payinSweepSend    `json:"sends"`
	ProceedsMicro  int64                `json:"proceeds_micro"`
	UsdcPayinMicro int64                `json:"usdc_payin_micro"`
	// USDC pay-ins that landed at the destination itself, micro-USDC
	UsdcInPlaceMicro int64 `json:"usdc_in_place_micro"`
	SentMicro        int64 `json:"sent_micro"`
	// the network fees the exchange charged on top of the sends, micro-USDC
	SendFeesMicro int64 `json:"send_fees_micro,omitempty"`
	// what each coin committed in a week, micro-USD, against its cap: key week/coin
	CommittedMicro map[string]int64 `json:"committed_micro"`
	// what a coin's week held over its cap, until the owner releases it, key
	// week/coin: in 1e-8 units of where it waits (an exchange coin at the
	// exchange, a wallet coin in its wallet; usdc in micro-USDC), and its
	// micro-USD value when held
	HeldBase8 map[string]uint64 `json:"held_base8"`
	HeldMicro map[string]int64  `json:"held_micro"`
	// what the owner released, by coin, for its next step, uncapped
	ReleasedBase8 map[string]uint64 `json:"released_base8"`
	// a release not yet stepped, by coin: it steps at the next run
	ReleaseNow map[string]bool      `json:"release_now"`
	Releases   []*payinSweepRelease `json:"releases"`
	// what of a wallet coin reached the exchange since its last batch
	ArrivedBase8 map[string]uint64 `json:"arrived_base8"`
	// why a leg stopped for an operator, by coin
	Stopped map[string]string `json:"stopped"`
	// the owner's stop (payins pause): nothing starts until payins resume
	Paused bool `json:"paused,omitempty"`
	// the last look at the pay-ins key; nil without one
	KeyCheck *PayinSweepKeyCheck `json:"key_check,omitempty"`
	// the shadow state's only: the start the sweep set at its first run, when
	// payins.yml names none
	AutoStart time.Time `json:"auto_start,omitzero"`
}

func newPayinSweepState(mode string, random func() float64) *payinSweepState {
	return &payinSweepState{
		Version:          payinSweepStateVersion,
		Mode:             mode,
		Instance:         fmt.Sprintf("%016x", uint64(random()*float64(math.MaxUint32))<<32|uint64(random()*float64(math.MaxUint32))),
		AttributedAtomic: map[string]string{},
		PendingBase8:     map[string]uint64{},
		WalletBase8:      map[string]uint64{},
		ShortfallBase8:   map[string]uint64{},
		CountedDeposits:  map[string]bool{},
		BatchedWeek:      map[string]string{},
		LastSliceStart:   map[string]time.Time{},
		CommittedMicro:   map[string]int64{},
		HeldBase8:        map[string]uint64{},
		HeldMicro:        map[string]int64{},
		ReleasedBase8:    map[string]uint64{},
		ReleaseNow:       map[string]bool{},
		ArrivedBase8:     map[string]uint64{},
		Stopped:          map[string]string{},
	}
}

func decodePayinSweepState(raw []byte, mode string) (*payinSweepState, error) {
	var state payinSweepState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("payin sweep state: %w", err)
	}
	if state.Version == 1 {
		// The old journal retained the deposit ids but no link to the
		// venue. Preserve completed history and isolate unverified inventory.
		if state.Mode == model.PayinSweepModeLive {
			// A v1 worker may already have persisted the terminal reply
			// while leaving the reservation in the sent stage.
			for _, send := range state.Sends {
				if send.Stage == payinSweepSendSent && send.Id != "" && send.Status == "canceled" {
					send.Stage = payinSweepSendCanceled
				}
			}
			state.ReviewBtcBase8 = state.PendingBase8["xmr"]
			delete(state.PendingBase8, "xmr")
			delete(state.ArrivedBase8, "xmr")
			for _, slice := range state.Slices {
				if slice.Coin == "xmr" && slice.Stage != payinSweepSliceSold {
					slice.Review = true
					if slice.Stage == payinSweepSlicePlanned {
						slice.Stage = payinSweepSliceReview
					}
				}
			}
		}
		state.Version = 2
	}
	if state.Version == 2 {
		// no send had a fee booked
		state.Version = payinSweepStateVersion
	}
	if state.Version != payinSweepStateVersion || state.Mode != mode {
		return nil, fmt.Errorf("payin sweep state is version %d in %s mode, not version %d in %s mode", state.Version, state.Mode, payinSweepStateVersion, mode)
	}
	empty := newPayinSweepState(mode, func() float64 { return 0 })
	payinSweepFill(&state.AttributedAtomic, empty.AttributedAtomic)
	payinSweepFill(&state.PendingBase8, empty.PendingBase8)
	payinSweepFill(&state.WalletBase8, empty.WalletBase8)
	payinSweepFill(&state.ShortfallBase8, empty.ShortfallBase8)
	payinSweepFill(&state.CountedDeposits, empty.CountedDeposits)
	payinSweepFill(&state.BatchedWeek, empty.BatchedWeek)
	payinSweepFill(&state.LastSliceStart, empty.LastSliceStart)
	payinSweepFill(&state.CommittedMicro, empty.CommittedMicro)
	payinSweepFill(&state.HeldBase8, empty.HeldBase8)
	payinSweepFill(&state.HeldMicro, empty.HeldMicro)
	payinSweepFill(&state.ReleasedBase8, empty.ReleasedBase8)
	payinSweepFill(&state.ReleaseNow, empty.ReleaseNow)
	payinSweepFill(&state.ArrivedBase8, empty.ArrivedBase8)
	payinSweepFill(&state.Stopped, empty.Stopped)
	return &state, nil
}

func payinSweepFill[K comparable, V any](m *map[K]V, empty map[K]V) {
	if *m == nil {
		*m = empty
	}
}

// payinSweepWeekStart is the Monday 00:00 UTC that starts t's week.
func payinSweepWeekStart(t time.Time) time.Time {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
}

func payinSweepWeek(t time.Time) string {
	return payinSweepWeekStart(t).Format("2006-01-02")
}

// payinSweepShadowWeek is the first full week at or after start.
func payinSweepShadowWeek(start time.Time) (time.Time, time.Time) {
	first := payinSweepWeekStart(start)
	if first.Before(start) {
		first = first.AddDate(0, 0, 7)
	}
	return first, first.AddDate(0, 0, 7)
}

// payinSweepResolveStart gives a config that names no start the one the sweep
// set at its first run: the first Monday 00:00 UTC at or after that run, kept
// in the shadow state, so every run, the status and the approval read the
// same start. A start payins.yml names is kept. With set false it only reads,
// and before the sweep's first run the start stays unset.
func payinSweepResolveStart(ctx context.Context, cfg *payinSweepConfig, store payinSweepStore, random func() float64, now time.Time, set bool) error {
	if !cfg.Start.IsZero() {
		return nil
	}
	for attempt := 0; attempt < 3; attempt += 1 {
		raw, version := store.LoadState(ctx, model.PayinSweepModeShadow)
		var state *payinSweepState
		if raw != nil {
			decoded, err := decodePayinSweepState(raw, model.PayinSweepModeShadow)
			if err != nil {
				return err
			}
			if !decoded.AutoStart.IsZero() {
				cfg.Start, cfg.StartAutomatic = decoded.AutoStart.UTC(), true
				return nil
			}
			state = decoded
		}
		if !set {
			return nil
		}
		if state == nil {
			state = newPayinSweepState(model.PayinSweepModeShadow, random)
		}
		start := payinSweepWeekStart(now)
		if start.Before(now) {
			start = start.AddDate(0, 0, 7)
		}
		state.AutoStart = start
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if _, ok := store.SaveState(ctx, model.PayinSweepModeShadow, encoded, version); ok {
			cfg.Start, cfg.StartAutomatic = start, true
			store.AddEvent(ctx, model.PayinSweepModeShadow, now, "start_set", map[string]any{"start": start.Format(time.RFC3339), "shadow": true})
			return nil
		}
	}
	return errors.New("payin sweep: the shadow state kept changing while its start was set")
}

// payinSweepCryptoRandom is a float in [0, 1) from crypto/rand.
func payinSweepCryptoRandom() float64 {
	var b [8]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		panic(err)
	}
	return float64(binary.BigEndian.Uint64(b[:])>>11) / float64(uint64(1)<<53)
}

// The dependencies of one run.
type payinSweepDeps struct {
	store payinSweepStore
	// the pay-ins key's exchange; nil without the key
	exchange payinSweepExchange
	// the exchange reads that need no key (the book, the products)
	publicExchange payinSweepExchange
	zecWallet      payinSweepWallet
	xmrWallet      payinSweepWallet
	rates          payinSweepRates
	random         func() float64
	// where the rail's USDC pay-ins land: its Solana Pay receiver
	usdcReceiver func() string
}

// One run's answer, for the task and the status.
type PayinSweepResult struct {
	Configured bool          `json:"configured"`
	Mode       string        `json:"mode,omitempty"`
	Refused    string        `json:"refused,omitempty"`
	Waiting    string        `json:"waiting,omitempty"`
	Active     bool          `json:"active,omitempty"`
	Interval   time.Duration `json:"interval,omitempty"`
}

type payinSweepJob struct {
	cfg      *payinSweepConfig
	settings *payinSweepSettings
	mode     string
	deps     payinSweepDeps
	ex       payinSweepExchange
	zec      payinSweepWallet
	xmr      payinSweepWallet
	state    *payinSweepState
	version  uint64
	products map[string]*payinSweepProduct
	caps     map[string]int64
}

// decidePayinSweepMode is the mode a run takes, or why a live config may not
// run at all. A live config whose hash is not approved refuses everything; a
// live config before the shadow week's end, or with no pay-ins key, runs in
// shadow and says why.
func decidePayinSweepMode(cfg *payinSweepConfig, now time.Time) (mode string, refused string, waiting string) {
	if cfg.Mode != model.PayinSweepModeLive {
		return model.PayinSweepModeShadow, "", ""
	}
	if cfg.Start.IsZero() {
		return "", "the start is not set yet: the sweep sets it at its first run, then approve the config", ""
	}
	if hash := cfg.approvalHash(); cfg.ApprovedConfigSha256 != hash {
		return "", fmt.Sprintf("the config is not approved: its hash is %s; review it, then set approved_config_sha256 to it", hash), ""
	}
	_, shadowEnd := payinSweepShadowWeek(cfg.Start)
	if now.Before(shadowEnd) {
		return model.PayinSweepModeShadow, "", "live starts after the shadow week ends at " + shadowEnd.Format(time.RFC3339)
	}
	if cfg.Coinbase == nil {
		return model.PayinSweepModeShadow, "", payinSweepCoinbaseVaultResource + " is missing: live needs the pay-ins key"
	}
	return model.PayinSweepModeLive, "", ""
}

func newPayinSweepJob(ctx context.Context, cfg *payinSweepConfig, settings *payinSweepSettings, mode string, deps payinSweepDeps) (*payinSweepJob, error) {
	self := &payinSweepJob{cfg: cfg, settings: settings, mode: mode, deps: deps, products: map[string]*payinSweepProduct{}}
	switch {
	case mode == model.PayinSweepModeLive:
		self.ex, self.zec, self.xmr = deps.exchange, deps.zecWallet, deps.xmrWallet
	default:
		// shadow: the key's reads when there is a key, else the public ones,
		// and no write either way
		if deps.exchange != nil {
			self.ex = payinSweepReadOnly{payinSweepExchange: deps.exchange}
		} else if deps.publicExchange != nil {
			self.ex = payinSweepReadOnly{payinSweepExchange: deps.publicExchange}
		}
		if deps.zecWallet != nil {
			self.zec = payinSweepReadOnlyWallet{payinSweepWallet: deps.zecWallet}
		}
		if deps.xmrWallet != nil {
			self.xmr = payinSweepReadOnlyWallet{payinSweepWallet: deps.xmrWallet}
		}
	}
	if self.ex == nil {
		return nil, errors.New("payin sweep: no exchange")
	}
	raw, version := deps.store.LoadState(ctx, mode)
	if raw == nil {
		self.state = newPayinSweepState(mode, deps.random)
	} else {
		state, err := decodePayinSweepState(raw, mode)
		if err != nil {
			return nil, err
		}
		self.state = state
	}
	self.version = version
	return self, nil
}

func (self *payinSweepJob) live() bool {
	return self.mode == model.PayinSweepModeLive
}

// save writes the state at its version; a lost race stops the run.
func (self *payinSweepJob) save(ctx context.Context) error {
	encoded, err := json.Marshal(self.state)
	if err != nil {
		return err
	}
	next, ok := self.deps.store.SaveState(ctx, self.mode, encoded, self.version)
	if !ok {
		return errors.New("payin sweep: the state was written by another run; this one stops")
	}
	self.version = next
	return nil
}

func (self *payinSweepJob) event(ctx context.Context, now time.Time, kind string, data map[string]any) {
	data["shadow"] = !self.live()
	self.deps.store.AddEvent(ctx, self.mode, now, kind, data)
}

// payinSweepAtomicToBase8 is an atomic amount of an asset in 1e-8 units,
// rounded down.
func payinSweepAtomicToBase8(atomic *big.Int, decimals int) uint64 {
	v := new(big.Int).Set(atomic)
	if 8 < decimals {
		v.Quo(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals-8)), nil))
	} else if decimals < 8 {
		v.Mul(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(8-decimals)), nil))
	}
	if v.Sign() < 0 {
		return 0
	}
	if !v.IsUint64() {
		return math.MaxUint64
	}
	return v.Uint64()
}

// takeIn is what waits of a coin after a change of its credited pay-ins. What
// stopped being credited comes off what waits. The part that is no longer there
// was sold or sent: it is the coin's shortfall, and the next pay-ins make up for
// it before any of them waits for a sale.
func (self *payinSweepJob) takeIn(coin string, waits uint64, units uint64, credited bool) uint64 {
	short := self.state.ShortfallBase8[coin]
	if credited {
		covered := min(units, short)
		waits += units - covered
		short -= covered
	} else {
		taken := min(units, waits)
		waits -= taken
		short += units - taken
	}
	if short == 0 {
		delete(self.state.ShortfallBase8, coin)
	} else {
		self.state.ShortfallBase8[coin] = short
	}
	return waits
}

// attribute takes in each enabled coin's credited pay-ins since the start that
// it has not taken yet, and takes back those that stopped being credited.
func (self *payinSweepJob) attribute(ctx context.Context, now time.Time) {
	assets := []string{}
	for _, coin := range payinSweepCoins {
		if self.cfg.Enabled[coin.Name] {
			assets = append(assets, coin.Asset)
		}
	}
	totals := self.deps.store.CreditedTotals(ctx, assets, self.cfg.Start, time.Time{})
	for _, coin := range payinSweepCoins {
		if !self.cfg.Enabled[coin.Name] {
			continue
		}
		total := totals[coin.Asset]
		if total == nil {
			continue
		}
		before := new(big.Int)
		if previous, ok := self.state.AttributedAtomic[coin.Name]; ok {
			before.SetString(previous, 10)
		}
		delta := new(big.Int).Sub(total.AmountAtomic, before)
		if delta.Sign() == 0 {
			continue
		}
		self.state.AttributedAtomic[coin.Name] = total.AmountAtomic.String()
		decimals := cryptoAssetDecimals(coin.Asset)
		switch {
		case coin.Name == "usdc":
			micro := payinSweepAtomicToBase8(new(big.Int).Abs(delta), decimals) / 100
			self.state.UsdcPendingMicro = int64(self.takeIn(coin.Name, uint64(max(0, self.state.UsdcPendingMicro)), micro, delta.Sign() > 0))
		case coin.Wallet:
			units := payinSweepAtomicToBase8(new(big.Int).Abs(delta), decimals)
			self.state.WalletBase8[coin.Name] = self.takeIn(coin.Name, self.state.WalletBase8[coin.Name], units, delta.Sign() > 0)
		default:
			units := payinSweepAtomicToBase8(new(big.Int).Abs(delta), decimals)
			self.state.PendingBase8[coin.Name] = self.takeIn(coin.Name, self.state.PendingBase8[coin.Name], units, delta.Sign() > 0)
		}
		self.event(ctx, now, "attributed", map[string]any{"coin": coin.Name, "atomic_delta": delta.String(), "receipts": total.Count})
	}
}

// checkKey looks at the pay-ins key with reads alone: that it may view, trade
// and transfer, that the account holds the pay-ins credited since the start (in
// shadow all of them, live what still waits), and that the USDC pay-ins'
// receiver is the account's. Without this, the first signed request a new key
// makes would be a live one. A key that passed is looked at once a day, one
// that did not once an hour.
func (self *payinSweepJob) checkKey(ctx context.Context, now time.Time) {
	if self.deps.exchange == nil || self.cfg.Coinbase == nil {
		self.state.KeyCheck = nil
		return
	}
	digest := sha256.Sum256([]byte(self.cfg.Coinbase.KeyName))
	key := hex.EncodeToString(digest[:8])
	if last := self.state.KeyCheck; last != nil && last.Key == key {
		interval := self.settings.KeyCheckInterval
		if !last.Ok {
			interval = self.settings.KeyRecheckInterval
		}
		if now.Sub(last.At) < interval {
			return
		}
	}
	problems := []string{}
	permissions, err := self.ex.KeyPermissions(ctx)
	switch {
	case err != nil:
		problems = append(problems, "its permissions cannot be read: "+err.Error())
	default:
		for _, permission := range []struct {
			name    string
			granted bool
		}{{"view", permissions.View}, {"trade", permissions.Trade}, {"transfer", permissions.Transfer}} {
			if !permission.granted {
				problems = append(problems, "it may not "+permission.name)
			}
		}
	}
	for _, coin := range payinSweepCoins {
		if !self.cfg.Enabled[coin.Name] || coin.Wallet {
			continue
		}
		available, err := self.ex.Available(ctx, coin.Currency)
		units := uint64(0)
		if err == nil {
			units, err = payinSweepUnits8(available)
		}
		if err != nil {
			problems = append(problems, coin.Name+"'s balance cannot be read: "+err.Error())
		} else if units < self.expectedBase8(coin) {
			problems = append(problems, "its account holds less "+coin.Name+" than the pay-ins that should be there: check that it is the account they arrive at")
		}
	}
	if receiver := self.usdcReceiverAddress(); self.cfg.Enabled["usdc"] && receiver != "" && receiver != self.cfg.Destination {
		owns, err := self.ex.OwnsAddress(ctx, "USDC", receiver)
		if err != nil {
			problems = append(problems, "the USDC addresses cannot be read: "+err.Error())
		} else if !owns {
			problems = append(problems, "the USDC pay-ins' receiver is not one of its account's addresses")
		}
	}
	self.state.KeyCheck = &PayinSweepKeyCheck{At: now, Key: key, Ok: len(problems) == 0, Problems: problems}
	self.event(ctx, now, "key_checked", map[string]any{"ok": len(problems) == 0, "problems": problems})
}

// expectedBase8 is how much of a coin's pay-ins the exchange's account should
// still hold, 1e-8 units: nothing was sold in shadow; live, what waits.
func (self *payinSweepJob) expectedBase8(coin payinSweepCoin) uint64 {
	if self.live() {
		if coin.Name == "usdc" {
			return uint64(max(0, self.state.UsdcPendingMicro)) * 100
		}
		return self.state.PendingBase8[coin.Name]
	}
	attributed, ok := new(big.Int).SetString(self.state.AttributedAtomic[coin.Name], 10)
	if !ok {
		return 0
	}
	return payinSweepAtomicToBase8(attributed, cryptoAssetDecimals(coin.Asset))
}

// loadCaps reads each coin's cap, once the shadow week is over: the one
// payins.yml names, else from that week's credited value. Before it, no coin has a cap: live does not run.
func (self *payinSweepJob) loadCaps(ctx context.Context, now time.Time) {
	shadowStart, shadowEnd := payinSweepShadowWeek(self.cfg.Start)
	self.caps = map[string]int64{}
	if now.Before(shadowEnd) {
		return
	}
	assets := []string{}
	for _, coin := range payinSweepCoins {
		assets = append(assets, coin.Asset)
	}
	totals := self.deps.store.CreditedTotals(ctx, assets, shadowStart, shadowEnd)
	for _, coin := range payinSweepCoins {
		total := totals[coin.Asset]
		value := int64(0)
		// the rail's nano cents (model.UsdToNanoCents) in micro-USD; a sum past
		// int64 leaves the coin's cap at zero, so all of it is held
		if total != nil && total.UsdValueNanoCents.IsInt64() {
			value = model.NanoCentsToMicroUsd(total.UsdValueNanoCents.Int64())
		}
		self.caps[coin.Name] = value * self.settings.CapMultiple
		if named, ok := self.cfg.WeeklyCapMicro[coin.Name]; ok {
			self.caps[coin.Name] = named
		}
	}
}

// allowance is how much more a coin may commit this week, micro-USD: its cap
// less what it committed. Shadow is not capped.
func (self *payinSweepJob) allowance(coin string, week string) int64 {
	if !self.live() {
		return math.MaxInt64
	}
	return max(0, self.caps[coin]-self.state.CommittedMicro[week+"/"+coin])
}

// commit records value committed against a coin's week. What the owner
// released is not committed: it goes uncapped.
func (self *payinSweepJob) commit(coin string, week string, value int64) {
	if self.live() && 0 < value {
		self.state.CommittedMicro[week+"/"+coin] += value
	}
}

// hold sets units of a coin's week aside, over its cap, until the owner
// releases them.
func (self *payinSweepJob) hold(ctx context.Context, coin string, week string, units uint64, value int64, now time.Time) {
	if units == 0 {
		return
	}
	self.state.HeldBase8[week+"/"+coin] += units
	self.state.HeldMicro[week+"/"+coin] += value
	self.event(ctx, now, "held", map[string]any{"coin": coin, "week": week, "units": payinSweepDecimal(units), "value_micro": value, "cap_micro": self.caps[coin]})
}

// releasePayinSweepHeld moves what a coin's week held into what the coin's
// next step takes uncapped. Zero when the week holds nothing of the coin.
func releasePayinSweepHeld(state *payinSweepState, week string, coin string, now time.Time) *payinSweepRelease {
	key := week + "/" + coin
	units := state.HeldBase8[key]
	if units == 0 {
		return nil
	}
	release := &payinSweepRelease{Week: week, Coin: coin, Base8: units, Micro: state.HeldMicro[key], At: now}
	state.ReleasedBase8[coin] += units
	state.ReleaseNow[coin] = true
	delete(state.HeldBase8, key)
	delete(state.HeldMicro, key)
	state.Releases = append(state.Releases, release)
	return release
}

func (self *payinSweepJob) product(ctx context.Context, productId string) (*payinSweepProduct, error) {
	if product, ok := self.products[productId]; ok {
		return product, nil
	}
	product, err := self.ex.Product(ctx, productId)
	if err != nil {
		return nil, err
	}
	self.products[productId] = product
	return product, nil
}

// payinSweepUnits8 is a decimal amount in 1e-8 units, rounded down.
func payinSweepUnits8(s string) (uint64, error) {
	r, ok := new(big.Rat).SetString(strings.TrimPrefix(strings.TrimSpace(s), "+"))
	if !ok || r.Sign() < 0 {
		return 0, fmt.Errorf("not a decimal amount: %q", s)
	}
	v := new(big.Int).Quo(new(big.Int).Mul(r.Num(), big.NewInt(100_000_000)), r.Denom())
	if !v.IsUint64() {
		return 0, fmt.Errorf("amount out of range: %q", s)
	}
	return v.Uint64(), nil
}

// payinSweepDecimal formats 1e-8 units as a decimal.
func payinSweepDecimal(base8 uint64) string {
	s := fmt.Sprintf("%d.%08d", base8/100_000_000, base8%100_000_000)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// payinSweepMicro is a decimal of USD in micro-USD, rounded down.
func payinSweepMicro(s string) (int64, error) {
	units, err := payinSweepUnits8(s)
	if err != nil {
		return 0, err
	}
	return int64(units / 100), nil
}

// payinSweepPrice8 is a price in 1e-8 USD.
func payinSweepPrice8(s string) (*big.Int, error) {
	units, err := payinSweepUnits8(s)
	if err != nil || units == 0 {
		return nil, fmt.Errorf("not a usable price: %q", s)
	}
	return new(big.Int).SetUint64(units), nil
}

// payinSweepValueMicro is base8 units at price8, micro-USD.
func payinSweepValueMicro(base8 uint64, price8 *big.Int) int64 {
	v := new(big.Int).Mul(new(big.Int).SetUint64(base8), price8)
	v.Quo(v, big.NewInt(10_000_000_000))
	if !v.IsInt64() {
		return math.MaxInt64
	}
	return v.Int64()
}

// payinSweepUnitsFor is how many base8 units micro buys at price8.
func payinSweepUnitsFor(micro int64, price8 *big.Int) uint64 {
	v := new(big.Int).Mul(big.NewInt(micro), big.NewInt(10_000_000_000))
	v.Quo(v, price8)
	if !v.IsUint64() {
		return math.MaxUint64
	}
	return v.Uint64()
}

// payinSweepFloorTo rounds a price8 down to the increment's multiple and
// formats it.
func payinSweepFloorTo(price8 *big.Int, increment string) (string, error) {
	step, err := payinSweepUnits8(increment)
	if err != nil || step == 0 {
		return "", fmt.Errorf("unusable increment %q", increment)
	}
	v := new(big.Int).Quo(price8, new(big.Int).SetUint64(step))
	v.Mul(v, new(big.Int).SetUint64(step))
	if !v.IsUint64() {
		return "", errors.New("price out of range")
	}
	return payinSweepDecimal(v.Uint64()), nil
}

// payinSweepMakerPrice is one tick inside the ask when the spread allows it,
// else the ask: never at or below the bid.
func payinSweepMakerPrice(book *payinSweepBook, increment string) (string, error) {
	bid, err1 := payinSweepPrice8(book.Bid)
	ask, err2 := payinSweepPrice8(book.Ask)
	step, err3 := payinSweepUnits8(increment)
	if err := errors.Join(err1, err2, err3); err != nil || step == 0 {
		return "", fmt.Errorf("unusable book or increment: %v", err)
	}
	price := new(big.Int).Sub(ask, new(big.Int).SetUint64(step))
	if price.Cmp(bid) <= 0 {
		price = ask
	}
	return payinSweepFloorTo(price, increment)
}

func (self *payinSweepJob) clientId(slice *payinSweepSlice, kind string, n int) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("%s/payin-sweep/%s/%s/%d", self.state.Instance, slice.Id, kind, n))).String()
}

// payinSweepIdem is the week's send key in the UUIDv4 form the exchange takes.
func payinSweepIdem(instance string, week string) string {
	sum := sha256.Sum256([]byte(instance + "/payin-sweep/send/" + week))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	id, err := uuid.FromBytes(sum[:16])
	if err != nil {
		panic(err)
	}
	return id.String()
}

// batch plans a coin's slices: an exchange coin's week at the week's first
// run, a wallet coin's arrivals at the exchange, and what the owner released.
// Live, an exchange coin's week takes at most its allowance at the bid, never
// more than the exchange holds; the rest is held. What is too little to sell
// waits for the next batch. The week is marked only once its reads succeed,
// so a failed read is tried again at the next run.
func (self *payinSweepJob) batch(ctx context.Context, coin payinSweepCoin, now time.Time) error {
	week := payinSweepWeek(now)
	weekly := self.state.BatchedWeek[coin.Name] != week
	pending := self.state.PendingBase8[coin.Name]
	released := uint64(0)
	take := uint64(0)
	if coin.Wallet {
		// a wallet coin's release is taken at its transfer
		if !weekly && self.state.ArrivedBase8[coin.Name] == 0 {
			return nil
		}
		take = pending
	} else {
		if !weekly && !self.state.ReleaseNow[coin.Name] {
			return nil
		}
		released = self.state.ReleasedBase8[coin.Name]
		if weekly {
			take = pending
		}
	}
	mark := func() {
		self.state.BatchedWeek[coin.Name] = week
		delete(self.state.ArrivedBase8, coin.Name)
		delete(self.state.ReleaseNow, coin.Name)
	}
	if take == 0 && released == 0 {
		mark()
		return nil
	}
	product, err := self.product(ctx, coin.Product)
	if err != nil {
		return err
	}
	increment, err1 := payinSweepUnits8(product.BaseIncrement)
	minimum, err2 := payinSweepUnits8(product.BaseMinSize)
	if err := errors.Join(err1, err2); err != nil || increment == 0 {
		return fmt.Errorf("%s: unusable base increment or minimum", coin.Product)
	}
	book, err := self.ex.Book(ctx, coin.Product)
	if err != nil {
		return err
	}
	bid, err := payinSweepPrice8(book.Bid)
	if err != nil {
		return fmt.Errorf("%s: %w", coin.Product, err)
	}
	held := uint64(0)
	if self.live() {
		available, err := self.ex.Available(ctx, coin.Currency)
		if err != nil {
			return err
		}
		availableBase8, err := payinSweepUnits8(available)
		if err != nil {
			return err
		}
		// The full week's receipts face the cap, even if some are
		// temporarily unavailable. Wallet arrivals were capped on send.
		if !coin.Wallet {
			if allowed := self.allowance(coin.Name, week); allowed < payinSweepValueMicro(take, bid) {
				capped := min(take, payinSweepUnitsFor(allowed, bid))
				held, take = take-capped, capped
			}
		}
		released = min(released, availableBase8)
		take = min(take, availableBase8-released)
	}
	mark()
	self.state.PendingBase8[coin.Name] = pending - held
	self.hold(ctx, coin.Name, week, held, payinSweepValueMicro(held, bid), now)
	sell := (take + released) / increment * increment
	value := payinSweepValueMicro(sell, bid)
	if sell < minimum || value < self.settings.MinSliceMicro {
		// too little to sell now: it waits for the next batch
		self.event(ctx, now, "batch_waits", map[string]any{"coin": coin.Name, "week": week, "units": payinSweepDecimal(take + released), "value_micro": payinSweepValueMicro(take+released, bid)})
		return nil
	}
	// Spend the release first. Each increment remainder keeps its
	// original approval, and only scheduled ordinary units use the cap.
	released = min(released, sell)
	take = sell - released
	self.state.ReleasedBase8[coin.Name] -= released
	self.state.PendingBase8[coin.Name] -= take
	if !coin.Wallet {
		self.commit(coin.Name, week, payinSweepValueMicro(take, bid))
	}
	period := self.settings.SpreadPeriod
	if coin.Wallet || !weekly {
		// arrivals and releases sell over the rest of the week, at least a day
		period = max(24*time.Hour, payinSweepWeekStart(now).AddDate(0, 0, 7).Sub(now))
	}
	n := self.planSlices(coin, week, sell, increment, minimum, value, period, now)
	self.event(ctx, now, "batch", map[string]any{"coin": coin.Name, "week": week, "units": payinSweepDecimal(sell), "released": payinSweepDecimal(released), "slices": n, "bid": book.Bid, "value_micro": value})
	return nil
}

// planSlices cuts units into even slices of about MaxSliceMicro, at least
// MinSliceMicro, each due at a point of its share of the period drawn from the
// random source. It returns how many it planned.
func (self *payinSweepJob) planSlices(coin payinSweepCoin, week string, units uint64, increment uint64, minimum uint64, value int64, period time.Duration, now time.Time) int {
	n := int((value + self.settings.MaxSliceMicro - 1) / self.settings.MaxSliceMicro)
	n = max(1, min(n, self.settings.MaxSlices))
	if value/int64(n) < self.settings.MinSliceMicro {
		n = max(1, int(value/self.settings.MinSliceMicro))
	}
	per := units / uint64(n) / increment * increment
	share := period / time.Duration(n)
	planned := uint64(0)
	count := 0
	for i := 0; i < n; i += 1 {
		size := per
		if i == n-1 {
			size = units - planned
		}
		if size < minimum {
			continue
		}
		jitter := time.Duration(self.deps.random() * self.settings.SliceJitterFraction * float64(share))
		self.state.Slices = append(self.state.Slices, &payinSweepSlice{
			Id: fmt.Sprintf("%s/%s/%d/%d", coin.Name, week, now.Unix(), i), Coin: coin.Name, Product: coin.Product, Week: week,
			DueAt: now.Add(share*time.Duration(i) + jitter), SizeBase8: size, Stage: payinSweepSlicePlanned,
		})
		planned += size
		count += 1
	}
	// a slice too small to place waits for the next batch
	self.state.PendingBase8[coin.Name] += units - planned
	return count
}

// advance moves a coin's selling slice along, or starts its next due one.
// One slice of a coin sells at a time, and slices start at least MinSliceGap
// apart.
func (self *payinSweepJob) advance(ctx context.Context, coin payinSweepCoin, now time.Time) (bool, error) {
	for _, slice := range self.state.Slices {
		if slice.Coin == coin.Name && slice.Stage == payinSweepSliceSelling {
			return true, self.manage(ctx, slice, now)
		}
	}
	for _, slice := range self.state.Slices {
		if slice.Coin != coin.Name || slice.Stage != payinSweepSlicePlanned || now.Before(slice.DueAt) {
			continue
		}
		if last, ok := self.state.LastSliceStart[coin.Name]; ok && now.Sub(last) < self.settings.MinSliceGap {
			return false, nil
		}
		if !self.live() {
			return false, self.shadowSell(ctx, slice, now)
		}
		return true, self.placeMaker(ctx, slice, now)
	}
	return false, nil
}

// windDown is a paused run: it follows the selling slices to their orders'
// ends, canceling what rests, and the sends that are out, and starts nothing.
func (self *payinSweepJob) windDown(ctx context.Context, now time.Time) (active bool, returnErr error) {
	for _, slice := range self.state.Slices {
		if slice.Stage != payinSweepSliceSelling {
			continue
		}
		returnErr = errors.Join(returnErr, self.manage(ctx, slice, now))
		// an order that is over leaves nothing at the exchange to follow
		if n := len(slice.Orders); slice.Stage == payinSweepSliceSelling && 0 < n && !slice.Orders[n-1].Settled {
			active = true
		}
	}
	moving, err := self.send(ctx, now)
	return active || moving, errors.Join(returnErr, err)
}

// fairBid is whether the book is one to sell into now: its bid is at most
// MaxRateGap below the rail's rate for what is sold. Without a rate it is not.
// The slice says why it waits, and the ledger says so once; the next run looks
// again.
func (self *payinSweepJob) fairBid(ctx context.Context, slice *payinSweepSlice, book *payinSweepBook, now time.Time) bool {
	bid, err := payinSweepPrice8(book.Bid)
	rate := float64(0)
	if err == nil {
		rate, err = self.saleRate(ctx, slice)
	}
	wait := ""
	if err != nil {
		wait = err.Error()
	} else if bidUsd, _ := new(big.Float).SetInt(bid).Float64(); bidUsd < rate*(1-self.settings.MaxRateGap)*1e8 {
		wait = "the bid is too far below the rate"
	}
	if wait != "" && slice.PriceWait == "" {
		self.event(ctx, now, "price_waits", map[string]any{"slice": slice.Id, "bid": book.Bid, "rate_usd": rate, "why": wait})
	}
	slice.PriceWait = wait
	return wait == ""
}

// saleRate is the rail's rate in USD of what a slice sells: its coin, or the
// BTC that XMR became.
func (self *payinSweepJob) saleRate(ctx context.Context, slice *payinSweepSlice) (float64, error) {
	coin, ok := payinSweepCoinNamed(slice.Coin)
	if !ok || self.deps.rates == nil {
		return 0, errors.New("no rate source")
	}
	asset := coin.Asset
	if coin.Name == "xmr" {
		asset = model.CryptoAssetBtc
	}
	rate, err := self.deps.rates.UsdPerUnit(ctx, asset)
	if err != nil {
		return 0, err
	}
	if !(0 < rate) || math.IsInf(rate, 0) {
		return 0, errors.New("unusable rate")
	}
	return rate, nil
}

// shadowSell takes the whole slice at the bid, with no fee and no write.
func (self *payinSweepJob) shadowSell(ctx context.Context, slice *payinSweepSlice, now time.Time) error {
	book, err := self.ex.Book(ctx, slice.Product)
	if err != nil {
		return err
	}
	if !self.fairBid(ctx, slice, book, now) {
		return nil
	}
	bid, err := payinSweepPrice8(book.Bid)
	if err != nil {
		return err
	}
	slice.SoldBase8, slice.GrossMicro = slice.SizeBase8, payinSweepValueMicro(slice.SizeBase8, bid)
	slice.Stage, slice.StartedAt, slice.CompletedAt = payinSweepSliceSold, now, now
	self.state.LastSliceStart[slice.Coin] = now
	self.state.ProceedsMicro += slice.GrossMicro
	self.event(ctx, now, "slice_sold", map[string]any{"slice": slice.Id, "sold": payinSweepDecimal(slice.SoldBase8), "gross_micro": slice.GrossMicro, "bid": book.Bid})
	return nil
}

// placeMaker journals, then posts, a post-only sell of the slice one tick
// inside the ask.
func (self *payinSweepJob) placeMaker(ctx context.Context, slice *payinSweepSlice, now time.Time) error {
	product, err := self.product(ctx, slice.Product)
	if err != nil {
		return err
	}
	book, err := self.ex.Book(ctx, slice.Product)
	if err != nil {
		return err
	}
	if !self.fairBid(ctx, slice, book, now) {
		return nil
	}
	price, err := payinSweepMakerPrice(book, product.PriceIncrement)
	if err != nil {
		return err
	}
	record := &payinSweepOrderRecord{Kind: "maker", ClientOrderId: self.clientId(slice, "maker", len(slice.Orders)+1), Size: payinSweepDecimal(slice.SizeBase8),
		LimitPrice: price, CreatedAt: now, RepricedAt: now}
	slice.Orders = append(slice.Orders, record)
	slice.Stage, slice.StartedAt = payinSweepSliceSelling, now
	self.state.LastSliceStart[slice.Coin] = now
	if err := self.save(ctx); err != nil {
		return err
	}
	orderId, err := self.ex.CreateLimitGtc(ctx, record.ClientOrderId, slice.Product, record.Size, price)
	if err != nil {
		var refused *errPayinSweepOrderRefused
		if errors.As(err, &refused) {
			if self.settings.MaxRefusals <= slice.Refusals+1 {
				// the last try: an earlier one may have been taken after all
				// and listed too late, and it has the same client order id
				order, err := self.findOrder(ctx, slice, record)
				if err != nil {
					return err
				}
				if order != nil {
					record.OrderId, slice.Unlisted = order.OrderId, false
					return nil
				}
			}
			// nothing rests: priced afresh next run, until the exchange has
			// refused it too often; then it waits for the next week
			slice.Orders = slice.Orders[:len(slice.Orders)-1]
			slice.Refusals += 1
			self.event(ctx, now, "order_refused", map[string]any{"slice": slice.Id, "kind": "maker", "reason": refused.Reason})
			if self.settings.MaxRefusals <= slice.Refusals {
				return self.completeSlice(ctx, slice, now)
			}
			slice.Stage = payinSweepSlicePlanned
			delete(self.state.LastSliceStart, slice.Coin)
			return nil
		}
		// unknown: looked up by its client order id next run
		return err
	}
	record.OrderId, record.Status, slice.Unlisted = orderId, "OPEN", false
	self.event(ctx, now, "order_placed", map[string]any{"slice": slice.Id, "kind": "maker", "order_id": orderId, "client_order_id": record.ClientOrderId, "size": record.Size, "price": price, "bid": book.Bid, "ask": book.Ask})
	return nil
}

// findOrder looks an order up by its client order id. A slice's maker order has
// the same id each time it is tried, so it is looked for from the slice's first
// try on.
func (self *payinSweepJob) findOrder(ctx context.Context, slice *payinSweepSlice, record *payinSweepOrderRecord) (*payinSweepOrder, error) {
	since := record.CreatedAt
	if !slice.DueAt.IsZero() && slice.DueAt.Before(since) {
		since = slice.DueAt
	}
	return self.ex.FindOrder(ctx, slice.Product, record.ClientOrderId, since.Add(-5*time.Minute))
}

// recoverOrder finds an order whose acceptance is unknown by its client order
// id, or drops its record once the exchange cannot have it.
func (self *payinSweepJob) recoverOrder(ctx context.Context, slice *payinSweepSlice, record *payinSweepOrderRecord, now time.Time) error {
	order, err := self.findOrder(ctx, slice, record)
	if err != nil {
		return err
	}
	if order != nil {
		record.OrderId, slice.Unlisted = order.OrderId, false
		return nil
	}
	if now.Sub(record.CreatedAt) > self.settings.OrderRecoverAfter {
		if slice.Review {
			slice.Stage = payinSweepSliceReview
			return nil
		}
		slice.Orders = slice.Orders[:len(slice.Orders)-1]
		if len(slice.Orders) == 0 {
			slice.Stage = payinSweepSlicePlanned
		}
		slice.Unlisted = true
		self.event(ctx, now, "order_not_listed", map[string]any{"slice": slice.Id, "kind": record.Kind, "client_order_id": record.ClientOrderId})
	}
	return nil
}

// cancelOrder asks the exchange to cancel an order, and notes when it did.
func (self *payinSweepJob) cancelOrder(ctx context.Context, slice *payinSweepSlice, record *payinSweepOrderRecord, kind string, now time.Time) error {
	if err := self.ex.CancelOrder(ctx, record.OrderId); err != nil {
		return err
	}
	record.Cancelling, record.CancelAskedAt = true, now
	self.event(ctx, now, kind, map[string]any{"slice": slice.Id, "order_id": record.OrderId, "filled": record.FilledSize})
	return nil
}

// manage follows a slice's latest order: reprices a resting maker order the
// ask has passed, cancels it after the maker timeout, and settles a finished
// one before the next order. An accepted cancel is only a promise: an order
// that still rests CancelRetryInterval later is canceled again.
func (self *payinSweepJob) manage(ctx context.Context, slice *payinSweepSlice, now time.Time) error {
	if len(slice.Orders) == 0 {
		slice.Stage = payinSweepSlicePlanned
		if slice.Review {
			slice.Stage = payinSweepSliceReview
		}
		return nil
	}
	record := slice.Orders[len(slice.Orders)-1]
	if record.Settled {
		return self.nextOrder(ctx, slice, now)
	}
	if record.OrderId == "" {
		return self.recoverOrder(ctx, slice, record, now)
	}
	order, err := self.ex.GetOrder(ctx, record.OrderId)
	if err != nil {
		return err
	}
	record.Status, record.FilledSize, record.FilledValue, record.Fees = order.Status, order.FilledSize, order.FilledValue, order.TotalFees
	switch order.Status {
	case "FILLED", "CANCELLED", "EXPIRED", "FAILED":
		if err := self.settleOrder(ctx, slice, record, now); err != nil {
			return err
		}
		return self.nextOrder(ctx, slice, now)
	}
	if record.Kind != "maker" {
		return nil
	}
	if record.Cancelling {
		if now.Sub(record.CancelAskedAt) < self.settings.CancelRetryInterval {
			return nil
		}
		return self.cancelOrder(ctx, slice, record, "order_cancel_repeated", now)
	}
	if slice.Review || self.state.Paused || now.Sub(record.CreatedAt) >= self.settings.MakerTimeout {
		return self.cancelOrder(ctx, slice, record, "order_timeout", now)
	}
	if now.Sub(record.RepricedAt) < self.settings.RepriceInterval {
		return nil
	}
	record.RepricedAt = now
	product, err := self.product(ctx, slice.Product)
	if err != nil {
		return err
	}
	book, err := self.ex.Book(ctx, slice.Product)
	if err != nil {
		return err
	}
	ours, err1 := payinSweepPrice8(record.LimitPrice)
	ask, err2 := payinSweepPrice8(book.Ask)
	// a resting order does not follow a broken book down
	if errors.Join(err1, err2) != nil || ask.Cmp(ours) >= 0 || !self.fairBid(ctx, slice, book, now) {
		return nil
	}
	price, err := payinSweepMakerPrice(book, product.PriceIncrement)
	if err != nil {
		return nil
	}
	if err := self.ex.EditOrder(ctx, record.OrderId, price, record.Size); err != nil {
		glog.Warningf("[payinsweep]%s: reprice: %s\n", slice.Id, err)
		return nil
	}
	record.LimitPrice = price
	return nil
}

// settleOrder folds a finished order into its slice exactly once.
func (self *payinSweepJob) settleOrder(ctx context.Context, slice *payinSweepSlice, record *payinSweepOrderRecord, now time.Time) error {
	if record.Settled {
		return nil
	}
	filled, err := payinSweepUnits8(record.FilledSize)
	if err != nil {
		return err
	}
	gross, err := payinSweepMicro(record.FilledValue)
	if err != nil {
		return err
	}
	fees, err := payinSweepMicro(record.Fees)
	if err != nil {
		return err
	}
	slice.SoldBase8 += filled
	slice.GrossMicro += gross
	slice.FeesMicro += fees
	record.Settled = true
	self.event(ctx, now, "order_settled", map[string]any{"slice": slice.Id, "order_id": record.OrderId, "kind": record.Kind, "status": record.Status, "filled": record.FilledSize, "filled_value": record.FilledValue, "fees": record.Fees})
	return nil
}

// nextOrder completes the slice, or journals and sends a bounded IOC for its
// remainder at the bid less the tolerance.
func (self *payinSweepJob) nextOrder(ctx context.Context, slice *payinSweepSlice, now time.Time) error {
	// Follow a pre-upgrade order to its final fill, with no replacement
	// or automatic credit of its unverified proceeds.
	if slice.Review {
		slice.Stage = payinSweepSliceReview
		return nil
	}
	// the rest of the slice waits for payins resume
	if self.state.Paused {
		return nil
	}
	product, err := self.product(ctx, slice.Product)
	if err != nil {
		return err
	}
	increment, err1 := payinSweepUnits8(product.BaseIncrement)
	minimum, err2 := payinSweepUnits8(product.BaseMinSize)
	if err := errors.Join(err1, err2); err != nil || increment == 0 {
		return fmt.Errorf("%s: unusable base increment or minimum", slice.Product)
	}
	remaining := uint64(0)
	if slice.SizeBase8 > slice.SoldBase8 {
		remaining = (slice.SizeBase8 - slice.SoldBase8) / increment * increment
	}
	if remaining < minimum || slice.IocAttempts >= self.settings.MaxIocAttempts {
		return self.completeSlice(ctx, slice, now)
	}
	book, err := self.ex.Book(ctx, slice.Product)
	if err != nil {
		return err
	}
	bid, err := payinSweepPrice8(book.Bid)
	if err != nil {
		return err
	}
	if !self.fairBid(ctx, slice, book, now) {
		return nil
	}
	floor := new(big.Int).Mul(bid, big.NewInt(int64(math.Round((1-self.settings.TakerTolerance)*1_000_000))))
	floor.Quo(floor, big.NewInt(1_000_000))
	price, err := payinSweepFloorTo(floor, product.PriceIncrement)
	if err != nil {
		return err
	}
	slice.IocAttempts++
	record := &payinSweepOrderRecord{Kind: "ioc", ClientOrderId: self.clientId(slice, "ioc", slice.IocAttempts), Size: payinSweepDecimal(remaining), LimitPrice: price, CreatedAt: now}
	slice.Orders = append(slice.Orders, record)
	if err := self.save(ctx); err != nil {
		return err
	}
	orderId, err := self.ex.CreateLimitIoc(ctx, record.ClientOrderId, slice.Product, record.Size, price)
	if err != nil {
		var refused *errPayinSweepOrderRefused
		if errors.As(err, &refused) {
			slice.Orders = slice.Orders[:len(slice.Orders)-1]
			return nil
		}
		return err
	}
	record.OrderId, slice.Unlisted = orderId, false
	self.event(ctx, now, "order_placed", map[string]any{"slice": slice.Id, "kind": "ioc", "order_id": orderId, "client_order_id": record.ClientOrderId, "size": record.Size, "price": price, "bid": book.Bid})
	return nil
}

// completeSlice credits the slice's net USDC and returns what it left to
// what waits. An open shortfall is made up for first, as with a new pay-in. A
// wallet coin's slices sell another coin than its shortfall counts.
func (self *payinSweepJob) completeSlice(ctx context.Context, slice *payinSweepSlice, now time.Time) error {
	if slice.SizeBase8 > slice.SoldBase8 {
		unsold := slice.SizeBase8 - slice.SoldBase8
		if slices.ContainsFunc(payinSweepCoins, func(coin payinSweepCoin) bool { return coin.Name == slice.Coin && coin.Wallet }) {
			self.state.PendingBase8[slice.Coin] += unsold
		} else {
			self.state.PendingBase8[slice.Coin] = self.takeIn(slice.Coin, self.state.PendingBase8[slice.Coin], unsold, true)
		}
	}
	net := slice.GrossMicro - slice.FeesMicro
	self.state.ProceedsMicro += net
	slice.Stage, slice.CompletedAt = payinSweepSliceSold, now
	self.event(ctx, now, "slice_sold", map[string]any{"slice": slice.Id, "sold": payinSweepDecimal(slice.SoldBase8), "unsold": payinSweepDecimal(slice.SizeBase8 - min(slice.SizeBase8, slice.SoldBase8)),
		"gross_micro": slice.GrossMicro, "fees_micro": slice.FeesMicro, "net_micro": net})
	return nil
}

// Where the rail's USDC pay-ins land.
const (
	// the destination itself: delivered, nothing to send
	payinSweepUsdcInPlace = "in_place"
	// one of the exchange's USDC deposit addresses: sent with the week's USDC
	payinSweepUsdcExchange = "exchange"
	// anywhere else: the sweep cannot send them
	payinSweepUsdcElsewhere = "elsewhere"
	// shadow, which reads nothing with the key, takes a receiver that is not
	// the destination as the exchange's; live checks it
	payinSweepUsdcUnchecked = "unchecked"
)

const payinSweepUsdcElsewhereReason = "the USDC pay-ins' receiver is neither the destination nor one of the exchange's USDC deposit addresses: the sweep cannot send them"

// usdcReceiverAddress is where the rail's USDC pay-ins land; "" when it names
// none.
func (self *payinSweepJob) usdcReceiverAddress() string {
	if self.deps.usdcReceiver == nil {
		return ""
	}
	return strings.TrimSpace(self.deps.usdcReceiver())
}

func (self *payinSweepJob) usdcLocation(ctx context.Context) (string, error) {
	receiver := self.usdcReceiverAddress()
	switch {
	case receiver == "":
		return payinSweepUsdcElsewhere, nil
	case receiver == self.cfg.Destination:
		return payinSweepUsdcInPlace, nil
	case !self.live():
		return payinSweepUsdcUnchecked, nil
	}
	owns, err := self.ex.OwnsAddress(ctx, "USDC", receiver)
	if err != nil {
		return "", err
	}
	if owns {
		return payinSweepUsdcExchange, nil
	}
	return payinSweepUsdcElsewhere, nil
}

// creditUsdc commits the week's USDC pay-ins, and what the owner released, to
// the next send, when they land at the exchange. Live, the week takes at most
// its allowance; the rest is held.
func (self *payinSweepJob) creditUsdc(ctx context.Context, now time.Time) error {
	week := payinSweepWeek(now)
	weekly := self.state.BatchedWeek["usdc"] != week
	if !weekly && !self.state.ReleaseNow["usdc"] {
		return nil
	}
	location, err := self.usdcLocation(ctx)
	if err != nil {
		return err
	}
	switch location {
	case payinSweepUsdcInPlace:
		self.state.BatchedWeek["usdc"] = week
		delete(self.state.ReleaseNow, "usdc")
		delete(self.state.Stopped, "usdc")
		moved := self.state.UsdcPendingMicro + int64(self.state.ReleasedBase8["usdc"])
		self.state.UsdcPendingMicro = 0
		delete(self.state.ReleasedBase8, "usdc")
		if 0 < moved {
			self.state.UsdcInPlaceMicro += moved
			self.event(ctx, now, "usdc_in_place", map[string]any{"week": week, "usdc_micro": moved})
		}
		return nil
	case payinSweepUsdcElsewhere:
		self.state.BatchedWeek["usdc"] = week
		delete(self.state.ReleaseNow, "usdc")
		if self.state.Stopped["usdc"] != payinSweepUsdcElsewhereReason {
			self.state.Stopped["usdc"] = payinSweepUsdcElsewhereReason
			self.event(ctx, now, "usdc_held", map[string]any{"week": week, "usdc_micro": self.state.UsdcPendingMicro, "why": payinSweepUsdcElsewhereReason})
		}
		return nil
	}
	delete(self.state.Stopped, "usdc")
	take := int64(0)
	if weekly {
		take = self.state.UsdcPendingMicro
	}
	held := int64(0)
	if allowed := self.allowance("usdc", week); allowed < take {
		held, take = take-allowed, allowed
	}
	released := int64(self.state.ReleasedBase8["usdc"])
	self.state.BatchedWeek["usdc"] = week
	delete(self.state.ReleaseNow, "usdc")
	delete(self.state.ReleasedBase8, "usdc")
	self.state.UsdcPendingMicro -= take + held
	self.hold(ctx, "usdc", week, uint64(held), held, now)
	self.commit("usdc", week, take)
	if credit := take + released; 0 < credit {
		self.state.UsdcPayinMicro += credit
		self.event(ctx, now, "usdc_credited", map[string]any{"week": week, "usdc_micro": credit, "released_micro": released, "location": location})
	}
	return nil
}

// The wallet coin's weekly transfer: its destination, and how it is valued.
func (self *payinSweepJob) walletLeg(coin payinSweepCoin) (wallet payinSweepWallet, to string, note string) {
	switch coin.Name {
	case "zec":
		if self.zec == nil {
			return nil, "", "no spending zecd is configured"
		}
		return self.zec, self.cfg.ZecDepositAddress, ""
	case "xmr":
		if self.cfg.XmrAsb == nil {
			return nil, "", "no swap venue is configured: XMR is held"
		}
		if self.xmr == nil {
			return nil, "", "no spending monero-wallet-rpc is configured"
		}
		return self.xmr, self.cfg.XmrAsb.MoneroAddress, ""
	}
	return nil, "", "not a wallet coin"
}

// walletPrice8 is a wallet coin's USD price in 1e-8 USD: ZEC at the
// exchange's bid, XMR at the rail's rate.
func (self *payinSweepJob) walletPrice8(ctx context.Context, coin payinSweepCoin) (*big.Int, error) {
	if coin.Name == "xmr" {
		rate, err := self.deps.rates.UsdPerUnit(ctx, coin.Asset)
		if err != nil {
			return nil, err
		}
		if !(0 < rate) || math.IsInf(rate, 0) || 1e12 < rate {
			return nil, errors.New("unusable xmr rate")
		}
		return big.NewInt(int64(math.Round(rate * 1e8))), nil
	}
	book, err := self.ex.Book(ctx, coin.Product)
	if err != nil {
		return nil, err
	}
	return payinSweepPrice8(book.Bid)
}

// payinSweepTransferPeriod is when a wallet coin's transfer is next due: each
// week, or each day for XMR. The XMR venue sits on the validator's host, so
// sending it XMR daily keeps it holding about a day's pay-ins rather than a
// week's (owner 2026-12-10: keep its balances minimal). Caps stay weekly.
func payinSweepTransferPeriod(coin payinSweepCoin, now time.Time) string {
	if coin.Name == "xmr" {
		return now.UTC().Format("2006-01-02")
	}
	return payinSweepWeek(now)
}

// transfer journals, then sends, a wallet coin's pay-ins to its destination:
// what waits at the first run of each period (a week, a day for XMR), and what
// the owner released. Live, the week takes at most its allowance at the coin's
// price, never more than the wallet can spend; the rest is held. Shadow
// records what it would send and takes it as arrived. A send whose outcome is
// unknown stops the coin's transfers until the wallet's history or an operator
// settles it; one the wallet refused waits for the next period.
func (self *payinSweepJob) transfer(ctx context.Context, coin payinSweepCoin, now time.Time) error {
	week := payinSweepWeek(now)
	self.settleUnknown(ctx, coin, now)
	if reason, stopped := self.state.Stopped[coin.Name]; stopped {
		// the status says so; what already reached the exchange still sells
		glog.Warningf("[payinsweep]%s transfers stopped: %s\n", coin.Name, reason)
		return nil
	}
	key := coin.Name + "/transfer"
	period := payinSweepTransferPeriod(coin, now)
	due := self.state.BatchedWeek[key] != period
	if !due && !self.state.ReleaseNow[coin.Name] {
		return nil
	}
	pending := self.state.WalletBase8[coin.Name]
	released := self.state.ReleasedBase8[coin.Name]
	take := uint64(0)
	if due {
		take = pending
	}
	mark := func() {
		self.state.BatchedWeek[key] = period
		delete(self.state.ReleaseNow, coin.Name)
	}
	wallet, to, note := self.walletLeg(coin)
	if wallet == nil {
		mark()
		if 0 < take+released {
			self.event(ctx, now, "transfer_held", map[string]any{"coin": coin.Name, "week": week, "units": payinSweepDecimal(take + released), "why": note})
		}
		return nil
	}
	if take == 0 && released == 0 {
		mark()
		return nil
	}
	spendable, err := wallet.Spendable(ctx)
	if err != nil {
		if self.live() {
			return err
		}
		// shadow simulates without the wallet's balance
		glog.Warningf("[payinsweep]%s wallet unread in shadow: %s\n", coin.Name, err)
		spendable = math.MaxUint64
	}
	price8, err := self.walletPrice8(ctx, coin)
	if err != nil {
		return err
	}
	held := uint64(0)
	if allowed := self.allowance(coin.Name, week); allowed < payinSweepValueMicro(take, price8) {
		capped := min(take, payinSweepUnitsFor(allowed, price8))
		held, take = take-capped, capped
	}
	// As for exchange balances, availability limits today's send only.
	released = min(released, spendable)
	take = min(take, spendable-released)
	mark()
	self.state.WalletBase8[coin.Name] = pending - take - held
	self.state.ReleasedBase8[coin.Name] -= released
	self.hold(ctx, coin.Name, week, held, payinSweepValueMicro(held, price8), now)
	amount := take + released
	if amount == 0 {
		return nil
	}
	value := payinSweepValueMicro(amount, price8)
	transfer := &payinSweepTransfer{Id: fmt.Sprintf("%s/%s/%d", coin.Name, week, now.Unix()), Coin: coin.Name, Week: week, To: to, Base8: amount, ValueMicro: value,
		Stage: payinSweepTransferSending, CreatedAt: now, UpdatedAt: now}
	self.state.Transfers = append(self.state.Transfers, transfer)
	if !self.live() {
		// shadow takes it as arrived: ZEC at the exchange, XMR as BTC at the bid
		transfer.Stage = payinSweepTransferArrived
		arrived := amount
		if coin.Name == "xmr" {
			book, err := self.ex.Book(ctx, coin.Product)
			if err != nil {
				return err
			}
			bid, err := payinSweepPrice8(book.Bid)
			if err != nil {
				return err
			}
			arrived = payinSweepUnitsFor(value, bid)
		}
		self.state.PendingBase8[coin.Name] += arrived
		self.state.ArrivedBase8[coin.Name] += arrived
		self.event(ctx, now, "transfer", map[string]any{"transfer": transfer.Id, "coin": coin.Name, "units": payinSweepDecimal(amount), "value_micro": value})
		return nil
	}
	takeValue := payinSweepValueMicro(take, price8)
	self.commit(coin.Name, week, takeValue)
	if err := self.save(ctx); err != nil {
		return err
	}
	txId, err := wallet.Send(ctx, to, amount)
	if err != nil {
		var refused *errPayinSweepWalletRefused
		if errors.As(err, &refused) {
			// nothing left: the next period tries again with what waits
			transfer.Stage, transfer.Error, transfer.UpdatedAt = payinSweepTransferRefused, refused.Error(), now
			self.state.WalletBase8[coin.Name] += take
			self.state.ReleasedBase8[coin.Name] += released
			self.state.CommittedMicro[week+"/"+coin.Name] -= takeValue
			self.event(ctx, now, "transfer_refused", map[string]any{"transfer": transfer.Id, "error": refused.Reason})
			return nil
		}
		// unknown: the journaled send stays, and the next run looks it up in
		// the wallet's history, the coin's transfers stopped until it settles
		return err
	}
	transfer.Stage, transfer.TxId, transfer.UpdatedAt = payinSweepTransferSent, txId, now
	self.event(ctx, now, "transfer", map[string]any{"transfer": transfer.Id, "coin": coin.Name, "units": payinSweepDecimal(amount), "value_micro": value, "tx_id": txId})
	return nil
}

// payinSweepUnknownStop is why a coin's transfers stop for a send whose
// outcome is unknown, with the command that settles it.
func payinSweepUnknownStop(transferId string) string {
	return "the " + transferId + " send's outcome is unknown. Each run looks for it in the wallet's history and settles it when it shows. " +
		"If it never shows, check the wallet, then run bringyourctl payins settle --transfer " + transferId + " with --sent and its transaction id, or --not-sent"
}

// settleUnknown settles a coin's journaled sends whose outcome is unknown
// from the wallet's own history, never by sending again. A send of exactly
// the amount to the destination since it was journaled is sent; one the
// wallet reports failed is not, and its amount waits in the wallet again.
// Until the history shows one or the other, the coin's transfers stay
// stopped, and each run looks again.
func (self *payinSweepJob) settleUnknown(ctx context.Context, coin payinSweepCoin, now time.Time) {
	for _, transfer := range self.state.Transfers {
		if transfer.Coin != coin.Name || (transfer.Stage != payinSweepTransferSending && transfer.Stage != payinSweepTransferUnknown) {
			continue
		}
		if transfer.Stage == payinSweepTransferSending {
			transfer.Stage, transfer.UpdatedAt = payinSweepTransferUnknown, now
			self.state.Stopped[coin.Name] = payinSweepUnknownStop(transfer.Id)
			self.event(ctx, now, "transfer_unknown", map[string]any{"transfer": transfer.Id})
		}
		wallet, _, _ := self.walletLeg(coin)
		if wallet == nil {
			continue
		}
		found, err := wallet.FindSend(ctx, transfer.To, transfer.Base8, transfer.CreatedAt)
		if err != nil {
			glog.Warningf("[payinsweep]%s history unread for the unknown send %s: %s\n", coin.Name, transfer.Id, err)
			continue
		}
		if found == nil {
			continue
		}
		settlePayinSweepTransfer(self.state, transfer, found.TxId, found.Failed, now)
		self.event(ctx, now, "transfer_settled", map[string]any{"transfer": transfer.Id, "by": "wallet", "sent": !found.Failed, "tx_id": found.TxId})
	}
}

// settlePayinSweepTransfer records an unknown send's outcome: sent, with its
// transaction id, or never sent, its amount waiting in the wallet for the next
// week's transfer, under that week's cap. A coin stopped for it runs again.
func settlePayinSweepTransfer(state *payinSweepState, transfer *payinSweepTransfer, txId string, notSent bool, now time.Time) {
	if notSent {
		transfer.Stage, transfer.Error = payinSweepTransferRefused, "settled as never sent"
		state.WalletBase8[transfer.Coin] += transfer.Base8
	} else {
		transfer.Stage, transfer.TxId = payinSweepTransferSent, txId
	}
	transfer.UpdatedAt = now
	if state.Stopped[transfer.Coin] == payinSweepUnknownStop(transfer.Id) {
		delete(state.Stopped, transfer.Coin)
	}
}

// settlePayinSweepTransferById is an operator's settling of a send whose
// outcome is unknown, from the wallet: sent with txId, or notSent. Only a
// send a later run marked unknown settles, so no run is still making it.
func settlePayinSweepTransferById(state *payinSweepState, transferId string, txId string, notSent bool, now time.Time) error {
	txId = strings.TrimSpace(txId)
	if (txId == "") != notSent {
		return errors.New("settle a send as sent, with its transaction id, or as never sent")
	}
	for _, transfer := range state.Transfers {
		if transfer.Id != transferId {
			continue
		}
		if transfer.Stage != payinSweepTransferUnknown {
			return fmt.Errorf("the %s send is %s, not unknown", transferId, transfer.Stage)
		}
		settlePayinSweepTransfer(state, transfer, txId, notSent, now)
		return nil
	}
	return fmt.Errorf("the live sweep has no send %s", transferId)
}

// A positive, exact count of satoshis. A settlement cannot be rounded.
func payinSwapUnits(amount string) (uint64, error) {
	whole, fraction, _ := strings.Cut(strings.TrimSpace(amount), ".")
	if whole == "" || len(fraction) > 8 || strings.Trim(whole+fraction, "0123456789") != "" {
		return 0, errors.New("expected a positive btc amount with at most eight decimal places")
	}
	units, err := payinSweepUnits8(amount)
	if err != nil || units == 0 {
		return 0, errors.New("invalid btc settlement amount")
	}
	return units, nil
}

// The venue has no withdrawal feed. Bind one verified withdrawal to one
// journaled wallet send, without authorizing any other deposit at the address.
func settlePayinSweepSwap(state *payinSweepState, transferId string, txId string, amount string, now time.Time) error {
	txId = strings.ToLower(strings.TrimSpace(txId))
	if hash, err := hex.DecodeString(txId); err != nil || len(hash) != 32 {
		return errors.New("expected a 64-digit hexadecimal btc transaction id")
	}
	units, err := payinSwapUnits(amount)
	if err != nil {
		return err
	}
	var sent *payinSweepTransfer
	for _, transfer := range state.Transfers {
		if strings.EqualFold(transfer.SwapTxId, txId) {
			return errors.New("this btc withdrawal is already recorded")
		}
		if transfer.Id == transferId {
			sent = transfer
		}
	}
	if state.Mode != model.PayinSweepModeLive || sent == nil || sent.Coin != "xmr" || sent.Stage != payinSweepTransferSent ||
		sent.TxId == "" || sent.Base8 == 0 || sent.SwapTxId != "" || sent.CreatedAt.IsZero() || now.Before(sent.CreatedAt) {
		return errors.New("expected an unsettled live xmr transfer with a confirmed wallet transaction")
	}
	sent.SwapTxId, sent.SwapBase8, sent.UpdatedAt = txId, units, now
	return nil
}

// Credit only deposits matched to wallet sends or verified swap withdrawals.
func (self *payinSweepJob) arrivals(ctx context.Context, now time.Time) error {
	if !self.live() {
		return nil
	}
	if self.cfg.Enabled["zec"] {
		deposits, err := self.ex.Deposits(ctx, "ZEC", self.cfg.ZecDepositAddress)
		if err != nil {
			return err
		}
		for _, transfer := range self.state.Transfers {
			if transfer.Coin != "zec" || transfer.Stage != payinSweepTransferSent {
				continue
			}
			for _, deposit := range deposits {
				if deposit.Completed && deposit.Id != "" && transfer.TxId != "" && !self.state.CountedDeposits[deposit.Id] && strings.EqualFold(deposit.NetworkHash, transfer.TxId) {
					units, err := payinSweepUnits8(deposit.Amount)
					if err != nil {
						return err
					}
					self.state.CountedDeposits[deposit.Id] = true
					self.state.PendingBase8["zec"] += units
					self.state.ArrivedBase8["zec"] += units
					transfer.Stage, transfer.UpdatedAt = payinSweepTransferArrived, now
					self.event(ctx, now, "transfer_arrived", map[string]any{"transfer": transfer.Id, "deposit": deposit.Id, "units": deposit.Amount})
					break
				}
			}
		}
	}
	if self.cfg.Enabled["xmr"] && self.cfg.XmrAsb != nil {
		withdrawals := map[string]*payinSweepTransfer{}
		for _, transfer := range self.state.Transfers {
			if transfer.Coin == "xmr" && transfer.Stage == payinSweepTransferSent && transfer.TxId != "" &&
				transfer.SwapTxId != "" && transfer.To == self.cfg.XmrAsb.MoneroAddress && !transfer.CreatedAt.Before(self.cfg.Start) {
				withdrawals[transfer.SwapTxId] = transfer
			}
		}
		if len(withdrawals) == 0 {
			return nil
		}
		deposits, err := self.ex.Deposits(ctx, "BTC", self.cfg.XmrAsb.CoinbaseBtcDepositAddress)
		if err != nil {
			return err
		}
		for _, deposit := range deposits {
			transfer := withdrawals[strings.ToLower(deposit.NetworkHash)]
			if transfer == nil || !deposit.Completed || deposit.Id == "" || self.state.CountedDeposits[deposit.Id] ||
				deposit.CreatedAt.IsZero() || deposit.CreatedAt.Before(self.cfg.Start) || deposit.CreatedAt.Before(transfer.CreatedAt) || now.Before(deposit.CreatedAt) {
				continue
			}
			units, err := payinSwapUnits(deposit.Amount)
			if err != nil || units != transfer.SwapBase8 {
				continue
			}
			delete(withdrawals, transfer.SwapTxId)
			transfer.Stage, transfer.SwapDepositId, transfer.UpdatedAt = payinSweepTransferArrived, deposit.Id, now
			self.state.CountedDeposits[deposit.Id] = true
			self.state.PendingBase8["xmr"] += units
			self.state.ArrivedBase8["xmr"] += units
			self.event(ctx, now, "swap_proceeds", map[string]any{"transfer": transfer.Id, "deposit": deposit.Id, "btc": deposit.Amount})
		}
	}
	return nil
}

// Only a send that ended without sending releases its reservation.
func (self *payinSweepJob) owedMicro() int64 {
	inflight := int64(0)
	for _, send := range self.state.Sends {
		if send.Stage != payinSweepSendCompleted && send.Stage != payinSweepSendCanceled {
			inflight += send.Micro
		}
	}
	return self.state.ProceedsMicro + self.state.UsdcPayinMicro - self.state.SentMicro - self.state.SendFeesMicro - inflight
}

// Creation, recovery and polling can all deliver a terminal outcome.
// The stage keeps it final across restarts and consumes the week's key.
func (self *payinSweepJob) observeSend(ctx context.Context, send *payinSweepSend, result *payinSweepSendResult, now time.Time) error {
	if result == nil || result.Id == "" || send.Id != "" && send.Id != result.Id {
		return fmt.Errorf("payin sweep: no matching status for the %s send", send.Week)
	}
	send.Stage, send.Id, send.Status, send.NetworkHash, send.UpdatedAt = payinSweepSendSent, result.Id, result.Status, result.NetworkHash, now
	switch result.Status {
	case "completed":
		send.Stage, send.FeeMicro = payinSweepSendCompleted, result.FeeMicro
		self.state.SentMicro += send.Micro
		self.state.SendFeesMicro += send.FeeMicro
		self.event(ctx, now, "send_completed", map[string]any{"week": send.Week, "usdc_micro": send.Micro, "fee_micro": send.FeeMicro, "network_hash": result.NetworkHash})
	case "canceled", "failed", "expired":
		// the exchange's documented ends of a send that did not go out
		send.Stage = payinSweepSendCanceled
		glog.Warningf("[payinsweep]the %s send ended %s: its amount goes with the next week's\n", send.Week, result.Status)
		self.event(ctx, now, "send_canceled", map[string]any{"week": send.Week, "usdc_micro": send.Micro, "send_id": send.Id, "status": result.Status})
	}
	return nil
}

// refuseSend ends a send the exchange refused: nothing left, and its amount
// goes with the next week's send.
func (self *payinSweepJob) refuseSend(ctx context.Context, send *payinSweepSend, refused *errPayinSweepSendRefused, now time.Time) {
	send.Stage, send.Status, send.Error, send.UpdatedAt = payinSweepSendCanceled, payinSweepSendStatusRefused, refused.Reason, now
	glog.Warningf("[payinsweep]the %s send was refused: %s\n", send.Week, refused.Reason)
	self.event(ctx, now, "send_refused", map[string]any{"week": send.Week, "usdc_micro": send.Micro, "reason": refused.Reason})
}

// send journals, then makes, the week's one send of USDC to the destination,
// keyed by the week, and follows it to its end. A send whose outcome is
// unknown is looked up by its key, never made again under a new one. The
// exchange charges its network fee on top of the amount, so the send leaves
// room for it, and one the exchange refuses waits for the next week instead of
// holding every later week up.
func (self *payinSweepJob) send(ctx context.Context, now time.Time) (bool, error) {
	week := payinSweepWeek(now)
	for _, send := range self.state.Sends {
		switch send.Stage {
		case payinSweepSendSending:
			found, err := self.ex.FindSend(ctx, send.Idem)
			if err != nil {
				return true, err
			}
			// the request that may never have left is not made while paused
			if found == nil && self.state.Paused {
				return true, nil
			}
			// A crash after saving the journal can precede the request.
			// Resume that request only under its original idempotency key.
			if found == nil {
				found, err = self.ex.SendUsdc(ctx, send.To, payinSweepDecimal(uint64(send.Micro)*100), send.Idem)
				var refused *errPayinSweepSendRefused
				if errors.As(err, &refused) && self.settings.SendRefusedAfter <= now.Sub(send.CreatedAt) {
					// An earlier request may have gone out, so a refusal alone
					// ends nothing: after this long its list would show it.
					self.refuseSend(ctx, send, refused, now)
					return false, nil
				}
				if err != nil {
					return true, err
				}
			}
			return true, self.observeSend(ctx, send, found, now)
		case payinSweepSendSent:
			found, err := self.ex.SendStatus(ctx, send.Id)
			if err != nil {
				return true, err
			}
			return true, self.observeSend(ctx, send, found, now)
		}
	}
	if self.state.Paused || slices.ContainsFunc(self.state.Sends, func(s *payinSweepSend) bool { return s.Week == week }) {
		return false, nil
	}
	owed := self.owedMicro()
	if owed < self.settings.MinSendMicro {
		return false, nil
	}
	if self.live() {
		available, err := self.ex.Available(ctx, "USDC")
		if err != nil {
			return false, err
		}
		availableMicro, err := payinSweepMicro(available)
		if err != nil {
			return false, err
		}
		owed = min(owed, availableMicro-self.settings.SendFeeReserveMicro)
	}
	owed -= owed % payinSweepCentMicro
	if owed < self.settings.MinSendMicro {
		return false, nil
	}
	send := &payinSweepSend{Week: week, To: self.cfg.Destination, Micro: owed, Idem: payinSweepIdem(self.state.Instance, week), Stage: payinSweepSendSending, CreatedAt: now, UpdatedAt: now}
	self.state.Sends = append(self.state.Sends, send)
	if !self.live() {
		send.Stage, send.Status = payinSweepSendCompleted, "shadow"
		self.state.SentMicro += send.Micro
		self.event(ctx, now, "send_completed", map[string]any{"week": week, "usdc_micro": send.Micro})
		return false, nil
	}
	if err := self.save(ctx); err != nil {
		return true, err
	}
	result, err := self.ex.SendUsdc(ctx, send.To, payinSweepDecimal(uint64(send.Micro)*100), send.Idem)
	var refused *errPayinSweepSendRefused
	if errors.As(err, &refused) {
		// the key's first request, so nothing went out under it
		self.refuseSend(ctx, send, refused, now)
		return false, nil
	}
	if err != nil {
		// unknown: looked up by its key next run
		return true, err
	}
	if err := self.observeSend(ctx, send, result, now); err != nil {
		return true, err
	}
	self.event(ctx, now, "send", map[string]any{"week": week, "usdc_micro": send.Micro, "send_id": result.Id})
	return true, nil
}

// step is one run: take in the week's pay-ins, move the wallet coins, plan and
// sell, send the week's USDC, and save.
func (self *payinSweepJob) step(ctx context.Context, now time.Time) (active bool, returnErr error) {
	self.attribute(ctx, now)
	self.checkKey(ctx, now)
	if self.live() {
		self.loadCaps(ctx, now)
	}
	collect := func(err error) {
		if err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}
	collect(self.arrivals(ctx, now))
	if self.state.Paused {
		moving, err := self.windDown(ctx, now)
		collect(err)
		collect(self.save(ctx))
		return moving, returnErr
	}
	for _, coin := range payinSweepCoins {
		if !self.cfg.Enabled[coin.Name] {
			continue
		}
		if coin.Name == "usdc" {
			collect(self.creditUsdc(ctx, now))
			continue
		}
		if coin.Wallet {
			collect(self.transfer(ctx, coin, now))
		}
		collect(self.batch(ctx, coin, now))
		moving, err := self.advance(ctx, coin, now)
		collect(err)
		active = active || moving
	}
	moving, err := self.send(ctx, now)
	collect(err)
	active = active || moving
	collect(self.save(ctx))
	return active, returnErr
}

// runPayinSweep is one run of the sweep with its dependencies.
func runPayinSweep(ctx context.Context, cfg *payinSweepConfig, settings *payinSweepSettings, deps payinSweepDeps, now time.Time) (*PayinSweepResult, error) {
	if err := payinSweepResolveStart(ctx, cfg, deps.store, deps.random, now, true); err != nil {
		return &PayinSweepResult{Configured: true, Interval: settings.IdleInterval}, err
	}
	mode, refused, waiting := decidePayinSweepMode(cfg, now)
	result := &PayinSweepResult{Configured: true, Mode: mode, Refused: refused, Waiting: waiting, Interval: settings.IdleInterval}
	if refused != "" {
		glog.Warningf("[payinsweep]refused: %s\n", refused)
		return result, nil
	}
	job, err := newPayinSweepJob(ctx, cfg, settings, mode, deps)
	if err != nil {
		return result, err
	}
	active, err := job.step(ctx, now)
	if active {
		result.Active, result.Interval = true, settings.ActiveInterval
	}
	return result, err
}
