// compute payout status: what the env's compute_payout records, and the days each provider's balance lasts.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

const computePayoutStatusWords = "compute payout status"

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   computePayoutStatusWords,
		usage:   "<env>",
		summary: "List recorded provider payments, uncredited first, and days left at the last balance read in the env WARP_ENV names.",
		run: func(args []string, out io.Writer) error {
			return sidecarctlServerCall(func() error {
				return runComputePayoutStatus(args, defaultComputePayoutStatusSettings(), out)
			})
		},
	})
}

// What the command runs with. A test replaces the read and the clock.
type computePayoutStatusSettings struct {
	timeout      time.Duration
	paymentLimit int
	now          func() time.Time
	read         func(context.Context, string, time.Time, int) (*computePayoutStatus, error)
}

// The defaults, against the env as server reaches it. A caller changes its own copy.
func defaultComputePayoutStatusSettings() *computePayoutStatusSettings {
	return &computePayoutStatusSettings{
		timeout:      30 * time.Second,
		paymentLimit: 100,
		now:          time.Now,
		read:         readServerComputePayoutStatus,
	}
}

// What one read found.
type computePayoutStatus struct {
	payments   []*model.ComputePayment
	balances   map[int16]*model.ComputeProviderLedgerEntry
	forecasts  map[computeservice.ComputeProviderId]*computeservice.ComputeTreasuryForecast
	configured []computeservice.ComputeProviderId
}

// Parses args, reads the env and prints the payments and the balances.
func runComputePayoutStatus(args []string, settings *computePayoutStatusSettings, out io.Writer) error {
	flags := flag.NewFlagSet(computePayoutStatusWords, flag.ContinueOnError)
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	env, _, err := computeProviderPositionals(positionals, 1)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	status, err := settings.read(ctx, env, settings.now().UTC(), settings.paymentLimit)
	if err != nil {
		return err
	}
	return writeComputePayoutStatus(out, env, status, settings.paymentLimit)
}

// The status of the env WARP_ENV names, which must be envName.
func readServerComputePayoutStatus(ctx context.Context, envName string, now time.Time, paymentLimit int) (*computePayoutStatus, error) {
	processEnv, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, err
	}
	if processEnv != envName {
		return nil, fmt.Errorf("this process runs as WARP_ENV=%s and was asked for %s", processEnv, envName)
	}
	if !server.SidecarMgC2Linked() {
		return nil, errors.New("this binary does not link MG-C2, which holds compute_payout")
	}
	if !server.SidecarMgC1Linked() {
		return nil, errors.New("this binary does not link MG-C1, which holds the charges used in the balance forecast")
	}
	settings := computeservice.DefaultGammaTreasurySettings()
	var config *computeservice.GammaTreasuryConfig
	resource, err := server.Config.SimpleResource(computeservice.GammaTreasuryConfigFileName)
	if err == nil {
		data, err := resource.BytesE()
		if err != nil {
			return nil, err
		}
		config, err = computeservice.ParseGammaTreasuryConfig(data, settings)
		if err != nil {
			return nil, err
		}
	} else if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
		return nil, err
	}
	server.RequirePgReadOnly()
	env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
	if err != nil {
		return nil, err
	}
	return readComputePayoutStatus(ctx, env, now, paymentLimit, config, settings)
}

// The payments, one more than paymentLimit where there are more, and each provider's last observed balance and forecast.
func readComputePayoutStatus(ctx context.Context, env operator.Env, now time.Time, paymentLimit int,
	config *computeservice.GammaTreasuryConfig, settings *computeservice.GammaTreasurySettings) (*computePayoutStatus, error) {
	// An extra row tells the operator that more payments exist. The model orders the entire history before limiting it.
	payments, err := model.ComputePaymentsSince(env, ctx, time.Time{}, paymentLimit+1)
	if err != nil {
		return nil, fmt.Errorf("read recorded compute payments: %w", err)
	}
	balances, err := model.ComputeProviderLedgerLatestBalances(env, ctx)
	if err != nil {
		return nil, fmt.Errorf("read last compute provider balances: %w", err)
	}
	forecasts, err := computeservice.ComputeTreasuryForecasts(env, ctx, config, nil, now, settings)
	if err != nil {
		return nil, fmt.Errorf("read compute provider forecasts: %w", err)
	}
	status := &computePayoutStatus{payments: payments, balances: balances, forecasts: forecasts}
	if config != nil {
		status.configured = config.Providers()
	}
	return status, nil
}

