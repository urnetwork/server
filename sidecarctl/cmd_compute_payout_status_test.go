// Tests of the payout status command over scripted query answers: the order and the limit of the list, the forecast with
// running enclaves, and what is refused before anything is read.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// An env that has a database and nothing else.
type payoutStatusTestEnv struct {
	operator.Env
	store operator.Db
}

// Answers the test's store as the env's database.
func (self payoutStatusTestEnv) Db() (operator.Db, error) {
	return self.store, nil
}

// A database whose every answer is the test's function of the statement and its arguments.
type payoutStatusTestStore struct {
	operator.DbConn
	query func(string, []any) [][]any
}

// Runs read on the store itself.
func (self *payoutStatusTestStore) Db(_ context.Context, read func(operator.DbConn) error, _ ...operator.DbOption) error {
	return read(self)
}

// Refuses every transaction, since the command only reads.
func (self *payoutStatusTestStore) Tx(context.Context, func(operator.DbTx) error, ...operator.DbOption) error {
	return errors.New("unexpected transaction")
}

// Answers the rows the test's function gives for the statement, its words joined by single spaces.
func (self *payoutStatusTestStore) Query(_ context.Context, sql string, args ...any) (operator.DbRows, error) {
	return &payoutStatusTestRows{values: self.query(strings.Join(strings.Fields(sql), " "), args)}, nil
}

// Rows given as values, read once from the first on.
type payoutStatusTestRows struct {
	values [][]any
	index  int
}

// Steps to the next row, if there is one.
func (self *payoutStatusTestRows) Next() bool {
	self.index++
	return self.index <= len(self.values)
}

// Copies the row's values into dest, nil as the zero value, and refuses another number of columns.
func (self *payoutStatusTestRows) Scan(dest ...any) error {
	row := self.values[self.index-1]
	if len(dest) != len(row) {
		return fmt.Errorf("scan of %d values into %d destinations", len(row), len(dest))
	}
	for i, value := range row {
		field := reflect.ValueOf(dest[i]).Elem()
		if value == nil {
			field.SetZero()
		} else {
			field.Set(reflect.ValueOf(value))
		}
	}
	return nil
}

// No reading of given rows fails.
func (self *payoutStatusTestRows) Err() error { return nil }

// Holds nothing to release.
func (self *payoutStatusTestRows) Close() {}

// The list opens with the payments not credited yet, says when more exist than it shows, and gives each balance its days.
func TestPayoutStatusListsUncreditedFirst(t *testing.T) {
	const dollar = model.ComputeCreditNanoUsd
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	observed := now.Add(-time.Hour)
	paymentRows := func(id byte, code computeservice.ComputeProviderCode, receipt string, paid time.Time, credit *time.Time, creditedUsd *int64) []any {
		return []any{
			operator.Id{id}, int16(code), int16(model.ComputePaymentMethodCard), 10*dollar + 1, receipt,
			"fixture operator", "fixture reason", paid, now, credit, creditedUsd,
		}
	}
	creditTime, creditedUsd := now, 9*dollar+1
	treasury := computeservice.DefaultGammaTreasurySettings()
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(`providers:
  chutes: {method: manual, floor_usd: 10}
  cathedral: {method: manual, floor_usd: 20}
`), treasury)
	if err != nil {
		t.Fatal(err)
	}
	store := &payoutStatusTestStore{query: func(sql string, args []any) [][]any {
		switch {
		case strings.Contains(sql, "FROM compute_payout"):
			if !strings.Contains(sql, "ORDER BY (credited_time IS NULL) DESC, paid_time DESC, payment_id DESC LIMIT $2") {
				t.Fatalf("payment status lost its ordering: %s", sql)
			}
			if len(args) != 2 || args[0] != (time.Time{}) || args[1] != 4 {
				t.Fatalf("payment query must include older uncredited payments and check for truncation: %v", args)
			}
			return [][]any{
				paymentRows(1, computeservice.ComputeProviderCodeChutes, "new uncredited", now.Add(-2*time.Hour), nil, nil),
				paymentRows(2, computeservice.ComputeProviderCodeCathedral, "old uncredited", now.AddDate(0, -8, 0), nil, nil),
				paymentRows(3, computeservice.ComputeProviderCodeChutes, "credited\u202e", observed, &creditTime, &creditedUsd),
				paymentRows(4, computeservice.ComputeProviderCodeChutes, "older credited", now.AddDate(0, -2, 0), &creditTime, &creditedUsd),
			}
		case strings.Contains(sql, "FROM compute_provider_ledger"):
			return [][]any{{
				operator.Id{5}, int16(computeservice.ComputeProviderCodeChutes), int16(model.ComputeProviderLedgerBalance),
				observed, 25 * dollar, nil, nil, nil, nil,
			}}
		case strings.Contains(sql, "FROM compute_charge"):
			return nil // The providers' forecast comes from the public floors in this fixture.
		default:
			t.Fatalf("unexpected query: %s", sql)
			return nil
		}
	}}
	settings := defaultComputePayoutStatusSettings()
	settings.paymentLimit = 3
	settings.now = func() time.Time { return now }
	settings.read = func(ctx context.Context, env string, at time.Time, limit int) (*computePayoutStatus, error) {
		if env != "fixture" || !at.Equal(now) || limit != 3 {
			t.Fatalf("status read for %q at %v, limit %d", env, at, limit)
		}
		return readComputePayoutStatus(ctx, payoutStatusTestEnv{store: store}, nil, at, limit, config, treasury)
	}
	var out bytes.Buffer
	if err := runComputePayoutStatus([]string{"fixture"}, settings, &out); err != nil {
		t.Fatal(err)
	}
	printed := out.String()
	previous := -1
	for _, receipt := range []string{`"new uncredited"`, `"old uncredited"`, `"credited\u202e"`} {
		index := strings.Index(printed, receipt)
		if index <= previous {
			t.Fatalf("%s was missing or out of order in:\n%s", receipt, printed)
		}
		previous = index
	}
	if strings.Contains(printed, "older credited") || strings.Contains(printed, "\u202e") {
		t.Fatalf("unexpected payment or terminal control in:\n%s", printed)
	}
	compact := strings.Join(strings.Fields(printed), " ")
	for _, want := range []string{
		"10.000000001", "9.000000001", "Showing 3 payments. More are recorded.",
		"chutes 2.50 2026-12-08T13:00:00Z", "cathedral unknown -",
	} {
		if !strings.Contains(compact, want) {
			t.Errorf("missing %q in:\n%s", want, printed)
		}
	}
}

