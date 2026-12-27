//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-5 composes the shipped inference, receipt verification, booker and UTC
// rollup with the shipped treasury jobs, over a recorded week of the venue, the
// chain and the provider accounts (user_pay_treasury_test.go).

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/mcp"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	userPay5DayCount = 7
	userPay5EngyCost = 2 * directFixtureCharge
	// Two of the providers serve a busy network's day, so their accounts move by whole dollars.
	userPay5SaygmCost   = 2 * computeLedgerCredit
	userPay5SaygmRetail = userPay5SaygmCost * 6 / 5
	userPay5LiumCost    = 3 * computeLedgerCredit
	userPay5LiumRetail  = userPay5LiumCost * 6 / 5
	userPay5ReplayFund  = 100 * computeLedgerCredit
	userPay5PhaseLimit  = 20 * time.Second
	// A day of the treasury's schedule is 24 balance checks and wallet watches beside its rollup and usage.
	userPay5DayLimit = 60 * time.Second

	userPay5EngyOpening   = 5 * computeLedgerCredit / 2
	userPay5SaygmOverbill = userPay5SaygmCost * 3 / 100
	userPay5SaygmOpening  = 13*computeLedgerCredit + userPay5SaygmOverbill
	userPay5LiumOpening   = 14 * computeLedgerCredit
)

