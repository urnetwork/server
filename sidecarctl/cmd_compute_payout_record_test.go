// Tests of the payout record command over compute_payout in memory: the row it writes, the credit of a top-up's spend, and
// what it refuses to record.

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// compute_payout in memory: the four statements the record command's model calls run, keyed as the table's unique
// index keys a payment, by provider, method and reference.
type payoutRecordTestStore struct {
	operator.DbConn
	payments []*model.ComputePayment
	// every statement, its words joined by single spaces
	statements []string
}

// Runs read on the store itself, which answers a connection's queries.
func (self *payoutRecordTestStore) Db(_ context.Context, read func(operator.DbConn) error, _ ...operator.DbOption) error {
	return read(self)
}

// Runs write on a transaction over the store, whose changes stand whatever write answers.
func (self *payoutRecordTestStore) Tx(_ context.Context, write func(operator.DbTx) error, _ ...operator.DbOption) error {
	return write(&payoutRecordTestTx{store: self})
}

// The payment a query's first argument names, by id.
func (self *payoutRecordTestStore) byId(id any) *model.ComputePayment {
	for _, payment := range self.payments {
		if payment.PaymentId == id.(operator.Id) {
			return payment
		}
	}
	return nil
}

// Answers the payments the statement asks for, and refuses a statement the command has no use for.
func (self *payoutRecordTestStore) Query(_ context.Context, sql string, args ...any) (operator.DbRows, error) {
	sql = strings.Join(strings.Fields(sql), " ")
	self.statements = append(self.statements, sql)
	found := []*model.ComputePayment{}
	switch {
	case strings.Contains(sql, "FROM compute_payout WHERE provider = $1 AND method = $2 AND reference = $3"):
		for _, payment := range self.payments {
			if payment.Provider == args[0].(int16) && int16(payment.Method) == args[1].(int16) && payment.Reference == args[2].(string) {
				found = append(found, payment)
			}
		}
	case strings.HasPrefix(sql, "SELECT 1 FROM compute_payout WHERE payment_id = $1"):
		if self.byId(args[0]) != nil {
			return &payoutStatusTestRows{values: [][]any{{}}}, nil
		}
		return &payoutStatusTestRows{}, nil
	case strings.Contains(sql, "FROM compute_payout WHERE payment_id = $1"):
		if payment := self.byId(args[0]); payment != nil {
			found = append(found, payment)
		}
	default:
		return nil, errors.New("unexpected query")
	}
	rows := [][]any{}
	for _, payment := range found {
		rows = append(rows, []any{payment.PaymentId, payment.Provider, int16(payment.Method), payment.AmountNanoUsd,
			payment.Reference, payment.RecordedBy, payment.Reason, payment.PaidTime, payment.RecordTime, payment.CreditedTime,
			payment.CreditedNanoUsd})
	}
	return &payoutStatusTestRows{values: rows}, nil
}

// A transaction of a payoutRecordTestStore.
type payoutRecordTestTx struct {
	operator.DbTx
	store *payoutRecordTestStore
}

// Applies the insert or the credit the statement holds to the store's payments.
func (self *payoutRecordTestTx) Exec(_ context.Context, sql string, args ...any) (operator.DbResult, error) {
	sql = strings.Join(strings.Fields(sql), " ")
	self.store.statements = append(self.store.statements, sql)
	switch {
	case strings.HasPrefix(sql, "INSERT INTO compute_payout") && strings.Contains(sql, "ON CONFLICT (provider, method, reference) DO NOTHING"):
		for _, payment := range self.store.payments {
			if payment.Provider == args[1].(int16) && int16(payment.Method) == args[2].(int16) && payment.Reference == args[4].(string) {
				return operator.DbResult{}, nil
			}
		}
		self.store.payments = append(self.store.payments, &model.ComputePayment{
			PaymentId: args[0].(operator.Id), Provider: args[1].(int16), Method: model.ComputePaymentMethod(args[2].(int16)),
			AmountNanoUsd: args[3].(int64), Reference: args[4].(string), RecordedBy: args[5].(string), Reason: args[6].(string),
			PaidTime: args[7].(time.Time), RecordTime: args[8].(time.Time),
		})
		return operator.DbResult{RowsAffected: 1}, nil
	case strings.HasPrefix(sql, "UPDATE compute_payout SET credited_time = $2, credited_nano_usd = $3 WHERE payment_id = $1 AND credited_time IS NULL"):
		payment := self.store.byId(args[0])
		if payment == nil || payment.CreditedTime != nil {
			return operator.DbResult{}, nil
		}
		creditedTime, creditedNanoUsd := args[1].(time.Time), args[2].(int64)
		payment.CreditedTime, payment.CreditedNanoUsd = &creditedTime, &creditedNanoUsd
		return operator.DbResult{RowsAffected: 1}, nil
	}
	return operator.DbResult{}, errors.New("unexpected statement")
}

