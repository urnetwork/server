package controller

// Pay with Gamma: the API (mmm/BTCPAY.md §18.3, connect/api/bringyour.yml
// "Gamma"). Every step but the customer's one mint is an API call:
//
//	GET  /pay/gamma/services.json  the services document set_service publishes (CORS *)
//	GET  /pay/gamma/terms          netuid, service hotkey, spender, prices, minimum caps, minting now
//	POST /pay/gamma/intent         bearer: the account's deposit hotkey, the price and the mint command
//	POST /pay/gamma/status         status token: pending, seen, confirming, paid, expired, review
//	GET  /pay/gamma/settings       bearer: the automatic renewal and top-up switches
//	POST /pay/gamma/settings       bearer: set them, the top-up item and the monthly limit; a switch
//	                               turned off cancels the charges it governs not yet sent, and
//	                               lists those already sent (charging)
//
// The API reads Postgres only: the biller (gamma_biller.go) keeps the chain's
// view there, so a request never waits on a node. The bearer token is the only
// authentication: we assigned the deposit hotkey to the account, so whoever
// mints into it pays for that account. A deposit hotkey is not a pay-to
// address and there is no wallet URI: the customer's coldkey mints with
// `btcli tx mint-gamma`, and we charge the price with spend_gamma, signed by
// the deposit's own hotkey at our service (runtime 493: a deposit names no
// spender, and the customer's coldkey can move its gamma away at any time).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/vedhavyas/go-subkey/v2"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The approved wording (the owner, 2026-11-11). Do not edit; renewals and
// top-ups are described in a sentence of their own.
const GammaDisclaimer = "Gamma can't be refunded or transferred. We charge only the price of what you buy. Unspent Gamma stays in your deposit and works only on SN25."

// GammaAutomaticNotice describes the automatic charges.
const GammaAutomaticNotice = "Unless you turn them off, we charge the same deposit automatically: plans paid with Gamma renew at the end of each term, a data pack (1 TiB unless you choose another) is added when your data runs out, and a free account that reaches its client limit is upgraded to Pro."

// GammaSubnetCaveat is the separate caveat of the /gamma page.
const GammaSubnetCaveat = "Dissolving a subnet destroys its gamma."

// Error codes of the Gamma endpoints, beside the shared PurchaseErrorCode*
// ones (asset_unavailable, invalid_request, plan_unavailable,
// item_unavailable, offer_unavailable, rate_limited,
// start_failed, invalid_email).
const (
	// the deposit holds less gamma than the price (also a skipped spend)
	GammaErrorCodeInsufficientGamma = "insufficient_gamma"
	// the deposit's daily spend cap did not allow the price when we spent
	GammaErrorCodeDailyCapExceeded = "daily_cap_exceeded"
	// the deposit's daily spend cap is below the price, so no spend can pass
	// (also a skipped spend)
	GammaErrorCodeDailyCapTooLow = "daily_cap_too_low"
	// there is no deposit at the hotkey (a skipped spend)
	GammaErrorCodeNoDeposit = "no_deposit"
	// the chain refused the amount or the spend (a skipped spend)
	GammaErrorCodeInvalidAmount = "invalid_amount"
	// a mint below 0.1 gamma fails (AmountTooLow)
	GammaErrorCodeMintTooSmall = "mint_too_small"
	// the hotkey's deposit or the hotkey belongs to another coldkey
	// (NonAssociatedColdKey): ask for the intent again with `coldkey`
	GammaErrorCodeDepositColdkeyMismatch = "deposit_coldkey_mismatch"
	// a mint above the pool's swap input limit fails (InsufficientLiquidity)
	GammaErrorCodeMintLiquidityExceeded = "mint_liquidity_exceeded"
	// a mint that would mint less than its minimum fails (SlippageTooHigh)
	GammaErrorCodeMintSlippage = "mint_slippage"
	// another Gamma payment of the account is still being processed: a second
	// purchase ended waiting for it, or an earlier gift can't be left or asked for
	// again yet
	GammaErrorCodePaymentInProgress = "payment_in_progress"
	// codes and gifts are not bought from the deposit with a device's token
	GammaErrorCodeSignInRequired = "sign_in_required"
)

// The plans and data items gamma sells. Monthly too: gamma can renew.
var gammaKnownPlans = []string{model.SolanaPlanMonthly, model.SolanaPlanYearly, model.SolanaPlanYearlyOnboarding}

// gammaKnownItems are the data packs pro.yml sells with Gamma, in its order:
// data_1tib, data_10tib and the 256 GiB pack.
func gammaKnownItems() []string {
	return dataPackIdsOn(model.DataRailGamma)
}

// The biller writes its state every run; older than this, it is not running
// and nothing is sold.
const gammaStateFreshness = 3 * time.Minute

// The most open purchases one account may have.
const gammaMaxOpenIntentsPerNetwork = 10

// How long a second purchase waits for the one that is being charged. A charge
// takes about a minute; one that never lands is known only once its era is over,
// after 13 minutes.
const gammaBesideWaitLimit = 5 * time.Minute

// The biller ends no wait this close to its limit: the api may tell the time a
// little later, and has then said already that nothing was taken.
const gammaBesideWaitMargin = 15 * time.Second

// ----- the services document -----

// GammaServicesDocument is the document set_service publishes the url of
// (the Bittensor services guide's format; readers skip what they do not
// know).
type GammaServicesDocument struct {
	Version     int                       `json:"version"`
	Name        string                    `json:"name"`
	Description string                    `json:"description"`
	Publishers  []*GammaServicesPublisher `json:"publishers"`
	Services    []*GammaServicesService   `json:"services"`
	Payments    []*GammaServicesPayment   `json:"payments"`
}

type GammaServicesPublisher struct {
	Netuid uint16 `json:"netuid"`
	Hotkey string `json:"hotkey"`
}

type GammaServicesService struct {
	Type     string `json:"type"`
	Endpoint string `json:"endpoint"`
	Spec     string `json:"spec,omitempty"`
}

type GammaServicesPayment struct {
	Type string `json:"type"`
	// gamma: the most one spend takes, so a deposit keeps at least this much
	MaxSpend string `json:"max_spend,omitempty"`
	// gamma: where the prices, the spender and the minting state are
	Terms string `json:"terms,omitempty"`
	// x402: the catalog
	Skus string `json:"skus,omitempty"`
}

const gammaApiEndpoint = "https://api.bringyour.com"

// the spec as ur.io publishes it (connect/api/bringyour.yml without its
// x-internal operations); ur.io serves no /api/bringyour.yml
const gammaApiSpecUrl = "https://ur.io/openapi.yml"

// GammaServices answers GET /pay/gamma/services.json.
func GammaServices(clientSession *session.ClientSession) (*GammaServicesDocument, error) {
	document := &GammaServicesDocument{
		Version: 1,
		Name:    "URnetwork",
		// read by agents, which buy over x402 and never UR Pro (owner
		// 2026-12-18)
		Description: "A decentralized VPN and proxy network. A person pays for a plan or data from an SN25 gamma deposit; an agent buys what the x402 catalog lists. Both work entirely by API.",
		Publishers:  []*GammaServicesPublisher{},
		Services: []*GammaServicesService{
			{Type: "openapi", Endpoint: gammaApiEndpoint, Spec: gammaApiSpecUrl},
		},
		Payments: []*GammaServicesPayment{
			{Type: "gamma", MaxSpend: gammaFormatUnits(gammaMaxSpend()), Terms: gammaApiEndpoint + "/pay/gamma/terms"},
			{Type: "x402", Skus: gammaApiEndpoint + "/x402/skus"},
		},
	}
	if settings, err := gammaLoadSettings(); err == nil {
		document.Publishers = append(document.Publishers, &GammaServicesPublisher{Netuid: settings.Netuid, Hotkey: settings.ServiceAddress})
	}
	return document, nil
}

// gammaMaxSpend is the largest single charge at the standard tier: a year.
func gammaMaxSpend() int64 {
	largest := int64(0)
	tier := model.Pro().DefaultPriceTier()
	for _, plan := range []string{model.SolanaPlanMonthly, model.SolanaPlanYearly} {
		if priceUsd, ok := solanaPlanPriceUsdForTier(plan, tier); ok {
			largest = max(largest, model.UsdToNanoCents(priceUsd))
		}
	}
	for _, item := range gammaKnownItems() {
		if priceUsd, ok := dataPackPriceUsd(item, model.DataRailGamma); ok {
			largest = max(largest, model.UsdToNanoCents(priceUsd))
		}
	}
	return largest
}

// A new deposit's daily spend cap is the largest charge it is opened for,
// plus this headroom (the owner, 2026-11-20: "Yes, with headroom"): a price
// raised by up to a quarter, or a smaller second charge the same day, still
// passes without the customer raising the cap. Gamma is one US dollar, so
// the cap moves only with our own prices, never with TAO's.
const gammaDailyCapHeadroomPercent = 125

// gammaDailyCapFor is the daily spend cap, in gamma units, a new deposit
// opens with for a purchase of amount: the larger of the purchase and the
// largest automatic charge (gammaMaxSpend: a yearly renewal, a data top-up,
// a seat upgrade), plus the headroom, rounded up to a whole gamma. A spend
// larger than its deposit's cap can never pass, so every charge the deposit
// is opened for must fit within one day's cap.
func gammaDailyCapFor(amount int64) int64 {
	return gammaDailyCapOf(max(amount, gammaMaxSpend()))
}

// gammaDailyCapOf is the cap for a largest charge: plus the headroom, rounded
// up to a whole gamma.
func gammaDailyCapOf(largest int64) int64 {
	scaled := new(big.Int).Mul(big.NewInt(max(largest, 0)), big.NewInt(gammaDailyCapHeadroomPercent))
	unit := big.NewInt(100 * gammaUnitsPerGamma)
	gammas := new(big.Int).Div(scaled.Add(scaled, new(big.Int).Sub(unit, big.NewInt(1))), unit)
	return max(gammas.Int64(), 1) * gammaUnitsPerGamma
}

