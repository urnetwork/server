package model

// Pay with Gamma: the tables (server/gamma_pay_schema.go, mmm/BTCPAY.md §18).
//
// An intent is an invoice payable from an account's deposit hotkey: one the
// customer bought, or one the biller made for a renewal, a data top-up or a
// seat upgrade. Every intent has one public 32-byte random reference, made
// with it, and an automatic intent is unique per (account, purpose, period),
// so a reference is never minted twice for the same thing. The biller records
// the intent's charge before it signs anything; puts at most 512 charges in
// one spend batch; and keeps exactly one batch live (signed or submitted) at a
// time, so a charge is in at most one extrinsic that can still land. A batch
// whose era ends without it landing releases its charges, references
// unchanged, to the next batch. A charge is spent or skipped only by a
// finalized event carrying its reference, an intent is credited only from a
// spent charge, and a skipped charge is re-armed only once its deposit has
// changed. An automatic intent whose switch the account turned off is voided
// by the biller, unless its charge is already in flight, and no batch takes
// its charge meanwhile.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// SubscriptionMarketGamma is a plan paid from an SN25 gamma deposit.
const SubscriptionMarketGamma = "gamma"

// OnboardingStoreGamma is the store a welcome offer bought with gamma is
// redeemed on.
const OnboardingStoreGamma = "gamma"

// Intent purposes.
const (
	// the customer bought it (POST /pay/gamma/intent)
	GammaPurposePurchase = "purchase"
	// the biller renews a plan paid with gamma at the end of its term
	GammaPurposeRenew = "renew"
	// the biller buys data when the account's balance runs out
	GammaPurposeTopup = "topup"
	// the biller upgrades a free account at its client limit to Pro
	GammaPurposeSeat = "seat"
)

// GammaAutomaticPurposes are the purposes the biller makes intents for.
var GammaAutomaticPurposes = []string{GammaPurposeRenew, GammaPurposeTopup, GammaPurposeSeat}

// Charge states.
const (
	GammaChargePending = "pending"
	GammaChargeSpent   = "spent"
	// the chain skipped the entry; re-armed once the deposit changes
	GammaChargeSkipped = "skipped"
	// the batch landed but spent nothing for the charge (the proxied call
	// failed); re-armed like a skip
	GammaChargeFailed = "failed"
	// a pending charge in no batch whose automatic intent was voided when the
	// account turned its switch off (VoidSwitchedOffGammaIntents), or a pending
	// charge in no batch, or a skipped or failed one, of a gift purchase voided
	// by a newer gift purchase or its cancel (gift_gamma_model.go): it never
	// joins a batch, is never re-armed, and takes nothing
	GammaChargeVoided = "voided"
)

// Batch states.
const (
	GammaBatchSigned    = "signed"
	GammaBatchSubmitted = "submitted"
	GammaBatchIncluded  = "included"
	GammaBatchExpired   = "expired"
	// something that must not happen happened; an operator looks, and the
	// biller signs nothing while any batch is in review
	GammaBatchReview = "review"
)

// ----- deposit hotkeys -----

// GammaDepositHotkey is a deposit hotkey we assigned an account, with the
// biller's last look at its deposit.
type GammaDepositHotkey struct {
	Hotkey          string
	NetworkId       server.Id
	DerivationIndex int64
	CreateTime      time.Time

	ObservedBlock *int64
	ObservedAt    *time.Time
	// nil: no deposit at the hotkey when last looked
	DepositColdkey   *string
	DepositSpender   *string
	DepositBalance   *int64
	DepositSpendable *int64
	// nil with a deposit: no daily cap
	DepositDailyCap *int64
	// SubtensorModule.Owner of the hotkey, nil when unassociated
	HotkeyOwner *string
	StrayTaoRao int64
}

// Fingerprint is the deposit as last observed, in one string: a skipped
// charge is re-armed only once this changes.
func (self *GammaDepositHotkey) Fingerprint() string {
	text := func(value *string) string {
		if value == nil {
			return "-"
		}
		return *value
	}
	number := func(value *int64) string {
		if value == nil {
			return "-"
		}
		return strconv.FormatInt(*value, 10)
	}
	return text(self.DepositColdkey) + "|" + text(self.DepositSpender) + "|" + number(self.DepositBalance) + "|" + number(self.DepositSpendable) + "|" + number(self.DepositDailyCap)
}

func scanGammaDepositHotkey(result pgx.Rows) *GammaDepositHotkey {
	hotkey := &GammaDepositHotkey{}
	server.Raise(result.Scan(
		&hotkey.Hotkey,
		&hotkey.NetworkId,
		&hotkey.DerivationIndex,
		&hotkey.CreateTime,
		&hotkey.ObservedBlock,
		&hotkey.ObservedAt,
		&hotkey.DepositColdkey,
		&hotkey.DepositSpender,
		&hotkey.DepositBalance,
		&hotkey.DepositSpendable,
		&hotkey.DepositDailyCap,
		&hotkey.HotkeyOwner,
		&hotkey.StrayTaoRao,
	))
	return hotkey
}

const gammaDepositHotkeyColumns = `
	hotkey, network_id, derivation_index, create_time,
	observed_block, observed_at, deposit_coldkey, deposit_spender,
	deposit_balance, deposit_spendable, deposit_daily_cap, hotkey_owner,
	stray_tao_rao
`

// GetGammaDepositHotkeys are an account's deposit hotkeys, oldest first.
func GetGammaDepositHotkeys(ctx context.Context, networkId server.Id) (hotkeys []*GammaDepositHotkey) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaDepositHotkeyColumns+`
			FROM gamma_deposit_hotkey
			WHERE network_id = $1
			ORDER BY derivation_index`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				hotkeys = append(hotkeys, scanGammaDepositHotkey(result))
			}
		})
	})
	return
}

// GetGammaDepositHotkey is one deposit hotkey, or nil when it is not ours.
func GetGammaDepositHotkey(ctx context.Context, hotkey string) (out *GammaDepositHotkey) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaDepositHotkeyColumns+` FROM gamma_deposit_hotkey WHERE hotkey = $1`,
			hotkey,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				out = scanGammaDepositHotkey(result)
			}
		})
	})
	return
}

// GetGammaDepositHotkeysByAddresses are which of the addresses are our
// deposit hotkeys.
func GetGammaDepositHotkeysByAddresses(ctx context.Context, addresses []string) map[string]*GammaDepositHotkey {
	out := map[string]*GammaDepositHotkey{}
	if len(addresses) == 0 {
		return out
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaDepositHotkeyColumns+` FROM gamma_deposit_hotkey WHERE hotkey = ANY($1)`,
			addresses,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				hotkey := scanGammaDepositHotkey(result)
				out[hotkey.Hotkey] = hotkey
			}
		})
	})
	return out
}

// The advisory lock that serializes deposit hotkey allocation.
const gammaDepositHotkeyAllocationLock = 0x67616d6d61 // "gamma"

// AllocateGammaDepositHotkey gives an account its next deposit hotkey: the
// next global derivation index, derived by derive. Allocation is serialized,
// so two accounts never derive the same index.
//
// The transaction reads committed, so the index read after the lock is held
// sees every allocation that held the lock before. At repeatable read the
// transaction's snapshot is the one the lock statement took when it began,
// before it waited: an allocation that waited behind another read the
// indexes from before the other committed, derived the index the other had
// just taken, and failed on the unique index (only the transaction's rerun
// of a unique violation recovered it).
func AllocateGammaDepositHotkey(
	ctx context.Context,
	networkId server.Id,
	derive func(index int64) (string, error),
	now time.Time,
) (hotkey *GammaDepositHotkey, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`/* gamma-deposit-hotkey-allocation-lock */ SELECT pg_advisory_xact_lock($1)`,
			int64(gammaDepositHotkeyAllocationLock),
		))
		// a statement after the lock: its snapshot is taken once the lock is
		// held
		var next int64
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT COALESCE(MAX(derivation_index) + 1, 0) FROM gamma_deposit_hotkey`,
		).Scan(&next))
		address, err := derive(next)
		if err != nil {
			returnErr = err
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO gamma_deposit_hotkey (hotkey, network_id, derivation_index, create_time)
				VALUES ($1, $2, $3, $4)
			`,
			address,
			networkId,
			next,
			now,
		))
		hotkey = &GammaDepositHotkey{
			Hotkey:          address,
			NetworkId:       networkId,
			DerivationIndex: next,
			CreateTime:      now,
		}
	}, server.TxReadCommitted)
	return
}

// GammaDepositObservation is what the biller saw at a hotkey.
type GammaDepositObservation struct {
	Block int64
	// false: no deposit
	Exists    bool
	Coldkey   string
	Spender   string
	Balance   int64
	Spendable int64
	DailyCap  *int64
	// "" when the hotkey is not associated
	HotkeyOwner string
}

// SetGammaDepositObservation records the biller's look at a hotkey.
func SetGammaDepositObservation(ctx context.Context, hotkey string, observation *GammaDepositObservation, now time.Time) {
	nullable := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	var coldkey, spender *string
	var balance, spendable, dailyCap *int64
	if observation.Exists {
		coldkey = nullable(observation.Coldkey)
		spender = nullable(observation.Spender)
		balance = &observation.Balance
		spendable = &observation.Spendable
		dailyCap = observation.DailyCap
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE gamma_deposit_hotkey
				SET observed_block = $2, observed_at = $3,
				    deposit_coldkey = $4, deposit_spender = $5,
				    deposit_balance = $6, deposit_spendable = $7,
				    deposit_daily_cap = $8, hotkey_owner = $9
				WHERE hotkey = $1
			`,
			hotkey,
			observation.Block,
			now,
			coldkey,
			spender,
			balance,
			spendable,
			dailyCap,
			nullable(observation.HotkeyOwner),
		))
	})
}

// ListGammaHotkeysToObserve are the hotkeys the biller looks at each run:
// those with an open intent or a skipped charge, the hotkeys accounts pay
// automatically from, and those it has never looked at.
func ListGammaHotkeysToObserve(ctx context.Context, now time.Time, limit int) (hotkeys []string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT hotkey FROM (
					SELECT hotkey FROM gamma_payment_intent
					WHERE credited_at IS NULL AND voided_at IS NULL AND $1 < expires_at
					UNION
					SELECT hotkey FROM gamma_account WHERE hotkey IS NOT NULL
					UNION
					SELECT hotkey FROM gamma_deposit_hotkey WHERE observed_at IS NULL
				) t
				ORDER BY hotkey
				LIMIT $2
			`,
			now,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var hotkey string
				server.Raise(result.Scan(&hotkey))
				hotkeys = append(hotkeys, hotkey)
			}
		})
	})
	return
}