// Real signed inference receipts feed a seven-day replay on a second enrolled
// account, whose charges the treasury's scheduled jobs forecast, fund and
// reconcile. The venue, the chain and the provider accounts are fixtures.
func TestE2eUserPay5(t *testing.T) {
	stock := readUserPay5StockRun(t)
	if stock != nil {
		requireUserSdkFixture(t)
	}
	runPayClosedCompute(t, newTierClose(t, "PAY-5", false), func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		ledger := world.computeLedgerWorld
		if stock != nil {
			stock.initialBrokerRuns = world.Block(worldBlockComputeLedger).RunCount()
		}
		settleJob := work.RegisteredJob(work.ComputeJobSettle)
		if settleJob == nil {
			t.Fatal("the production settlement task is unavailable")
		}
		receipts := collectUserPay5Receipts(ctx, world, settleJob, stock)
		replay := ledger.addNetwork(ctx, "provider-week-replay", 1, nil)
		device := replay.Owner()
		ledger.paidLot(ctx, replay.NetworkId, userPay5ReplayFund)
		transferBefore := model.GetTransferBalanceSummary(ctx, replay.NetworkId)
		// The margin is an ISO week's, so the replay starts on the next Monday whatever day this runs.
		start := computemodel.ComputeUtcDay(ledger.clock.Now()).AddDate(0, 0, 1)
		for start.Weekday() != time.Monday {
			start = start.AddDate(0, 0, 1)
		}
		treasury, removeTreasury := newUserPay5Treasury(ctx, t, ledger, start)
		defer removeTreasury()
		var retailTotal int64
		for index := range userPay5DayCount {
			t.Logf("PAY-5 day %d treasury schedule, ledger replay and UTC rollup", index+1)
			dayCtx, cancelDay := context.WithTimeout(ctx, userPay5DayLimit)
			day := start.AddDate(0, 0, index)
			treasury.advance(dayCtx, index*24+userPay5UsageHour)
			for _, receipt := range receipts[index] {
				writeUserPay5Usage(dayCtx, ledger, device, day, computeservice.ComputeProviderCodeEngy, receipt)
			}
			writeUserPay5Usage(dayCtx, ledger, device, day, computeservice.ComputeProviderCodeSaygm, &computeledger.ComputeOutcome{
				Units:         computemodel.ComputeUnits{InputTokens: 800_000, OutputTokens: 400_000},
				AmountNanoUsd: userPay5SaygmRetail, CostNanoUsd: userPay5SaygmCost,
			})
			writeUserPay5Usage(dayCtx, ledger, device, day, computeservice.ComputeProviderCodeLium, &computeledger.ComputeOutcome{
				Units:         computemodel.ComputeUnits{EgressBytes: 1024 * 1024},
				AmountNanoUsd: userPay5LiumRetail, CostNanoUsd: userPay5LiumCost,
			})
			runUserPay5Booker(dayCtx, ledger, settleJob, replay.NetworkId)
			// A repeat of the same task must not recharge the same booked rows.
			runUserPay5Booker(dayCtx, ledger, settleJob, replay.NetworkId)
			booked := userPay5BookedDay(dayCtx, ledger, replay.NetworkId, day)
			expected := map[computeservice.ComputeProviderCode]userPay5ProviderAmounts{
				computeservice.ComputeProviderCodeEngy:  {count: 2, amountNanoUsd: userPay5EngyCost, costNanoUsd: userPay5EngyCost},
				computeservice.ComputeProviderCodeSaygm: {count: 1, amountNanoUsd: userPay5SaygmRetail, costNanoUsd: userPay5SaygmCost},
				computeservice.ComputeProviderCodeLium:  {count: 1, amountNanoUsd: userPay5LiumRetail, costNanoUsd: userPay5LiumCost},
			}
			if !reflect.DeepEqual(booked, expected) {
				t.Fatalf("day %d provider charges were %+v, want %+v", index+1, booked, expected)
			}
			costs := map[computeservice.ComputeProviderId]int64{}
			for code, provider := range booked {
				retailTotal += provider.amountNanoUsd
				id, _ := computeservice.ComputeProviderIdOf(code)
				costs[id] = provider.costNanoUsd
			}
			treasury.bill(index, costs)
			cancelDay()
		}
		closeCtx, cancelClose := context.WithTimeout(ctx, userPay5DayLimit)
		defer cancelClose()
		treasury.advance(closeCtx, userPay5DayCount*24+4)
		treasury.checkWeek(closeCtx)
		account := ledger.client(device)
		balance, err := account.Balance(ctx)
		if err != nil || balance == nil || balance.BalanceNanoUsd != userPay5ReplayFund-retailTotal || balance.HeldNanoUsd != 0 || balance.PromoNanoUsd != 0 {
			t.Fatalf("the device did not see exactly the week's fiat charges: %+v, %v", balance, err)
		}
		spend, err := account.Spend(ctx, sidecar.ComputeSpendByProvider)
		if err != nil || spend == nil || spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != retailTotal || spend.AllTotal.Count != 4*userPay5DayCount {
			t.Fatalf("the device's provider spend did not reconcile with the booked week: %+v, %v", spend, err)
		}
		providerSpend := map[int16]int64{}
		for _, line := range spend.Lines {
			for _, view := range line.Rows {
				if view == nil || view.Row == nil || view.Row.Provider == nil || view.Row.Total == nil {
					t.Fatal("the app's by-provider spend row had no provider or total")
				}
				providerSpend[*view.Row.Provider] += view.Row.Total.AmountNanoUsd
			}
		}
		if !reflect.DeepEqual(providerSpend, map[int16]int64{
			int16(computeservice.ComputeProviderCodeEngy):  userPay5DayCount * userPay5EngyCost,
			int16(computeservice.ComputeProviderCodeSaygm): userPay5DayCount * userPay5SaygmRetail,
			int16(computeservice.ComputeProviderCodeLium):  userPay5DayCount * userPay5LiumRetail,
		}) {
			t.Fatalf("the app's provider totals did not match the week: %+v", providerSpend)
		}
		if after := model.GetTransferBalanceSummary(ctx, replay.NetworkId); !reflect.DeepEqual(after, transferBefore) {
			t.Fatal("provider funding changed the person's transfer balance")
		}
		t.Log("the native Harness and loopback gateway each completed seven signed Engy calls, and the treasury paid and reconciled seven production ledger days")
		stock.finish(world)
	})
	if stock != nil {
		stock.report(t)
	}
}

