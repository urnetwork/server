// The operator's single gamma top-up (QD-1637). All reads use the named server environment. Only an
// operator host can link a venue and signers. This binary never accepts signing keys or simulated receipts.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

const computeTopupWords = "compute treasury topup"

// The ordinary build has no venue or payment keys. It must still consult the primary before any attempt.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   computeTopupWords,
		usage:   "<env> <provider> --by=<operator> --reason=<text>",
		summary: "Top up a configured gamma provider from the operator host. Refuse on a payment stop.",
		run: func(args []string, out io.Writer) error {
			return sidecarctlServerCall(func() error {
				return runComputeTopup(args, defaultComputeTopupSettings(), out)
			})
		},
	})
}

// Reuse the operator identity and treasury configuration used by the manual payment record.
type computeTopupSettings struct {
	*computePayoutRecordSettings
	prepare computeservice.GammaPrepareStep
}

// One sitting includes the venue and chain finality waits. No automated retry.
func defaultComputeTopupSettings() *computeTopupSettings {
	settings := defaultComputePayoutRecordSettings()
	settings.timeout = 30 * time.Minute
	return &computeTopupSettings{computePayoutRecordSettings: settings}
}

// Print each completed step even on interruption. Never print signer material or any person using a model.
func runComputeTopup(args []string, settings *computeTopupSettings, out io.Writer) error {
	flags := flag.NewFlagSet(computeTopupWords, flag.ContinueOnError)
	by := flags.String("by", "", "")
	reason := flags.String("reason", "", "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	name, provider, err := computeProviderPositionals(positionals, 2)
	if err != nil {
		return err
	}
	maxBytes := settings.treasury.RecordTextMaxByteCount
	if !model.ComputeTreasuryTextValid(*by, maxBytes) || !model.ComputeTreasuryTextValid(*reason, maxBytes) {
		return sidecarctlUsageErrorf("give --by and --reason")
	}
	code, ok := computeservice.ComputeProviderCodeOf(provider)
	if !ok {
		return sidecarctlUsageErrorf("no operator account for that provider")
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	env, config, err := settings.openEnv(ctx, name, settings.treasury)
	if err != nil {
		return err
	}
	db, err := env.Db()
	if err != nil {
		return err
	}
	stop := computeservice.NewComputeChainStop(db)
	if err := computeservice.GammaCheckPayment(ctx, stop); err != nil {
		return fmt.Errorf("no step started: %w", err)
	}
	if config == nil {
		return errors.New("no compute_gamma.yml in this environment")
	}
	if _, err := config.Triple(provider); err != nil {
		return err
	}
	if settings.prepare == nil {
		return errors.New("no operator venue or signer linked, no step started")
	}
	forecasts, err := computeservice.ComputeTreasuryForecasts(env, ctx, config, computeTreasuryEnclaveRates(), settings.now(), settings.treasury)
	if err != nil {
		return err
	}
	balances, err := model.ComputeProviderLedgerLatestBalances(env, ctx)
	if err != nil {
		return err
	}
	balance := balances[int16(code)]
	if balance == nil || forecasts[provider] == nil {
		return errors.New("a recorded provider balance and forecast are required")
	}
	amount, err := forecasts[provider].TopUpNanoUsd(balance.AmountNanoUsd, settings.treasury)
	if err != nil {
		return err
	}
	if amount == 0 {
		return errors.New("provider balance already covers its target")
	}

	payment := &model.ComputePayment{
		PaymentId: sidecar.NewId(), Provider: int16(code), Method: model.ComputePaymentMethodGamma,
		RecordedBy: *by, Reason: *reason,
	}
	if _, err := fmt.Fprintf(out, "Top-up %s for %s. Signatures already made remain valid.\n", payment.PaymentId, provider); err != nil {
		return err
	}
	record := func(op *model.ComputeGammaOp) error {
		op.OpId = sidecar.NewId()
		op.OpTime = settings.now().UTC()
		op.Provider = payment.Provider
		op.PaymentId = payment.PaymentId
		if err := model.ComputeGammaOpInsert(env, ctx, op, maxBytes); err != nil {
			return err
		}
		switch op.Kind {
		case model.ComputeGammaOpBuy:
			payment.AmountNanoUsd = *op.AmountNanoUsd
			if payment.AmountNanoUsd > amount {
				return errors.New("venue exceeded the configured target")
			}
		case model.ComputeGammaOpSpend:
			payment.Reference = hex.EncodeToString(op.ExtrinsicHash)
			payment.PaidTime = op.OpTime
			payment.RecordTime = op.OpTime
			inserted, err := model.ComputePaymentInsert(env, ctx, payment, maxBytes)
			if err != nil {
				return err
			}
			if !inserted {
				return errors.New("spend reference already recorded")
			}
		}
		_, err := fmt.Fprintf(out, "%s completed and recorded\n", op.Kind)
		return err
	}
	if err := computeservice.GammaOperatorTopup(ctx, stop, config, settings.treasury, provider, amount, settings.prepare, record); err != nil {
		return err
	}
	// a payment nobody marks takes its provider out of the catalog (DESIGN-COMPUTE §10.9)
	_, err = fmt.Fprintf(out, "Once %s's balance shows it, mark it credited: sidecarctl compute payout record %s %s --method=gamma --ref=%s --credited. Uncredited for %s, it suspends %s.\n",
		provider, name, provider, payment.Reference, computeservice.DefaultComputeProviderBalanceSettings().UncreditedWait, provider)
	return err
}