// Answers as the store does, inside the transaction.
func (self *payoutRecordTestTx) Query(ctx context.Context, sql string, args ...any) (operator.DbRows, error) {
	return self.store.Query(ctx, sql, args...)
}

// A compute_gamma.yml paying engy in gamma and Chutes and Cathedral by hand, for these tests alone.
func payoutRecordTestConfig(tb testing.TB) *computeservice.GammaTreasuryConfig {
	tb.Helper()
	account := func(b byte) string {
		var id computeservice.GammaAccountId
		for i := range id {
			id[i] = b
		}
		return id.Ss58()
	}
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(`mint_coldkey: `+account(1)+`
providers:
  engy:
    method: gamma
    netuid: 53
    service_hotkey: `+account(2)+`
    api_key_hotkey: `+account(3)+`
    floor_usd: 200
  chutes:
    method: manual
    netuid: 64
    floor_usd: 500
`), nil)
	if err != nil {
		tb.Fatal(err)
	}
	return config
}

// The command over an in-memory compute_payout at a fixed clock, and whether it opened the env.
type payoutRecordTestWorld struct {
	store  *payoutRecordTestStore
	config *computeservice.GammaTreasuryConfig
	now    time.Time
	opened int
}

// An empty store, the treasury's config and a fixed time.
func newPayoutRecordTestWorld(t *testing.T) *payoutRecordTestWorld {
	return &payoutRecordTestWorld{
		store:  &payoutRecordTestStore{},
		config: payoutRecordTestConfig(t),
		now:    time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC),
	}
}

// Runs the record command's line, returning what it printed and its error.
func (self *payoutRecordTestWorld) run(args ...string) (string, error) {
	settings := defaultComputePayoutRecordSettings()
	settings.now = func() time.Time { return self.now }
	settings.openEnv = func(ctx context.Context, env string, treasury *computeservice.GammaTreasurySettings) (operator.Env, *computeservice.GammaTreasuryConfig, error) {
		self.opened++
		return payoutStatusTestEnv{store: self.store}, self.config, nil
	}
	out := &bytes.Buffer{}
	err := runComputePayoutRecord(args, settings, out)
	return out.String(), err
}