// AddGammaStrayTao counts plain TAO sent to one of our deposit hotkeys.
func AddGammaStrayTao(ctx context.Context, hotkey string, amountRao int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gamma_deposit_hotkey SET stray_tao_rao = stray_tao_rao + $2 WHERE hotkey = $1`,
			hotkey,
			amountRao,
		))
	})
}

// ----- accounts -----

// GammaAccount is an account that pays with gamma.
type GammaAccount struct {
	NetworkId server.Id
	// renew a plan paid with gamma at the end of its term
	AutoRenew bool
	// buy data when the balance runs out, and Pro at the client limit
	AutoTopup bool
	TopupItem string
	// the most automatic charges may take in a calendar month (UTC), in gamma
	// units; nil: no limit
	MonthlyLimit *int64
	// the plan a renewal or a seat upgrade buys
	RenewPlan string
	// the price tier of the last plan paid
	PriceTier string
	// the deposit hotkey automatic charges draw from: the one that paid last
	Hotkey           string
	LastBalanceBytes *int64
	LastBalanceAt    *time.Time
	SeatDemandAt     *time.Time
	CreateTime       time.Time
	UpdateTime       time.Time
}

const gammaAccountColumns = `
	network_id, auto_renew, auto_topup, topup_item, monthly_limit, renew_plan,
	price_tier, hotkey, last_balance_bytes, last_balance_at, seat_demand_at,
	create_time, update_time
`

func scanGammaAccount(result pgx.Rows) *GammaAccount {
	account := &GammaAccount{}
	var renewPlan, priceTier, hotkey *string
	server.Raise(result.Scan(
		&account.NetworkId,
		&account.AutoRenew,
		&account.AutoTopup,
		&account.TopupItem,
		&account.MonthlyLimit,
		&renewPlan,
		&priceTier,
		&hotkey,
		&account.LastBalanceBytes,
		&account.LastBalanceAt,
		&account.SeatDemandAt,
		&account.CreateTime,
		&account.UpdateTime,
	))
	if renewPlan != nil {
		account.RenewPlan = *renewPlan
	}
	if priceTier != nil {
		account.PriceTier = *priceTier
	}
	if hotkey != nil {
		account.Hotkey = *hotkey
	}
	return account
}

// GetGammaAccount is an account's gamma settings, or nil when it never paid
// with gamma nor set them.
func GetGammaAccount(ctx context.Context, networkId server.Id) (account *GammaAccount) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaAccountColumns+` FROM gamma_account WHERE network_id = $1`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				account = scanGammaAccount(result)
			}
		})
	})
	return
}

// gammaNetworkLiveSql is true when the network of the row in `table` still
// exists: an account deletion removes the network row, and a gamma charge
// is only ever made for a network the credit can reach.
func gammaNetworkLiveSql(table string) string {
	return `EXISTS (SELECT 1 FROM network WHERE network.network_id = ` + table + `.network_id)`
}

// ListGammaAccounts are the accounts that pay with gamma, a page at a time:
// only those whose network still exists, so the automatic charges never
// reach a deleted account.
func ListGammaAccounts(ctx context.Context, after *server.Id, limit int) (accounts []*GammaAccount) {
	server.Db(ctx, func(conn server.PgConn) {
		var result pgx.Rows
		var err error
		if after == nil {
			result, err = conn.Query(
				ctx,
				`SELECT `+gammaAccountColumns+` FROM gamma_account WHERE hotkey IS NOT NULL AND `+gammaNetworkLiveSql("gamma_account")+` ORDER BY network_id LIMIT $1`,
				limit,
			)
		} else {
			result, err = conn.Query(
				ctx,
				`SELECT `+gammaAccountColumns+` FROM gamma_account WHERE hotkey IS NOT NULL AND $1 < network_id AND `+gammaNetworkLiveSql("gamma_account")+` ORDER BY network_id LIMIT $2`,
				*after,
				limit,
			)
		}
		server.WithPgResult(result, err, func() {
			for result.Next() {
				accounts = append(accounts, scanGammaAccount(result))
			}
		})
	})
	return
}

// GammaAccountSettings are the switches the customer sets (nil: unchanged).
type GammaAccountSettings struct {
	AutoRenew *bool
	AutoTopup *bool
	TopupItem *string
	// set: the limit, with 0 or less clearing it
	MonthlyLimit *int64
}

// gammaSwitchOffSql is true when the switches of the account row (in table
// account) forbid the automatic intent (in table intent): a renewal with
// automatic renewal off; a top-up with automatic top-up off; a seat upgrade,
// an automatic Pro charge that adds a seat, with either off. A purchase is
// never switched off.
func gammaSwitchOffSql(intent string, account string) string {
	return `(
		(` + intent + `.purpose = 'renew' AND NOT ` + account + `.auto_renew)
		OR (` + intent + `.purpose = 'topup' AND NOT ` + account + `.auto_topup)
		OR (` + intent + `.purpose = 'seat' AND NOT (` + account + `.auto_renew AND ` + account + `.auto_topup))
	)`
}

// gammaIntentSwitchedOffSql is true when the account turned off the switch of
// the row's automatic intent (in table intent): it is never charged.
func gammaIntentSwitchedOffSql(intent string) string {
	return `EXISTS (
		SELECT 1 FROM gamma_account
		WHERE gamma_account.network_id = ` + intent + `.network_id
		  AND ` + gammaSwitchOffSql(intent, "gamma_account") + `
	)`
}

// gammaChargeInFlightSql is true when the row's charge (table gamma_charge)
// may still take, or has taken, the customer's gamma: pending in a spend batch
// that can still land (signed, submitted or in review; an expired batch
// releases its charges), or spent.
const gammaChargeInFlightSql = `(
	(gamma_charge.state = 'pending' AND gamma_charge.batch_id IS NOT NULL)
	OR gamma_charge.state = 'spent'
)`

// GammaAutomaticChargeInFlight is an automatic charge whose switch is off but
// that was already being made when it was turned off: its charge is in a spend
// batch that can still land, or was spent and is not yet credited. A spend
// already sent to the chain cannot be recalled, and one that lands for a
// voided intent is never credited, so it is not voided: if it lands it is
// charged this once, and credited as usual.
type GammaAutomaticChargeInFlight struct {
	IntentId server.Id
	Purpose  string
	Item     string
	Amount   int64
	// pending (in a batch) or spent (landed; its credit is next)
	ChargeState string
}

// GetGammaSwitchedOffChargesInFlight are the account's automatic charges whose
// switch is off that were already being made (GammaAutomaticChargeInFlight),
// oldest first.
func GetGammaSwitchedOffChargesInFlight(ctx context.Context, networkId server.Id) (inFlight []*GammaAutomaticChargeInFlight) {
	server.Db(ctx, func(conn server.PgConn) {
		inFlight = getGammaSwitchedOffChargesInFlight(ctx, conn, networkId)
	})
	return
}

func getGammaSwitchedOffChargesInFlight(ctx context.Context, query server.PgCanQuery, networkId server.Id) (inFlight []*GammaAutomaticChargeInFlight) {
	result, err := query.Query(
		ctx,
		`
			SELECT
				gamma_payment_intent.intent_id,
				gamma_payment_intent.purpose,
				gamma_payment_intent.item,
				gamma_payment_intent.price_usd_nano_cents,
				gamma_charge.state
			FROM gamma_payment_intent
			INNER JOIN gamma_charge ON gamma_charge.intent_id = gamma_payment_intent.intent_id
			WHERE gamma_payment_intent.network_id = $1
			  AND gamma_payment_intent.credited_at IS NULL
			  AND gamma_payment_intent.voided_at IS NULL
			  AND `+gammaChargeInFlightSql+`
			  AND `+gammaIntentSwitchedOffSql("gamma_payment_intent")+`
			ORDER BY gamma_payment_intent.create_time, gamma_payment_intent.intent_id
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			charge := &GammaAutomaticChargeInFlight{}
			server.Raise(result.Scan(
				&charge.IntentId,
				&charge.Purpose,
				&charge.Item,
				&charge.Amount,
				&charge.ChargeState,
			))
			inFlight = append(inFlight, charge)
		}
	})
	return
}

// SetGammaAccountSettings applies the customer's switches, creating the
// account's row (both automatic switches on) when it has none. It returns the
// account's automatic charges whose switch is now off but that were already
// being made (GammaAutomaticChargeInFlight): each is charged this once if its
// spend lands. Every other open automatic intent whose switch is off is voided
// by the biller, in its own step before it charges
// (VoidSwitchedOffGammaIntents), and no spend batch takes its charge
// meanwhile (CreateGammaSpendBatch).
//
// The transaction reads committed and locks the account's row before it
// looks. A spend batch share-locks the rows of its automatic charges'
// accounts and reads their switches, so the two are ordered: a batch that
// locked first has committed when this looks, and its charges are returned;
// one that locks after this sees the switch off and records nothing.
func SetGammaAccountSettings(ctx context.Context, networkId server.Id, settings *GammaAccountSettings, now time.Time) (inFlight []*GammaAutomaticChargeInFlight) {
	server.Tx(ctx, func(tx server.PgTx) {
		inFlight = nil
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO gamma_account (network_id, create_time, update_time)
				VALUES ($1, $2, $2)
				ON CONFLICT (network_id) DO NOTHING
			`,
			networkId,
			now,
		))
		var autoRenew, autoTopup bool
		var topupItem *string
		var monthlyLimit *int64
		server.Raise(tx.QueryRow(
			ctx,
			`/* gamma-account-settings-lock */ SELECT auto_renew, auto_topup, topup_item, monthly_limit FROM gamma_account WHERE network_id = $1 FOR UPDATE`,
			networkId,
		).Scan(&autoRenew, &autoTopup, &topupItem, &monthlyLimit))
		recordGammaAccountChangesInTx(ctx, tx, networkId, settings, autoRenew, autoTopup, topupItem, monthlyLimit)
		if settings.AutoRenew != nil {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE gamma_account SET auto_renew = $2, update_time = $3 WHERE network_id = $1`, networkId, *settings.AutoRenew, now))
		}
		if settings.AutoTopup != nil {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE gamma_account SET auto_topup = $2, update_time = $3 WHERE network_id = $1`, networkId, *settings.AutoTopup, now))
		}
		if settings.TopupItem != nil {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE gamma_account SET topup_item = $2, update_time = $3 WHERE network_id = $1`, networkId, *settings.TopupItem, now))
		}
		if settings.MonthlyLimit != nil {
			var limit *int64
			if 0 < *settings.MonthlyLimit {
				limit = settings.MonthlyLimit
			}
			server.RaisePgResult(tx.Exec(ctx, `UPDATE gamma_account SET monthly_limit = $2, update_time = $3 WHERE network_id = $1`, networkId, limit, now))
		}
		// a statement after the lock: it sees every batch that locked first
		inFlight = getGammaSwitchedOffChargesInFlight(ctx, tx, networkId)
	}, server.TxReadCommitted)
	return
}