// The running enclaves' rates at one provider.
type payoutStatusTestRates map[computeservice.ComputeProviderId]int64

// Answers the hourly cost the test gave each provider.
func (self payoutStatusTestRates) ProviderHourlyNanoUsd(operator.Env, context.Context) (map[computeservice.ComputeProviderId]int64, error) {
	return self, nil
}

// The status shows the forecast the balance page fires on: a provider whose enclaves run is forecast at their cost, over
// its floor. It once left them out, so the page fired on an account the status showed as covered.
func TestPayoutStatusForecastCountsTheRunningEnclaves(t *testing.T) {
	const dollar = model.ComputeCreditNanoUsd
	config, err := computeservice.ParseGammaTreasuryConfig([]byte("providers:\n  cathedral: {method: manual, floor_usd: 20}\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	env := payoutStatusTestEnv{store: &payoutStatusTestStore{query: func(string, []any) [][]any { return nil }}}
	for _, c := range []struct {
		rates computeservice.ComputeTreasuryEnclaveRates
		daily int64
	}{{daily: 20 * dollar}, {rates: payoutStatusTestRates{computeservice.ComputeProviderIdCathedral: 2 * dollar}, daily: 48 * dollar}} {
		status, err := readComputePayoutStatus(t.Context(), env, c.rates, time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC), 1, config, computeservice.DefaultGammaTreasurySettings())
		if err != nil {
			t.Fatal(err)
		}
		if forecast := status.forecasts[computeservice.ComputeProviderIdCathedral]; forecast == nil || forecast.DailyNanoUsd != c.daily {
			t.Errorf("the forecast with rates %v: %+v", c.rates, forecast)
		}
	}
}

// A line that names no env, a path for one, or a word too many is a usage error, and nothing is read for it.
func TestPayoutStatusRefusesBadArgumentsBeforeReading(t *testing.T) {
	settings := defaultComputePayoutStatusSettings()
	settings.read = func(context.Context, string, time.Time, int) (*computePayoutStatus, error) {
		t.Fatal("invalid arguments reached the ledger")
		return nil, nil
	}
	for _, args := range [][]string{nil, {"../fixture"}, {"fixture", "chutes"}, {"fixture", "--credited"}} {
		var usageErr *sidecarctlUsageError
		if err := runComputePayoutStatus(args, settings, io.Discard); !errors.As(err, &usageErr) {
			t.Errorf("%q: got %v, want usage error", args, err)
		}
	}
}

// A process of no env, or of another one, prints no status and names WARP_ENV.
func TestPayoutStatusRequiresExactEnvironment(t *testing.T) {
	for _, warpEnv := range []string{"", "elsewhere"} {
		t.Setenv("WARP_ENV", warpEnv)
		var out, stderr bytes.Buffer
		code := sidecarctlCommands.run([]string{"compute", "payout", "status", "fixture"}, &out, &stderr)
		if code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "WARP_ENV") {
			t.Fatalf("WARP_ENV=%q exited %d with stdout %q and stderr %q", warpEnv, code, out.String(), stderr.String())
		}
	}
}