// The seconds a Subtensor block takes, for the time a daily cap needs to
// refill.
const gammaBlockSeconds = 12

// gammaCapRefillWait is how long a deposit's daily cap, allowing spendable
// now, takes to allow amount: the cap refills linearly over 7200 blocks.
func gammaCapRefillWait(dailyCap int64, spendable int64, amount int64) time.Duration {
	if dailyCap <= 0 || amount <= spendable {
		return 0
	}
	blocks := new(big.Int).Mul(big.NewInt(amount-max(spendable, 0)), big.NewInt(gammaRefillBlocks))
	blocks.Add(blocks, big.NewInt(dailyCap-1))
	blocks.Div(blocks, big.NewInt(dailyCap))
	return time.Duration(blocks.Int64()*gammaBlockSeconds) * time.Second
}

// gammaWaitText is a wait in plain words, rounded up: "40 minutes",
// "about 3 hours".
func gammaWaitText(wait time.Duration) string {
	if wait < time.Hour {
		minutes := max(1, int64((wait+time.Minute-1)/time.Minute))
		if minutes == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", minutes)
	}
	hours := int64((wait + time.Hour - 1) / time.Hour)
	if hours == 1 {
		return "about 1 hour"
	}
	return fmt.Sprintf("about %d hours", hours)
}

// GammaServicesCors lets any web app read the services document, as the
// services guide requires, with exactly one Access-Control-Allow-Origin: the
// load balancer's for the origins on its allowlist, else "*"
// (PublicDocumentCors).
func GammaServicesCors(w http.ResponseWriter, r *http.Request) {
	PublicDocumentCors(w, r)
}

// ----- terms -----

type GammaTermsItem struct {
	Plan             string  `json:"plan,omitempty"`
	ItemId           string  `json:"item_id,omitempty"`
	PriceGamma       string  `json:"price_gamma"`
	PriceUsd         float64 `json:"price_usd"`
	MinDailyCapGamma string  `json:"min_daily_cap_gamma"`
	// plans: renewed automatically at the end of each term unless turned off
	Renews bool `json:"renews"`
	// TAO that mints about the price now; "" while minting is unavailable
	IndicativeTao string `json:"indicative_tao"`
}

type GammaTermsResult struct {
	Available             bool   `json:"available"`
	UnavailableReason     string `json:"unavailable_reason,omitempty"`
	MintAvailable         bool   `json:"mint_available"`
	MintUnavailableReason string `json:"mint_unavailable_reason,omitempty"`
	Netuid                uint16 `json:"netuid"`
	ServiceHotkey         string `json:"service_hotkey"`
	// retired with runtime 493 (a deposit names no spender; its own hotkey
	// spends it): always empty, kept so clients that read it do not break
	Spender     string `json:"spender"`
	ServicesUrl string `json:"services_url"`
	PriceTier   string `json:"price_tier"`
	// the oracle's accepted TAO/USD price, in dollars; "" before any feed
	TaoUsd            string            `json:"tao_usd"`
	PriceAgeBlocks    uint64            `json:"price_age_blocks"`
	MaxPriceAgeBlocks uint64            `json:"max_price_age_blocks"`
	MinMintGamma      string            `json:"min_mint_gamma"`
	FinalizedBlock    uint64            `json:"finalized_block"`
	Items             []*GammaTermsItem `json:"items"`
	// the daily cap that lets every automatic charge (a yearly renewal, a
	// seat upgrade, a top-up) be spent
	AutoMinDailyCapGamma string `json:"auto_min_daily_cap_gamma"`
	// the daily spend cap a new deposit opens with for a plan or a data pack
	// (the mint command names it): the largest of those charges plus
	// headroom, in gamma
	DailyCapGamma   string     `json:"daily_cap_gamma"`
	Disclaimer      string     `json:"disclaimer"`
	AutomaticNotice string     `json:"automatic_notice"`
	UpdatedAt       *time.Time `json:"updated_at"`
}

// gammaView is what the API knows of Gamma: the settings and the biller's
// last state.
type gammaView struct {
	settings *gammaSettings
	state    *model.GammaChainState
	terms    *gammaTerms
	// "ready" or why not
	readiness string
	mint      string
}

func gammaLoadView(clientSession *session.ClientSession) *gammaView {
	view := &gammaView{readiness: gammaNotConfigured, mint: gammaNotConfigured}
	settings, err := gammaLoadSettings()
	if err != nil {
		return view
	}
	view.settings = settings
	state := model.GetGammaChainState(clientSession.Ctx)
	view.state = state
	if state == nil {
		view.readiness, view.mint = gammaChainUnreachable, gammaChainUnreachable
		return view
	}
	view.readiness, view.mint = state.Readiness, state.MintReadiness
	if gammaNow().Sub(state.UpdateTime) > gammaStateFreshness {
		view.readiness, view.mint = gammaChainUnreachable, gammaChainUnreachable
	}
	terms := &gammaTerms{}
	if 0 < len(state.Terms) && json.Unmarshal(state.Terms, terms) == nil {
		view.terms = terms
	}
	// Sell only while this copy of gamma.yml names the deposit master the
	// biller signs for: a hotkey assigned from another master is one the
	// biller cannot spend from (a rollout with the api and the taskworker on
	// different gamma.yml, or terms from before the deposit seed). Until they
	// agree, Gamma is not configured: "temporarily unavailable".
	if view.terms == nil || view.terms.DepositHotkeyMaster != gammaAddress(settings.DepositHotkeyMaster) {
		view.readiness, view.mint = gammaNotConfigured, gammaNotConfigured
	}
	return view
}

// GammaTerms answers GET /pay/gamma/terms.
func GammaTerms(clientSession *session.ClientSession) (*GammaTermsResult, error) {
	view := gammaLoadView(clientSession)
	result := &GammaTermsResult{
		MaxPriceAgeBlocks: gammaPriceMaxAgeBlocks,
		MinMintGamma:      gammaFormatUnits(gammaMinMintUnits),
		Items:             []*GammaTermsItem{},
		Disclaimer:        GammaDisclaimer,
		AutomaticNotice:   GammaAutomaticNotice,
	}
	result.Available = view.readiness == gammaReady
	if !result.Available {
		result.UnavailableReason = view.readiness
	}
	result.MintAvailable = view.mint == gammaReady
	if !result.MintAvailable {
		result.MintUnavailableReason = view.mint
	}
	if view.settings != nil {
		result.Netuid = view.settings.Netuid
		result.ServiceHotkey = view.settings.ServiceAddress
		result.ServicesUrl = view.settings.ServicesUrl
	}
	if view.state != nil {
		updated := view.state.UpdateTime
		result.UpdatedAt = &updated
	}
	gammaPerTao := uint64(0)
	if view.terms != nil {
		result.PriceAgeBlocks = view.terms.PriceAgeBlocks
		result.FinalizedBlock = view.terms.FinalizedBlock
		if 0 < view.terms.TaoUsdAccepted {
			result.TaoUsd = gammaFormatUnits(int64(view.terms.TaoUsdAccepted))
		}
		if result.MintAvailable {
			gammaPerTao = view.terms.GammaPerTao
		}
	}
	// the tier an intent made now is priced at
	tier := ResolvePurchasePriceTier(clientSession, "")
	result.PriceTier = tier.Tier.Name
	largest := int64(0)
	for _, plan := range []string{model.SolanaPlanMonthly, model.SolanaPlanYearly} {
		priceUsd, ok := solanaPlanPriceUsdForTier(plan, tier.Tier)
		if !ok {
			continue
		}
		units := model.UsdToNanoCents(priceUsd)
		largest = max(largest, units)
		result.Items = append(result.Items, &GammaTermsItem{
			Plan:             plan,
			PriceGamma:       gammaFormatUnits(units),
			PriceUsd:         priceUsd,
			MinDailyCapGamma: gammaFormatUnits(units),
			Renews:           true,
			IndicativeTao:    gammaIndicativeTao(units, gammaPerTao),
		})
	}
	for _, item := range gammaKnownItems() {
		priceUsd, ok := dataPackPriceUsd(item, model.DataRailGamma)
		if !ok {
			continue
		}
		units := model.UsdToNanoCents(priceUsd)
		largest = max(largest, units)
		result.Items = append(result.Items, &GammaTermsItem{
			ItemId:           item,
			PriceGamma:       gammaFormatUnits(units),
			PriceUsd:         priceUsd,
			MinDailyCapGamma: gammaFormatUnits(units),
			IndicativeTao:    gammaIndicativeTao(units, gammaPerTao),
		})
	}
	result.AutoMinDailyCapGamma = gammaFormatUnits(largest)
	result.DailyCapGamma = gammaFormatUnits(gammaDailyCapFor(largest))
	return result, nil
}

// gammaIndicativeTao is about the TAO that mints units of gamma now, with 3%
// for slippage and the gamma price's lag, rounded up to 6 decimals; "" when
// minting is unavailable.
func gammaIndicativeTao(units int64, gammaPerTao uint64) string {
	if units <= 0 || gammaPerTao == 0 {
		return ""
	}
	tao := float64(units) / float64(gammaPerTao) * 1.03
	micro := math.Ceil(tao * 1e6)
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", micro/1e6), "0"), ".")
}

// ----- intents -----

type CreateGammaPaymentIntentArgs struct {
	// monthly | yearly | yearly_onboarding
	Plan string `json:"plan,omitempty"`
	// a pack pro.yml sells with Gamma: data_1tib | data_10tib | data_256gib
	ItemId string `json:"item_id,omitempty"`
	// account (default): the plan or data lands on the caller's network;
	// code: a data pack as a balance code
	Delivery string `json:"delivery,omitempty"`
	// delivery code: where the code is also emailed
	Email string `json:"email,omitempty"`
	// a store's storefront country. No store sells this, so the price tier is
	// never taken from it (price_tier_signals.go); a plan's intent keeps it
	// in its tier's evidence
	StorefrontCountry string `json:"storefront_country,omitempty"`
	// the SS58 coldkey that will mint: picks a hotkey whose deposit that
	// coldkey can open or already owns
	Coldkey string `json:"coldkey,omitempty"`
}