// Records each setting the change moves, from what the account's row, locked,
// holds before it.
func recordGammaAccountChangesInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	settings *GammaAccountSettings,
	autoRenew bool,
	autoTopup bool,
	topupItem *string,
	monthlyLimit *int64,
) {
	record := func(change AccountChange, previous string, value string) {
		if previous != value {
			recordAccountChangeInTx(ctx, tx, networkId, AccountChangeTrail{Change: change, Previous: previous, New: value})
		}
	}
	if settings.AutoRenew != nil {
		record(AccountChangeGammaAutoRenew, accountChangeSwitch(autoRenew), accountChangeSwitch(*settings.AutoRenew))
	}
	if settings.AutoTopup != nil {
		record(AccountChangeGammaAutoTopup, accountChangeSwitch(autoTopup), accountChangeSwitch(*settings.AutoTopup))
	}
	if settings.TopupItem != nil {
		previous := ""
		if topupItem != nil {
			previous = *topupItem
		}
		record(AccountChangeGammaTopupItem, previous, *settings.TopupItem)
	}
	if settings.MonthlyLimit != nil {
		// in the units the row keeps; "none" without a limit
		limit := func(units *int64) string {
			if units == nil || *units <= 0 {
				return "none"
			}
			return strconv.FormatInt(*units, 10)
		}
		record(AccountChangeGammaMonthlyLimit, limit(monthlyLimit), limit(settings.MonthlyLimit))
	}
}

// RecordGammaAccountPaymentInTx notes, in a credit's transaction, that the
// account paid with gamma: its row is made with both automatic switches on
// when it has none, and the hotkey (and for a plan, the plan and tier) that
// paid become what renewals and top-ups use.
func RecordGammaAccountPaymentInTx(tx server.PgTx, ctx context.Context, networkId server.Id, hotkey string, renewPlan string, priceTier string, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO gamma_account (network_id, hotkey, renew_plan, price_tier, create_time, update_time)
			VALUES ($1, $2, $3, $4, $5, $5)
			ON CONFLICT (network_id) DO UPDATE SET
				hotkey = EXCLUDED.hotkey,
				renew_plan = COALESCE(EXCLUDED.renew_plan, gamma_account.renew_plan),
				price_tier = COALESCE(EXCLUDED.price_tier, gamma_account.price_tier),
				update_time = EXCLUDED.update_time
		`,
		networkId,
		hotkey,
		nullIfEmptyString(renewPlan),
		nullIfEmptyString(priceTier),
		now,
	))
}

// SetGammaAccountBalanceSample records the balance the top-up check saw.
func SetGammaAccountBalanceSample(ctx context.Context, networkId server.Id, balanceBytes int64, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gamma_account SET last_balance_bytes = $2, last_balance_at = $3 WHERE network_id = $1`,
			networkId,
			balanceBytes,
			now,
		))
	})
}

// NoteGammaSeatDemand records that a free account that pays with gamma hit
// its client limit. noted = false when the account does not pay with gamma,
// or a switch a seat upgrade needs is off (gammaIntentSwitchedOffSql).
func NoteGammaSeatDemand(ctx context.Context, networkId server.Id, now time.Time) (noted bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gamma_account SET seat_demand_at = $2 WHERE network_id = $1 AND hotkey IS NOT NULL AND auto_topup AND auto_renew`,
			networkId,
			now,
		))
		noted = tag.RowsAffected() == 1
	})
	return
}

// ClearGammaSeatDemand ends a seat demand the biller has answered.
func ClearGammaSeatDemand(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE gamma_account SET seat_demand_at = NULL WHERE network_id = $1`, networkId))
	})
}

// GetGammaProCoverEnd is when the Pro that the network's other subscriptions
// pay for, or still bill, ends, for a gamma plan whose term would start at
// `after`: the latest end of the network's supporter windows that end after
// `after`, zero when none does. Every market counts but gamma; gamma's own
// windows count only from gammaFrom on (nil: none of them), so a renewal does
// not count the term it continues, and does count a gamma plan bought after
// that term began. A window is the period it paid plus the time its market
// keeps it open for a payment still coming (Stripe's and the crypto markets'
// 30-day grace, a store's day), so a subscription that is still retrying a
// failed renewal still covers; a queued window that has not started covers
// too. A gamma Pro charge for days such a window covers would charge the
// customer twice for them (the owner, 2026-11-11).
func GetGammaProCoverEnd(ctx context.Context, networkId server.Id, after time.Time, gammaFrom *time.Time) (end time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		end = getGammaProCoverEnd(ctx, conn, networkId, after, gammaFrom)
	})
	return
}

// GetGammaProCoverEndInTx is GetGammaProCoverEnd in the caller's transaction.
func GetGammaProCoverEndInTx(tx server.PgTx, ctx context.Context, networkId server.Id, after time.Time, gammaFrom *time.Time) time.Time {
	return getGammaProCoverEnd(ctx, tx, networkId, after, gammaFrom)
}

func getGammaProCoverEnd(ctx context.Context, query server.PgCanQuery, networkId server.Id, after time.Time, gammaFrom *time.Time) (end time.Time) {
	var latest *time.Time
	result, err := query.Query(
		ctx,
		`
			SELECT MAX(end_time)
			FROM subscription_renewal
			WHERE network_id = $1
			  AND subscription_type = $2
			  AND $3 < end_time
			  AND (
				COALESCE(market, '') <> $4
				OR ($5::timestamp IS NOT NULL AND $5::timestamp <= start_time)
			  )
		`,
		networkId,
		SubscriptionTypeSupporter,
		after,
		SubscriptionMarketGamma,
		gammaFrom,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&latest))
		}
	})
	if latest != nil {
		end = *latest
	}
	return
}

// ----- one Gamma plan charge at a time -----

// A network's gamma plan intents (the items in plans: a purchase of a plan, a
// renewal, a seat upgrade) are charged one at a time, and none is charged for
// days another one paid for (the owner, 2026-11-11). A purchase ignores the
// network's own gamma windows, so that a plan can be upgraded; these rules
// keep a purchase and the plan charges around it from both being charged. A
// purchase made while another plan was already being charged is a second one: it
// waits for that one, and its days come after (the owner, 2026-12-22).

// The charge of an intent (tables gamma_payment_intent other and gamma_charge) is
// being made: pending, in a batch or not yet, or spent and not yet credited.
const gammaIntentChargingSql = `(
	other.credited_at IS NULL
	AND other.voided_at IS NULL
	AND gamma_charge.state IN ('pending', 'spent')
)`

// ListChargingGammaPlanIntents are the network's intents of a plan (an item in
// plans) that are being charged (GetGammaPlanChargeState), oldest first.
func ListChargingGammaPlanIntents(ctx context.Context, networkId server.Id, plans []string) (intents []*GammaPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaPaymentIntentColumns+`
			FROM gamma_payment_intent
			WHERE network_id = $1
			  AND item = ANY($2)
			  AND EXISTS (
				SELECT 1
				FROM gamma_payment_intent other
				INNER JOIN gamma_charge ON gamma_charge.intent_id = other.intent_id
				WHERE other.intent_id = gamma_payment_intent.intent_id
				  AND `+gammaIntentChargingSql+`
			  )
			ORDER BY create_time, intent_id`,
			networkId,
			plans,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intents = append(intents, scanGammaPaymentIntent(result))
			}
		})
	})
	return
}

// EndGammaPurchaseWaits gives every purchase whose wait is over its full lifetime:
// none of the intents it was made beside is being charged now, whether they were
// paid or failed. From then on it is charged like any other. A gift among them that
// was not paid is voided: the newer one replaces it, as it does a gift nothing is
// charging (VoidOpenGammaGiftIntentsInTx). One whose wait ends within margin is left
// to expire: its status, read at another clock, may say already that nothing was
// taken for it.
func EndGammaPurchaseWaits(ctx context.Context, now time.Time, margin time.Duration) (intentIds []server.Id) {
	const waitOverSql = `
		after_wait_expires_at IS NOT NULL
		AND credited_at IS NULL
		AND voided_at IS NULL
		AND $1 < expires_at
		AND NOT EXISTS (
			SELECT 1
			FROM gamma_payment_intent other
			INNER JOIN gamma_charge ON gamma_charge.intent_id = other.intent_id
			WHERE other.intent_id = ANY(gamma_payment_intent.beside_intent_ids)
			  AND ` + gammaIntentChargingSql + `
		)
	`
	waited := []*GammaPaymentIntent{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaPaymentIntentColumns+` FROM gamma_payment_intent WHERE `+waitOverSql+` ORDER BY create_time, intent_id`,
			now.Add(margin),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				waited = append(waited, scanGammaPaymentIntent(result))
			}
		})
	})
	for _, intent := range waited {
		ended := false
		server.Tx(ctx, func(tx server.PgTx) {
			if intent.Item == GammaGiftItem {
				lockGammaGiftPurchasesInTx(tx, ctx, intent.NetworkId)
			}
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE gamma_payment_intent
					SET expires_at = after_wait_expires_at, after_wait_expires_at = NULL
					WHERE intent_id = $2 AND `+waitOverSql,
				now.Add(margin),
				intent.IntentId,
			))
			ended = tag.RowsAffected() == 1
			if ended && intent.Item == GammaGiftItem {
				voidGammaGiftsNotInFlightInTx(tx, ctx, intent.NetworkId, intent.BesideIntentIds, now)
			}
		}, server.TxReadCommitted)
		if ended {
			intentIds = append(intentIds, intent.IntentId)
		}
	}
	return
}

// GetGammaPlanChargeState says, for a gamma plan intent of the network, whether
// another of the network's plan intents is being charged: its charge is pending, in
// a batch or not yet, or spent and not yet credited (a batch can carry it to the
// chain, so it is in flight); and, with since, whether another was credited at or
// after since. A plan intent made before another plan was paid is never charged
// after it: the other one paid for those days. excludeIntentIds are the intent
// itself, and those it was made beside (WaitBeside), which it does come after.
func GetGammaPlanChargeState(
	ctx context.Context,
	networkId server.Id,
	plans []string,
	excludeIntentIds []server.Id,
	since *time.Time,
) (charging bool, paidSince bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					EXISTS (
						SELECT 1
						FROM gamma_payment_intent other
						INNER JOIN gamma_charge ON gamma_charge.intent_id = other.intent_id
						WHERE other.network_id = $1
						  AND other.item = ANY($2)
						  AND other.intent_id <> ALL(COALESCE($3::uuid[], '{}'))
						  AND `+gammaIntentChargingSql+`
					),
					$4::timestamp IS NOT NULL AND EXISTS (
						SELECT 1
						FROM gamma_payment_intent other
						WHERE other.network_id = $1
						  AND other.item = ANY($2)
						  AND other.intent_id <> ALL(COALESCE($3::uuid[], '{}'))
						  AND $4::timestamp <= other.credited_at
					)
			`,
			networkId,
			plans,
			excludeIntentIds,
			since,
		).Scan(&charging, &paidSince))
	})
	return
}