// Collects an ordinary paid app and gateway call per replay day before
// advancing the replay's clock. Signing and enrollment use their normal clocks.
func collectUserPay5Receipts(ctx context.Context, world *directComputeWorld, settleJob *work.Job, stock *userPay5StockRun) [userPay5DayCount][2]*computeledger.ComputeOutcome {
	t := world.t
	t.Helper()
	caller := world.addCallers(ctx, "provider-week-inference", 1)[0]
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	world.confirmDirect(ctx, caller)
	running := caller.device.Sidecar()
	record, err := running.Record()
	if err == nil {
		err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
	}
	if err != nil {
		t.Fatal(err)
	}
	harness, agent := newUserDirectHarness(t, ctx, running, caller.Router, record.Writer())
	defer harness.Close()
	if err := agent.SetModel(directFixtureModel); err != nil {
		t.Fatal(err)
	}

	journal, err := running.SessionGatewayRecorder()
	if err != nil {
		t.Fatal(err)
	}
	processes := sidecartest.NewFakeProcessTable(world.clock)
	mcpSettings := mcp.NewMcpServerSettings(caller.device.Settings, sidecar.Version)
	mcpSettings.Processes = processes
	settings := sidecar.DefaultGatewaySettings()
	settings.PortFirst, settings.PortLast = 51000, 59000
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
		Settings: settings, StateDirectory: t.TempDir(), Clock: world.clock, Processes: processes,
	})
	defer gateway.Close()
	gateway.SetHosts(&gatewaySessionNetwork{Sidecar: running, router: caller.Router})
	gateway.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: &gatewaySessionRecorder{journal: journal}})
	defer fronts.Close()
	_, token := mintGatewaySession(t, ctx, gateway, processes, "provider-week-fixture")
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	request := &gatewaySessionRequest{
		url:   "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gateway.Status().Port)) + "/v1/responses",
		token: token.Token,
		body:  fmt.Sprintf(`{"model":%q,"input":%q,"store":false,"stream":true}`, directFixtureModel, directFixturePrompt),
	}
	verify := func(day int, surface string, callCount int) *computeledger.ComputeOutcome {
		t.Logf("PAY-5 day %d verify the %s usage and signed receipt", day, surface)
		ctx, cancel := context.WithTimeout(ctx, userPay5PhaseLimit)
		defer cancel()
		call := world.keptDirectCall(caller, callCount)
		lookup, err := world.directUsage(ctx, call)
		if err != nil || lookup == nil || lookup.State != computeservice.ComputeUsageFinished || lookup.InputTokens != 70 || lookup.OutputTokens != 20 {
			t.Fatalf("day %d %s usage lookup for call %d did not corroborate the signed receipt (%v)", day, surface, callCount, err)
		}
		settled := world.settleReceipt(ctx, call)
		calls := world.provider.Calls()
		if len(calls) != callCount || settled.State != computeledger.ComputeSettleSettled || settled.Outcome == nil ||
			settled.Outcome.CostNanoUsd != calls[callCount-1].ChargeMicro*1000 || settled.Outcome.AmountNanoUsd != directFixtureCharge {
			t.Fatalf("day %d %s receipt for call %d did not match the independent provider bill", day, surface, callCount)
		}
		return settled.Outcome
	}
	var receipts [userPay5DayCount][2]*computeledger.ComputeOutcome
	for index := range receipts {
		day := index + 1
		runUserPay5HarnessTurn(ctx, world, harness, agent, day)
		agent = nil
		receipts[index][0] = verify(day, "native Harness", 2*index+1)
		t.Logf("PAY-5 day %d gateway request", day)
		world.provider.Script(directFixtureTurn())
		request.session = fmt.Sprintf("provider-week-session-%d", index)
		request.key = fmt.Sprintf("provider-week-turn-%d", index)
		gatewayCtx, cancelGateway := context.WithTimeout(ctx, userPay5PhaseLimit)
		answer := request.send(gatewayCtx, client, nil)
		cancelGateway()
		if answer.err != nil || answer.status != http.StatusOK || !bytes.Contains(answer.body, []byte("response.completed")) ||
			!bytes.Contains(answer.body, []byte(directFixtureAnswer)) {
			t.Fatalf("day %d gateway turn did not complete (HTTP %d, %v, %s)", day, answer.status, answer.err, userPay5ProviderActivity(world))
		}
		receipts[index][1] = verify(day, "gateway", 2*index+2)
		stock.verifyDay(ctx, world, caller, day)
	}
	t.Log("PAY-5 book and reconcile the fourteen paid inference calls")
	bookCtx, cancelBook := context.WithTimeout(ctx, userPay5PhaseLimit)
	defer cancelBook()
	runUserPay5Booker(bookCtx, world.computeLedgerWorld, settleJob, running.Identity().NetworkId)
	if balance, err := world.client(caller.device).Balance(bookCtx); err != nil || balance == nil || balance.HeldNanoUsd != 0 ||
		balance.BalanceNanoUsd != directFixtureFunding-userPay5DayCount*userPay5EngyCost ||
		world.provider.Balance(world.signer.key.Hotkey()) != 1_000_000-userPay5DayCount*userPay5EngyCost/1000 {
		t.Fatalf("the actual inference account and provider did not move by their signed calls: %+v, %v", balance, err)
	}
	return receipts
}

