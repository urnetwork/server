// `sidecarctl compute payout record <env> <provider> --method=card|tao|usdc --usd=<x> --ref=<reference> --by=<operator>
// --reason=<text> [--paid-at=<RFC 3339 time>] [--credited [--credited-usd=<x>]]` (GAMMA-M12-12; DESIGN-COMPUTE §10.4,
// §10.10, §14.10 as the owner's QD-1637 amends them): records a payment the operator made to a prepaid provider when
// the balance check paged (GAMMA-M12-10), by card on the provider's dashboard, which no API drives, or in TAO or USDC to
// the provider's payment address, as one compute_payout row (GAMMA-M12-01) naming the provider, the method, the
// dollars, the payment's reference, the operator and the reason. Run again with --credited once the provider's
// balance shows the payment, it marks the same row credited, with the dollars the provider credited (--credited-usd,
// the paid dollars where it is not given; a TAO payment's provider prices it at its own TAO price).
//
// A gamma payment is recorded by its top-up (GAMMA-M12-07), never here. `<env> <provider> --method=gamma
// --ref=<the spend's extrinsic hash> --credited [--credited-usd=<x>]` marks one credited once the provider's balance
// shows the spend, at 0 dollars where the provider never credited it and the operator gave it up.
//
// It refuses before it writes anything: a gamma payment no top-up recorded; a payment by another method to a provider
// compute_gamma.yml does not list as a prepaid account; an env without the file; a payment paid in the future; and an
// env other than the one WARP_ENV names, or a binary that does not link MG-C2. A payment recorded again under the same
// provider, method and reference writes nothing and says so, and one recorded again with other dollars is refused. It
// never writes a credit the operator did not ask for, and no command holds, asks for or prints a key.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
)

const computePayoutRecordWords = "compute payout record"

// Registers the command under its words.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   computePayoutRecordWords,
		usage:   "<env> <provider> --method=card|tao|usdc --usd=<dollars> --ref=<reference> --by=<operator> --reason=<text> [--paid-at=<RFC 3339 time>] [--credited [--credited-usd=<dollars>]] | <env> <provider> --method=gamma --ref=<spend> --credited [--credited-usd=<dollars>]",
		summary: "Record a payment made to a prepaid compute provider in the env WARP_ENV names, and mark it credited once the provider's balance shows it.",
		run: func(args []string, out io.Writer) error {
			return sidecarctlServerCall(func() error {
				return runComputePayoutRecord(args, defaultComputePayoutRecordSettings(), out)
			})
		},
	})
}

// What the command runs with; a test replaces the env and the clock.
type computePayoutRecordSettings struct {
	// one insert, a read back and a credit, well under a second on a healthy env, with room for a pool's first connect
	timeout  time.Duration
	treasury *computeservice.GammaTreasurySettings
	now      func() time.Time
	// the env's store and its compute_gamma.yml, nil where the env has none
	openEnv func(ctx context.Context, env string, settings *computeservice.GammaTreasurySettings) (operator.Env, *computeservice.GammaTreasuryConfig, error)
}

// The defaults, against the env as server reaches it.
func defaultComputePayoutRecordSettings() *computePayoutRecordSettings {
	return &computePayoutRecordSettings{
		timeout:  30 * time.Second,
		treasury: computeservice.DefaultGammaTreasurySettings(),
		now:      time.Now,
		openEnv:  openServerComputePayoutEnv,
	}
}

// The env WARP_ENV names, which must be env, with MG-C2 linked, and its compute_gamma.yml, nil where it has none.
func openServerComputePayoutEnv(ctx context.Context, envName string, settings *computeservice.GammaTreasurySettings) (operator.Env, *computeservice.GammaTreasuryConfig, error) {
	processEnv, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, nil, err
	}
	if processEnv != envName {
		return nil, nil, fmt.Errorf("this process runs as WARP_ENV=%s and was asked for %s", processEnv, envName)
	}
	if !server.SidecarMgC2Linked() {
		return nil, nil, errors.New("this binary does not link MG-C2, which holds compute_payout")
	}
	config, err := readServerGammaTreasuryConfig(settings)
	if err != nil {
		return nil, nil, err
	}
	env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
	if err != nil {
		return nil, nil, err
	}
	return env, config, nil
}

// The env's compute_gamma.yml, parsed, or nil where the env has none.
func readServerGammaTreasuryConfig(settings *computeservice.GammaTreasurySettings) (*computeservice.GammaTreasuryConfig, error) {
	resource, err := server.Config.SimpleResource(computeservice.GammaTreasuryConfigFileName)
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return nil, nil
		}
		return nil, err
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	return computeservice.ParseGammaTreasuryConfig(data, settings)
}

