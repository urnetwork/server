//go:build sidecar_pending

// The compute treasury's first path on the env as server reaches it (GAMMA-M12-10, GAMMA-M12-12): MG-C2's
// compute_payout and compute_provider_ledger and MG-C1's compute_charge on the private test stack's Postgres, so this
// builds under sidecar_pending and runs through .stack/server-test.sh (server.DefaultTestEnv), under its WARP_ENV.
// computeservice's hourly balance check reads a prepaid account through a scripted adapter and writes its balance row
// once an occurrence; `sidecarctl compute payout record` records the operator's payment and marks it credited; and
// `sidecarctl compute payout status` lists the payments, the uncredited first, with the days the last balance read
// lasts. compute_gamma.yml is this test's own, since no env carries one yet (it is External, set at each gate).

package main

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
)

// A prepaid account whose balance the test sets, every other provider call unoffered.
type payoutServerTestProvider struct {
	computeservice.ComputeProviderBase
	payment computeservice.ComputeProviderPayment
	balance int64
	reads   int
}

// How the account is paid, as the test set it.
func (self *payoutServerTestProvider) Payment() computeservice.ComputeProviderPayment {
	return self.payment
}

// Answers the balance the test set, and counts the read.
func (self *payoutServerTestProvider) Balance(ctx context.Context) (operator.NanoCents, error) {
	self.reads++
	return operator.NanoCents(self.balance), nil
}

// The registry over the one account: no provider serves calls, and the account is reachable for its balance.
type payoutServerTestRegistry struct {
	provider *payoutServerTestProvider
}

// No provider takes calls.
func (self *payoutServerTestRegistry) EnabledProviders(ctx context.Context) ([]computeservice.ComputeProvider, error) {
	return nil, nil
}

// Answers the one account by its id, and refuses every other.
func (self *payoutServerTestRegistry) Reachable(ctx context.Context, id computeservice.ComputeProviderId) (computeservice.ComputeProvider, error) {
	if id != self.provider.Id() {
		return nil, computeservice.ErrComputeProviderDisabled
	}
	return self.provider, nil
}

// The two payout commands as the binary runs them against the env, at now, with this test's compute_gamma.yml in
// place of the env's.
func runServerComputePayoutCommand(tb testing.TB, now time.Time, config *computeservice.GammaTreasuryConfig, args ...string) (int, string, string) {
	record := defaultComputePayoutRecordSettings()
	record.now = func() time.Time { return now }
	record.openEnv = func(ctx context.Context, envName string, treasury *computeservice.GammaTreasurySettings) (operator.Env, *computeservice.GammaTreasuryConfig, error) {
		env, _, err := openServerComputePayoutEnv(ctx, envName, treasury)
		return env, config, err
	}
	status := defaultComputePayoutStatusSettings()
	status.now = func() time.Time { return now }
	status.read = func(ctx context.Context, envName string, now time.Time, paymentLimit int) (*computePayoutStatus, error) {
		env, _, err := openServerComputePayoutEnv(ctx, envName, computeservice.DefaultGammaTreasurySettings())
		if err != nil {
			return nil, err
		}
		return readComputePayoutStatus(ctx, env, computeTreasuryEnclaveRates(), now, paymentLimit, config, computeservice.DefaultGammaTreasurySettings())
	}
	commands := newSidecarctlCommandSet()
	for _, words := range []string{computePayoutRecordWords, computePayoutStatusWords} {
		registered, _ := sidecarctlCommands.find(strings.Fields(words))
		if registered == nil {
			tb.Fatalf("%s is not registered", words)
		}
		command := *registered
		switch words {
		case computePayoutRecordWords:
			command.run = func(args []string, out io.Writer) error { return runComputePayoutRecord(args, record, out) }
		case computePayoutStatusWords:
			command.run = func(args []string, out io.Writer) error { return runComputePayoutStatus(args, status, out) }
		}
		commands.add(&command)
	}
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	code := commands.run(args, stdout, stderr)
	return code, stdout.String(), stderr.String()
}