// Each day's independent request uses a fresh Harness history, so a summary
// of earlier fixture days cannot consume the single scripted provider answer.
func runUserPay5HarnessTurn(parent context.Context, world *directComputeWorld, harness *sidecar.Harness, agent sidecar.HarnessAgent, day int) {
	t := world.t
	t.Helper()
	t.Logf("PAY-5 day %d native Harness request", day)
	ctx, cancel := context.WithTimeout(parent, userPay5PhaseLimit)
	defer cancel()
	if agent == nil {
		var err error
		agent, err = harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("provider-week-day-%d", day), Model: directFixtureModel})
		if err != nil {
			t.Fatalf("open the native Harness for day %d (%v)", day, err)
		}
	}
	defer agent.Close()
	defer agent.Abort()
	defer harness.UiBroker().AttachPerson(agent.Run().Id())()
	events := make(chan *sidecar.HarnessEvent, 128)
	unsubscribe := agent.Subscribe(func(event *sidecar.HarnessEvent) {
		select {
		case events <- event:
		case <-ctx.Done():
		}
	})
	defer func() {
		cancel()
		unsubscribe()
	}()
	world.provider.Script(directFixtureTurn())
	if err := agent.Prompt(ctx, directFixturePrompt, nil); err != nil {
		t.Fatalf("prompt the native Harness for day %d (%v)", day, err)
	}
	var last sidecar.HarnessEventType
	var answer string
	for {
		select {
		case event := <-events:
			last = event.Type
			switch event.Type {
			case sidecar.HarnessEventCompactionStart:
				t.Fatalf("day %d native Harness unexpectedly compacted its new run (%s)", day, userPay5ProviderActivity(world))
			case sidecar.HarnessEventUiRequest:
				if request := event.UiRequest(); request != nil {
					t.Fatalf("day %d native Harness unexpectedly requested %s (%s)", day, request.Method, userPay5ProviderActivity(world))
				}
				t.Fatalf("day %d native Harness emitted an unreadable UI request", day)
			case sidecar.HarnessEventMessageEnd:
				if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
					answer = message.Text()
				}
			case sidecar.HarnessEventAgentSettled:
				stop := string(event.Field("stopReason"))
				if answer != directFixtureAnswer || stop != strconv.Quote(sidecar.HarnessStopEnded) {
					t.Fatalf("day %d native Harness settled with stop reason %s and expected answer present=%t (%s)",
						day, stop, answer == directFixtureAnswer, userPay5ProviderActivity(world))
				}
				if err := agent.WaitForIdle(ctx); err != nil {
					t.Fatalf("finish the native Harness journal for day %d (%v)", day, err)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("day %d native Harness deadline after %q (%v, %s)", day, last, ctx.Err(), userPay5ProviderActivity(world))
		}
	}
}

// Reports counts only. The fixture's prompts, receipts and authorization data stay out of failure logs.
func userPay5ProviderActivity(world *directComputeWorld) string {
	return fmt.Sprintf("%d authorizations, %d signatures, %d provider calls, %d refusals, %d scripted turns queued",
		world.authorizeCount.Load(), world.signer.sign.Load(), len(world.provider.Calls()), len(world.provider.Refusals()), world.provider.Remaining())
}