type GammaPaymentIntentResult struct {
	IntentId        string  `json:"intent_id"`
	StatusToken     string  `json:"status_token"`
	Plan            string  `json:"plan"`
	ItemId          string  `json:"item_id"`
	Delivery        string  `json:"delivery"`
	Tier            string  `json:"tier"`
	OfferApplied    bool    `json:"offer_applied"`
	PriceUsd        float64 `json:"price_usd"`
	RegularPriceUsd float64 `json:"regular_price_usd"`
	AmountGamma     string  `json:"amount_gamma"`
	// the purchase's 32-byte reference: since runtime 493 a GammaSpent
	// carries none, and it names the purchase only here and in its status
	Reference     string `json:"reference"`
	Netuid        uint16 `json:"netuid"`
	DepositHotkey string `json:"deposit_hotkey"`
	ServiceHotkey string `json:"service_hotkey"`
	// retired with runtime 493: always empty (GammaTermsResult.Spender)
	Spender string `json:"spender"`
	// the daily cap the deposit needs for this purchase, and for every
	// automatic charge after it
	MinDailyCapGamma     string `json:"min_daily_cap_gamma"`
	AutoMinDailyCapGamma string `json:"auto_min_daily_cap_gamma"`
	// the daily spend cap the mint command opens a new deposit with (that,
	// plus headroom); "" when the deposit exists, whose own cap the mint
	// keeps (naming another fails: GammaDepositDailySpendCapMismatch)
	MintDailyCapGamma     string                    `json:"mint_daily_cap_gamma"`
	MinMintGamma          string                    `json:"min_mint_gamma"`
	IndicativeTao         string                    `json:"indicative_tao"`
	MintAvailable         bool                      `json:"mint_available"`
	MintUnavailableReason string                    `json:"mint_unavailable_reason,omitempty"`
	MintDryRunCommand     string                    `json:"mint_dry_run_command"`
	MintCommand           string                    `json:"mint_command"`
	Disclaimer            string                    `json:"disclaimer"`
	AutomaticNotice       string                    `json:"automatic_notice"`
	ExpiresAt             *time.Time                `json:"expires_at"`
	Status                *GammaPaymentStatusResult `json:"status,omitempty"`
	Error                 *CryptoPaymentError       `json:"error,omitempty"`
}

func gammaIntentError(code string, message string) *GammaPaymentIntentResult {
	return &GammaPaymentIntentResult{Error: &CryptoPaymentError{Code: code, Message: message}}
}

const gammaUnavailableMessage = "Paying with Gamma is temporarily unavailable."

// the status of a renewal or seat upgrade the biller holds while another Pro
// subscription pays for the days it would buy (gammaPlanHold)
const gammaPlanCoveredMessage = "Another Pro subscription pays for these days, so this automatic Gamma payment is not charged while it runs."

// A Gamma plan is never charged beside another Gamma plan charge for the same
// days (the owner, 2026-11-11), and a payment is never refused (the owner,
// 2026-12-22). A plan or a gift bought anew while another one is being charged, whose
// spend may still land, waits for it and is charged right after; a plan's days come
// after that one's. This is the status of one whose wait took too long
// (gammaBesideWaitLimit).
const gammaBesideWaitEndedMessage = "Your last payment with Gamma is taking longer than usual, so this one was canceled. Nothing was taken for it. Try again in a few minutes, or pay another way."

// the status of a plan intent held while another Gamma plan charge of the
// network is in flight (gammaPlanHold)
const gammaPlanChargingMessage = "Another Gamma payment for your Pro plan is being charged now, so this one waits: if that one is paid, this one is not charged, since both would pay for the same days."

// the status of a plan intent made before another Gamma plan of the network
// was paid (gammaPlanHold)
const gammaPlanPaidSinceMessage = "Another Gamma payment for your Pro plan was paid after this one was started, so this one is not charged: both would pay for the same days."

// the status of a renewal or seat upgrade while a plan purchase of the
// network is open (gammaPlanHold); automatic intents hand out no status
// token, so this is for operators
const gammaPlanReplacedMessage = "A Gamma plan purchase of this account is open and replaces this automatic charge: it waits while the purchase is open, is voided once the purchase is paid, and goes ahead only if the purchase expires unpaid."

// CreateGammaPaymentIntent answers POST /pay/gamma/intent. A purchase's
// answer is recorded in the transaction that writes it (gammaPurchaseStart.issue),
// and a refusal is recorded in a transaction of its own before it is
// answered, both only while the request still holds its key: a copy that
// stalled past its claim's time while the client's repeat took the key over
// and bought rolls back and fails with errGammaIdempotencyTakenOver instead of
// answering a refusal its client would take as the operation's answer, though
// the purchase was made (owner decision, 2026-12-11). A request without a key
// records nothing. POST /pay/gift/gamma-intent answers the same way
// (GiftGammaIntent).
func CreateGammaPaymentIntent(args *CreateGammaPaymentIntentArgs, clientSession *session.ClientSession) (*GammaPaymentIntentResult, error) {
	result, err := createGammaPaymentIntent(args, clientSession)
	if err != nil || result == nil || result.Error == nil {
		return result, err
	}
	if err := gammaRecordRefusal(clientSession, result); err != nil {
		return nil, err
	}
	return result, nil
}

// Records refusal as the answer of the keyed request clientSession serves, in
// a transaction of its own, for a route that records its answers in its
// transactions (RecordsInTransaction): only while the request still holds its
// key, and errGammaIdempotencyTakenOver when another copy took the key over,
// so the copy answers no refusal its client would take for the operation's
// answer. Nothing for a request without a key.
func gammaRecordRefusal(clientSession *session.ClientSession, refusal any) error {
	if _, keyed := router.IdempotencyProviderKey(clientSession.Ctx); !keyed {
		return nil
	}
	body, err := json.Marshal(refusal)
	if err != nil {
		return err
	}
	var recordErr error
	server.HandleError(func() {
		server.Tx(clientSession.Ctx, func(tx server.PgTx) {
			if !router.IdempotencyRecordInTx(clientSession.Ctx, tx, http.StatusOK, body) {
				server.Raise(errGammaIdempotencyTakenOver)
			}
		})
	}, func(err error) {
		recordErr = err
	})
	if errors.Is(recordErr, errGammaIdempotencyTakenOver) {
		if glog.V(1) {
			glog.Infof("[gamma]a refusal was not answered: another copy of its request took its key over\n")
		}
	}
	return recordErr
}

const gammaCodesDeviceMessage = "A device's sign-in can't buy codes or gifts from your Gamma deposit. Sign in to your account, then buy."

// The refusal of a purchase whose codes leave the account, for a device's client
// token; nil for every other caller. A plan or data for the account itself takes
// a device's too.
func gammaCodesDeviceRefusal(clientSession *session.ClientSession) *GammaPaymentIntentResult {
	if clientSession.ByJwt != nil && clientSession.ByJwt.ClientId != nil {
		return gammaIntentError(GammaErrorCodeSignInRequired, gammaCodesDeviceMessage)
	}
	return nil
}

func createGammaPaymentIntent(args *CreateGammaPaymentIntentArgs, clientSession *session.ClientSession) (*GammaPaymentIntentResult, error) {
	if strings.TrimSpace(args.Delivery) == model.CryptoDeliveryCode {
		if refusal := gammaCodesDeviceRefusal(clientSession); refusal != nil {
			return refusal, nil
		}
	}
	view, refusal := gammaPurchaseView(clientSession)
	if refusal != nil {
		return refusal, nil
	}
	networkId := clientSession.ByJwt.NetworkId

	plan := strings.TrimSpace(args.Plan)
	itemId := strings.TrimSpace(args.ItemId)
	if (plan == "") == (itemId == "") {
		return gammaIntentError(PurchaseErrorCodeInvalidRequest, "Name a plan or a data pack."), nil
	}
	if plan != "" && !slices.Contains(gammaKnownPlans, plan) {
		return gammaIntentError(PurchaseErrorCodePlanUnavailable, "That plan is not available with Gamma."), nil
	}
	if plan != "" {
		if refusal := proRefusalForTeam(clientSession.Ctx, networkId); refusal != nil {
			return gammaIntentError(refusal.Code, refusal.Message), nil
		}
	}
	if itemId != "" && !slices.Contains(gammaKnownItems(), itemId) {
		if refusal := dataPackRefusal(itemId, model.DataRailGamma); refusal != "" {
			return gammaIntentError(PurchaseErrorCodeItemUnavailable, refusal), nil
		}
		return gammaIntentError(PurchaseErrorCodeItemUnavailable, "That data pack is not available with Gamma."), nil
	}
	delivery := strings.TrimSpace(args.Delivery)
	switch delivery {
	case "", model.CryptoDeliveryAccount:
		delivery = model.CryptoDeliveryAccount
	case model.CryptoDeliveryCode:
		if plan != "" {
			return gammaIntentError(PurchaseErrorCodeInvalidRequest, "Only a data pack can be bought as a code."), nil
		}
	default:
		return gammaIntentError(PurchaseErrorCodeInvalidRequest, "Delivery is account or code."), nil
	}
	email := strings.TrimSpace(args.Email)
	if email != "" && (delivery != model.CryptoDeliveryCode || !payDataValidEmail(email)) {
		return gammaIntentError(PurchaseErrorCodeInvalidEmail, "That email address does not look right."), nil
	}
	coldkey, ok := gammaColdkeyArg(args.Coldkey)
	if !ok {
		return gammaIntentError(PurchaseErrorCodeInvalidRequest, gammaInvalidColdkeyMessage), nil
	}

	offerApplied := false
	if plan != "" {
		if plan == model.SolanaPlanYearlyOnboarding {
			if EligibleOnboardingOffer(clientSession, networkId) == nil {
				return gammaIntentError(PurchaseErrorCodeOfferUnavailable, "The welcome offer is not available."), nil
			}
			offerApplied = true
		}
	}
	if !allowNetworkIntent(networkId) {
		return gammaIntentError(PurchaseErrorCodeRateLimited, "Too many payment attempts. Try again in a minute."), nil
	}

	var priceUsd, regularUsd float64
	tierName := ""
	priceTierEvidence := ""
	if plan != "" {
		tier := ResolvePurchasePriceTier(clientSession, args.StorefrontCountry)
		var ok bool
		priceUsd, ok = solanaPlanPriceUsdForTier(plan, tier.Tier)
		if !ok || priceUsd <= 0 {
			return gammaIntentError(PurchaseErrorCodePlanUnavailable, "That plan is not available."), nil
		}
		regularUsd = priceUsd
		if offerApplied {
			regularUsd = tier.Tier.YearlyUsd
		}
		tierName = tier.Tier.Name
		priceTierEvidence = tier.Evidence.rowJson()
	} else {
		var ok bool
		priceUsd, ok = dataPackPriceUsd(itemId, model.DataRailGamma)
		if !ok {
			return gammaIntentError(PurchaseErrorCodeItemUnavailable, "That data pack is not available."), nil
		}
		regularUsd = priceUsd
	}
	item := plan
	if item == "" {
		item = itemId
	}

	start, refusal := gammaStartPurchase(clientSession, view, &gammaPurchase{
		item:              item,
		delivery:          delivery,
		tier:              tierName,
		offerApplied:      offerApplied,
		priceTierEvidence: priceTierEvidence,
		priceUsd:          priceUsd,
		regularUsd:        regularUsd,
		email:             email,
		coldkey:           coldkey,
	})
	if refusal != nil {
		return refusal, nil
	}
	// the purchase's result is this route's whole answer, recorded with the
	// purchase (the route's RecordsInTransaction)
	return start.issue(clientSession, nil, func(result *GammaPaymentIntentResult) any {
		return result
	})
}