// HasOpenGammaPlanPurchase reports whether the network has an open purchase
// of a plan (an item in plans): one the customer may still pay. While it is
// open, the network's automatic plan charges (a renewal, a seat upgrade) wait,
// since the purchase replaces them once it is paid.
func HasOpenGammaPlanPurchase(ctx context.Context, networkId server.Id, plans []string, now time.Time) (open bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM gamma_payment_intent
					WHERE network_id = $1
					  AND purpose = 'purchase'
					  AND item = ANY($2)
					  AND credited_at IS NULL
					  AND voided_at IS NULL
					  AND $3 < expires_at
				)
			`,
			networkId,
			plans,
			now,
		).Scan(&open))
	})
	return
}

// HasOpenGammaPurchaseBeside reports whether a purchase the customer made while the
// intent was being charged is still open. Once that charge has failed, the later
// purchase goes first.
func HasOpenGammaPurchaseBeside(ctx context.Context, intent *GammaPaymentIntent, now time.Time) (open bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM gamma_payment_intent
					WHERE network_id = $1
					  AND $2 = ANY(beside_intent_ids)
					  AND credited_at IS NULL
					  AND voided_at IS NULL
					  AND $3 < expires_at
				)
			`,
			intent.NetworkId,
			intent.IntentId,
			now,
		).Scan(&open))
	})
	return
}

// VoidReplacedGammaPlanIntentsInTx voids, in the credit of a plan purchase,
// the network's open automatic plan intents (a renewal, a seat upgrade: the
// items in plans): the purchase pays for the days they would buy. Never one
// whose charge is in flight (pending, in a batch or not yet, or spent and not
// yet credited): a spend that lands for a voided intent is never credited. The
// biller held them while the purchase was open, so none is. A voided intent's
// charge never joins a batch and is never re-armed. Returns how many were
// voided, and how many were left because their charge is in flight (which
// the biller's rules should never let happen).
func VoidReplacedGammaPlanIntentsInTx(tx server.PgTx, ctx context.Context, networkId server.Id, plans []string, now time.Time) (voided int64, inFlight int64) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_payment_intent
			SET voided_at = $3
			WHERE network_id = $1
			  AND purpose IN ('renew', 'seat')
			  AND item = ANY($2)
			  AND credited_at IS NULL
			  AND voided_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM gamma_charge
				WHERE gamma_charge.intent_id = gamma_payment_intent.intent_id
				  AND gamma_charge.state IN ('pending', 'spent')
			  )
		`,
		networkId,
		plans,
		now,
	))
	voided = tag.RowsAffected()
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT COUNT(*)
			FROM gamma_payment_intent
			INNER JOIN gamma_charge ON gamma_charge.intent_id = gamma_payment_intent.intent_id
			WHERE gamma_payment_intent.network_id = $1
			  AND gamma_payment_intent.purpose IN ('renew', 'seat')
			  AND gamma_payment_intent.item = ANY($2)
			  AND gamma_payment_intent.credited_at IS NULL
			  AND gamma_payment_intent.voided_at IS NULL
			  AND gamma_charge.state IN ('pending', 'spent')
		`,
		networkId,
		plans,
	).Scan(&inFlight))
	return
}

// ----- a switch turned off -----

// VoidSwitchedOffGammaIntents voids every open automatic intent whose switch
// its account turned off (gammaSwitchOffSql): a renewal with automatic
// renewal off, a top-up with automatic top-up off, a seat upgrade with either
// off. Never one whose charge is in flight (in a spend batch that can still
// land, or spent and not yet credited): a spend that lands for a voided intent
// is never credited, so that charge goes ahead, as the settings answer says
// (SetGammaAccountSettings). A voided intent's pending charge in no batch is
// voided with it (GammaChargeVoided), and a skipped or failed one is never
// re-armed. A voided intent gives up its period (period_key), so the switch
// turned back on makes a new intent for the same term, hour or day: the voided
// one can never be charged.
//
// Only the biller calls this, in its own step before it charges: no spend
// batch is being made then, so a charge seen in no batch stays in none. The
// voided intents are returned.
func VoidSwitchedOffGammaIntents(ctx context.Context, now time.Time) (voided []*GammaPaymentIntent) {
	server.Tx(ctx, func(tx server.PgTx) {
		voided = nil
		result, err := tx.Query(
			ctx,
			`
				UPDATE gamma_payment_intent
				SET voided_at = $1, period_key = NULL
				WHERE credited_at IS NULL
				  AND voided_at IS NULL
				  AND purpose IN ('renew', 'topup', 'seat')
				  AND `+gammaIntentSwitchedOffSql("gamma_payment_intent")+`
				  AND NOT EXISTS (
					SELECT 1 FROM gamma_charge
					WHERE gamma_charge.intent_id = gamma_payment_intent.intent_id
					  AND `+gammaChargeInFlightSql+`
				  )
				RETURNING `+gammaPaymentIntentColumns,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				voided = append(voided, scanGammaPaymentIntent(result))
			}
		})
		if len(voided) == 0 {
			return
		}
		intentIds := make([]server.Id, 0, len(voided))
		for _, intent := range voided {
			intentIds = append(intentIds, intent.IntentId)
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE gamma_charge
				SET state = 'voided', resolved_at = $2
				WHERE intent_id = ANY($1) AND state = 'pending' AND batch_id IS NULL
			`,
			intentIds,
			now,
		))
	})
	return
}

// ----- account deletion -----

// gammaChargeInFlightInTx reports, under the deletion's lock on the network
// row, whether a gamma charge of the network may still take, or has taken,
// the customer's gamma without the credit having run: a pending charge in a
// spend batch that can still land (signed, submitted or in review), or a spent
// charge whose open intent is not yet credited. A network deleted then would
// leave that payment with nothing to credit, and gamma cannot be refunded, so
// the deletion waits for the credit. A spend batch takes the same network row
// lock (key share) before it records a charge (CreateGammaSpendBatch), so none
// can join a batch while the deletion holds it.
func gammaChargeInFlightInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (inFlight bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM gamma_payment_intent
				INNER JOIN gamma_charge ON gamma_charge.intent_id = gamma_payment_intent.intent_id
				WHERE gamma_payment_intent.network_id = $1
				  AND gamma_payment_intent.credited_at IS NULL
				  AND gamma_payment_intent.voided_at IS NULL
				  AND (
					(gamma_charge.state = 'pending' AND gamma_charge.batch_id IS NOT NULL)
					OR gamma_charge.state = 'spent'
				  )
			)
		`,
		networkId,
	).Scan(&inFlight))
	return
}

// endGammaAutomaticChargesInTx ends what the biller charges a network's
// deposit for, in the transaction that deletes the network, the way account
// deletion cancels a store subscription: automatic renewal, top-up and seat
// upgrade off, the seat demand dropped, and every open intent voided, so
// nothing the account asked for or the biller made is charged after it. A
// voided intent's charge never joins a batch and is never re-armed. Only
// rows of ours change: the deposit is the customer's, on chain, and keeps its
// gamma (the account's deposit hotkey rows stay, for support).
// gammaChargeInFlightInTx must have been false in the same transaction.
func endGammaAutomaticChargesInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_account
			SET auto_renew = false, auto_topup = false, seat_demand_at = NULL, update_time = $2
			WHERE network_id = $1
		`,
		networkId,
		now,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_payment_intent
			SET voided_at = $2
			WHERE network_id = $1 AND credited_at IS NULL AND voided_at IS NULL
		`,
		networkId,
		now,
	))
}

// ----- intents -----

// GammaPaymentIntent is an invoice payable from a deposit hotkey.
type GammaPaymentIntent struct {
	IntentId               server.Id
	StatusTokenHash        []byte
	ExtraStatusTokenHashes [][]byte
	NetworkId              server.Id
	Hotkey                 string
	Purpose                string
	// automatic intents: what period the intent is for; nil for a purchase,
	// and for an automatic intent voided when its switch was turned off (it
	// gives up its period: VoidSwitchedOffGammaIntents)
	PeriodKey *string
	// the public 32-byte spend reference, random, made with the intent
	Reference                []byte
	Delivery                 string
	Item                     string
	Tier                     string
	OfferApplied             bool
	PriceUsdNanoCents        NanoCents
	RegularPriceUsdNanoCents NanoCents
	// what decided a bought plan's tier, json (controller.PriceTierEvidence);
	// "" for a data pack, a gift and an automatic intent, which renews at the
	// account's tier
	PriceTierEvidenceJson string
	Email                 string
	// a renewal: the new term starts when the old one ends
	TermStartTime      *time.Time
	CreateTime         time.Time
	ExpiresAt          time.Time
	CreditedAt         *time.Time
	BalanceId          *server.Id
	BalanceCodeId      *server.Id
	CreditFailureCount int
	VoidedAt           *time.Time
	// a purchase for the account holds its purchase's reuse slot while it is
	// open (purchase_reuse_schema.go): written on insert, never read back
	Reusable bool
	// a purchase made while others of the account were being charged: those
	// (WaitBeside)
	BesideIntentIds []server.Id
	// set while it waits for them: the lifetime it gets once their charges are
	// done. ExpiresAt is then the end of the wait
	AfterWaitExpiresAt *time.Time
}

// WaitBeside makes a new purchase wait for the intents, which are being charged now:
// it is charged right after them, and never when they take longer than limit. None
// makes it wait for nothing.
func (self *GammaPaymentIntent) WaitBeside(intentIds []server.Id, limit time.Duration) {
	if self.AfterWaitExpiresAt != nil {
		self.ExpiresAt = *self.AfterWaitExpiresAt
	}
	self.BesideIntentIds = intentIds
	self.AfterWaitExpiresAt = nil
	if len(intentIds) == 0 {
		return
	}
	expiresAt := self.ExpiresAt
	self.AfterWaitExpiresAt = &expiresAt
	if waitEnd := self.CreateTime.Add(limit); waitEnd.Before(expiresAt) {
		self.ExpiresAt = waitEnd
	}
}

// Waiting reports whether the purchase waits for others that are being charged, or
// expired waiting for them.
func (self *GammaPaymentIntent) Waiting() bool {
	return self.AfterWaitExpiresAt != nil
}

// PayableUntil is until when the purchase can be paid: while it waits, with the
// lifetime it gets after; once its wait took too long, when that was.
func (self *GammaPaymentIntent) PayableUntil(now time.Time) time.Time {
	if self.AfterWaitExpiresAt != nil && now.Before(self.ExpiresAt) {
		return *self.AfterWaitExpiresAt
	}
	return self.ExpiresAt
}

// AmountGamma is the price in gamma units: one gamma is one dollar.
func (self *GammaPaymentIntent) AmountGamma() int64 {
	return self.PriceUsdNanoCents
}

// Automatic reports whether the biller made the intent.
func (self *GammaPaymentIntent) Automatic() bool {
	return self.Purpose != GammaPurposePurchase
}

