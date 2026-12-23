// Package loopbackpproftest checks a service's loopback pprof listener from
// the service's own start tests: the port its gauge publishes, whether the
// port serves a heap profile, and whether it accepts at all.
package loopbackpproftest

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/internal/loopbackpprof"
)

// The port service's gauge carries in gatherer, or 0 without one.
func Port(t testing.TB, service *loopbackpprof.Service, gatherer prometheus.Gatherer) int {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == service.PortGaugeName() {
			if len(family.Metric) != 1 || 0 < len(family.Metric[0].Label) {
				t.Fatalf("the port gauge has series %v, want one unlabeled", family.Metric)
			}
			return int(family.Metric[0].GetGauge().GetValue())
		}
	}
	return 0
}

// Whether the loopback port answers a GET of the heap profile with a
// profile.
func ServesHeapProfile(port int) bool {
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		// a hang guard: a heap profile does not wait on time
		Timeout: 60 * time.Second,
	}
	response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/debug/pprof/heap", port))
	if err != nil {
		return false
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		return false
	}
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return false
	}
	decoded, err := io.ReadAll(reader)
	return err == nil && bytes.Contains(decoded, []byte("inuse_space"))
}

// Whether the loopback port accepts a connection.
func Accepts(port int) bool {
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