const gammaInvalidColdkeyMessage = "The coldkey is not an SS58 address."

// The refusal of a keyed request whose key an earlier run used for another
// purchase (gammaPurchaseStart.issue).
const gammaKeyReusedMessage = "This request's idempotency key was used for another purchase. Start a new purchase with a new key."

// The reference of the purchase a keyed request records: a digest of the
// request's provider key (providerIdempotencyKey), which every run of the
// request derives alike. References are unique
// (gamma_payment_intent_reference), so a run again finds the purchase its
// first run recorded rather than recording a second one.
func gammaKeyedReference(providerKey string) []byte {
	digest := sha256.Sum256([]byte("urnetwork gamma purchase reference v1:" + providerKey))
	return digest[:]
}

// The purchase as an object of its request's idempotency key.
const gammaPurchaseKeyObject = "gamma-purchase"

// gammaStartedAnew reports whether a purchase is a second one beside intents of the
// same item that are being charged: a request with an idempotency key of its own, as
// every new purchase of a client has. Without a key it is taken for the same purchase
// asked for again, and so is one that names a coldkey, which asks for a deposit
// hotkey that coldkey can use.
func gammaStartedAnew(clientSession *session.ClientSession, coldkey string, intents ...*model.GammaPaymentIntent) bool {
	key := providerIdempotencyKey(clientSession.Ctx, gammaPurchaseKeyObject)
	if key == "" || coldkey != "" {
		return false
	}
	reference := gammaKeyedReference(key)
	return !slices.ContainsFunc(intents, func(intent *model.GammaPaymentIntent) bool {
		return bytes.Equal(intent.Reference, reference)
	})
}

// gammaColdkeyArg is a request's coldkey, trimmed: "" for none, and ok = false
// for one that is not an SS58 address.
func gammaColdkeyArg(coldkey string) (string, bool) {
	coldkey = strings.TrimSpace(coldkey)
	if coldkey != "" && !model.IsValidBittensorAddress(coldkey) {
		return "", false
	}
	return coldkey, true
}

// gammaPurchaseView is what a purchase starts from: the view of Gamma while
// purchases are available now (GET /pay/gamma/terms' available), else the
// refusal, asset_unavailable.
func gammaPurchaseView(clientSession *session.ClientSession) (*gammaView, *GammaPaymentIntentResult) {
	view := gammaLoadView(clientSession)
	if view.settings == nil || view.readiness != gammaReady {
		return nil, gammaIntentError(PurchaseErrorCodeAssetUnavailable, gammaUnavailableMessage)
	}
	return view, nil
}

// gammaPurchase is a purchase as the intent endpoints start it, priced: POST
// /pay/gamma/intent's plan or data pack, and POST /pay/gift/gamma-intent's
// gift order (gift_gamma_controller.go).
type gammaPurchase struct {
	// a plan (gammaKnownPlans), a data pack (gammaKnownItems), or a gift
	// order's codes (GiftGammaItem)
	item     string
	delivery string
	// the price tier, and whether the welcome offer priced it; "" and false
	// when neither priced it (a data pack, a gift order)
	tier         string
	offerApplied bool
	// what decided the tier, json (PriceTierEvidence); "" when no tier
	// priced it
	priceTierEvidence string
	priceUsd          float64
	regularUsd        float64
	// delivery code: where the code is also emailed; "" for none
	email string
	// the SS58 coldkey that will mint (gammaColdkeyArg); "" for none
	coldkey string
	// the longest the purchase stays open, when shorter than gamma.yml's
	// intent_ttl; 0 for intent_ttl
	maxTtl time.Duration
}

// gammaPurchaseStart is a purchase that passed the checks every purchase
// shares: the deposit hotkey it is paid from, and the open purchase of the same
// item to hand out again, if any.
type gammaPurchaseStart struct {
	view     *gammaView
	purchase *gammaPurchase
	hotkey   *model.GammaDepositHotkey
	open     *model.GammaPaymentIntent
	// the open purchase of the same item that is not handed out again, since
	// another plan was paid after it was made, or it is being charged and this is a
	// second one; nil for none
	passedOver *model.GammaPaymentIntent
	// the account's purchases that are being charged, which a new one waits for
	beside   []server.Id
	now      time.Time
	settings *gammaIssueSettings
}

// Tunables of a purchase's issue (gammaPurchaseStart.issue).
type gammaIssueSettings struct {
	// Bounds the read that learns whether a purchase's transaction committed
	// when its COMMIT result was lost, where the purchase itself tells (a
	// request without a key, whose answer is not recorded with the
	// purchase): the wait for a connection and the read of the
	// intent. A keyed request's answer reads its record instead, within its
	// route's StoreTimeout. Past the bound the outcome is unknown. As the
	// durable idempotency store's StoreTimeout, 5 s: what a busy pool takes
	// to hand out a connection. Non-positive reads nothing, so the outcome
	// is unknown.
	LostCommitReadTimeout time.Duration
}

// A new instance on every call.
func defaultGammaIssueSettings() *gammaIssueSettings {
	return &gammaIssueSettings{
		LostCommitReadTimeout: 5 * time.Second,
	}
}

// gammaStartPurchase applies the checks every purchase intent shares, after
// the endpoint's own and its rate limit, to the caller's network: the deposit
// hotkey (for a coldkey, one it can mint into); minting, which a deposit that
// cannot already pay needs; the open purchase of the same item and delivery
// account, from the same hotkey, which is handed out again rather than a
// second intent the deposit would also pay; for a plan, the Gamma plan charges of
// the network in flight, which a new purchase waits for; and the open purchases'
// limit. The start, to issue, or the refusal.
func gammaStartPurchase(clientSession *session.ClientSession, view *gammaView, purchase *gammaPurchase) (*gammaPurchaseStart, *GammaPaymentIntentResult) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	hotkey, err := gammaPickDepositHotkey(clientSession, view.settings, networkId, purchase.coldkey)
	if err != nil {
		if err == errGammaNoFreeHotkey {
			return nil, gammaIntentError(GammaErrorCodeDepositColdkeyMismatch, "Every deposit hotkey of this account belongs to another coldkey.")
		}
		glog.Errorf("[gamma]could not assign a deposit hotkey: %s\n", err)
		return nil, gammaIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}

	now := gammaNow()
	amount := model.UsdToNanoCents(purchase.priceUsd)
	// with minting unavailable, only a deposit that already covers the price
	// can pay
	if view.mint != gammaReady && (hotkey.DepositSpendable == nil || *hotkey.DepositSpendable < amount) {
		result := gammaIntentError(PurchaseErrorCodeAssetUnavailable, gammaMintUnavailableMessage(view.mint))
		result.MintUnavailableReason = view.mint
		return nil, result
	}

	var open *model.GammaPaymentIntent
	var passedOver *model.GammaPaymentIntent
	if purchase.delivery == model.CryptoDeliveryAccount {
		open = model.GetOpenGammaPaymentIntentForReuse(ctx, networkId, hotkey.Hotkey, purchase.item, purchase.delivery, now)
	}
	var beside []server.Id
	if slices.Contains(gammaKnownPlans, purchase.item) {
		charging := model.ListChargingGammaPlanIntents(ctx, networkId, gammaKnownPlans)
		if open != nil && !gammaHandOutOpenPlan(clientSession, purchase, open, charging) {
			passedOver, open = open, nil
		} else if open == nil {
			// it may be charged from another deposit hotkey of the account
			for _, intent := range charging {
				if intent.Purpose != model.GammaPurposePurchase || intent.Item != purchase.item || !gammaHandOutOpenPlan(clientSession, purchase, intent, charging) {
					continue
				}
				if intentHotkey := model.GetGammaDepositHotkey(ctx, intent.Hotkey); intentHotkey != nil {
					open, hotkey = intent, intentHotkey
				}
			}
		}
		if open == nil {
			for _, intent := range charging {
				beside = append(beside, intent.IntentId)
			}
		}
	}
	start := &gammaPurchaseStart{
		view:       view,
		purchase:   purchase,
		hotkey:     hotkey,
		open:       open,
		passedOver: passedOver,
		beside:     beside,
		now:        now,
		settings:   defaultGammaIssueSettings(),
	}
	if open != nil {
		return start, nil
	}
	if gammaMaxOpenIntentsPerNetwork <= model.CountOpenGammaPaymentIntents(ctx, networkId, now) {
		return nil, gammaIntentError(PurchaseErrorCodeRateLimited, "Too many open Gamma payments. Pay or let one expire first.")
	}
	return start, nil
}

