package controller

// How far a crypto payment may fall short of its invoice and still pay it in
// full (owner, December 2026: "more tolerance to crypto payments"). A wallet
// that rounds, or an exchange that takes its fee from the amount sent, leaves
// a payment a few cents short; held for an operator, its buyer waited for
// hours over pennies.
//
// The rule, for every rail whose payment names its invoice: a payment may be
// short by the larger of 1% of the price and 5 US cents, and never by more
// than 5% of the price. The last bound matters only under a dollar, where 5
// cents alone would give a small invoice away.
//
// The quote fixes the amount that is the price, so a share of the price is the
// same share of the amount: the cents are converted at the invoice's own
// locked quote, never at a later rate. Every rounding is in the buyer's favor.
//
// The callers, all of which ask this file and keep no rule of their own:
//   - an invoice's judgment (cryptoJudgeIntent): the coins received in time
//     against the amount, and a late payment's USD value against the price
//   - the reconcile's check that the receipts left of a credit still cover it
//     (cryptoReconcileOrphan)
//   - a USDC payment on Solana found by its reference, from the webhook, the
//     chain or a stored record (solanaDecidePaymentMatching,
//     solanaReconcileUnfulfilledReference)
//
// Not where the amount is what tells whose payment it is: a USDC payment
// without its reference is matched by its exact amount
// (solana_memoless_match.go), and an operator credits one by hand only at its
// quote or more (crypto_pay_operator_usdc.go). A near amount there could be
// another buyer's.
//
// Splitting a purchase to be short on each part is not worth it: the cheapest
// item sold for crypto is $3, so the most a buyer can keep is 1.7% of what
// they buy, against 1% on one invoice, and each part pays its own network fee.

import (
	"math/big"

	"github.com/urnetwork/server/v2026/model"
)

// CryptoPayShortfallConfig is the rule's three numbers (quote.shortfall in
// crypto_pay.yml). A key the file leaves out has the default, so the rule
// holds with any file, an older one that still has accept_percent included:
// that key is no longer read.
type CryptoPayShortfallConfig struct {
	// the share of the price that may be missing, percent
	Percent float64 `yaml:"percent"`
	// or this many US dollars, whichever is larger
	Usd float64 `yaml:"usd"`
	// but never more than this share of the price, percent
	MaxPercent float64 `yaml:"max_percent"`
}

// A new instance on every call.
func DefaultCryptoPayShortfallConfig() *CryptoPayShortfallConfig {
	return &CryptoPayShortfallConfig{
		Percent: 1,
		// a wallet's rounding or an exchange's fee on the smallest invoices
		Usd: 0.05,
		// 5 cents of a dollar
		MaxPercent: 5,
	}
}

// The defaults for what the file leaves out or gives a value no rule can have:
// not above 0, or a share that would give the whole invoice away.
func (self *CryptoPayShortfallConfig) normalize() {
	defaults := DefaultCryptoPayShortfallConfig()
	if !(0 < self.Percent && self.Percent < 100) {
		self.Percent = defaults.Percent
	}
	if !(0 < self.Usd) {
		self.Usd = defaults.Usd
	}
	if !(0 < self.MaxPercent && self.MaxPercent < 100) {
		self.MaxPercent = defaults.MaxPercent
	}
}

// AcceptAtomic is the least that pays an invoice of amountAtomic at a price:
// the amount less the share of the price that may be missing, rounded down. At
// least 1 for an invoice with an amount: nothing received never pays one. The
// amount is in any unit the price was quoted in (a coin's atomic unit,
// micro-USDC, nano cents).
func (self *CryptoPayShortfallConfig) AcceptAtomic(amountAtomic int64, priceNanoCents model.NanoCents) int64 {
	if amountAtomic <= 0 {
		return 0
	}
	percent := func(value float64) *big.Rat {
		share := new(big.Rat)
		// nil, and the share 0, only for a value that is not finite
		if share.SetFloat64(value) == nil {
			return new(big.Rat)
		}
		return share.Quo(share, big.NewRat(100, 1))
	}
	missing := percent(self.Percent)
	if 0 < priceNanoCents {
		if usdShare := big.NewRat(model.UsdToNanoCents(self.Usd), priceNanoCents); missing.Cmp(usdShare) < 0 {
			missing = usdShare
		}
	}
	if most := percent(self.MaxPercent); most.Cmp(missing) < 0 {
		missing = most
	}
	accept := new(big.Rat).Sub(big.NewRat(1, 1), missing)
	accept.Mul(accept, new(big.Rat).SetInt64(amountAtomic))
	// no more than the amount, which fits
	floor := new(big.Int).Quo(accept.Num(), accept.Denom())
	return max(1, floor.Int64())
}

// AcceptValueNanoCents is the least USD value that pays a price.
func (self *CryptoPayShortfallConfig) AcceptValueNanoCents(priceNanoCents model.NanoCents) model.NanoCents {
	return self.AcceptAtomic(priceNanoCents, priceNanoCents)
}

// AcceptsUsdc reports whether a USDC payment pays its quote, both in USD as the
// chain and the intent carry them, compared in exact micro-USDC.
func (self *CryptoPayShortfallConfig) AcceptsUsdc(quotedUsd float64, receivedUsd float64) bool {
	return self.AcceptAtomic(model.SolanaUsdToMicro(quotedUsd), model.UsdToNanoCents(quotedUsd)) <= model.SolanaUsdToMicro(receivedUsd)
}
