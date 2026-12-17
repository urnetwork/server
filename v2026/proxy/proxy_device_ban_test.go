package proxy

// The ban worker (proxy_device_ban.go): a report never blocks the reporting
// device, each client is recorded once however often it reports, a failed
// record is tried again up to the try count, and a client whose record failed
// can be queued again. The record itself is replaced, so these need no
// database; the database tests are in proxy_device_ban_db_test.go.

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

func newProxyDeviceBansTest(t *testing.T, tryCount int) (*proxyDeviceBans, chan server.Id) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultProxyDeviceManagerSettings()
	settings.NetworkBanTryCount = tryCount
	settings.NetworkBanRetryTimeout = 0
	bans := newProxyDeviceBans(ctx, settings)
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
// recorded once, in report order, however often it reports.
func TestProxyDeviceBansRecordEachClientOnceOffTheReporter(t *testing.T) {
	bans, finished := newProxyDeviceBansTest(t, 1)
	recorder := &proxyDeviceBansTestRecorder{}
	release := make(chan struct{})
	bans.ban = func(ctx context.Context, clientId server.Id) {
		recorder.add(clientId)
		<-release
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
	bans.ban = func(ctx context.Context, clientId server.Id) {
		recorder.add(clientId)
		if len(recorder.take()) < 3 {
			panic(errors.New("the test database is away"))
		}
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
	bans.ban = func(ctx context.Context, clientId server.Id) {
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