// gammaHandOutOpenPlan reports whether a plan purchase is the open one of the same
// plan asked for again. charging are the network's plan intents that are being
// charged. One of them may be the open one, which is handed out until a request is a
// second purchase (gammaStartedAnew); the welcome offer is sold once.
// Another one, that the open one was not made beside, ends it once it is paid, and
// one paid since has ended it: a purchase started anew is then a new one.
func gammaHandOutOpenPlan(clientSession *session.ClientSession, purchase *gammaPurchase, open *model.GammaPaymentIntent, charging []*model.GammaPaymentIntent) bool {
	ends := false
	for _, intent := range charging {
		if intent.IntentId == open.IntentId {
			return purchase.item == model.SolanaPlanYearlyOnboarding || !gammaStartedAnew(clientSession, purchase.coldkey, open)
		}
		ends = ends || !slices.Contains(open.BesideIntentIds, intent.IntentId)
	}
	_, paidSince := model.GetGammaPlanChargeState(clientSession.Ctx, open.NetworkId, gammaKnownPlans, gammaWithBeside(open), &open.CreateTime)
	return !paidSince && !(ends && gammaStartedAnew(clientSession, purchase.coldkey, open))
}

// gammaIssueStep is what a purchase does in the ReadCommitted transaction that
// records its new intent, before the intent is recorded: what the intent pays
// for, and what it replaces. It may refuse the purchase, before it writes
// anything; an error rolls the transaction back. The biller charges an intent
// from the moment it is committed, so the intent is committed only with what
// the step wrote, and never without it.
type gammaIssueStep func(tx server.PgTx, intent *model.GammaPaymentIntent) (refusal *GammaPaymentIntentResult, err error)

// gammaIssueAnswer is the route's whole answer for a purchase's result, as its
// handler answers it: a keyed request records it, as JSON, in the
// transaction that writes the purchase (gammaPurchaseStart.issue), so it must
// be exactly what the handler answers for that result.
type gammaIssueAnswer func(result *GammaPaymentIntentResult) any

// The step's writes must not outlive an intent that was not recorded.
var errGammaIntentNotRecorded = errors.New("the intent was not recorded: its network is gone")

// Runs in a purchase's recording transaction, before its insert; nil but in
// tests, which hold a copy there (gamma_purchase_reuse_race_db_test.go).
var gammaIssueBeforeInsert func()

// Runs once a purchase's recording transaction committed its new intent,
// before the answer goes back; nil but in tests, which hold a copy there, as a
// crash after the commit leaves it (money_idempotency_route_db_test.go).
var gammaIssueAfterCommit func()

// The failure of a keyed request whose key's record another copy of the
// request took over while it ran (router.IdempotencyRecordInTx): the copy
// rolls its purchase back, and the copy that holds the key answers. A server
// error, 503, which the client asks again with its key; a contention refusal,
// which server.HandleError counts rather than reports.
var errGammaIdempotencyTakenOver = server.NewContentionError(fmt.Sprintf("%d Another copy of this request holds its idempotency key. Retry shortly with the same key.", http.StatusServiceUnavailable))

// issue hands the purchase out: the open one again, with a new status token,
// or a new intent, recorded in one ReadCommitted transaction with what step,
// when set, writes (gammaIssueStep). The step's refusal is answered as it is.
// start_failed when no intent could be recorded (the network is gone, or the
// step failed).
//
// A purchase for the account holds its purchase's reuse slot while it is open
// (purchase_reuse_schema.go): one open intent per network, hotkey and item,
// which the biller charges once. In the recording transaction it looks for
// the open purchase again, frees the slot from a holder that is no longer
// handed out, and inserts; another copy of the purchase that looked at the
// same time (a resend while this copy ran, or a copy sent together with it)
// makes one of the two inserts conflict on the slot, after the other
// committed, and that copy hands the other's intent out.
//
// A keyed request's purchase has a reference derived from the request's key
// (gammaKeyedReference). A run of the request again under its key, after its
// first run committed and its record was lost, hands out the intent its first
// run recorded, paid or not; with a step (a gift order, written before this),
// the second insert conflicts and the run is refused, rolling the step back.
// Nothing is recorded twice either way.
//
// answer is the request's whole answer for the purchase's result
// (gammaIssueAnswer: the result itself for POST /pay/gamma/intent, the result
// and its order for POST /pay/gift/gamma-intent), and a keyed request records
// it in the transaction that writes the purchase (router.IdempotencyRecordInTx;
// the route's RecordsInTransaction): a new intent, or the status token of an
// intent handed out again, commits with its answer or not at all. A copy that
// ends after that commit, before its answer is recorded otherwise (its
// process crashed), leaves the answer for its repeats. Before, they were
// answered outcome unknown for the record's day, and the user's next try, a
// new operation, bought a code again, or a gift order again. A copy whose
// claim another copy took over once the claim's time ended rolls back and
// fails with errGammaIdempotencyTakenOver.
//
// A transaction whose COMMIT result is lost (the connection drops during
// COMMIT, or its reply times out) may have committed. Before, its purchase
// was answered start_failed (a handed out intent, a server error) even when
// it committed, so the user who tried again bought a second code. Whether it
// committed is read instead, from the key's record or the intent
// (lostCommitOutcome), and answered: the purchase when it committed, as
// before when it did not, and when it cannot be read, the record's outcome
// unknown (router.IdempotencyOutcomeUnknown), which the client reports as a
// failed operation that may have taken effect.
func (self *gammaPurchaseStart) issue(
	clientSession *session.ClientSession,
	step gammaIssueStep,
	answer gammaIssueAnswer,
) (*GammaPaymentIntentResult, error) {
	ctx := clientSession.Ctx
	// records result's answer as the request's in tx, or rolls tx back with
	// errGammaIdempotencyTakenOver; nothing for a request without a key's
	// claim (router.IdempotencyRecordInTx)
	recordAnswer := func(tx server.PgTx, result *GammaPaymentIntentResult) {
		body, err := json.Marshal(answer(result))
		server.Raise(err)
		if !router.IdempotencyRecordInTx(ctx, tx, http.StatusOK, body) {
			server.Raise(errGammaIdempotencyTakenOver)
		}
	}
	// Whether a transaction whose body completed and whose commit then failed
	// committed: its COMMIT result was lost (the connection dropped during
	// COMMIT, or the reply timed out), so it may have. Read on a connection of
	// its own, detached from the request's end and bounded. A keyed request's
	// answer commits with the purchase, so its record tells, read under the
	// row's lock, which waits for a transaction still committing
	// (router.IdempotencyAnswerCommitted). Otherwise the purchase tells: the
	// intent holds the status token the transaction handed out. A new intent
	// whose transaction still commits is not seen yet, and reads as not
	// committed. known is false when nothing could be read.
	lostCommitOutcome := func(intentId server.Id, tokenHash []byte) (committed bool, known bool) {
		if answerCommitted, recorded, err := router.IdempotencyAnswerCommitted(ctx); recorded {
			return answerCommitted, err == nil
		}
		if self.settings.LostCommitReadTimeout <= 0 {
			return false, false
		}
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.LostCommitReadTimeout)
		defer cancel()
		known = true
		server.HandleError(func() {
			committed = model.GammaPaymentIntentHoldsStatusToken(readCtx, intentId, tokenHash)
		}, func(err error) {
			committed, known = false, false
		})
		return
	}
	// the open intent again, with a new status token that commits with the
	// answer, which is read first: the transaction holds a connection, and the
	// token is not part of what the answer reads
	handOut := func(open *model.GammaPaymentIntent) (*GammaPaymentIntentResult, error) {
		token, tokenHash := cryptoNewStatusToken()
		result := gammaIntentResult(clientSession, self.view, open, self.hotkey, token, self.now)
		// the body completed, so a failure is the commit's
		bodyDone := false
		var handOutErr error
		server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				bodyDone = false
				model.AddGammaPaymentIntentStatusTokenInTx(tx, ctx, open.IntentId, tokenHash)
				recordAnswer(tx, result)
				bodyDone = true
			})
		}, func(err error) {
			handOutErr = err
		})
		if handOutErr != nil && bodyDone {
			committed, known := lostCommitOutcome(open.IntentId, tokenHash)
			if !known {
				glog.Errorf("[gamma]intent %s: the commit of its new status token was lost, and whether it committed could not be read: %s\n", open.IntentId, handOutErr)
				return nil, router.IdempotencyOutcomeUnknown(ctx)
			}
			if committed {
				glog.Infof("[gamma]intent %s: the commit of its new status token was lost, and it committed\n", open.IntentId)
				return result, nil
			}
		}
		if handOutErr != nil {
			return nil, handOutErr
		}
		return result, nil
	}
	if self.open != nil {
		return handOut(self.open)
	}

	purchase := self.purchase
	reference := gammaNewReference()
	keyedReference := false
	if key := providerIdempotencyKey(ctx, gammaPurchaseKeyObject); key != "" {
		reference = gammaKeyedReference(key)
		keyedReference = true
	}
	ttl := self.view.settings.IntentTtl
	if 0 < purchase.maxTtl && purchase.maxTtl < ttl {
		ttl = purchase.maxTtl
	}
	token, tokenHash := cryptoNewStatusToken()
	intent := &model.GammaPaymentIntent{
		IntentId:                 server.NewId(),
		StatusTokenHash:          tokenHash,
		NetworkId:                clientSession.ByJwt.NetworkId,
		Hotkey:                   self.hotkey.Hotkey,
		Purpose:                  model.GammaPurposePurchase,
		Reference:                reference,
		Delivery:                 purchase.delivery,
		Item:                     purchase.item,
		Tier:                     purchase.tier,
		OfferApplied:             purchase.offerApplied,
		PriceUsdNanoCents:        model.UsdToNanoCents(purchase.priceUsd),
		RegularPriceUsdNanoCents: model.UsdToNanoCents(purchase.regularUsd),
		PriceTierEvidenceJson:    purchase.priceTierEvidence,
		Email:                    purchase.email,
		CreateTime:               self.now,
		ExpiresAt:                self.now.Add(ttl),
	}
	// the open purchase passed over since another plan was paid after it is
	// never handed out again (gammaStartPurchase)
	var madeAfter *time.Time
	if self.passedOver != nil {
		madeAfter = &self.passedOver.CreateTime
	}
	intent.Reusable = purchase.delivery == model.CryptoDeliveryAccount
	intent.WaitBeside(self.beside, gammaBesideWaitLimit)
	// the new intent's answer, read before its transaction, which holds a
	// connection: what it reads (the deposit, and a plan's holds, which leave
	// the intent itself out) is not what the transaction writes
	result := gammaIntentResult(clientSession, self.view, intent, self.hotkey, token, self.now)
	created := false
	// the body recorded the intent and completed, so a failure is the commit's
	bodyDone := false
	var open *model.GammaPaymentIntent
	var refusal *GammaPaymentIntentResult
	var createErr error
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			created = false
			bodyDone = false
			open = nil
			refusal = nil
			// an earlier run of this request recorded it: handed out again, but
			// only for the same purchase, since a key sent again with another
			// request after its record was lost names the earlier one
			byReference := func() {
				open = model.GetGammaPurchaseByReferenceInTx(tx, ctx, intent.NetworkId, reference)
				if open != nil && (open.Item != intent.Item || open.Delivery != intent.Delivery) {
					open = nil
					refusal = gammaIntentError(PurchaseErrorCodeInvalidRequest, gammaKeyReusedMessage)
				}
			}
			if keyedReference && step == nil {
				if byReference(); open != nil || refusal != nil {
					return
				}
			}
			if intent.Reusable {
				// another copy of the purchase may have recorded it since this
				// one looked
				open = model.GetOpenGammaPaymentIntentForReuseInTx(tx, ctx, intent.NetworkId, intent.Hotkey, intent.Item, intent.Delivery, self.now, madeAfter)
				if open != nil {
					return
				}
				model.ReleaseStaleGammaPurchaseReuseInTx(tx, ctx, intent.NetworkId, intent.Hotkey, intent.Item, intent.Delivery, self.now, madeAfter)
			}
			if step != nil {
				stepRefusal, err := step(tx, intent)
				server.Raise(err)
				if stepRefusal != nil {
					// the step wrote nothing
					refusal = stepRefusal
					return
				}
			}
			if gammaIssueBeforeInsert != nil {
				gammaIssueBeforeInsert()
			}
			created = model.CreateGammaPaymentIntentInTx(tx, ctx, intent)
			if created {
				recordAnswer(tx, result)
				bodyDone = true
				return
			}
			if step != nil {
				server.Raise(errGammaIntentNotRecorded)
			}
			if keyedReference {
				// another run of this request recorded it first
				byReference()
			}
			if open == nil && intent.Reusable {
				// another copy of the purchase took its slot; the insert
				// waited for that copy to commit, so its intent is seen now
				open = model.GetOpenGammaPaymentIntentForReuseInTx(tx, ctx, intent.NetworkId, intent.Hotkey, intent.Item, intent.Delivery, self.now, madeAfter)
			}
		}, server.TxReadCommitted)
	}, func(err error) {
		created = false
		open = nil
		refusal = nil
		createErr = err
	})
	if errors.Is(createErr, errGammaIdempotencyTakenOver) {
		if glog.V(1) {
			glog.Infof("[gamma]a %s intent was rolled back: another copy of its request took its key over\n", intent.Item)
		}
		return nil, createErr
	}
	if createErr != nil && bodyDone {
		// the commit's result was lost: committed, the purchase was made;
		// not committed, start_failed as before; unknown, the client is told
		committed, known := lostCommitOutcome(intent.IntentId, tokenHash)
		if !known {
			glog.Errorf("[gamma]intent %s: the commit of a %s intent was lost, and whether it committed could not be read: %s\n", intent.IntentId, intent.Item, createErr)
			return nil, router.IdempotencyOutcomeUnknown(ctx)
		}
		if committed {
			glog.Infof("[gamma]intent %s: the commit of a %s intent was lost, and it committed\n", intent.IntentId, intent.Item)
			created, createErr = true, nil
		}
	}
	if open != nil {
		return handOut(open)
	}
	if refusal != nil {
		return refusal, nil
	}
	if !created {
		if createErr != nil {
			glog.Errorf("[gamma]could not record a %s intent: %s\n", intent.Item, createErr)
		} else {
			glog.Errorf("[gamma]could not record a %s intent: its network is gone\n", intent.Item)
		}
		return gammaIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage), nil
	}
	if gammaIssueAfterCommit != nil {
		gammaIssueAfterCommit()
	}
	gammaIntentsCreated.WithLabelValues(model.GammaPurposePurchase).Inc()
	glog.Infof("[gamma]intent %s: %s, delivery %s, hotkey %s\n", intent.IntentId, intent.Item, intent.Delivery, self.hotkey.Hotkey)
	return result, nil
}