// One record, as the command line gives it.
type computePayoutRecordLine struct {
	env             string
	provider        computeservice.ComputeProviderId
	code            computeservice.ComputeProviderCode
	method          model.ComputePaymentMethod
	amountNanoUsd   int64
	reference       string
	by              string
	reason          string
	paidTime        *time.Time
	credited        bool
	creditedNanoUsd *int64
}

// Parses args, refusing a usage error before anything is opened.
func parseComputePayoutRecordLine(args []string) (*computePayoutRecordLine, error) {
	flags := flag.NewFlagSet(computePayoutRecordWords, flag.ContinueOnError)
	methodWord := flags.String("method", "", "")
	usd := flags.String("usd", "", "")
	reference := flags.String("ref", "", "")
	by := flags.String("by", "", "")
	reason := flags.String("reason", "", "")
	paidAt := flags.String("paid-at", "", "")
	credited := flags.Bool("credited", false, "")
	creditedUsd := flags.String("credited-usd", "", "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return nil, err
	}
	env, provider, err := computeProviderPositionals(positionals, 2)
	if err != nil {
		return nil, err
	}
	line := &computePayoutRecordLine{env: env, provider: provider, reference: *reference, by: *by, reason: *reason, credited: *credited}
	kind, _ := computeservice.ComputeProviderKindOf(provider)
	code, coded := computeservice.ComputeProviderCodeOf(provider)
	if !coded || kind == computeservice.ComputeProviderKindSearch || provider == computeservice.ComputeProviderIdReference {
		return nil, sidecarctlUsageErrorf("%s is paid by no treasury account", provider)
	}
	line.code = code
	method, known := model.ParseComputePaymentMethod(*methodWord)
	switch {
	case !known:
		return nil, sidecarctlUsageErrorf("--method is card, tao, usdc or, to mark a top-up's spend credited, gamma")
	case method == model.ComputePaymentMethodGamma && (!*credited || *usd != "" || *by != "" || *reason != "" || *paidAt != ""):
		return nil, sidecarctlUsageErrorf("gamma's payments are recorded by its top-up (sidecarctl compute treasury topup), never by hand: --method=gamma takes --ref, --credited and --credited-usd alone")
	}
	line.method = method
	required := map[string]string{"--ref": *reference}
	if method != model.ComputePaymentMethodGamma {
		required["--by"], required["--reason"] = *by, *reason
		if line.amountNanoUsd, err = parseComputeLedgerUsd(*usd); err != nil {
			return nil, sidecarctlUsageErrorf("--usd: %v", err)
		}
		if line.amountNanoUsd <= 0 {
			return nil, sidecarctlUsageErrorf("--usd: a payment pays more than nothing")
		}
	}
	for name, given := range required {
		if strings.TrimSpace(given) == "" {
			return nil, sidecarctlUsageErrorf("%s is required", name)
		}
	}
	if *paidAt != "" {
		paidTime, err := time.Parse(time.RFC3339, *paidAt)
		if err != nil {
			return nil, sidecarctlUsageErrorf("--paid-at is an RFC 3339 time, such as 2026-12-15T14:00:00Z")
		}
		paidTime = paidTime.UTC()
		line.paidTime = &paidTime
	}
	if *creditedUsd != "" {
		if !*credited {
			return nil, sidecarctlUsageErrorf("--credited-usd goes with --credited")
		}
		creditedNanoUsd, err := parseComputeLedgerUsd(*creditedUsd)
		if err != nil {
			return nil, sidecarctlUsageErrorf("--credited-usd: %v", err)
		}
		line.creditedNanoUsd = &creditedNanoUsd
	}
	return line, nil
}