// The balance check writes Chutes' balance once an hour on the env's Postgres; status shows the days it lasts; the
// operator's card payment is recorded uncredited and listed first, a TAO payment credited at once is listed after it,
// and marking the card payment credited moves it below; a second record of the same payment writes nothing.
func TestComputePayoutRecordAndStatusOnTheEnv(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		envName := server.RequireEnv()
		config := payoutRecordTestConfig(tb)
		now := server.NowUtc().Truncate(time.Hour).Add(10 * time.Minute)
		dollar := model.ComputeCreditNanoUsd

		// the hourly check: Chutes' floor is $500 a day and its account holds $1,000, two days, under the 5-day page
		chutes := &payoutServerTestProvider{
			ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: computeservice.ComputeProviderIdChutes},
			payment:             *config.Payments()[computeservice.ComputeProviderIdChutes],
			balance:             1000 * dollar,
		}
		env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		observations := []computeservice.ComputeProviderBalanceObservation{}
		clock := sidecartest.NewFakeClock(now)
		job := computeservice.ComputeProviderBalanceJob{
			Env: env, Config: config, Providers: &payoutServerTestRegistry{provider: chutes}, Clock: clock,
			Deliver: func(ctx context.Context, observation computeservice.ComputeProviderBalanceObservation) error {
				observations = append(observations, observation)
				return nil
			},
		}
		// engy is listed in gamma too: no adapter reaches it here, so it is unreadable and pages after its one try
		if err := job.Run(ctx); err != nil {
			tb.Fatalf("the check: %v", err)
		}
		// the same hour, replayed with another balance, writes no second row
		clock.Advance(30 * time.Minute)
		chutes.balance = 900 * dollar
		if err := job.Run(ctx); err != nil {
			tb.Fatalf("the replay: %v", err)
		}
		balances, err := model.ComputeProviderLedgerLatestBalances(env, ctx)
		chutesCode := int16(computeservice.ComputeProviderCodeChutes)
		if err != nil || balances[chutesCode] == nil || balances[chutesCode].AmountNanoUsd != 1000*dollar || chutes.reads != 2 {
			tb.Fatalf("the occurrence's balance row: %+v, %v, reads %d", balances[chutesCode], err, chutes.reads)
		}
		entries, err := model.ComputeProviderLedgerOf(env, ctx, chutesCode, now.Add(-time.Hour), 10)
		if err != nil || len(entries) != 1 {
			tb.Fatalf("a replayed occurrence wrote %d rows: %v", len(entries), err)
		}
		if len(observations) != 4 || observations[0].Provider != computeservice.ComputeProviderIdChutes ||
			observations[0].Lasts == nil || *observations[0].Lasts != 48*time.Hour || observations[0].PageClass != "compute-provider-balance-low" ||
			observations[0].TopUpTo != 14*24*time.Hour || observations[1].Lasts != nil || observations[1].PageClass != "compute-provider-balance-low" ||
			observations[2].Occurrence != observations[0].Occurrence {
			tb.Fatalf("observations %+v", observations)
		}

		code, stdout, stderr := runServerComputePayoutCommand(tb, now, config, "compute", "payout", "record", envName, "chutes",
			"--method=card", "--usd=6000", "--ref=card receipt 7731", "--by=rota-a", "--reason=compute-provider-balance-low at 2 days")
		if code != 0 || !strings.Contains(stdout, "Recorded payment") || !strings.Contains(stdout, "uncredited") {
			tb.Fatalf("record exited %d: %q %q", code, stdout, stderr)
		}
		code, stdout, stderr = runServerComputePayoutCommand(tb, now, config, "compute", "payout", "record", envName, "chutes",
			"--method=tao", "--usd=100", "--ref=0x5f1e", "--by=rota-a", "--reason=a top-up in TAO",
			"--paid-at="+now.Add(-2*time.Hour).Format(time.RFC3339), "--credited", "--credited-usd=99.5")
		if code != 0 || !strings.Contains(stdout, "credited: $99.500000000") {
			tb.Fatalf("a credited TAO payment exited %d: %q %q", code, stdout, stderr)
		}
		code, stdout, stderr = runServerComputePayoutCommand(tb, now, config, "compute", "payout", "record", envName, "chutes",
			"--method=card", "--usd=6000", "--ref=card receipt 7731", "--by=rota-a", "--reason=compute-provider-balance-low at 2 days")
		if code != 0 || !strings.Contains(stdout, "recorded already") {
			tb.Fatalf("a second record exited %d: %q %q", code, stdout, stderr)
		}
		code, _, stderr = runServerComputePayoutCommand(tb, now, config, "compute", "payout", "record", envName, "engy",
			"--method=card", "--usd=10", "--ref=r", "--by=rota-a", "--reason=r")
		if code == 0 || !strings.Contains(stderr, "no prepaid account") {
			tb.Fatalf("a record for a gamma provider exited %d: %q", code, stderr)
		}

		code, stdout, stderr = runServerComputePayoutCommand(tb, now, config, "compute", "payout", "status", envName)
		card := strings.Index(stdout, "card receipt 7731")
		tao := strings.Index(stdout, "0x5f1e")
		if code != 0 || card < 0 || tao < 0 || tao < card || !strings.Contains(stdout, "uncredited") ||
			!regexp.MustCompile(`(?m)^chutes +2\.00 `).MatchString(stdout) || !regexp.MustCompile(`(?m)^engy +unknown `).MatchString(stdout) {
			tb.Fatalf("status exited %d, card at %d, TAO at %d: %q %q", code, card, tao, stdout, stderr)
		}

		later := now.Add(time.Hour)
		code, stdout, stderr = runServerComputePayoutCommand(tb, later, config, "compute", "payout", "record", envName, "chutes",
			"--method=card", "--usd=6000", "--ref=card receipt 7731", "--by=rota-a", "--reason=compute-provider-balance-low at 2 days", "--credited")
		if code != 0 || !strings.Contains(stdout, "credited: $6000.000000000") {
			tb.Fatalf("marking it credited exited %d: %q %q", code, stdout, stderr)
		}
		payment, err := model.ComputePaymentByReference(env, ctx, chutesCode, model.ComputePaymentMethodCard, "card receipt 7731")
		if err != nil || payment == nil || !payment.Credited() || *payment.CreditedNanoUsd != 6000*dollar || payment.RecordedBy != "rota-a" ||
			!payment.PaidTime.Equal(now) || !payment.CreditedTime.Equal(later) {
			tb.Fatalf("the card payment reads %+v, %v", payment, err)
		}
		code, stdout, _ = runServerComputePayoutCommand(tb, later, config, "compute", "payout", "status", envName)
		if code != 0 || strings.Contains(stdout, "uncredited") {
			tb.Fatalf("status after the credit exited %d: %q", code, stdout)
		}
	})
}