// A card payment is one row naming the provider, method, dollars, reference, operator, reason and times, uncredited;
// recorded again it writes nothing and says so; recorded again for other dollars it is refused; marked credited it keeps
// the paid dollars, or those --credited-usd names, once.
func TestPayoutRecordWritesTheRow(t *testing.T) {
	world := newPayoutRecordTestWorld(t)
	line := []string{"local", "chutes", "--method=card", "--usd=250.5", "--ref=receipt 0042", "--by=operator-a", "--reason=balance page"}
	out, err := world.run(line...)
	if err != nil || len(world.store.payments) != 1 || !strings.Contains(out, "Recorded payment") || !strings.Contains(out, "uncredited") {
		t.Fatalf("first record: %v, %q, %+v", err, out, world.store.payments)
	}
	payment := world.store.payments[0]
	if payment.Provider != int16(computeservice.ComputeProviderCodeChutes) || payment.Method != model.ComputePaymentMethodCard ||
		payment.AmountNanoUsd != 250*model.ComputeCreditNanoUsd+model.ComputeCreditNanoUsd/2 || payment.Reference != "receipt 0042" ||
		payment.RecordedBy != "operator-a" || payment.Reason != "balance page" || !payment.PaidTime.Equal(world.now) ||
		!payment.RecordTime.Equal(world.now) || payment.Credited() || payment.PaymentId == (operator.Id{}) {
		t.Fatalf("row %+v", payment)
	}

	world.now = world.now.Add(time.Hour)
	out, err = world.run(line...)
	if err != nil || len(world.store.payments) != 1 || !strings.Contains(out, "recorded already") || !strings.Contains(out, payment.PaymentId.String()) {
		t.Fatalf("recorded again: %v, %q", err, out)
	}
	other := append([]string{}, line...)
	other[3] = "--usd=251"
	if out, err = world.run(other...); err == nil || !strings.Contains(err.Error(), "nothing was written") || len(world.store.payments) != 1 {
		t.Fatalf("recorded again for other dollars: %v, %q", err, out)
	}

	out, err = world.run(append(line, "--credited")...)
	if err != nil || !payment.Credited() || *payment.CreditedNanoUsd != payment.AmountNanoUsd || !payment.CreditedTime.Equal(world.now) ||
		!strings.Contains(out, "credited: $250.500000000") {
		t.Fatalf("credited: %v, %q, %+v", err, out, payment)
	}
	out, err = world.run(append(line, "--credited", "--credited-usd=1")...)
	if err != nil || *payment.CreditedNanoUsd != payment.AmountNanoUsd || !strings.Contains(out, "credited already: $250.500000000") {
		t.Fatalf("credited again: %v, %q, %+v", err, out, payment)
	}

	// a TAO payment the provider credits at its own price, paid before it is recorded
	paid := world.now.Add(-3 * time.Hour)
	out, err = world.run("local", "chutes", "--method=tao", "--usd=100", "--ref=0xabc", "--by=operator-a", "--reason=balance page",
		"--paid-at="+paid.Format(time.RFC3339), "--credited", "--credited-usd=98.75")
	if err != nil || len(world.store.payments) != 2 || !world.store.payments[1].PaidTime.Equal(paid) ||
		*world.store.payments[1].CreditedNanoUsd != 98*model.ComputeCreditNanoUsd+750_000_000 {
		t.Fatalf("TAO payment: %v, %q, %+v", err, out, world.store.payments)
	}
}

// A gamma payment, which only its top-up records, is marked credited by its spend: once, at the dollars the provider
// credited or at nothing where it never did. A spend no top-up recorded writes nothing.
func TestPayoutRecordCreditsATopUpsSpend(t *testing.T) {
	world := newPayoutRecordTestWorld(t)
	for _, reference := range []string{"0x01", "0x02"} {
		world.store.payments = append(world.store.payments, &model.ComputePayment{
			PaymentId: operator.Id{byte(len(world.store.payments) + 1)}, Provider: int16(computeservice.ComputeProviderCodeEngy), Method: model.ComputePaymentMethodGamma,
			AmountNanoUsd: 100 * model.ComputeCreditNanoUsd, Reference: reference, RecordedBy: "operator-a", Reason: "balance page",
			PaidTime: world.now.Add(-48 * time.Hour), RecordTime: world.now.Add(-48 * time.Hour),
		})
	}
	credited, lost := world.store.payments[0], world.store.payments[1]
	out, err := world.run("local", "engy", "--method=gamma", "--ref=0x01", "--credited", "--credited-usd=99.5")
	if err != nil || !credited.Credited() || *credited.CreditedNanoUsd != 99*model.ComputeCreditNanoUsd+500_000_000 || !credited.CreditedTime.Equal(world.now) || lost.Credited() {
		t.Fatalf("the credited spend: %v, %q, %+v", err, out, credited)
	}
	if out, err = world.run("local", "engy", "--method=gamma", "--ref=0x01", "--credited"); err != nil || !strings.Contains(out, "credited already: $99.5") {
		t.Fatalf("credited again: %v, %q", err, out)
	}
	if out, err = world.run("local", "engy", "--method=gamma", "--ref=0x02", "--credited", "--credited-usd=0"); err != nil || !lost.Credited() || *lost.CreditedNanoUsd != 0 {
		t.Fatalf("the spend given up: %v, %q, %+v", err, out, lost)
	}
	for _, args := range [][]string{
		{"local", "engy", "--method=gamma", "--ref=0x03", "--credited"},
		{"local", "engy", "--method=gamma", "--ref=0x01"},
		{"local", "engy", "--method=gamma", "--credited"},
		{"local", "engy", "--method=gamma", "--ref=0x03", "--credited", "--usd=10", "--by=operator-a", "--reason=balance page"},
	} {
		if out, err := world.run(args...); err == nil {
			t.Errorf("%q: accepted, %q", args, out)
		}
	}
	if len(world.store.payments) != 2 {
		t.Errorf("a credit recorded a payment: %+v", world.store.payments)
	}
}

