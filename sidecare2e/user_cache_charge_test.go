//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-12: a run that writes its provider's prompt cache at both lifetimes, and what Dana is charged for it. Claude
// Code marks the system text for an hour and its latest message for five minutes, as its marker's ttl says, so one run
// writes at both prices. Her second run is on a model inside verified hardware, whose cache writes by itself and has no
// price for it. Each charge is held to the usage the provider counted, the rollups to the charges' sum, and the
// statement and the spend view, in the app and in ur, to both.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

const cache12TurnCount = 10

// What a run on model came to, by the units a charge counts.
type cache12Sum struct {
	count, input, output, cached, written, amount int64
}

// Adds count charges of the same units.
func (self *cache12Sum) add(units sidecar.ComputeUnits, amountNanoUsd int64, count int64) {
	self.count += count
	self.input += units.InputTokens
	self.output += units.OutputTokens
	self.cached += units.CachedTokens
	self.written += units.CacheWriteTokens
	self.amount += amountNanoUsd
}

// Adds another run's sum.
func (self *cache12Sum) join(other *cache12Sum) {
	self.count += other.count
	self.input += other.input
	self.output += other.output
	self.cached += other.cached
	self.written += other.written
	self.amount += other.amount
}

// CACHE-12 on the stock runner: a run that writes the cache at both lifetimes, then one inside verified hardware.
func runUserCache12(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readCacheStackRun(t, "CACHE-12")
	closing := stock.close(t)
	transcript := userGate2Transcript(t)
	executable := buildUserGatewayUr(t)
	writeCache11Claude(t, executable)
	settings := defaultCacheStackSettings()
	settings.Tee = true
	runCacheStackCase(t, settings, cache11Answer(cache12TurnCount), func(ctx context.Context, world *cacheStackWorld) {
		t := world.t
		callers, records := world.addDana(ctx, "dana-cache-writes", 2)
		dana := callers[0]
		running := dana.device.Sidecar()
		cli := newUserGatewayCli(t, ctx, executable, running, dana.Router)
		for _, tier := range [][2]string{{sidecar.HarnessModelsTierOpus, cacheStackMarkedModel}, {sidecar.HarnessModelsTierSonnet, cacheStackMarkedModel},
			{sidecar.HarnessModelsTierHaiku, teeWorldModel}} {
			cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=claude", "--tier="+tier[0], tier[1])
		}
		installCache11Gateway(t, ctx, world, cli, running)

		session := cache11Session(t, transcript.Sessions[0], &cache11SessionArgs{
			Id: "3f6ab3ac-84d2-4f05-a511-000000000012", Model: cacheStackMarkedModel, TurnCount: cache12TurnCount, LongHead: true,
		})
		cutAt := fmt.Sprintf("turn-%d", 2+stock.seed%(cache12TurnCount-1))
		runCache11Session(t, ctx, cli, transcript, session, func(request *conformance.TranscriptRequest) {
			if stock.chaos && request.Name == cutAt {
				cutCacheBroker(ctx, world.directComputeWorld, world.callCount, dana, request.Name)
				stock.faults++
			}
		})
		calls := world.provider.Calls()
		if len(calls) != cache12TurnCount || len(world.provider.Refusals()) != 0 {
			t.Fatalf("the provider took %d calls and refused %d, want %d and none", len(calls), len(world.provider.Refusals()), cache12TurnCount)
		}
		runCache11Session(t, ctx, cli, transcript, cache11Session(t, transcript.Sessions[0], &cache11SessionArgs{
			Id: "3f6ab3ac-84d2-4f05-a511-000000000013", Model: teeWorldModel, TurnCount: cache12TurnCount, LongHead: true,
		}), nil)
		if len(world.provider.Calls()) != len(calls) || len(world.tee.chutes.Calls()) != cache12TurnCount {
			t.Fatalf("the second run made %d calls inside verified hardware, want %d and none elsewhere", len(world.tee.chutes.Calls()), cache12TurnCount)
		}
		world.settles.await(t, ctx, len(calls))
		networkId := running.Identity().NetworkId
		world.book(ctx, networkId, world.callCount())
		world.heldDirect(ctx, dana, 0)

		charges := cache12Charges(t, ctx, world, dana)
		runs := []*cache12Sum{checkCache12Charges(t, world, charges[cache12CatalogId(cacheStackMarkedModel)], calls),
			checkCache12TeeCharges(t, world, charges[cache12CatalogId(teeWorldModel)])}
		charged := &cache12Sum{}
		for _, run := range runs {
			charged.join(run)
		}
		balance, err := world.client(dana.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != settings.FundingNanoUsd-charged.amount {
			t.Fatalf("the balance is %+v, %v, want the funding less %d", balance, err, charged.amount)
		}
		checkCache12Rollups(t, ctx, world, networkId, charged)
		checkCacheStackMoney(t, ctx, world.client(dana.device), settings, world.usages())
		checkCache12Views(t, ctx, cli, running, calls[0].Started.UTC().Format("2006-01"), runs, charged, closing)
		showCacheStackRecord(t, ctx, records[0], records[1], world.callCount())
		needles := map[string]string{"the system text": "Read each of the rehearsal's notes in order", "a tool's result": "The second arrangement held"}
		world.checkDirectLog(needles)
		plantUserCache(closing, closing.currentCapture(), needles, nil)
		closing.Screens().Says(cacheStackOther, cacheStackRecorded, needles["a tool's result"])
		stock.completed = true
		closing.finish(ctx, t)
	})
}

// What usage costs at the catalog's prices, in nano-USD rounded up, summed here from the provider's own count.
func cache12Amount(settings *cacheStackSettings, usage *computetest.FakeInferenceUsage) int64 {
	fresh := int64(usage.InputTokens) - int64(usage.CachedInputTokens) - int64(usage.CacheWriteTokens) - int64(usage.CacheLongWriteTokens)
	sum := new(big.Int)
	for _, term := range [][2]int64{
		{fresh, settings.InputPrice}, {int64(usage.CachedInputTokens), settings.ReadPrice}, {int64(usage.CacheWriteTokens), settings.WritePrice},
		{int64(usage.CacheLongWriteTokens), settings.LongWritePrice}, {int64(usage.OutputTokens), settings.OutputPrice},
	} {
		sum.Add(sum, new(big.Int).Mul(big.NewInt(term[0]), big.NewInt(term[1]*1000)))
	}
	quotient, rest := new(big.Int).QuoRem(sum, big.NewInt(1_000_000), new(big.Int))
	if rest.Sign() != 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	return quotient.Int64()
}

// The catalog's id of model, which a charge names: the model without its effort.
func cache12CatalogId(model string) string {
	return strings.TrimSuffix(model, "-off")
}

// Every charge Dana sees by its catalog id, in no order: calls are settled together, whichever came first.
func cache12Charges(t testing.TB, ctx context.Context, world *cacheStackWorld, dana *directComputeCaller) map[string][]*sidecar.ComputeChargeRow {
	t.Helper()
	view, err := world.client(dana.device).Charges(ctx, "")
	if err != nil || view.NextCursor != "" || len(view.Charges) != world.callCount() {
		t.Fatalf("Dana's charges are %d of her runs' %d calls: %v", len(view.Charges), world.callCount(), err)
	}
	charges := map[string][]*sidecar.ComputeChargeRow{}
	for _, row := range view.Charges {
		charges[row.Charge.CatalogId] = append(charges[row.Charge.CatalogId], row.Charge)
	}
	if len(charges) != 2 {
		t.Fatalf("Dana's two runs are charged to %d models: %v", len(charges), slices.Collect(maps.Keys(charges)))
	}
	return charges
}

// The marked run's calls, each against the one charge that counts what the provider counted of it, and the charges' sum.
// Every call carries one turn more than the last, so no two count the same.
func checkCache12Charges(t testing.TB, world *cacheStackWorld, charges []*sidecar.ComputeChargeRow, calls []*computetest.FakeInferenceCall) *cache12Sum {
	t.Helper()
	if len(charges) != len(calls) {
		t.Fatalf("the run is charged %d times for %d calls", len(charges), len(calls))
	}
	sum := &cache12Sum{}
	shortWrites, longWrites, reads := 0, 0, 0
	left := slices.Clone(charges)
	for index, call := range calls {
		usage := call.Usage
		counts := func(charge *sidecar.ComputeChargeRow) bool {
			units := charge.Units
			return charge.Kind == sidecar.ComputeChargeKindInference && units.InputTokens == int64(usage.InputTokens) && units.OutputTokens == int64(usage.OutputTokens) &&
				units.CachedTokens == int64(usage.CachedInputTokens) && units.CacheWriteTokens == int64(usage.CacheWriteTokens)+int64(usage.CacheLongWriteTokens) &&
				units.CacheWriteLongTokens == int64(usage.CacheLongWriteTokens)
		}
		at := slices.IndexFunc(left, counts)
		if at < 0 {
			counted := []string{}
			for _, charge := range left {
				counted = append(counted, fmt.Sprintf("%+v", charge.Units))
			}
			t.Fatalf("no charge counts what the provider counted of call %d, %+v: %s", index+1, usage, strings.Join(counted, ", "))
		}
		charge := left[at]
		units := charge.Units
		if left = slices.Delete(left, at, at+1); slices.ContainsFunc(left, counts) {
			t.Fatalf("two charges count what the provider counted of call %d: %+v", index+1, units)
		}
		want := cache12Amount(world.settings, usage)
		if charge.AmountNanoUsd != want || charge.AbsorbedNanoUsd != 0 {
			t.Fatalf("charge %d is %d nano-USD, its usage at the catalog's prices %d: %+v", index+1, charge.AmountNanoUsd, want, usage)
		}
		// the provider bills whole micro-USD, rounded up, at the same prices
		if billed := call.ChargeMicro * 1000; billed < charge.AmountNanoUsd || charge.AmountNanoUsd+1000 <= billed {
			t.Fatalf("charge %d is %d nano-USD, the provider billed %d", index+1, charge.AmountNanoUsd, billed)
		}
		if usage.CacheWriteTokens > 0 {
			shortWrites++
		}
		if usage.CacheLongWriteTokens > 0 {
			longWrites++
		}
		if usage.CachedInputTokens > 0 {
			reads++
		}
		sum.add(units, charge.AmountNanoUsd, 1)
	}
	// the head is written once for an hour, every turn's tail for five minutes, and each later turn reads the last
	if longWrites != 1 || shortWrites != len(calls) || reads != len(calls)-1 {
		t.Fatalf("the run wrote %d times for an hour and %d for five minutes and read %d times in %d calls", longWrites, shortWrites, reads, len(calls))
	}
	return sum
}

// Each charge of the run inside verified hardware against the provider's own record of the call: what the cache wrote is
// input like any other, no part of it counted or priced as a write.
func checkCache12TeeCharges(t testing.TB, world *cacheStackWorld, charges []*sidecar.ComputeChargeRow) *cache12Sum {
	t.Helper()
	calls := world.tee.chutes.Calls()
	if len(charges) != len(calls) {
		t.Fatalf("the run inside verified hardware is charged %d times for %d calls", len(charges), len(calls))
	}
	sum, reads := &cache12Sum{}, 0
	for index, charge := range charges {
		record, err := world.tee.chutes.Records().ByRequestId(charge.ChargeId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		at := slices.IndexFunc(calls, func(call *computetest.FakeTeeCall) bool { return call.InvocationId == record.ProviderRequestId })
		if at < 0 || calls[at].Err != nil {
			t.Fatalf("charge %d is of no call the instance answered: %+v", index+1, record)
		}
		usage, units := calls[at].Usage, charge.Units
		calls = slices.Delete(calls, at, at+1)
		if charge.Kind != sidecar.ComputeChargeKindInference || units.InputTokens != int64(usage.InputTokens) || units.OutputTokens != int64(usage.OutputTokens) ||
			units.CachedTokens != int64(usage.CachedInputTokens) || units.CacheWriteTokens != 0 || units.CacheWriteLongTokens != 0 {
			t.Fatalf("charge %d counts %+v, the provider counted %+v", index+1, units, usage)
		}
		// the provider bills whole micro-USD, rounded up, at the same prices
		want, billed := cache12Amount(world.settings, usage), record.ChargeMicroUsd*1000
		if charge.AmountNanoUsd != want || charge.AbsorbedNanoUsd != 0 || billed < want || want+1000 <= billed {
			t.Fatalf("charge %d is %d nano-USD and the provider billed %d, its usage at the catalog's prices is %d: %+v", index+1, charge.AmountNanoUsd, billed, want, usage)
		}
		if usage.CachedInputTokens > 0 {
			reads++
		}
		sum.add(units, charge.AmountNanoUsd, 1)
	}
	if reads != len(charges)-1 {
		t.Fatalf("the run inside verified hardware read its cache %d times in %d calls", reads, len(charges))
	}
	return sum
}

// The day's and the total's rows, as an auditor reads them.
func checkCache12Rollups(t testing.TB, ctx context.Context, world *cacheStackWorld, networkId sidecar.Id, want *cache12Sum) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"compute_charge_day", "compute_charge_total"} {
		got := cache12Sum{}
		err := db.Db(ctx, func(conn operator.DbConn) error {
			rows, err := conn.Query(ctx, `
				SELECT coalesce(sum(count), 0)::bigint, coalesce(sum(input_tokens), 0)::bigint, coalesce(sum(output_tokens), 0)::bigint,
					coalesce(sum(cached_tokens), 0)::bigint, coalesce(sum(cache_write_tokens), 0)::bigint, coalesce(sum(amount_nano_usd), 0)::bigint
				FROM `+table+` WHERE network_id = $1 AND kind = $2`, networkId, int16(sidecar.ComputeChargeKindInference))
			if err != nil {
				return err
			}
			defer rows.Close()
			if !rows.Next() {
				return errors.Join(errors.New("no sum"), rows.Err())
			}
			if err := rows.Scan(&got.count, &got.input, &got.output, &got.cached, &got.written, &got.amount); err != nil {
				return err
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		if got != *want {
			t.Fatalf("%s holds %+v, the charges come to %+v", table, got, *want)
		}
	}
}

// The month's statement and the spend by model, as the app reads them through the sdk and as ur prints them.
func checkCache12Views(t testing.TB, ctx context.Context, cli *userGatewayCli, running *sidecar.Sidecar, month string, runs []*cache12Sum, want *cache12Sum,
	closing *caseClose) {
	t.Helper()
	app := openCacheStackApp(t, ctx, cli, running)
	statement := &sidecar.ComputeStatementView{}
	encoded, err := app.Compute().Statement(fmt.Sprintf(`{"month":%q}`, month))
	if err != nil || json.Unmarshal([]byte(encoded), statement) != nil || statement.Month != month {
		t.Fatalf("the app's statement of %s: %s, %v", month, encoded, err)
	}
	sum := cache12Sum{}
	for _, row := range statement.Rows {
		sum.add(row.Row.Units, row.Row.AmountNanoUsd, row.Row.Count)
	}
	if sum != *want {
		t.Fatalf("the app's statement comes to %+v, the charges to %+v", sum, *want)
	}
	spend := &sidecar.ComputeSpendView{}
	encoded, err = app.Compute().Spend(`{"by":"model"}`)
	if err != nil || json.Unmarshal([]byte(encoded), spend) != nil {
		t.Fatalf("the app's spend: %s, %v", encoded, err)
	}
	spent := cache12Sum{}
	for _, line := range spend.Lines {
		for _, row := range line.Rows {
			spent.add(row.Row.Total.Units, row.Row.Total.AmountNanoUsd, row.Row.Total.Count)
		}
	}
	if spent != *want || spend.AllTotal.AmountNanoUsd != want.amount {
		t.Fatalf("the app's spend by model comes to %+v of %d, the charges to %+v", spent, spend.AllTotal.AmountNanoUsd, *want)
	}

	for _, args := range [][]string{{"compute", "statement", "--month=" + month}, {"compute", "spend", "--by=model"}} {
		output, err := cli.command(ctx, cli.executable, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ur %s: %v\n%s", strings.Join(args, " "), err, output)
		}
		closing.Screens().Showed(cache21DeskLaptop, cacheRunTerminal, string(output))
		for _, run := range runs {
			line := fmt.Sprintf("\n    Cache writes  %d tokens\n", run.written)
			closing.Screens().Says(cache21DeskLaptop, cacheRunTerminal, line)
			if bytes.Count(output, []byte(line)) != 1 || !bytes.Contains(output, []byte(sidecar.ComputeMoneyText(run.amount))) {
				t.Fatalf("ur %s shows no line of %d written tokens and %s:\n%s", strings.Join(args, " "), run.written, sidecar.ComputeMoneyText(run.amount), output)
			}
		}
	}
	printed := &sidecar.ComputeStatementView{}
	output, err := cli.command(ctx, cli.executable, "compute", "statement", "--month="+month, "--json").Output()
	if err != nil || json.Unmarshal(output, printed) != nil {
		t.Fatalf("ur's statement as JSON: %v\n%s", err, output)
	}
	printedSum := cache12Sum{}
	for _, row := range printed.Rows {
		printedSum.add(row.Row.Units, row.Row.AmountNanoUsd, row.Row.Count)
	}
	if printedSum != *want {
		t.Fatalf("ur's statement comes to %+v, the charges to %+v", printedSum, *want)
	}
}