// MatchesStatusToken reports whether the hash of a presented status token is
// one this intent handed out, comparing every stored hash in constant time.
func (self *GammaPaymentIntent) MatchesStatusToken(tokenHash []byte) bool {
	match := 0
	for _, stored := range append([][]byte{self.StatusTokenHash}, self.ExtraStatusTokenHashes...) {
		match |= subtle.ConstantTimeCompare(stored, tokenHash)
	}
	return match == 1
}

const gammaPaymentIntentColumns = `
	intent_id, status_token_hash, extra_status_token_hashes, network_id,
	hotkey, purpose, period_key, reference, delivery, item, tier,
	offer_applied, price_usd_nano_cents, regular_price_usd_nano_cents,
	price_tier_evidence::text, email, term_start_time, create_time,
	expires_at, credited_at, balance_id, balance_code_id,
	credit_failure_count, voided_at, beside_intent_ids, after_wait_expires_at
`

func scanGammaPaymentIntent(result pgx.Rows) *GammaPaymentIntent {
	intent := &GammaPaymentIntent{}
	var tier, priceTierEvidence, email *string
	server.Raise(result.Scan(
		&intent.IntentId,
		&intent.StatusTokenHash,
		&intent.ExtraStatusTokenHashes,
		&intent.NetworkId,
		&intent.Hotkey,
		&intent.Purpose,
		&intent.PeriodKey,
		&intent.Reference,
		&intent.Delivery,
		&intent.Item,
		&tier,
		&intent.OfferApplied,
		&intent.PriceUsdNanoCents,
		&intent.RegularPriceUsdNanoCents,
		&priceTierEvidence,
		&email,
		&intent.TermStartTime,
		&intent.CreateTime,
		&intent.ExpiresAt,
		&intent.CreditedAt,
		&intent.BalanceId,
		&intent.BalanceCodeId,
		&intent.CreditFailureCount,
		&intent.VoidedAt,
		&intent.BesideIntentIds,
		&intent.AfterWaitExpiresAt,
	))
	if tier != nil {
		intent.Tier = *tier
	}
	if priceTierEvidence != nil {
		intent.PriceTierEvidenceJson = *priceTierEvidence
	}
	if email != nil {
		intent.Email = *email
	}
	return intent
}

// CreateGammaPaymentIntent records a new intent. created = false when an
// automatic intent for the same account, purpose and period already exists
// (the period's reference was already made, and is never made twice), when
// an intent with its reference exists, when a reusable purchase's slot is
// held by another open purchase (purchase_reuse_schema.go), or when the
// network no longer exists.
func CreateGammaPaymentIntent(ctx context.Context, intent *GammaPaymentIntent) (created bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		created = CreateGammaPaymentIntentInTx(tx, ctx, intent)
	})
	return
}

// CreateGammaPaymentIntentInTx is CreateGammaPaymentIntent in the caller's
// transaction, for a caller that records what the intent pays for with it (a
// gift order's link, model.SetGiftOrderGammaIntentIdInTx): the biller charges
// an intent from the moment it is committed.
func CreateGammaPaymentIntentInTx(tx server.PgTx, ctx context.Context, intent *GammaPaymentIntent) (created bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO gamma_payment_intent (
				intent_id, status_token_hash, network_id, hotkey, purpose,
				period_key, reference, delivery, item, tier, offer_applied,
				price_usd_nano_cents, regular_price_usd_nano_cents, email,
				term_start_time, create_time, expires_at, price_tier_evidence,
				reusable, beside_intent_ids, after_wait_expires_at
			)
			SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18::jsonb, $19, $20::uuid[], $21
			WHERE EXISTS (SELECT 1 FROM network WHERE network.network_id = $3)
			ON CONFLICT DO NOTHING
		`,
		intent.IntentId,
		intent.StatusTokenHash,
		intent.NetworkId,
		intent.Hotkey,
		intent.Purpose,
		intent.PeriodKey,
		intent.Reference,
		intent.Delivery,
		intent.Item,
		nullIfEmptyString(intent.Tier),
		intent.OfferApplied,
		intent.PriceUsdNanoCents,
		intent.RegularPriceUsdNanoCents,
		nullIfEmptyString(intent.Email),
		intent.TermStartTime,
		intent.CreateTime,
		intent.ExpiresAt,
		nullIfEmptyString(intent.PriceTierEvidenceJson),
		nullIfFalse(intent.Reusable),
		intent.BesideIntentIds,
		intent.AfterWaitExpiresAt,
	))
	if tag.RowsAffected() != 1 {
		return false
	}
	// an automatic charge is a task's, and makes no record
	recordAccountChangeInTx(ctx, tx, intent.NetworkId, AccountChangeTrail{
		Change:    AccountChangeGammaPurchaseStarted,
		SubjectId: intent.IntentId.String(),
		New:       intent.Item,
	})
	return true
}

// GetGammaPaymentIntent is an intent, or nil.
func GetGammaPaymentIntent(ctx context.Context, intentId server.Id) (intent *GammaPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaPaymentIntentColumns+` FROM gamma_payment_intent WHERE intent_id = $1`,
			intentId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				intent = scanGammaPaymentIntent(result)
			}
		})
	})
	return
}

// GetGammaPaymentIntentsByReferences are the intents with the given
// references, by reference (as a string of its bytes).
func GetGammaPaymentIntentsByReferences(ctx context.Context, references [][]byte) map[string]*GammaPaymentIntent {
	out := map[string]*GammaPaymentIntent{}
	if len(references) == 0 {
		return out
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaPaymentIntentColumns+` FROM gamma_payment_intent WHERE reference = ANY($1)`,
			references,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intent := scanGammaPaymentIntent(result)
				out[string(intent.Reference)] = intent
			}
		})
	})
	return out
}

// GetOpenGammaPaymentIntentForReuse is the network's open purchase of the
// same item and delivery from the same hotkey: asking again returns it rather
// than a second intent the same deposit would also pay.
func GetOpenGammaPaymentIntentForReuse(ctx context.Context, networkId server.Id, hotkey string, item string, delivery string, now time.Time) (intent *GammaPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		intent = getOpenGammaPaymentIntentForReuse(ctx, conn, networkId, hotkey, item, delivery, now, nil)
	})
	return
}

// The open purchase GetOpenGammaPaymentIntentForReuse finds, made after
// madeAfter (nil for any).
func getOpenGammaPaymentIntentForReuse(
	ctx context.Context,
	query server.PgCanQuery,
	networkId server.Id,
	hotkey string,
	item string,
	delivery string,
	now time.Time,
	madeAfter *time.Time,
) (intent *GammaPaymentIntent) {
	result, err := query.Query(
		ctx,
		`SELECT `+gammaPaymentIntentColumns+`
		FROM gamma_payment_intent
		WHERE network_id = $1 AND hotkey = $2 AND item = $3 AND delivery = $4
		  AND purpose = 'purchase'
		  AND credited_at IS NULL AND voided_at IS NULL AND $5 < expires_at
		  AND ($6::timestamp IS NULL OR $6::timestamp < create_time)
		ORDER BY create_time DESC
		LIMIT 1`,
		networkId,
		hotkey,
		item,
		delivery,
		now,
		madeAfter,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			intent = scanGammaPaymentIntent(result)
		}
	})
	return
}

// The network's purchase with the reference, or nil. A keyed request's
// purchase has a reference derived from the request's key (the controller's
// gammaKeyedReference), so this is the purchase an earlier run of the same
// request recorded.
func GetGammaPurchaseByReferenceInTx(tx server.PgTx, ctx context.Context, networkId server.Id, reference []byte) *GammaPaymentIntent {
	return getGammaPaymentIntentByReference(ctx, tx, networkId, GammaPurposePurchase, reference)
}

// The network's intent of the purpose with the reference, or nil. References
// are unique (gamma_payment_intent_reference).
func getGammaPaymentIntentByReference(ctx context.Context, query server.PgCanQuery, networkId server.Id, purpose string, reference []byte) (intent *GammaPaymentIntent) {
	result, err := query.Query(
		ctx,
		`SELECT `+gammaPaymentIntentColumns+`
		FROM gamma_payment_intent
		WHERE reference = $1 AND network_id = $2 AND purpose = $3`,
		reference,
		networkId,
		purpose,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			intent = scanGammaPaymentIntent(result)
		}
	})
	return
}

// GetOpenGammaPaymentIntentForReuse in the caller's transaction, made after
// madeAfter (nil for any): with ReleaseStaleGammaPurchaseReuseInTx and a
// reusable insert, the transaction that records a purchase for the account
// (purchase_reuse_schema.go). tx is read committed, so each look sees what was
// committed before it.
func GetOpenGammaPaymentIntentForReuseInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	hotkey string,
	item string,
	delivery string,
	now time.Time,
	madeAfter *time.Time,
) *GammaPaymentIntent {
	return getOpenGammaPaymentIntentForReuse(ctx, tx, networkId, hotkey, item, delivery, now, madeAfter)
}

// Frees the purchase's reuse slot from a holder that is no longer handed out:
// one that expired by now, or one made at or before madeAfter (passed over,
// since another plan was paid after it; nil for none). A holder still handed
// out keeps the slot, so a purchase recorded by another copy since this one
// looked makes this one's reusable insert conflict
// (gamma_payment_intent_reusable).
func ReleaseStaleGammaPurchaseReuseInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	hotkey string,
	item string,
	delivery string,
	now time.Time,
	madeAfter *time.Time,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_payment_intent
			SET reusable = NULL
			WHERE network_id = $1 AND hotkey = $2 AND item = $3 AND delivery = $4
			  AND reusable AND credited_at IS NULL AND voided_at IS NULL
			  AND (expires_at <= $5 OR ($6::timestamp IS NOT NULL AND create_time <= $6::timestamp))
		`,
		networkId,
		hotkey,
		item,
		delivery,
		now,
		madeAfter,
	))
}

// CountOpenGammaPaymentIntents is how many unpaid purchases a network has
// open.
func CountOpenGammaPaymentIntents(ctx context.Context, networkId server.Id, now time.Time) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT COUNT(*) FROM gamma_payment_intent
				WHERE network_id = $1 AND purpose = 'purchase'
				  AND credited_at IS NULL AND voided_at IS NULL AND $2 < expires_at
			`,
			networkId,
			now,
		).Scan(&count))
	})
	return
}

// AddGammaPaymentIntentStatusToken hands out an intent again with a new
// token; every token handed out stays valid.
func AddGammaPaymentIntentStatusToken(ctx context.Context, intentId server.Id, tokenHash []byte) {
	server.Tx(ctx, func(tx server.PgTx) {
		AddGammaPaymentIntentStatusTokenInTx(tx, ctx, intentId, tokenHash)
	})
}

// AddGammaPaymentIntentStatusToken in the caller's transaction, which commits
// the token with what else it writes, such as the answer that hands it out.
func AddGammaPaymentIntentStatusTokenInTx(tx server.PgTx, ctx context.Context, intentId server.Id, tokenHash []byte) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_payment_intent
			SET extra_status_token_hashes = array_append(extra_status_token_hashes, $2)
			WHERE intent_id = $1 AND cardinality(extra_status_token_hashes) < 64
		`,
		intentId,
		tokenHash,
	))
}