// --reason, --by and --ref are each required, and a line without one opens nothing.
func TestPayoutRecordAsksForAReason(t *testing.T) {
	world := newPayoutRecordTestWorld(t)
	full := []string{"local", "chutes", "--method=card", "--usd=10", "--ref=receipt", "--by=operator-a", "--reason=balance page"}
	for _, drop := range []string{"--reason", "--by", "--ref"} {
		args := []string{}
		for _, arg := range full {
			if !strings.HasPrefix(arg, drop+"=") {
				args = append(args, arg)
			}
		}
		_, err := world.run(args...)
		var usage *sidecarctlUsageError
		if !errors.As(err, &usage) || !strings.Contains(err.Error(), drop) {
			t.Errorf("without %s: %v", drop, err)
		}
		_, err = world.run(append(args, drop+"=  ")...)
		if !errors.As(err, &usage) {
			t.Errorf("with a blank %s: %v", drop, err)
		}
	}
	if world.opened != 0 || len(world.store.statements) != 0 {
		t.Errorf("a line without a reason opened the env %d times: %q", world.opened, world.store.statements)
	}
}

// What the command may not record is refused before anything is written: gamma's method, a provider paid in gamma or
// not listed as a prepaid account, an env without compute_gamma.yml, a search or reference provider, a payment in the
// future, nothing paid, and a credit's dollars without --credited.
func TestPayoutRecordRefusesWhatItMayNotRecord(t *testing.T) {
	world := newPayoutRecordTestWorld(t)
	tail := []string{"--ref=receipt", "--by=operator-a", "--reason=balance page"}
	for _, c := range []struct {
		name   string
		args   []string
		config bool
	}{
		{"gamma's method", []string{"local", "chutes", "--method=gamma", "--usd=10"}, true},
		{"no method", []string{"local", "chutes", "--usd=10"}, true},
		{"a provider paid in gamma", []string{"local", "engy", "--method=card", "--usd=10"}, true},
		{"an unlisted provider", []string{"local", "saygm", "--method=card", "--usd=10"}, true},
		{"no compute_gamma.yml", []string{"local", "chutes", "--method=card", "--usd=10"}, false},
		{"the reference provider", []string{"local", string(computeservice.ComputeProviderIdReference), "--method=card", "--usd=10"}, true},
		{"nothing paid", []string{"local", "chutes", "--method=card", "--usd=0"}, true},
		{"a negative payment", []string{"local", "chutes", "--method=card", "--usd=-1"}, true},
		{"a payment in the future", []string{"local", "chutes", "--method=card", "--usd=10", "--paid-at=2026-12-15T15:00:00Z"}, true},
		{"a credit without --credited", []string{"local", "chutes", "--method=card", "--usd=10", "--credited-usd=10"}, true},
		{"no provider", []string{"local", "--method=card", "--usd=10"}, true},
	} {
		world.config = nil
		if c.config {
			world.config = payoutRecordTestConfig(t)
		}
		if out, err := world.run(append(c.args, tail...)...); err == nil {
			t.Errorf("%s: accepted, %q", c.name, out)
		}
	}
	for _, statement := range world.store.statements {
		if !strings.HasPrefix(statement, "SELECT") {
			t.Errorf("a refused line wrote: %q", statement)
		}
	}
	if len(world.store.payments) != 0 {
		t.Errorf("refused lines wrote %+v", world.store.payments)
	}
}
