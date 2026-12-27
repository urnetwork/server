package server

// FileClusterSettings.ListAgainTimeout: a LIST the store refuses for a moment as not surely whole, 503 SlowDownRead, is
// asked again, and one it goes on refusing, or that fails any other way, is its caller's error.

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"
)

// Clusters of three hosts over store, holding seg/r/0/_ on meta-1, whose List waits a millisecond before it first asks
// again. The clusters' Clock stands still.
func newFileClusterListAgainCluster(t *testing.T, store *fakeS3, listAgainTimeout time.Duration) *FileCluster {
	t.Helper()
	store.objects["meta-bucket/seg/r/0/_"] = &fakeS3Object{body: []byte("synthetic"), etag: "etag-synthetic"}
	settings := fileClusterTestSettings(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()))
	settings.NoChecks = true
	settings.ListAgainTimeout = listAgainTimeout
	settings.ListAgainWait = time.Millisecond
	endpoints := []string{"host-a.example:9000", "host-b.example:9000", "host-c.example:9000"}
	hostIndex := 0
	clusters, err := newFileClusters(t.Context(), fileClusterTestConfigs(endpoints...), settings, func(tls bool) (http.RoundTripper, error) {
		host := endpoints[hostIndex%len(endpoints)]
		hostIndex += 1
		return store.transport(host), nil
	}, func() *SidecarConfig { return &SidecarConfig{} })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clusters.Close)
	return clusters.clusterIdClusters["meta-1"]
}

func (self *fakeS3) requestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.requests)
}

// Two refusals, then an answer: the List gives the whole page, each request having gone to the next host, and marks
// none of them failed, since each answered.
func TestFileClusterListAsksAgainWhatTheStoreRefused(t *testing.T) {
	store := newFakeS3(1, "build-1")
	cluster := newFileClusterListAgainCluster(t, store, time.Minute)
	store.refuseLists = 2
	objects, more, err := cluster.List(t.Context(), "seg/r/", "", 10)
	if err != nil {
		t.Fatalf("a List refused twice: %v", err)
	}
	if len(objects) != 1 || objects[0].Key != "seg/r/0/_" || more {
		t.Fatalf("a List refused twice gave %d keys, more %v", len(objects), more)
	}
	hosts := map[string]bool{}
	requests := store.takeRequests()
	for _, request := range requests {
		hosts[request.host] = true
		if request.deadline == "" {
			t.Error("a LIST carried no deadline")
		}
	}
	if len(requests) != 3 || len(hosts) != 3 {
		t.Errorf("%d requests to %d hosts, want 3 to 3", len(requests), len(hosts))
	}
	for _, host := range cluster.picker.hosts {
		if host.failedAtNanos.Load() != 0 {
			t.Error("a refusal that passed marked its host failed")
		}
	}
}

// A set past its line is refused at every try: the List ends with the store's 503 once its time is out, never with a
// page of nothing.
func TestFileClusterListRefusedToTheEndIsAnError(t *testing.T) {
	store := newFakeS3(1, "build-1")
	cluster := newFileClusterListAgainCluster(t, store, 20*time.Millisecond)
	store.refuseLists = -1
	objects, _, err := cluster.List(t.Context(), "seg/r/", "", 10)
	if !fileClusterListRefused(err) || objects != nil {
		t.Fatalf("a List refused throughout: %v, %d keys", err, len(objects))
	}
	// waits of 1, 2, 4 and 8 ms fit in 20 ms, and the next does not, however fast the store answers
	if requests := store.takeRequests(); 5 < len(requests) {
		t.Errorf("%d requests, want at most 5", len(requests))
	}
}

// Asked once: with no time to ask again, on any other 503, and on a host that gives no answer.
func TestFileClusterListAsksOnceForAnyOtherFailure(t *testing.T) {
	for _, c := range []struct {
		name             string
		listAgainTimeout time.Duration
		fail             func(store *fakeS3)
	}{
		{name: "no time to ask again", fail: func(store *fakeS3) { store.refuseLists = -1 }},
		{name: "another 503", listAgainTimeout: time.Minute, fail: func(store *fakeS3) { store.failStatus = http.StatusServiceUnavailable }},
		{name: "no answer", listAgainTimeout: time.Minute, fail: func(store *fakeS3) {
			for _, host := range []string{"host-a.example:9000", "host-b.example:9000", "host-c.example:9000"} {
				store.downHosts[host] = true
			}
		}},
	} {
		store := newFakeS3(1, "build-1")
		cluster := newFileClusterListAgainCluster(t, store, c.listAgainTimeout)
		c.fail(store)
		if _, _, err := cluster.List(t.Context(), "seg/r/", "", 10); err == nil {
			t.Errorf("%s: no error", c.name)
		}
		if requests := store.takeRequests(); len(requests) != 1 {
			t.Errorf("%s: %d requests, want 1", c.name, len(requests))
		}
	}
}

// A caller that ends its List while it waits to ask again gets its ctx's error, and nothing more is sent.
func TestFileClusterListEndsWithItsCallerBetweenAsks(t *testing.T) {
	store := newFakeS3(1, "build-1")
	cluster := newFileClusterListAgainCluster(t, store, 2*time.Hour)
	cluster.clusters.settings.ListAgainWait = time.Hour
	store.refuseLists = -1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listed := make(chan error, 1)
	go func() {
		_, _, err := cluster.List(ctx, "seg/r/", "", 10)
		listed <- err
	}()
	for store.requestCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-listed; !errors.Is(err, context.Canceled) {
		t.Fatalf("a List whose caller ended: %v", err)
	}
	if count := store.requestCount(); count != 1 {
		t.Errorf("%d requests, want 1", count)
	}
}