// Parses args and records the payment in the env, printing what it wrote.
func runComputePayoutRecord(args []string, settings *computePayoutRecordSettings, out io.Writer) error {
	line, err := parseComputePayoutRecordLine(args)
	if err != nil {
		return err
	}
	now := settings.now().UTC()
	paidTime := now
	if line.paidTime != nil {
		if now.Before(*line.paidTime) {
			return sidecarctlUsageErrorf("--paid-at is in the future; a payment is recorded once it is made")
		}
		paidTime = *line.paidTime
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	env, config, err := settings.openEnv(ctx, line.env, settings.treasury)
	if err != nil {
		return err
	}
	if config == nil {
		return fmt.Errorf("%s has no %s, so no provider there takes a recorded payment; nothing was written", line.env, computeservice.GammaTreasuryConfigFileName)
	}
	if line.method == model.ComputePaymentMethodGamma {
		payment, err := model.ComputePaymentByReference(env, ctx, int16(line.code), line.method, line.reference)
		if err != nil {
			return fmt.Errorf("read the top-up's payment: %w", err)
		}
		if payment == nil {
			return fmt.Errorf("no top-up recorded a gamma payment to %s under %+q; nothing was written", line.provider, line.reference)
		}
		fmt.Fprintf(out, "Payment %s, gamma to %s in %s, $%s, paid %s\n", payment.PaymentId, line.provider, line.env,
			computePayoutStatusUsd(payment.AmountNanoUsd), payment.PaidTime.UTC().Format(time.RFC3339Nano))
		return creditComputePayout(ctx, env, line, payment, now, out)
	}
	if listed := config.Provider(line.provider); listed == nil || listed.Method != computeservice.ComputeProviderPaymentApiKey {
		return fmt.Errorf("%s lists no prepaid account at %s, so no payment to it is recorded by hand; nothing was written", computeservice.GammaTreasuryConfigFileName, line.provider)
	}

	payment := &model.ComputePayment{
		PaymentId:     sidecar.NewId(),
		Provider:      int16(line.code),
		Method:        line.method,
		AmountNanoUsd: line.amountNanoUsd,
		Reference:     line.reference,
		RecordedBy:    line.by,
		Reason:        line.reason,
		PaidTime:      paidTime,
		RecordTime:    now,
	}
	inserted, err := model.ComputePaymentInsert(env, ctx, payment, settings.treasury.RecordTextMaxByteCount)
	if err != nil {
		return fmt.Errorf("record the payment: %w", err)
	}
	if !inserted {
		standing, err := model.ComputePaymentByReference(env, ctx, int16(line.code), line.method, line.reference)
		if err != nil {
			return fmt.Errorf("read the payment recorded before: %w", err)
		}
		if standing == nil {
			return errors.New("the payment was neither written nor found under its reference; nothing was written")
		}
		if standing.AmountNanoUsd != line.amountNanoUsd {
			return fmt.Errorf("%s's %s payment %+q is recorded already for $%s, not $%s; nothing was written",
				line.provider, line.method, line.reference, computePayoutStatusUsd(standing.AmountNanoUsd), computePayoutStatusUsd(line.amountNanoUsd))
		}
		payment = standing
	}
	if inserted {
		fmt.Fprintf(out, "Recorded payment %s in %s\n", payment.PaymentId, line.env)
	} else {
		fmt.Fprintf(out, "Payment %s was recorded already in %s; nothing new was written\n", payment.PaymentId, line.env)
	}
	fmt.Fprintf(out, "provider %s, %s, $%s, reference %+q, paid %s, by %s: %s\n", line.provider, payment.Method,
		computePayoutStatusUsd(payment.AmountNanoUsd), payment.Reference, payment.PaidTime.UTC().Format(time.RFC3339Nano),
		payment.RecordedBy, payment.Reason)

	if !line.credited {
		if payment.Credited() {
			fmt.Fprintln(out, "credited already")
		} else {
			fmt.Fprintln(out, "uncredited: run it again with --credited once the provider's balance shows it")
		}
		return nil
	}
	return creditComputePayout(ctx, env, line, payment, now, out)
}

// Marks payment credited at now for the dollars line gives, else those paid, and prints which credit stands: a payment
// keeps its first.
func creditComputePayout(ctx context.Context, env operator.Env, line *computePayoutRecordLine, payment *model.ComputePayment, now time.Time, out io.Writer) error {
	creditedNanoUsd := payment.AmountNanoUsd
	if line.creditedNanoUsd != nil {
		creditedNanoUsd = *line.creditedNanoUsd
	}
	marked, err := model.ComputePaymentCredit(env, ctx, payment.PaymentId, creditedNanoUsd, now)
	if err != nil {
		return fmt.Errorf("mark the payment credited: %w", err)
	}
	if !marked {
		standing, err := model.ComputePaymentGet(env, ctx, payment.PaymentId)
		if err != nil || standing == nil || standing.CreditedNanoUsd == nil || standing.CreditedTime == nil {
			return errors.Join(err, errors.New("the payment was neither marked credited nor found credited"))
		}
		fmt.Fprintf(out, "credited already: $%s at %s\n", computePayoutStatusUsd(*standing.CreditedNanoUsd), standing.CreditedTime.UTC().Format(time.RFC3339Nano))
		return nil
	}
	fmt.Fprintf(out, "credited: $%s at %s\n", computePayoutStatusUsd(creditedNanoUsd), now.Format(time.RFC3339Nano))
	return nil
}