// Prints the status: the payments with the uncredited ones first, then a line a provider.
func writeComputePayoutStatus(out io.Writer, env string, status *computePayoutStatus, paymentLimit int) error {
	var text strings.Builder
	providers := make(map[int16]struct{})
	for _, id := range status.configured {
		code, _ := computeservice.ComputeProviderCodeOf(id)
		providers[int16(code)] = struct{}{}
	}
	for code := range status.balances {
		providers[code] = struct{}{}
	}
	payments := status.payments
	if paymentLimit < len(payments) {
		payments = payments[:paymentLimit]
	}

	fmt.Fprintf(&text, "Recorded compute payments in %s\n", env)
	if len(payments) == 0 {
		fmt.Fprintln(&text, "No recorded payments")
	} else {
		table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "PAYMENT\tPROVIDER\tMETHOD\tPAID USD\tPAID AT (UTC)\tREFERENCE\tCREDIT\tCREDITED USD\tCREDITED AT (UTC)")
		for _, payment := range payments {
			providers[payment.Provider] = struct{}{}
			credit, creditUsd, creditTime := "uncredited", "-", "-"
			if payment.CreditedTime != nil && payment.CreditedNanoUsd != nil {
				credit = "credited"
				creditUsd = computePayoutStatusUsd(*payment.CreditedNanoUsd)
				creditTime = payment.CreditedTime.UTC().Format(time.RFC3339Nano)
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%+q\t%s\t%s\t%s\n",
				payment.PaymentId, computePayoutStatusProvider(payment.Provider), payment.Method, computePayoutStatusUsd(payment.AmountNanoUsd),
				payment.PaidTime.UTC().Format(time.RFC3339Nano), payment.Reference, credit, creditUsd, creditTime)
		}
		table.Flush()
		if len(payments) < len(status.payments) {
			fmt.Fprintf(&text, "Showing %d payments. More are recorded.\n", len(payments))
		}
	}

	fmt.Fprintln(&text, "\nProvider balances")
	if len(providers) == 0 {
		fmt.Fprintln(&text, "No provider balances recorded")
	} else {
		table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "PROVIDER\tDAYS LEFT\tLAST OBSERVED (UTC)")
		for _, code := range slices.Sorted(maps.Keys(providers)) {
			id, _ := computeservice.ComputeProviderIdOf(computeservice.ComputeProviderCode(code))
			days, observed := "unknown", "-"
			if balance := status.balances[code]; balance != nil {
				observed = balance.EntryTime.UTC().Format(time.RFC3339Nano)
				if forecast := status.forecasts[id]; forecast != nil && 0 < forecast.DailyNanoUsd {
					days = fmt.Sprintf("%.2f", float64(forecast.Lasts(balance.AmountNanoUsd))/float64(24*time.Hour))
				}
			}
			fmt.Fprintf(table, "%s\t%s\t%s\n", computePayoutStatusProvider(code), days, observed)
		}
		table.Flush()
	}
	_, err := io.WriteString(out, text.String())
	return err
}

// A provider's name, or its code where this build knows none.
func computePayoutStatusProvider(code int16) string {
	if id, ok := computeservice.ComputeProviderIdOf(computeservice.ComputeProviderCode(code)); ok {
		return string(id)
	}
	return fmt.Sprintf("provider-%d", code)
}

// Nano dollars as dollars with all nine places.
func computePayoutStatusUsd(nanoUsd int64) string {
	const scale = model.ComputeCreditNanoUsd
	return fmt.Sprintf("%d.%09d", nanoUsd/scale, nanoUsd%scale)
}