// GammaPaymentIntentHoldsStatusToken reports whether the intent exists and
// holds the status token whose hash is tokenHash, as its first or as one
// handed out since: for a purchase whose transaction's COMMIT result was lost
// (the controller's gammaPurchaseStart.issue), to learn whether it committed.
// One read on a connection of its own, without reruns, under a row lock: a
// transaction that still writes the intent (a token handed out) is waited
// for. An intent whose inserting transaction still commits is not seen.
func GammaPaymentIntentHoldsStatusToken(ctx context.Context, intentId server.Id, tokenHash []byte) (held bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT intent_id FROM gamma_payment_intent
				WHERE intent_id = $1
				  AND (status_token_hash = $2::bytea OR $2::bytea = ANY(extra_status_token_hashes))
				FOR SHARE
			`,
			intentId,
			tokenHash,
		)
		server.WithPgResult(result, err, func() {
			held = result.Next()
		})
	}, server.OptNoRetry())
	return
}

// ListChargeableGammaPaymentIntents are the open intents with no charge yet
// whose network still exists, oldest first: what the biller may charge next.
// Neither an automatic intent whose switch the account turned off nor a purchase
// that waits for another (WaitBeside) is among them.
func ListChargeableGammaPaymentIntents(ctx context.Context, now time.Time, limit int) (intents []*GammaPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaPaymentIntentColumns+`
			FROM gamma_payment_intent
			WHERE credited_at IS NULL AND voided_at IS NULL AND $1 < expires_at
			  AND after_wait_expires_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM gamma_charge WHERE gamma_charge.intent_id = gamma_payment_intent.intent_id
			  )
			  AND `+gammaNetworkLiveSql("gamma_payment_intent")+`
			  AND NOT `+gammaIntentSwitchedOffSql("gamma_payment_intent")+`
			ORDER BY create_time
			LIMIT $2`,
			now,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intents = append(intents, scanGammaPaymentIntent(result))
			}
		})
	})
	return
}

// GetLatestGammaPaymentIntent is the account's newest intent of a purpose, or
// nil.
func GetLatestGammaPaymentIntent(ctx context.Context, networkId server.Id, purpose string) (intent *GammaPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaPaymentIntentColumns+`
			FROM gamma_payment_intent
			WHERE network_id = $1 AND purpose = $2
			ORDER BY create_time DESC
			LIMIT 1`,
			networkId,
			purpose,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				intent = scanGammaPaymentIntent(result)
			}
		})
	})
	return
}

// SumGammaAutomaticSpend is what the account's automatic intents made since
// a time have taken or may still take: those credited, and those whose charge
// is pending or spent.
func SumGammaAutomaticSpend(ctx context.Context, networkId server.Id, since time.Time) (total int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT COALESCE(SUM(gamma_payment_intent.price_usd_nano_cents), 0)
				FROM gamma_payment_intent
				LEFT JOIN gamma_charge ON gamma_charge.intent_id = gamma_payment_intent.intent_id
				WHERE gamma_payment_intent.network_id = $1
				  AND gamma_payment_intent.purpose <> 'purchase'
				  AND $2 <= gamma_payment_intent.create_time
				  AND (gamma_payment_intent.credited_at IS NOT NULL OR gamma_charge.state IN ('pending', 'spent'))
			`,
			networkId,
			since,
		).Scan(&total))
	})
	return
}

// MarkGammaPaymentIntentCreditedInTx is the intent's one-shot: credited =
// false when it was already credited or voided, and nothing may be written.
func MarkGammaPaymentIntentCreditedInTx(tx server.PgTx, ctx context.Context, intentId server.Id, now time.Time) (credited bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_payment_intent
			SET credited_at = $2
			WHERE intent_id = $1 AND credited_at IS NULL AND voided_at IS NULL
		`,
		intentId,
		now,
	))
	return tag.RowsAffected() == 1
}

// SetGammaPaymentIntentGrantInTx records what the credit granted.
func SetGammaPaymentIntentGrantInTx(tx server.PgTx, ctx context.Context, intentId server.Id, balanceId *server.Id, balanceCodeId *server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE gamma_payment_intent SET balance_id = $2, balance_code_id = $3 WHERE intent_id = $1`,
		intentId,
		balanceId,
		balanceCodeId,
	))
}

// AddGammaPaymentIntentCreditFailure counts a credit that failed and returns
// the count.
func AddGammaPaymentIntentCreditFailure(ctx context.Context, intentId server.Id) (count int) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(tx.QueryRow(
			ctx,
			`
				UPDATE gamma_payment_intent
				SET credit_failure_count = credit_failure_count + 1
				WHERE intent_id = $1
				RETURNING credit_failure_count
			`,
			intentId,
		).Scan(&count))
	})
	return
}

// GammaPaymentPurchaseEventId is the balance-code purchase event of an
// intent's code: one code per intent.
func GammaPaymentPurchaseEventId(intentId server.Id) string {
	return "gamma/" + intentId.String()
}

// ----- charges -----

// GammaCharge is an intent's spend entry.
type GammaCharge struct {
	Reference  []byte
	IntentId   server.Id
	Hotkey     string
	Amount     int64
	State      string
	BatchId    *server.Id
	Attempts   int
	CreateTime time.Time
	ResolvedAt *time.Time
	// where the finalized event that resolved it is
	BlockNumber *int64
	BlockHash   *string
	EventIndex  *int
	SkipReason  string
	// the deposit's fingerprint when it was skipped
	SkipDeposit  string
	NoticeSentAt *time.Time
}

const gammaChargeColumns = `
	reference, intent_id, hotkey, amount, state, batch_id, attempts,
	create_time, resolved_at, block_number, block_hash, event_index,
	skip_reason, skip_deposit, notice_sent_at
`

func scanGammaCharge(result pgx.Rows) *GammaCharge {
	charge := &GammaCharge{}
	var skipReason, skipDeposit *string
	server.Raise(result.Scan(
		&charge.Reference,
		&charge.IntentId,
		&charge.Hotkey,
		&charge.Amount,
		&charge.State,
		&charge.BatchId,
		&charge.Attempts,
		&charge.CreateTime,
		&charge.ResolvedAt,
		&charge.BlockNumber,
		&charge.BlockHash,
		&charge.EventIndex,
		&skipReason,
		&skipDeposit,
		&charge.NoticeSentAt,
	))
	if skipReason != nil {
		charge.SkipReason = *skipReason
	}
	if skipDeposit != nil {
		charge.SkipDeposit = *skipDeposit
	}
	return charge
}

// CreateGammaCharge records an intent's charge, with the intent's own
// reference, before anything is signed. created = false when the intent
// already has its charge, is no longer open or waits for another purchase, or its
// network no longer exists.
func CreateGammaCharge(ctx context.Context, intent *GammaPaymentIntent, now time.Time) (created bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		// the intent is share-locked, so a void (VoidOpenGammaGiftIntentsInTx,
		// CancelGammaGiftIntent), which locks it for update, is ordered with
		// this: a void that commits first is read here (a row it changed after
		// this transaction's snapshot fails the lock, and the transaction runs
		// again with a fresh one), and one that waits sees the charge and voids
		// it too
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO gamma_charge (reference, intent_id, hotkey, amount, state, create_time)
				SELECT reference, intent_id, hotkey, price_usd_nano_cents, 'pending', $2
				FROM gamma_payment_intent
				WHERE intent_id = $1 AND credited_at IS NULL AND voided_at IS NULL AND $2 < expires_at
				  AND after_wait_expires_at IS NULL
				  AND `+gammaNetworkLiveSql("gamma_payment_intent")+`
				FOR SHARE OF gamma_payment_intent
				ON CONFLICT DO NOTHING
			`,
			intent.IntentId,
			now,
		))
		created = tag.RowsAffected() == 1
	})
	return
}

// GetGammaChargeForIntent is an intent's charge, or nil.
func GetGammaChargeForIntent(ctx context.Context, intentId server.Id) (charge *GammaCharge) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaChargeColumns+` FROM gamma_charge WHERE intent_id = $1`,
			intentId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				charge = scanGammaCharge(result)
			}
		})
	})
	return
}

// The charge columns, qualified for a query that joins the intent.
const gammaChargeColumnsQualified = `
	gamma_charge.reference, gamma_charge.intent_id, gamma_charge.hotkey,
	gamma_charge.amount, gamma_charge.state, gamma_charge.batch_id,
	gamma_charge.attempts, gamma_charge.create_time, gamma_charge.resolved_at,
	gamma_charge.block_number, gamma_charge.block_hash, gamma_charge.event_index,
	gamma_charge.skip_reason, gamma_charge.skip_deposit, gamma_charge.notice_sent_at
`

// gammaChargePayableSql is true when the charge's intent is still open and its
// network still exists: only such a charge may go into a batch.
const gammaChargePayableSql = `
	gamma_payment_intent.credited_at IS NULL
	AND gamma_payment_intent.voided_at IS NULL
	AND EXISTS (SELECT 1 FROM network WHERE network.network_id = gamma_payment_intent.network_id)
`

// ListUnbatchedGammaCharges are the pending charges in no batch whose intent
// is still open and whose network still exists, oldest first: the charges the
// next batch may carry. A pending charge of a deleted account (or of an intent
// voided with it) stays out of every batch, and so does one of an automatic
// intent whose switch the account turned off (the biller voids it).
func ListUnbatchedGammaCharges(ctx context.Context, limit int) (charges []*GammaCharge) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaChargeColumnsQualified+`
			FROM gamma_charge
			INNER JOIN gamma_payment_intent ON gamma_payment_intent.intent_id = gamma_charge.intent_id
			WHERE gamma_charge.state = 'pending' AND gamma_charge.batch_id IS NULL
			  AND `+gammaChargePayableSql+`
			  AND NOT `+gammaIntentSwitchedOffSql("gamma_payment_intent")+`
			ORDER BY gamma_charge.create_time
			LIMIT $1`,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				charges = append(charges, scanGammaCharge(result))
			}
		})
	})
	return
}

// ListGammaChargesForBatch are a batch's charges.
func ListGammaChargesForBatch(ctx context.Context, batchId server.Id) (charges []*GammaCharge) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaChargeColumns+` FROM gamma_charge WHERE batch_id = $1 ORDER BY create_time`,
			batchId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				charges = append(charges, scanGammaCharge(result))
			}
		})
	})
	return
}

// ListSkippedGammaCharges are the skipped and failed charges of intents that
// are still open and whose network still exists: the ones the biller may
// re-arm once their deposit changes.
func ListSkippedGammaCharges(ctx context.Context, now time.Time, limit int) (charges []*GammaCharge) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaChargeColumnsQualified+`
			FROM gamma_charge
			INNER JOIN gamma_payment_intent ON gamma_payment_intent.intent_id = gamma_charge.intent_id
			WHERE gamma_charge.state IN ('skipped', 'failed')
			  AND `+gammaChargePayableSql+`
			  AND $1 < gamma_payment_intent.expires_at
			ORDER BY gamma_charge.create_time
			LIMIT $2`,
			now,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				charges = append(charges, scanGammaCharge(result))
			}
		})
	})
	return
}

// GetGammaChargesByReferences are the charges with the given references, by
// reference (as a string of its bytes).
func GetGammaChargesByReferences(ctx context.Context, references [][]byte) map[string]*GammaCharge {
	out := map[string]*GammaCharge{}
	if len(references) == 0 {
		return out
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaChargeColumns+` FROM gamma_charge WHERE reference = ANY($1)`,
			references,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				charge := scanGammaCharge(result)
				out[string(charge.Reference)] = charge
			}
		})
	})
	return out
}

// SumPendingGammaCharges is the total of the pending charges on each hotkey.
func SumPendingGammaCharges(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT hotkey, SUM(amount)::bigint FROM gamma_charge WHERE state = 'pending' GROUP BY hotkey`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var hotkey string
				var total int64
				server.Raise(result.Scan(&hotkey, &total))
				out[hotkey] = total
			}
		})
	})
	return out
}

