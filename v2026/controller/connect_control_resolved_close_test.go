// Which close reports of resolved contracts are counted, and under which
// labels. The tests read the metric by name from the default registry, as the
// exporter does.
package controller

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The counter's series, keyed by their label values in the order ingress,
// party, report, kind, age.
func resolvedCloseSeries(t testing.TB) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	labelsCounts := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "urnetwork_connect_resolved_contract_closes_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labelValues := map[string]string{}
			for _, label := range metric.GetLabel() {
				labelValues[label.GetName()] = label.GetValue()
			}
			key := strings.Join([]string{labelValues["ingress"], labelValues["party"], labelValues["report"], labelValues["kind"], labelValues["age"]}, " ")
			if len(labelValues) != 5 {
				t.Fatalf("series %s has labels %v, want the five fixed ones", key, labelValues)
			}
			labelsCounts[key] = metric.GetCounter().GetValue()
		}
	}
	return labelsCounts
}

// Every combination of the fixed label values is exported from the start, and
// nothing else: a day without a class reads as zero, not as an absent series.
func TestResolvedContractCloseSeriesAreFixed(t *testing.T) {
	labelsCounts := resolvedCloseSeries(t)
	want := map[string]bool{}
	for _, ingress := range []string{"http", "internal"} {
		for _, party := range []string{"source", "destination", "other"} {
			for _, report := range []string{"identified", "legacy"} {
				for _, kind := range []string{"final", "checkpoint"} {
					for _, age := range []string{"under_10s", "under_5m", "over_5m"} {
						want[strings.Join([]string{ingress, party, report, kind, age}, " ")] = true
					}
				}
			}
		}
	}
	for labels := range want {
		if _, ok := labelsCounts[labels]; !ok {
			t.Errorf("series %q is missing", labels)
		}
	}
	for labels := range labelsCounts {
		if !want[labels] {
			t.Errorf("series %q is outside the fixed labels", labels)
		}
	}
}

// Both close paths, with and without a report id, through the control frame
// entry point. Each refused report of a settled contract is counted once, by
// who sent it and how long after the settlement, together exactly as often as
// the failure class that was the only signal. An exact repeat of an accepted
// report succeeds and a stranger's close is no party's, so neither counts.
func TestResolvedContractClosesAreCountedBySenderAndAge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		httpCtx := context.WithValue(ctx, controlHttpIngressKey{}, true)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "resolved-close", server.NewId())
		sourceId := server.NewId()
		destinationId := server.NewId()
		strangerId := server.NewId()
		for _, clientId := range []server.Id{sourceId, destinationId, strangerId} {
			model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "d", "d")
		}
		balanceCode, err := model.CreateBalanceCode(ctx, 1024*1024*1024, 365*24*time.Hour, 0, "resolved-close", "", "")
		connect.AssertEqual(t, err, nil)
		_, err = model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{
			Secret:    balanceCode.Secret,
			NetworkId: networkId,
		}, ctx)
		connect.AssertEqual(t, err, nil)
		contractId, _, err := model.CreateContract(ctx, networkId, sourceId, networkId, destinationId, 4*1024)
		connect.AssertEqual(t, err, nil)

		send := func(ctx context.Context, clientId server.Id, reportId *server.Id, checkpoint bool) error {
			closeContract := &protocol.CloseContract{
				ContractId:     contractId.Bytes(),
				AckedByteCount: 1024,
				Checkpoint:     checkpoint,
			}
			if reportId != nil {
				closeContract.ReportId = reportId.Bytes()
			}
			frame, err := connect.ToFrame(closeContract, connect.DefaultProtocolVersion)
			connect.AssertEqual(t, err, nil)
			frames := []*protocol.Frame{frame}
			defer returnConnectControlFrames(frames)
			outFrames, err := ConnectControlFrames(ctx, clientId, frames, connect.DefaultContractManagerSettings())
			returnConnectControlFrames(outFrames)
			return err
		}
		// a settled contract's close time is otherwise immutable, so the usage
		// guard is suspended in this test database only
		setResolvedAge := func(age time.Duration) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE transfer_contract DISABLE TRIGGER transfer_contract_usage_guard`))
				tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET close_time = $2 WHERE contract_id = $1 AND outcome = $3`,
					contractId, server.NowUtc().Add(-age), model.ContractOutcomeSettled))
				if tag.RowsAffected() != 1 {
					t.Fatal("the contract is not settled")
				}
				server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE transfer_contract ENABLE TRIGGER transfer_contract_usage_guard`))
			})
		}

		labelsCounts := resolvedCloseSeries(t)
		failureCount := controlFrameFailureCount("close_contract", "contract_already_closed")

		sourceReportId := server.NewId()
		destinationReportId := server.NewId()
		connect.AssertEqual(t, send(ctx, sourceId, &sourceReportId, false), nil)
		connect.AssertEqual(t, send(ctx, destinationId, &destinationReportId, false), nil)

		// a repeat the platform already accepted, and a client of no party
		setResolvedAge(time.Second)
		if err := send(ctx, sourceId, &sourceReportId, false); err != nil {
			t.Fatalf("an exact repeat of an accepted report was refused: %v", err)
		}
		for _, reportId := range []*server.Id{nil, {1}} {
			if err := send(ctx, strangerId, reportId, false); err == nil || !strings.Contains(err.Error(), "is not a party to the contract") {
				t.Fatalf("a stranger's close = %v, want no party", err)
			}
		}
		if !maps.Equal(labelsCounts, resolvedCloseSeries(t)) {
			t.Fatal("an accepted repeat or a stranger's close was counted")
		}

		for _, c := range []struct {
			ctx        context.Context
			clientId   server.Id
			identified bool
			checkpoint bool
			age        time.Duration
			labels     string
		}{
			// the settling host's clock can be ahead
			{ctx, sourceId, false, false, -time.Second, "internal source legacy final under_10s"},
			{ctx, sourceId, true, false, time.Second, "internal source identified final under_10s"},
			{ctx, destinationId, false, true, time.Minute, "internal destination legacy checkpoint under_5m"},
			{ctx, destinationId, true, true, time.Minute, "internal destination identified checkpoint under_5m"},
			{httpCtx, destinationId, false, false, time.Hour, "http destination legacy final over_5m"},
			{httpCtx, sourceId, true, true, time.Hour, "http source identified checkpoint over_5m"},
		} {
			setResolvedAge(c.age)
			var reportId *server.Id
			if c.identified {
				id := server.NewId()
				reportId = &id
			}
			if err := send(c.ctx, c.clientId, reportId, c.checkpoint); err == nil || !strings.Contains(err.Error(), "already closed with outcome settled") {
				t.Fatalf("%s: close of a settled contract = %v, want already closed", c.labels, err)
			}
			labelsCounts[c.labels]++
			failureCount++
			if got := resolvedCloseSeries(t); !maps.Equal(labelsCounts, got) {
				t.Fatalf("%s: counted as %v, want %v", c.labels, got, labelsCounts)
			}
			if got := controlFrameFailureCount("close_contract", "contract_already_closed"); got != failureCount {
				t.Fatalf("%s: the failure class counts %v, want %v", c.labels, got, failureCount)
			}
		}
	})
}