func gammaMintUnavailableMessage(reason string) string {
	switch reason {
	case gammaMintPriceStale:
		return "Minting gamma is paused: the chain's TAO/USD price is more than 300 blocks old. Try again later, or pay with TAO or x402."
	case gammaMintSubnetDisabled, gammaMintDisabled:
		return "Minting SN25 gamma is not switched on yet."
	}
	return gammaUnavailableMessage
}

var errGammaNoFreeHotkey = fmt.Errorf("no deposit hotkey of the account can take this coldkey's deposit")

// gammaPickDepositHotkey is the deposit hotkey a payer mints into: the
// account's first hotkey, or with a coldkey, the first whose deposit that
// coldkey owns or can open (no deposit there, and the hotkey unassociated or
// associated with it). An account with none gets its first; one whose every
// hotkey is taken gets another. Only hotkeys of the configured deposit master
// count: one of an earlier master is never handed out again, since nothing
// here can spend from it.
func gammaPickDepositHotkey(clientSession *session.ClientSession, settings *gammaSettings, networkId server.Id, coldkey string) (*model.GammaDepositHotkey, error) {
	ctx := clientSession.Ctx
	current := 0
	for _, hotkey := range model.GetGammaDepositHotkeys(ctx, networkId) {
		if !gammaDepositHotkeyCurrent(settings, hotkey) {
			continue
		}
		current++
		if coldkey == "" {
			return hotkey, nil
		}
		depositOk := hotkey.DepositColdkey == nil || *hotkey.DepositColdkey == coldkey
		ownerOk := hotkey.HotkeyOwner == nil || *hotkey.HotkeyOwner == coldkey
		if depositOk && ownerOk {
			return hotkey, nil
		}
	}
	if gammaMaxDepositHotkeysPerNetwork <= current {
		return nil, errGammaNoFreeHotkey
	}
	return model.AllocateGammaDepositHotkey(ctx, networkId, func(index int64) (string, error) {
		_, address, err := gammaDepositHotkeyAt(settings.DepositHotkeyMaster, index)
		return address, err
	}, gammaNow())
}

func gammaIntentResult(
	clientSession *session.ClientSession,
	view *gammaView,
	intent *model.GammaPaymentIntent,
	hotkey *model.GammaDepositHotkey,
	token string,
	now time.Time,
) *GammaPaymentIntentResult {
	settings := view.settings
	plan, itemId := cryptoSplitItem(intent.Item)
	if intent.Item == model.SolanaPlanMonthly {
		plan, itemId = intent.Item, ""
	}
	amount := intent.AmountGamma()
	status := gammaStatusResult(clientSession, view, intent, now)
	remaining := amount
	if hotkey.DepositBalance != nil {
		remaining = max(0, amount-max(0, *hotkey.DepositBalance-gammaTakenBefore(clientSession.Ctx, intent)))
	}
	gammaPerTao := uint64(0)
	if view.terms != nil && view.mint == gammaReady {
		gammaPerTao = view.terms.GammaPerTao
	}
	// a mint of the remainder, at least the chain's minimum. Since runtime 493
	// a mint names no spender (bittensor 11.3.5 and later): the deposit's
	// hotkey, which we hold, spends it at our service.
	mintUnits := max(remaining, gammaMinMintUnits)
	indicative := gammaIndicativeTao(mintUnits, gammaPerTao)
	amountArg := indicative
	if amountArg == "" {
		amountArg = "<TAO>"
	}
	command := fmt.Sprintf(
		"btcli tx mint-gamma --netuid %d --hotkey %s --amount-tao %s",
		settings.Netuid, hotkey.Hotkey, amountArg,
	)
	// a new deposit opens with its daily spend cap, so it never runs without
	// one; a mint into an existing deposit keeps that deposit's cap (naming
	// another fails the mint: GammaDepositDailySpendCapMismatch)
	mintDailyCap := ""
	if hotkey.DepositColdkey == nil {
		mintDailyCap = gammaFormatUnits(gammaDailyCapFor(amount))
		command += " --daily-spend-cap-gamma " + mintDailyCap
	}
	expiresAt := intent.PayableUntil(now)
	result := &GammaPaymentIntentResult{
		IntentId:             intent.IntentId.String(),
		StatusToken:          token,
		Plan:                 plan,
		ItemId:               itemId,
		Delivery:             intent.Delivery,
		Tier:                 intent.Tier,
		OfferApplied:         intent.OfferApplied,
		PriceUsd:             model.NanoCentsToUsd(intent.PriceUsdNanoCents),
		RegularPriceUsd:      model.NanoCentsToUsd(intent.RegularPriceUsdNanoCents),
		AmountGamma:          gammaFormatUnits(amount),
		Reference:            gammaHex(intent.Reference),
		Netuid:               settings.Netuid,
		DepositHotkey:        hotkey.Hotkey,
		ServiceHotkey:        settings.ServiceAddress,
		MinDailyCapGamma:     gammaFormatUnits(amount),
		AutoMinDailyCapGamma: gammaFormatUnits(max(amount, gammaMaxSpend())),
		MintDailyCapGamma:    mintDailyCap,
		MinMintGamma:         gammaFormatUnits(gammaMinMintUnits),
		IndicativeTao:        indicative,
		MintAvailable:        view.mint == gammaReady,
		MintDryRunCommand:    command + " --dry-run",
		MintCommand:          command + " -w <your_coldkey>",
		Disclaimer:           GammaDisclaimer,
		AutomaticNotice:      GammaAutomaticNotice,
		ExpiresAt:            &expiresAt,
		Status:               status,
	}
	if !result.MintAvailable {
		result.MintUnavailableReason = view.mint
	}
	return result
}