// GammaChargeResolution is the finalized event that resolved a charge.
type GammaChargeResolution struct {
	State       string
	BlockNumber int64
	BlockHash   string
	EventIndex  int
	SkipReason  string
	// a skip: the deposit's fingerprint when the charge was batched
	SkipDeposit string
}

// ResolveGammaChargeInTx moves a pending charge to spent or skipped, out of
// its batch. resolved = false when it was not pending.
func ResolveGammaChargeInTx(tx server.PgTx, ctx context.Context, reference []byte, resolution *GammaChargeResolution, now time.Time) (resolved bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_charge
			SET state = $2, resolved_at = $3, block_number = $4, block_hash = $5,
			    event_index = $6, skip_reason = $7, skip_deposit = $8,
			    attempts = attempts + 1
			WHERE reference = $1 AND state = 'pending'
		`,
		reference,
		resolution.State,
		now,
		resolution.BlockNumber,
		resolution.BlockHash,
		resolution.EventIndex,
		nullIfEmptyString(resolution.SkipReason),
		nullIfEmptyString(resolution.SkipDeposit),
	))
	return tag.RowsAffected() == 1
}

// ReArmGammaCharge makes a skipped or failed charge pending again, its
// reference unchanged, out of any batch. re-armed = false when it was not
// skipped or failed, its intent is no longer open, or its network no longer
// exists.
func ReArmGammaCharge(ctx context.Context, reference []byte) (reArmed bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE gamma_charge
				SET state = 'pending', batch_id = NULL, resolved_at = NULL,
				    block_number = NULL, block_hash = NULL, event_index = NULL,
				    skip_deposit = NULL
				WHERE reference = $1 AND state IN ('skipped', 'failed')
				  AND EXISTS (
					SELECT 1 FROM gamma_payment_intent
					WHERE gamma_payment_intent.intent_id = gamma_charge.intent_id
					  AND `+gammaChargePayableSql+`
				  )
			`,
			reference,
		))
		reArmed = tag.RowsAffected() == 1
	})
	return
}

// SetGammaChargeSkipDeposit records a skipped charge's deposit as first
// observed after the skip, once.
func SetGammaChargeSkipDeposit(ctx context.Context, reference []byte, fingerprint string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gamma_charge SET skip_deposit = $2 WHERE reference = $1 AND state IN ('skipped', 'failed') AND skip_deposit IS NULL`,
			reference,
			fingerprint,
		))
	})
}

// MarkGammaChargeNoticeSent records that the skip notice went out; sent =
// false when it already had.
func MarkGammaChargeNoticeSentInTx(tx server.PgTx, ctx context.Context, reference []byte, now time.Time) (marked bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE gamma_charge SET notice_sent_at = $2 WHERE reference = $1 AND notice_sent_at IS NULL`,
		reference,
		now,
	))
	return tag.RowsAffected() == 1
}

// ListSpentUncreditedGammaCharges are spent charges whose intent is not yet
// credited (nor voided) and whose credit failed fewer than maxFailures times,
// the fewest failures first, then the oldest: a new credit never waits behind
// credits that keep failing.
func ListSpentUncreditedGammaCharges(ctx context.Context, maxFailures int, limit int) []*GammaCharge {
	return listSpentUncreditedGammaCharges(ctx, `gamma_payment_intent.credit_failure_count < $1`, maxFailures, limit)
}

// ListSpentUncreditedGammaChargesInReview are spent charges whose intent is
// not yet credited (nor voided) and whose credit failed maxFailures times or
// more: held for an operator, and retried a few a run, the least retried
// first, so each is retried in turn and none crowds out a new credit.
func ListSpentUncreditedGammaChargesInReview(ctx context.Context, maxFailures int, limit int) []*GammaCharge {
	return listSpentUncreditedGammaCharges(ctx, `$1 <= gamma_payment_intent.credit_failure_count`, maxFailures, limit)
}

func listSpentUncreditedGammaCharges(ctx context.Context, failures string, maxFailures int, limit int) (charges []*GammaCharge) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaChargeColumnsQualified+`
			FROM gamma_charge
			INNER JOIN gamma_payment_intent ON gamma_payment_intent.intent_id = gamma_charge.intent_id
			WHERE gamma_charge.state = 'spent'
			  AND gamma_payment_intent.credited_at IS NULL
			  AND gamma_payment_intent.voided_at IS NULL
			  AND `+failures+`
			ORDER BY gamma_payment_intent.credit_failure_count, gamma_charge.create_time
			LIMIT $2`,
			maxFailures,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				charges = append(charges, scanGammaCharge(result))
			}
		})
	})
	return
}

// ----- spend batches -----

// GammaSpendBatch is one signed spend extrinsic.
type GammaSpendBatch struct {
	BatchId        server.Id
	Nonce          int64
	EraBirth       int64
	EraPeriod      int
	Extrinsic      []byte
	ExtrinsicHash  string
	State          string
	CreateTime     time.Time
	SubmittedAt    *time.Time
	ResolvedAt     *time.Time
	BlockNumber    *int64
	BlockHash      *string
	ExtrinsicIndex *int
	FeeRao         *int64
	Note           string
}

const gammaSpendBatchColumns = `
	batch_id, nonce, era_birth, era_period, extrinsic, extrinsic_hash, state,
	create_time, submitted_at, resolved_at, block_number, block_hash,
	extrinsic_index, fee_rao, note
`

func scanGammaSpendBatch(result pgx.Rows) *GammaSpendBatch {
	batch := &GammaSpendBatch{}
	var note *string
	server.Raise(result.Scan(
		&batch.BatchId,
		&batch.Nonce,
		&batch.EraBirth,
		&batch.EraPeriod,
		&batch.Extrinsic,
		&batch.ExtrinsicHash,
		&batch.State,
		&batch.CreateTime,
		&batch.SubmittedAt,
		&batch.ResolvedAt,
		&batch.BlockNumber,
		&batch.BlockHash,
		&batch.ExtrinsicIndex,
		&batch.FeeRao,
		&note,
	))
	if note != nil {
		batch.Note = *note
	}
	return batch
}

// ErrGammaBatchLive: another batch is still live, or a charge was taken by
// another batch; nothing was written.
var ErrGammaBatchLive = errors.New("a gamma spend batch is already live, or a charge is no longer free")

// ErrGammaChargeNotPayable: a charge's intent is no longer open or its network
// no longer exists (the account was deleted); nothing was written, and the
// charge stays out of every batch.
var ErrGammaChargeNotPayable = errors.New("a gamma charge's intent is no longer open or its network no longer exists")

// ErrGammaChargeSwitchedOff: the account turned off the switch of an
// automatic charge (SetGammaAccountSettings) after it was recorded; nothing
// was written, and the biller voids the intent before its next batch
// (VoidSwitchedOffGammaIntents). It is an ErrGammaChargeNotPayable.
var ErrGammaChargeSwitchedOff = fmt.Errorf("%w: the account turned an automatic charge's switch off", ErrGammaChargeNotPayable)

// CreateGammaSpendBatch records a signed batch and assigns its charges, in
// one transaction, before the batch is ever submitted. It fails, writing
// nothing, when a batch is already live, any charge is no longer a pending
// charge in no batch, any charge's intent is no longer open or its network
// no longer exists, or the account turned an automatic charge's switch off.
//
// The charges' networks are key-share locked first, the lock every credit
// takes, so an account deletion (which locks its network for update) is
// ordered with the batch: a deletion that commits first leaves its charges
// out of the batch, and one that waits sees them in a live batch and refuses
// (RemoveNetworkWithStoreSnapshot), so no batch ever carries a charge for an
// account that is gone.
//
// The automatic charges' accounts are then share-locked, and their switches
// read, so a settings change that turns a switch off is ordered with the
// batch too: one that waits sees the charges in flight
// (SetGammaAccountSettings), and one that committed first is read here (a
// row it changed after this transaction's snapshot fails the lock with a
// serialization failure, and the transaction runs again with a fresh one), so
// no batch carries a charge whose switch the customer was told is off.
func CreateGammaSpendBatch(ctx context.Context, batch *GammaSpendBatch, references [][]byte) (returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			var live int
			server.Raise(tx.QueryRow(
				ctx,
				`SELECT COUNT(*) FROM gamma_spend_batch WHERE state IN ('signed', 'submitted')`,
			).Scan(&live))
			if 0 < live {
				panic(ErrGammaBatchLive)
			}
			payable := 0
			result, err := tx.Query(
				ctx,
				`
					/* gamma-spend-batch-network-lock */
					SELECT gamma_charge.reference
					FROM gamma_charge
					INNER JOIN gamma_payment_intent ON gamma_payment_intent.intent_id = gamma_charge.intent_id
					INNER JOIN network ON network.network_id = gamma_payment_intent.network_id
					WHERE gamma_charge.reference = ANY($1)
					  AND gamma_payment_intent.credited_at IS NULL
					  AND gamma_payment_intent.voided_at IS NULL
					FOR KEY SHARE OF network
				`,
				references,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					payable++
				}
			})
			if payable != len(references) {
				panic(ErrGammaChargeNotPayable)
			}
			switchedOff := false
			result, err = tx.Query(
				ctx,
				`
					/* gamma-spend-batch-account-lock */
					SELECT `+gammaSwitchOffSql("gamma_payment_intent", "gamma_account")+`
					FROM gamma_charge
					INNER JOIN gamma_payment_intent ON gamma_payment_intent.intent_id = gamma_charge.intent_id
					INNER JOIN gamma_account ON gamma_account.network_id = gamma_payment_intent.network_id
					WHERE gamma_charge.reference = ANY($1)
					  AND gamma_payment_intent.purpose <> 'purchase'
					ORDER BY gamma_account.network_id
					FOR SHARE OF gamma_account
				`,
				references,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var off bool
					server.Raise(result.Scan(&off))
					switchedOff = switchedOff || off
				}
			})
			if switchedOff {
				panic(ErrGammaChargeSwitchedOff)
			}
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO gamma_spend_batch (
						batch_id, nonce, era_birth, era_period, extrinsic, extrinsic_hash,
						state, create_time
					)
					VALUES ($1, $2, $3, $4, $5, $6, 'signed', $7)
					ON CONFLICT DO NOTHING
				`,
				batch.BatchId,
				batch.Nonce,
				batch.EraBirth,
				batch.EraPeriod,
				batch.Extrinsic,
				batch.ExtrinsicHash,
				batch.CreateTime,
			))
			if tag.RowsAffected() != 1 {
				panic(ErrGammaBatchLive)
			}
			tag = server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE gamma_charge SET batch_id = $1
					WHERE reference = ANY($2) AND state = 'pending' AND batch_id IS NULL
				`,
				batch.BatchId,
				references,
			))
			if tag.RowsAffected() != int64(len(references)) {
				// rolls the batch row back with the charges
				panic(ErrGammaBatchLive)
			}
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

