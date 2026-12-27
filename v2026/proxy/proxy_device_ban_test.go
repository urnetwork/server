package proxy

// The ban worker (proxy_device_ban.go): a report never blocks the reporting
// device, a client is recorded once while it waits however often it reports,
// and not again until its record's quiet time ends (the warning's fix window;
// never for a banned network), a failed record is tried again up to the try
// count, and a client whose record failed can be queued again. The record and
// the clock are replaced, so these need no database and wait on no real time;
// the database tests are in proxy_device_ban_db_test.go.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

type proxyDeviceBansTestRecorder struct {
	stateLock sync.Mutex
	calls     []server.Id
}

func (self *proxyDeviceBansTestRecorder) add(clientId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls = append(self.calls, clientId)
}

func (self *proxyDeviceBansTestRecorder) take() []server.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.calls)
}

// The test's start time.
var proxyDeviceBansTestStart = time.Date(2026, time.March, 1, 12, 30, 0, 0, time.UTC)

// A clock the test sets.
type networkBanWarningTestClock struct {
	stateLock sync.Mutex
	now       time.Time
}

func (self *networkBanWarningTestClock) set(now time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = now
}

func (self *networkBanWarningTestClock) get() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func newProxyDeviceBansTest(t *testing.T, tryCount int) (*proxyDeviceBans, chan server.Id) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultProxyDeviceManagerSettings()
	settings.NetworkBanTryCount = tryCount
	settings.NetworkBanRetryTimeout = 0
	bans := newProxyDeviceBans(ctx, settings)
	now := networkBanWarningTestClock{}
	now.set(proxyDeviceBansTestStart)
	bans.now = now.get
	finished := make(chan server.Id, 64)
	bans.afterRecordForTest = func(clientId server.Id, recorded bool) {
		finished <- clientId
	}
	t.Cleanup(func() {
		cancel()
		<-bans.done
	})
	return bans, finished
}

func requireProxyDeviceBansFinished(t *testing.T, finished <-chan server.Id, want server.Id) {
	t.Helper()
	select {
	case clientId := <-finished:
		if clientId != want {
			t.Fatalf("the worker finished %s, want %s", clientId, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worker did not finish the client")
	}
}

// Reports return at once while a record is in progress, and each client is
// recorded once, in report order, however often it reports while it waits.
func TestProxyDeviceBansRecordEachClientOnceOffTheReporter(t *testing.T) {
	bans, finished := newProxyDeviceBansTest(t, 1)
	recorder := &proxyDeviceBansTestRecorder{}
	release := make(chan struct{})
	bans.recordAttempt = func(ctx context.Context, clientId server.Id, now time.Time) time.Time {
		recorder.add(clientId)
		<-release
		return proxyDeviceBansForever
	}

	first, second := server.NewId(), server.NewId()
	bans.report(first)
	// the worker holds the first record until released; the reports below
	// return without waiting for it
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		for range 10 {
			bans.report(first)
			bans.report(second)
		}
	}()
	select {
	case <-reported:
	case <-time.After(10 * time.Second):
		t.Fatal("a report waited for a record")
	}
	close(release)
	requireProxyDeviceBansFinished(t, finished, first)
	requireProxyDeviceBansFinished(t, finished, second)
	if calls := recorder.take(); !slices.Equal(calls, []server.Id{first, second}) {
		t.Fatalf("records = %v, want each client once in report order", calls)
	}
}

// A failed record is tried again, up to the try count.
func TestProxyDeviceBansRetryAFailedRecord(t *testing.T) {
	bans, finished := newProxyDeviceBansTest(t, 5)
	recorder := &proxyDeviceBansTestRecorder{}
	bans.recordAttempt = func(ctx context.Context, clientId server.Id, now time.Time) time.Time {
		recorder.add(clientId)
		if len(recorder.take()) < 3 {
			panic(errors.New("the test database is away"))
		}
		return proxyDeviceBansForever
	}
	clientId := server.NewId()
	bans.report(clientId)
	requireProxyDeviceBansFinished(t, finished, clientId)
	if calls := recorder.take(); len(calls) != 3 {
		t.Fatalf("records = %d, want two failures and a success", len(calls))
	}
}

// A client whose record failed every try is not lost: a later report queues
// it again.
func TestProxyDeviceBansRequeueAfterTheLastTryFails(t *testing.T) {
	bans, finished := newProxyDeviceBansTest(t, 2)
	recorder := &proxyDeviceBansTestRecorder{}
	bans.recordAttempt = func(ctx context.Context, clientId server.Id, now time.Time) time.Time {
		recorder.add(clientId)
		panic(errors.New("the test database is away"))
	}
	clientId := server.NewId()
	bans.report(clientId)
	requireProxyDeviceBansFinished(t, finished, clientId)
	bans.report(clientId)
	requireProxyDeviceBansFinished(t, finished, clientId)
	if calls := recorder.take(); len(calls) != 4 {
		t.Fatalf("records = %d, want two tries for each of the two reports", len(calls))
	}
}

// A warned network's client is quiet until its warning's fix window ends: its
// reports in the window queue nothing, and its first report from the window's
// end is recorded again, at the clock's time. A client of a banned network is
// quiet for good.
func TestProxyDeviceBansQuietUntilTheFixWindowEnds(t *testing.T) {
	bans, finished := newProxyDeviceBansTest(t, 1)
	clock := &networkBanWarningTestClock{}
	clock.set(proxyDeviceBansTestStart)
	bans.now = clock.get
	recordTimes := make(chan time.Time, 16)
	warned, banned := server.NewId(), server.NewId()
	fixWindowEnd := proxyDeviceBansTestStart.Add(24 * time.Hour)
	bans.recordAttempt = func(ctx context.Context, clientId server.Id, now time.Time) time.Time {
		recordTimes <- now
		if clientId == banned {
			return proxyDeviceBansForever
		}
		return fixWindowEnd
	}
	requireRecordTime := func(want time.Time) {
		t.Helper()
		select {
		case at := <-recordTimes:
			if !at.Equal(want) {
				t.Fatalf("recorded at %s, want %s", at, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no record")
		}
	}

	bans.report(warned)
	requireProxyDeviceBansFinished(t, finished, warned)
	requireRecordTime(proxyDeviceBansTestStart)
	bans.report(banned)
	requireProxyDeviceBansFinished(t, finished, banned)
	requireRecordTime(proxyDeviceBansTestStart)

	for _, at := range []time.Time{proxyDeviceBansTestStart.Add(time.Hour), fixWindowEnd.Add(-time.Second)} {
		clock.set(at)
		bans.report(warned)
		bans.report(banned)
	}
	// nothing was queued: a client reported after them is the next record
	sentinel := server.NewId()
	bans.report(sentinel)
	requireProxyDeviceBansFinished(t, finished, sentinel)
	requireRecordTime(fixWindowEnd.Add(-time.Second))

	clock.set(fixWindowEnd)
	bans.report(warned)
	requireProxyDeviceBansFinished(t, finished, warned)
	requireRecordTime(fixWindowEnd)

	clock.set(proxyDeviceBansTestStart.Add(365 * 24 * time.Hour))
	bans.report(banned)
	bans.report(sentinel)
	requireProxyDeviceBansFinished(t, finished, sentinel)
	requireRecordTime(proxyDeviceBansTestStart.Add(365 * 24 * time.Hour))
	select {
	case at := <-recordTimes:
		t.Fatalf("a client of a banned network was recorded again at %s", at)
	default:
	}
}
