package sidecart3

// evs's usage recorder over the in-memory Quota evs's own tests use: the real usage producer sends through it.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A batch whose answer is lost is sent again under its id and counts once, the list is the one evs read last, and each
// fault counts where it acted.
func TestEvsUsageRecorderCountsEachBatchOnce(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	inner := sidecartest.NewFakeQuota(clock, nil, nil)
	recorder := NewEvsUsageRecorder(nil)
	quota := recorder.Quota(inner)
	networkId, other := connect.Id{1}, connect.Id{2}
	inner.SetBalance(networkId, 1<<20)
	host := &sidecar.ServiceHost{Quota: quota, Clock: clock, Metrics: sidecartest.NewFakeMetrics(nil)}
	settings := sidecar.DefaultQuotaUsageBatcherSettings()
	// the loop below moves the clock at whatever timer waits: a report's own timeout, met while the report is still in
	// flight, would end it and have the batch rightly sent a third time
	settings.ReportTimeout = 0
	batcher, err := sidecar.NewQuotaUsageBatcher(t.Context(), host, "evs", settings)
	if err != nil {
		t.Fatal(err)
	}
	defer batcher.Close()

	connect.AssertEqual(t, recorder.Arm(EvsUsageFaultReportAnswerLost, 1), nil)
	connect.AssertEqual(t, batcher.AddTransfer(networkId, "evs", 700), nil)
	connect.AssertEqual(t, batcher.AddStoredDelta(networkId, 4_000), nil)
	deadline := time.After(30 * time.Second)
	for {
		changed := recorder.Changed()
		if batches := recorder.Batches(); 0 < len(batches) && batches[0].Answered {
			break
		}
		// the window, then the retry's wait
		pending, added := clock.WatchTimers()
		if 0 < len(pending) {
			clock.Advance(max(settings.RetryTimeout, pending[0].Sub(clock.Now())))
		}
		select {
		case <-changed:
		case <-added:
		case <-deadline:
			t.Fatal("the batch was not sent again")
		}
	}
	batches := recorder.Batches()
	connect.AssertEqual(t, len(batches), 1)
	connect.AssertEqual(t, batches[0].SendCount, 2)
	connect.AssertEqual(t, recorder.Acted(EvsUsageFaultReportAnswerLost), 1)
	transfer, stored := recorder.Reported(networkId)
	connect.AssertEqual(t, []int64{transfer, stored}, []int64{700, 4_000})
	connect.AssertEqual(t, inner.StoredDelta(networkId), int64(4_000))
	transfer, stored = recorder.Reported(other)
	connect.AssertEqual(t, []int64{transfer, stored}, []int64{0, 0})

	refusal := &sidecar.QuotaRefusal{LimitKey: "storage", Upgrade: true}
	inner.SetStorageRefusal(networkId, refusal)
	connect.AssertEqual(t, recorder.Arm(EvsUsageFaultOverLimitDown, 1), nil)
	if _, err := quota.OverLimit(context.Background()); !errors.Is(err, ErrEvsUsageFault) {
		t.Fatalf("the list's outage: %v", err)
	}
	listed, reads := recorder.StorageRefusal(networkId)
	connect.AssertEqual(t, listed == nil && reads == 0, true)
	if _, err := quota.OverLimit(context.Background()); err != nil {
		t.Fatal(err)
	}
	listed, reads = recorder.StorageRefusal(networkId)
	connect.AssertEqual(t, listed != nil && listed.LimitKey == "storage" && reads == 1, true)
	unlisted, _ := recorder.StorageRefusal(other)
	connect.AssertEqual(t, unlisted == nil, true)
	connect.AssertEqual(t, errors.Is(recorder.Arm("slow", 1), ErrEvsUsageArgs), true)
}

// A batch that never reaches the Quota moves nothing, wakes who waits on the fault, and counts once it is sent again.
func TestEvsUsageRecorderReportOutageAppliesNothing(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	inner := sidecartest.NewFakeQuota(clock, nil, nil)
	recorder := NewEvsUsageRecorder(nil)
	quota := recorder.Quota(inner)
	networkId := connect.Id{1}
	batch := &sidecar.UsageBatch{BatchId: connect.Id{9}, Producer: "evs", WindowStart: clock.Now(),
		Events: []*sidecar.UsageEvent{{NetworkId: networkId, Meter: "evs", StoredByteDelta: 4_000}}}
	connect.AssertEqual(t, recorder.Arm(EvsUsageFaultReportDown, 1), nil)
	changed := recorder.Changed()
	if err := quota.ReportUsage(t.Context(), batch); !errors.Is(err, ErrEvsUsageFault) {
		t.Fatalf("the report's outage: %v", err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("the fault woke nobody")
	}
	connect.AssertEqual(t, recorder.Acted(EvsUsageFaultReportDown), 1)
	connect.AssertEqual(t, inner.StoredDelta(networkId), int64(0))
	_, stored := recorder.Reported(networkId)
	connect.AssertEqual(t, stored, int64(0))
	sent := recorder.Batches()[0]
	connect.AssertEqual(t, sent.Applied || sent.Answered, false)

	connect.AssertEqual(t, quota.ReportUsage(t.Context(), batch), nil)
	connect.AssertEqual(t, inner.StoredDelta(networkId), int64(4_000))
	_, stored = recorder.Reported(networkId)
	connect.AssertEqual(t, stored, int64(4_000))
	sent = recorder.Batches()[0]
	connect.AssertEqual(t, sent.SendCount == 2 && sent.Applied && sent.Answered, true)
}

// Each request's octets add up by the network they counted to, a re-seed's left out, and a recorder told more than it
// keeps says so.
func TestEvsUsageRecorderKeepsTransfersByNetwork(t *testing.T) {
	recorder := NewEvsUsageRecorder(&EvsUsageRecorderSettings{KeptCount: 3})
	networkId := connect.Id{1}
	record := func(network connect.Id, reseed bool) {
		recorder.RecordTransfer(&evsservice.TransferMeterRecord{NetworkId: network, Reseed: reseed,
			RequestHeadByteCount: 100, RequestBodyByteCount: 1_000, ResponseHeadByteCount: 50, ResponseBodyByteCount: 7})
	}
	record(networkId, false)
	record(networkId, true)
	record(connect.Id{2}, false)
	connect.AssertEqual(t, recorder.TransferByteCount(networkId), int64(1_157))
	connect.AssertEqual(t, len(recorder.Transfers(networkId)), 2)
	connect.AssertEqual(t, recorder.Complete(), nil)
	record(networkId, false)
	connect.AssertEqual(t, errors.Is(recorder.Complete(), ErrEvsUsageOverflow), true)
}