// ----- status -----

type GammaPaymentStatusArgs struct {
	IntentId    string `json:"intent_id"`
	StatusToken string `json:"status_token"`
}

type GammaPaymentStatusResult struct {
	IntentId      string `json:"intent_id"`
	Purpose       string `json:"purpose"`
	Plan          string `json:"plan"`
	ItemId        string `json:"item_id"`
	Delivery      string `json:"delivery"`
	Status        string `json:"status"`
	ReviewReason  string `json:"review_reason"`
	AmountGamma   string `json:"amount_gamma"`
	Reference     string `json:"reference"`
	DepositHotkey string `json:"deposit_hotkey"`
	// as the biller last saw the deposit; "" when there is none
	DepositBalanceGamma string `json:"deposit_balance_gamma"`
	SpendableGamma      string `json:"spendable_gamma"`
	RemainingGamma      string `json:"remaining_gamma"`
	// "" with no cap
	DailyCapGamma    string     `json:"daily_cap_gamma"`
	MinDailyCapGamma string     `json:"min_daily_cap_gamma"`
	ObservedBlock    *int64     `json:"observed_block"`
	SpentBlock       *int64     `json:"spent_block"`
	ExpiresAt        *time.Time `json:"expires_at"`
	CreditedAt       *time.Time `json:"credited_at"`
	BalanceCode      string     `json:"balance_code"`
	// stray plain TAO seen at the deposit hotkey (a mistake we can return)
	StrayTaoRao int64               `json:"stray_tao_rao"`
	Error       *CryptoPaymentError `json:"error,omitempty"`
}

// The status words, as /pay/crypto/status uses them.
const (
	gammaStatusUnknown    = "unknown"
	gammaStatusPending    = "pending"
	gammaStatusSeen       = "seen"
	gammaStatusConfirming = "confirming"
	gammaStatusPaid       = "paid"
	gammaStatusExpired    = "expired"
	gammaStatusReview     = "review"
)

// GammaPaymentStatus answers POST /pay/gamma/status.
func GammaPaymentStatus(args *GammaPaymentStatusArgs, clientSession *session.ClientSession) (*GammaPaymentStatusResult, error) {
	if !payDataLookupLimiter.allow(clientSession) {
		return nil, errors.New("429 Too many status checks from this address. Try again in a minute.")
	}
	unknown := &GammaPaymentStatusResult{IntentId: args.IntentId, Status: gammaStatusUnknown}
	intentId, err := server.ParseId(strings.TrimSpace(args.IntentId))
	if err != nil {
		return unknown, nil
	}
	tokenHash, ok := cryptoStatusTokenHash(args.StatusToken)
	if !ok {
		return unknown, nil
	}
	intent := model.GetGammaPaymentIntent(clientSession.Ctx, intentId)
	if intent == nil || !intent.MatchesStatusToken(tokenHash) {
		return unknown, nil
	}
	return gammaStatusResult(clientSession, gammaLoadView(clientSession), intent, gammaNow()), nil
}

func gammaStatusResult(clientSession *session.ClientSession, view *gammaView, intent *model.GammaPaymentIntent, now time.Time) *GammaPaymentStatusResult {
	ctx := clientSession.Ctx
	plan, itemId := cryptoSplitItem(intent.Item)
	if intent.Item == model.SolanaPlanMonthly {
		plan, itemId = intent.Item, ""
	}
	amount := intent.AmountGamma()
	expiresAt := intent.PayableUntil(now)
	result := &GammaPaymentStatusResult{
		IntentId:         intent.IntentId.String(),
		Purpose:          intent.Purpose,
		Plan:             plan,
		ItemId:           itemId,
		Delivery:         intent.Delivery,
		AmountGamma:      gammaFormatUnits(amount),
		Reference:        gammaHex(intent.Reference),
		DepositHotkey:    intent.Hotkey,
		MinDailyCapGamma: gammaFormatUnits(amount),
		ExpiresAt:        &expiresAt,
		CreditedAt:       intent.CreditedAt,
	}
	hotkey := model.GetGammaDepositHotkey(ctx, intent.Hotkey)
	balance := int64(-1)
	spendable := int64(-1)
	if hotkey != nil {
		result.ObservedBlock = hotkey.ObservedBlock
		result.StrayTaoRao = hotkey.StrayTaoRao
		if hotkey.DepositBalance != nil {
			balance = *hotkey.DepositBalance
			result.DepositBalanceGamma = gammaFormatUnits(balance)
		}
		if hotkey.DepositSpendable != nil {
			spendable = *hotkey.DepositSpendable
			result.SpendableGamma = gammaFormatUnits(spendable)
		}
		if hotkey.DepositDailyCap != nil {
			result.DailyCapGamma = gammaFormatUnits(*hotkey.DepositDailyCap)
		}
	}
	if before := gammaTakenBefore(ctx, intent); 0 < before {
		if 0 <= balance {
			balance = max(0, balance-before)
		}
		if 0 <= spendable {
			spendable = max(0, spendable-before)
		}
	}
	if 0 <= balance {
		result.RemainingGamma = gammaFormatUnits(max(0, amount-balance))
	} else {
		result.RemainingGamma = gammaFormatUnits(amount)
	}
	charge := model.GetGammaChargeForIntent(ctx, intent.IntentId)
	if charge != nil && charge.State == model.GammaChargeSpent {
		result.SpentBlock = charge.BlockNumber
	}

	switch {
	case intent.CreditedAt != nil:
		result.Status = gammaStatusPaid
		if intent.BalanceCodeId != nil {
			result.BalanceCode = model.GetBalanceCodeSecretInConn(nil, ctx, *intent.BalanceCodeId)
		}
		return result
	case intent.VoidedAt != nil:
		result.Status, result.ReviewReason = gammaStatusReview, "voided"
		return result
	case charge != nil && charge.State == model.GammaChargeSpent:
		result.Status = gammaStatusConfirming
		if gammaMaxCreditFailures <= intent.CreditFailureCount {
			result.Status, result.ReviewReason = gammaStatusReview, "credit_failed"
		}
		return result
	case charge != nil && charge.State == model.GammaChargePending:
		result.Status = gammaStatusConfirming
		return result
	}
	if !intent.ExpiresAt.After(now) {
		result.Status = gammaStatusExpired
		result.Error = &CryptoPaymentError{Code: PurchaseErrorCodeQuoteExpired, Message: "The payment expired before the deposit could pay it."}
		if intent.Waiting() {
			result.Error = &CryptoPaymentError{Code: GammaErrorCodePaymentInProgress, Message: gammaBesideWaitEndedMessage}
		}
		return result
	}
	if hold := gammaPlanHold(ctx, intent, now); hold != "" {
		// covered: the biller does not charge it while another Pro
		// subscription or another Gamma plan pays for the same days
		// (gamma_auto.go)
		result.Status = gammaStatusSeen
		if balance < 0 {
			result.Status = gammaStatusPending
		}
		result.Error = &CryptoPaymentError{Code: PurchaseErrorCodeAlreadySubscribed, Message: hold}
		return result
	}
	if charge != nil && (charge.State == model.GammaChargeSkipped || charge.State == model.GammaChargeFailed) {
		result.Status = gammaStatusSeen
		if balance < 0 {
			result.Status = gammaStatusPending
		}
		result.Error = gammaSkipError(charge.SkipReason, amount)
		return result
	}
	switch {
	case hotkey == nil || balance <= 0:
		result.Status = gammaStatusPending
	case balance < amount:
		result.Status = gammaStatusSeen
	case hotkey.DepositDailyCap != nil && *hotkey.DepositDailyCap < amount:
		result.Status = gammaStatusSeen
		result.Error = &CryptoPaymentError{Code: GammaErrorCodeDailyCapTooLow, Message: fmt.Sprintf("The deposit's daily spend cap is below the price. Raise it to at least %s gamma.", gammaFormatUnits(amount))}
	case spendable < amount:
		// the cap refills; the charge goes when it allows the price. A
		// changed cap keeps what it allows now (gamma.rs
		// do_set_gamma_deposit_daily_spend_cap), so a higher cap only
		// refills faster; a removed cap allows the whole balance.
		result.Status = gammaStatusSeen
		if hotkey.DepositDailyCap != nil {
			wait := gammaCapRefillWait(*hotkey.DepositDailyCap, spendable, amount)
			result.Error = &CryptoPaymentError{Code: GammaErrorCodeDailyCapExceeded, Message: fmt.Sprintf(
				"The deposit's daily spend cap allows %s gamma now and refills over a day, so this payment goes through in %s, on its own. To pay sooner, raise the cap, which refills faster, or remove it.",
				gammaFormatUnits(max(spendable, 0)), gammaWaitText(wait),
			)}
		}
	default:
		// covered: the next biller run charges it
		result.Status = gammaStatusConfirming
	}
	return result
}