// Inserts a replayed inference outcome on its recorded date. The synthetic
// Lium report enters through the normal enclave egress settled-write seam.
func writeUserPay5Usage(ctx context.Context, ledger *computeLedgerWorld, device *sidecart3.T3Device, day time.Time,
	provider computeservice.ComputeProviderCode, measured *computeledger.ComputeOutcome) {
	t := ledger.t
	t.Helper()
	identity := device.Sidecar().Identity()
	start := day.Add(12 * time.Hour)
	outcome := *measured
	outcome.EndTime, outcome.SettleTime = start.Add(time.Second), start.Add(time.Second)
	if provider == computeservice.ComputeProviderCodeLium {
		enclaveId := sidecar.NewId()
		opKey, hour, err := computeledger.ComputeOpKeyForEgressHour(ledger.settings, enclaveId, 1, start)
		if err != nil {
			t.Fatal(err)
		}
		result, err := computeledger.ComputeWriteSettled(ledger.env, ctx, ledger.settings, &computeledger.ComputeSettledWrite{
			NetworkId: identity.NetworkId, OpKey: opKey, Kind: computemodel.ComputeChargeKindEnclaveHostEgress,
			SubjectRef: enclaveId, EnclaveId: &enclaveId, SidecarId: identity.SidecarId, MemberId: &device.MemberId,
			Provider: int16(provider), StartTime: hour, Outcome: &outcome,
		})
		if err != nil || result == nil || !result.Written {
			t.Fatalf("write the fixture enclave's metered report: %+v, %v", result, err)
		}
		return
	}
	inserted, _, err := computemodel.ComputeOpInsertSettled(ledger.env, ctx, ledger.settings, &computemodel.ComputeOp{
		NetworkId: identity.NetworkId, OpKey: sidecar.NewId(), State: computemodel.ComputeOpStateSettled,
		Kind: computemodel.ComputeChargeKindInference, Provider: int16(provider), SubjectRef: sidecar.NewId(),
		SidecarId: identity.SidecarId, MemberId: &device.MemberId, StartTime: start, Outcome: &outcome,
	})
	if err != nil || !inserted {
		t.Fatalf("write a replayed inference report: %v", err)
	}
}

// Runs the registered production settlement task on this network's shard.
func runUserPay5Booker(ctx context.Context, ledger *computeLedgerWorld, job *work.Job, networkId sidecar.Id) {
	ledger.t.Helper()
	if _, err := job.Run(ctx, work.ComputeSettleJobArgs(computemodel.ComputeOpShard(ledger.settings, networkId))); err != nil {
		ledger.t.Fatalf("execute the production settlement task: %v", err)
	}
}

type userPay5ProviderAmounts struct {
	count, amountNanoUsd, costNanoUsd int64
}

// Reads the provider-facing cost independently of the retail rollup and API.
func userPay5BookedDay(ctx context.Context, ledger *computeLedgerWorld, networkId sidecar.Id, day time.Time) map[computeservice.ComputeProviderCode]userPay5ProviderAmounts {
	t := ledger.t
	t.Helper()
	db, err := ledger.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	booked := map[computeservice.ComputeProviderCode]userPay5ProviderAmounts{}
	err = db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `
			SELECT provider, count(*), sum(amount_nano_usd)::bigint, sum(cost_nano_usd)::bigint
			FROM compute_charge WHERE network_id = $1 AND start_time >= $2 AND start_time < $3
			GROUP BY provider`, networkId, day, day.AddDate(0, 0, 1))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var code int16
			var totals userPay5ProviderAmounts
			if err := rows.Scan(&code, &totals.count, &totals.amountNanoUsd, &totals.costNanoUsd); err != nil {
				return err
			}
			booked[computeservice.ComputeProviderCode(code)] = totals
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read the provider-facing charges of %s: %v", day.Format(time.DateOnly), err)
	}
	return booked
}