// CountUnpayableGammaChargesInBatch is how many of a batch's pending charges
// can no longer be credited: their intent was voided or credited, or their
// network no longer exists. The biller never (re)submits a batch that has one.
func CountUnpayableGammaChargesInBatch(ctx context.Context, batchId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT COUNT(*)
				FROM gamma_charge
				INNER JOIN gamma_payment_intent ON gamma_payment_intent.intent_id = gamma_charge.intent_id
				WHERE gamma_charge.batch_id = $1 AND gamma_charge.state = 'pending'
				  AND NOT (`+gammaChargePayableSql+`)
			`,
			batchId,
		).Scan(&count))
	})
	return
}

// GetLiveGammaSpendBatch is the batch that is signed or submitted, or nil.
func GetLiveGammaSpendBatch(ctx context.Context) (batch *GammaSpendBatch) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaSpendBatchColumns+` FROM gamma_spend_batch WHERE state IN ('signed', 'submitted')`,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				batch = scanGammaSpendBatch(result)
			}
		})
	})
	return
}

// GetGammaSpendBatchByExtrinsicHash is the batch an extrinsic is, or nil.
func GetGammaSpendBatchByExtrinsicHash(ctx context.Context, extrinsicHash string) (batch *GammaSpendBatch) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaSpendBatchColumns+` FROM gamma_spend_batch WHERE extrinsic_hash = $1`,
			extrinsicHash,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				batch = scanGammaSpendBatch(result)
			}
		})
	})
	return
}

// MarkGammaSpendBatchSubmitted records that the pool took the batch.
func MarkGammaSpendBatchSubmitted(ctx context.Context, batchId server.Id, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gamma_spend_batch SET state = 'submitted', submitted_at = $2 WHERE batch_id = $1 AND state = 'signed'`,
			batchId,
			now,
		))
	})
}

// GammaBatchInclusion is where a batch landed.
type GammaBatchInclusion struct {
	BlockNumber    int64
	BlockHash      string
	ExtrinsicIndex int
	FeeRao         int64
}

// IncludeGammaSpendBatchInTx records where a live batch landed, in the
// transaction that resolved its charges from their own events. A charge of
// the batch still pending is failed: the batch landed and is final, so it
// spent nothing for that charge and never will; it is re-armed like a skip.
func IncludeGammaSpendBatchInTx(tx server.PgTx, ctx context.Context, batchId server.Id, inclusion *GammaBatchInclusion, note string, now time.Time) (included bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_spend_batch
			SET state = 'included', resolved_at = $2, block_number = $3, block_hash = $4,
			    extrinsic_index = $5, fee_rao = $6, note = $7
			WHERE batch_id = $1 AND state IN ('signed', 'submitted')
		`,
		batchId,
		now,
		inclusion.BlockNumber,
		inclusion.BlockHash,
		inclusion.ExtrinsicIndex,
		inclusion.FeeRao,
		nullIfEmptyString(note),
	))
	if tag.RowsAffected() != 1 {
		return false
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_charge
			SET state = 'failed', resolved_at = $2, block_number = $3, block_hash = $4,
			    skip_reason = 'spend_failed', attempts = attempts + 1
			WHERE batch_id = $1 AND state = 'pending'
		`,
		batchId,
		now,
		inclusion.BlockNumber,
		inclusion.BlockHash,
	))
	return true
}

// ExpireGammaSpendBatch ends a batch whose era passed without it landing:
// its charges are released, references unchanged, to the next batch.
func ExpireGammaSpendBatch(ctx context.Context, batchId server.Id, note string, now time.Time) (expired bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE gamma_spend_batch
				SET state = 'expired', resolved_at = $2, note = $3
				WHERE batch_id = $1 AND state IN ('signed', 'submitted')
			`,
			batchId,
			now,
			nullIfEmptyString(note),
		))
		if tag.RowsAffected() != 1 {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gamma_charge SET batch_id = NULL WHERE batch_id = $1 AND state = 'pending'`,
			batchId,
		))
		expired = true
	})
	return
}

// ReviewGammaSpendBatch holds a live batch for an operator: its charges stay
// pending and in the batch, so nothing re-batches them, and the biller signs
// nothing while any batch is in review.
func ReviewGammaSpendBatch(ctx context.Context, batchId server.Id, note string, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE gamma_spend_batch
				SET state = 'review', resolved_at = $2, note = $3
				WHERE batch_id = $1 AND state IN ('signed', 'submitted')
			`,
			batchId,
			now,
			nullIfEmptyString(note),
		))
	})
}

// CountGammaSpendBatchesInReview is how many batches wait for an operator.
func CountGammaSpendBatchesInReview(ctx context.Context) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM gamma_spend_batch WHERE state = 'review'`).Scan(&count))
	})
	return
}

// GetLastIncludedGammaSpendBatch is the included batch with the highest
// nonce, or nil.
func GetLastIncludedGammaSpendBatch(ctx context.Context) (batch *GammaSpendBatch) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+gammaSpendBatchColumns+` FROM gamma_spend_batch WHERE state = 'included' ORDER BY nonce DESC LIMIT 1`,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				batch = scanGammaSpendBatch(result)
			}
		})
	})
	return
}

// ----- the watcher's state -----

// GammaChainState is the watcher's cursor and what the terms endpoint shows.
type GammaChainState struct {
	ScannedBlock   *int64
	ScannedHash    *string
	FinalizedBlock *int64
	RuntimeSpec    *int
	// "ready", or why selling is paused
	Readiness string
	// "ready", or why minting fails now
	MintReadiness string
	Terms         json.RawMessage
	UpdateTime    time.Time
}

// GetGammaChainState is the watcher's state, or nil before its first run.
func GetGammaChainState(ctx context.Context) (state *GammaChainState) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT scanned_block, scanned_hash, finalized_block, runtime_spec,
				       readiness, mint_readiness, terms, update_time
				FROM gamma_chain_state
				WHERE singleton
			`,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				state = &GammaChainState{}
				var terms []byte
				server.Raise(result.Scan(
					&state.ScannedBlock,
					&state.ScannedHash,
					&state.FinalizedBlock,
					&state.RuntimeSpec,
					&state.Readiness,
					&state.MintReadiness,
					&terms,
					&state.UpdateTime,
				))
				state.Terms = terms
			}
		})
	})
	return
}

// SetGammaChainState records the watcher's state.
func SetGammaChainState(ctx context.Context, state *GammaChainState) {
	var terms any
	if 0 < len(state.Terms) {
		terms = string(state.Terms)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO gamma_chain_state (
					singleton, scanned_block, scanned_hash, finalized_block, runtime_spec,
					readiness, mint_readiness, terms, update_time
				)
				VALUES (true, $1, $2, $3, $4, $5, $6, $7::jsonb, $8)
				ON CONFLICT (singleton) DO UPDATE SET
					scanned_block = EXCLUDED.scanned_block,
					scanned_hash = EXCLUDED.scanned_hash,
					finalized_block = EXCLUDED.finalized_block,
					runtime_spec = EXCLUDED.runtime_spec,
					readiness = EXCLUDED.readiness,
					mint_readiness = EXCLUDED.mint_readiness,
					terms = EXCLUDED.terms,
					update_time = EXCLUDED.update_time
			`,
			state.ScannedBlock,
			state.ScannedHash,
			state.FinalizedBlock,
			state.RuntimeSpec,
			state.Readiness,
			state.MintReadiness,
			terms,
			state.UpdateTime,
		))
	})
}

// ----- alarms -----

// GammaAlarm is one recorded alarm.
type GammaAlarm struct {
	AlarmKey    string
	Kind        string
	BlockNumber *int64
	Detail      string
	CreateTime  time.Time
}

// AddGammaAlarm records an alarm once per key. added = false when the key
// was already recorded.
func AddGammaAlarm(ctx context.Context, alarmKey string, kind string, blockNumber *int64, detail string, now time.Time) (added bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		added = AddGammaAlarmInTx(tx, ctx, alarmKey, kind, blockNumber, detail, now)
	})
	return
}

// AddGammaAlarmInTx records an alarm, or a record of the watcher's (a direct
// payment), once per key; added = false when the key was there.
func AddGammaAlarmInTx(tx server.PgTx, ctx context.Context, alarmKey string, kind string, blockNumber *int64, detail string, now time.Time) (added bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO gamma_alarm (alarm_key, kind, block_number, detail, create_time)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT DO NOTHING
		`,
		alarmKey,
		kind,
		blockNumber,
		detail,
		now,
	))
	return tag.RowsAffected() == 1
}

// ListGammaAlarms are the alarms since a time, newest first. Direct payments,
// recorded in the same table for their claims (GammaRecordKindDirectPayment),
// are records and not alarms.
func ListGammaAlarms(ctx context.Context, since time.Time, limit int) (alarms []*GammaAlarm) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT alarm_key, kind, block_number, detail, create_time FROM gamma_alarm WHERE $1 <= create_time AND kind <> $3 ORDER BY create_time DESC LIMIT $2`,
			since,
			limit,
			GammaRecordKindDirectPayment,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				alarm := &GammaAlarm{}
				server.Raise(result.Scan(&alarm.AlarmKey, &alarm.Kind, &alarm.BlockNumber, &alarm.Detail, &alarm.CreateTime))
				alarms = append(alarms, alarm)
			}
		})
	})
	return
}