// gammaTakenBefore is what the purchases a waiting one was made beside still take
// from its deposit: gamma it can't be paid with. Zero for one that doesn't wait.
func gammaTakenBefore(ctx context.Context, intent *model.GammaPaymentIntent) int64 {
	if !intent.Waiting() {
		return 0
	}
	return model.SumPendingGammaCharges(ctx)[intent.Hotkey]
}

// gammaSkipError is a skipped charge's error: why the deposit could not pay
// when we went to spend (nothing was sent), and what to change.
func gammaSkipError(reason string, amount int64) *CryptoPaymentError {
	switch reason {
	case GammaErrorCodeInsufficientGamma:
		return &CryptoPaymentError{Code: reason, Message: "The deposit held less gamma than the price when we went to spend. Mint more; we try again once the deposit changes."}
	case GammaErrorCodeDailyCapExceeded:
		return &CryptoPaymentError{Code: reason, Message: fmt.Sprintf("The deposit's daily spend cap did not allow the price. Raise it to at least %s gamma.", gammaFormatUnits(amount))}
	case GammaErrorCodeDailyCapTooLow:
		return &CryptoPaymentError{Code: reason, Message: fmt.Sprintf("The deposit's daily spend cap is below the price. Raise it to at least %s gamma.", gammaFormatUnits(amount))}
	case GammaErrorCodeNoDeposit:
		return &CryptoPaymentError{Code: reason, Message: "There was no deposit at the hotkey when we went to spend."}
	}
	return &CryptoPaymentError{Code: GammaErrorCodeInvalidAmount, Message: "The spend did not go through; we try again once the deposit changes."}
}

// ----- settings -----

type GammaSettingsArgs struct {
	AutoRenew   *bool   `json:"auto_renew,omitempty"`
	AutoTopup   *bool   `json:"auto_topup,omitempty"`
	TopupItemId *string `json:"topup_item_id,omitempty"`
	// decimal gamma; "0" or "" removes the limit
	MonthlyLimitGamma *string `json:"monthly_limit_gamma,omitempty"`
}

type GammaSettingsResult struct {
	AutoRenew   bool   `json:"auto_renew"`
	AutoTopup   bool   `json:"auto_topup"`
	TopupItemId string `json:"topup_item_id"`
	// "" with no limit
	MonthlyLimitGamma string `json:"monthly_limit_gamma"`
	MonthSpentGamma   string `json:"month_spent_gamma"`
	// the plan a renewal or a seat upgrade buys; "" before a plan was paid
	RenewPlan string `json:"renew_plan"`
	// the deposit hotkey automatic charges draw from; "" before a payment
	DepositHotkey  string   `json:"deposit_hotkey"`
	DepositHotkeys []string `json:"deposit_hotkeys"`
	// the automatic charges whose switch is off that were already being
	// charged when it was turned off: a payment already sent to the chain
	// cannot be recalled, so each can still be charged this once; empty when
	// there is none
	Charging []*GammaSettingsCharge `json:"charging"`
	// Charging in a sentence; "" when it is empty
	Notice string              `json:"notice,omitempty"`
	Error  *CryptoPaymentError `json:"error,omitempty"`
}

// GammaSettingsCharge is an automatic charge already being made when its
// switch was turned off (model.GammaAutomaticChargeInFlight).
type GammaSettingsCharge struct {
	IntentId string `json:"intent_id"`
	// renew, topup or seat
	Purpose     string `json:"purpose"`
	Plan        string `json:"plan"`
	ItemId      string `json:"item_id"`
	AmountGamma string `json:"amount_gamma"`
	// confirming: its spend was sent, or landed and is being credited
	Status string `json:"status"`
}

// GetGammaSettings answers GET /pay/gamma/settings.
func GetGammaSettings(clientSession *session.ClientSession) (*GammaSettingsResult, error) {
	return gammaSettingsResult(clientSession, model.GetGammaSwitchedOffChargesInFlight(clientSession.Ctx, clientSession.ByJwt.NetworkId)), nil
}

// SetGammaSettings answers POST /pay/gamma/settings. A switch turned off
// (auto_renew: the renewal and the upgrade at the client limit; auto_topup:
// the data top-up and that upgrade) cancels the open charges it governs that
// are not yet sent: the biller voids them in its own step, and no spend batch
// takes them meanwhile. One already sent to the chain cannot be recalled, and
// voiding it would leave a payment that lands uncredited, so the switch is
// still turned off and the answer lists that charge (charging) and says
// plainly that it can still be charged this once (notice). Refusing instead
// would spare the customer nothing, since the charge lands either way, and
// would leave the switch on for the charges after it.
func SetGammaSettings(args *GammaSettingsArgs, clientSession *session.ClientSession) (*GammaSettingsResult, error) {
	settings := &model.GammaAccountSettings{AutoRenew: args.AutoRenew, AutoTopup: args.AutoTopup}
	if args.TopupItemId != nil {
		item := strings.TrimSpace(*args.TopupItemId)
		if !slices.Contains(gammaTopupItems(), item) {
			return &GammaSettingsResult{Error: &CryptoPaymentError{Code: PurchaseErrorCodeItemUnavailable, Message: gammaTopupItemMessage()}}, nil
		}
		settings.TopupItem = &item
	}
	if args.MonthlyLimitGamma != nil {
		units, ok := gammaParseUnits(*args.MonthlyLimitGamma)
		if !ok {
			return &GammaSettingsResult{Error: &CryptoPaymentError{Code: PurchaseErrorCodeInvalidRequest, Message: "The monthly limit is a decimal amount of gamma, or \"0\" for none."}}, nil
		}
		settings.MonthlyLimit = &units
	}
	// what was already being charged, read under the account's row lock: a
	// spend batch made after this sees the switch off
	inFlight := model.SetGammaAccountSettings(clientSession.Ctx, clientSession.ByJwt.NetworkId, settings, gammaNow())
	if settings.AutoRenew != nil {
		otherPlanRenewalChanged(clientSession.Ctx, clientSession.ByJwt.NetworkId, model.SubscriptionMarketGamma, "", *settings.AutoRenew)
	}
	return gammaSettingsResult(clientSession, inFlight), nil
}

func gammaSettingsResult(clientSession *session.ClientSession, inFlight []*model.GammaAutomaticChargeInFlight) *GammaSettingsResult {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	result := &GammaSettingsResult{
		AutoRenew:      true,
		AutoTopup:      true,
		TopupItemId:    StripeItemData1Tib,
		DepositHotkeys: []string{},
		Charging:       []*GammaSettingsCharge{},
	}
	for _, charge := range inFlight {
		plan, itemId := cryptoSplitItem(charge.Item)
		if charge.Item == model.SolanaPlanMonthly {
			plan, itemId = charge.Item, ""
		}
		result.Charging = append(result.Charging, &GammaSettingsCharge{
			IntentId:    charge.IntentId.String(),
			Purpose:     charge.Purpose,
			Plan:        plan,
			ItemId:      itemId,
			AmountGamma: gammaFormatUnits(charge.Amount),
			Status:      gammaStatusConfirming,
		})
	}
	result.Notice = gammaSettingsChargingNotice(inFlight)
	for _, hotkey := range model.GetGammaDepositHotkeys(ctx, networkId) {
		result.DepositHotkeys = append(result.DepositHotkeys, hotkey.Hotkey)
	}
	now := gammaNow()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	result.MonthSpentGamma = gammaFormatUnits(model.SumGammaAutomaticSpend(ctx, networkId, monthStart))
	account := model.GetGammaAccount(ctx, networkId)
	if account == nil {
		return result
	}
	result.AutoRenew = account.AutoRenew
	result.AutoTopup = account.AutoTopup
	result.TopupItemId = account.TopupItem
	if account.MonthlyLimit != nil {
		result.MonthlyLimitGamma = gammaFormatUnits(*account.MonthlyLimit)
	}
	result.RenewPlan = account.RenewPlan
	result.DepositHotkey = account.Hotkey
	return result
}

// gammaSettingsChargingNotice says, in plain words, which automatic charges
// were already being made when their switch was turned off, and that each can
// still be charged this once; "" when there is none.
func gammaSettingsChargingNotice(inFlight []*model.GammaAutomaticChargeInFlight) string {
	descriptions := []string{}
	for _, charge := range inFlight {
		what := fmt.Sprintf("(%s, %s gamma)", gammaItemDescription(charge.Item), gammaFormatUnits(charge.Amount))
		switch charge.Purpose {
		case model.GammaPurposeRenew:
			descriptions = append(descriptions, "the renewal of your plan "+what)
		case model.GammaPurposeSeat:
			descriptions = append(descriptions, "the upgrade to Pro at your client limit "+what)
		case model.GammaPurposeTopup:
			descriptions = append(descriptions, "the data top-up "+what)
		default:
			descriptions = append(descriptions, "an automatic charge "+what)
		}
	}
	switch len(descriptions) {
	case 0:
		return ""
	case 1:
		text := descriptions[0]
		return strings.ToUpper(text[:1]) + text[1:] + " was already being charged when you turned this off. A payment already sent to the chain can't be recalled, so it can still be charged this once, but none after it while the switch is off."
	}
	list := strings.Join(descriptions[:len(descriptions)-1], ", ") + " and " + descriptions[len(descriptions)-1]
	return "These automatic charges were already being made when you turned them off: " + list + ". A payment already sent to the chain can't be recalled, so each can still be charged this once, but none after it while its switch is off."
}

// gammaParseUnits parses a decimal amount of gamma into units (at most 9
// decimals). "" is 0.
func gammaParseUnits(text string) (int64, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, true
	}
	value, ok := new(big.Rat).SetString(text)
	if !ok || value.Sign() < 0 {
		return 0, false
	}
	value.Mul(value, big.NewRat(gammaUnitsPerGamma, 1))
	if !value.IsInt() || !value.Num().IsInt64() {
		return 0, false
	}
	return value.Num().Int64(), true
}

// gammaSS58 is a public key's SS58 address (prefix 42).
func gammaSS58(publicKey [32]byte) string {
	return subkey.SS58Encode(publicKey[:], model.BittensorSS58Prefix)
}
