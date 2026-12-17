package nginx

// The TLS version of the requests the front answers (owner: s-http):
// urnetwork_front_tls_requests_total, by the service a request is for, by its
// path when the settings count that path on its own
// (TlsSettings.VersionCountPaths), and by the version its connection
// negotiated. Before the front's oldest version is raised, it shows which
// services still negotiate TLS 1.2, and which partners do, each by the path
// it posts its notifications to. Connect's front_tls_handshakes_total counts
// the same versions by connection, with no service.
//
// Labels come only from the route table, the settings and the fixed version
// set. A request's path is compared with the counted paths and never written,
// so neither a hidden route prefix nor anything a client sent reaches a label
// (checkTlsVersionCountPaths). As with the request counter, a request's count
// takes no lookup by labels: each series is resolved on its first request
// and kept, so series appear only once seen.

import (
	"crypto/tls"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// The version labels, by frontTlsVersionIndex: other, then TLS 1.2 and TLS
// 1.3, the values connect's front_tls_handshakes_total uses.
var frontTlsVersions = [...]string{"other", "tls1.2", "tls1.3"}

// The index of a negotiated version's label in frontTlsVersions.
func frontTlsVersionIndex(version uint16) int {
	switch version {
	case tls.VersionTLS12:
		return 1
	case tls.VersionTLS13:
		return 2
	default:
		return 0
	}
}

// The path label of a request whose path is not counted on its own.
const frontTlsOtherPath = "other"

// One resolved series.
type frontTlsRequestSeries struct {
	requests prometheus.Counter
}

// The series of one service label and path label, by version. Safe for
// concurrent use.
type frontTlsPathRequestMetrics struct {
	metrics *frontMetrics
	service string
	path    string
	series  [len(frontTlsVersions)]atomic.Pointer[frontTlsRequestSeries]
}

// Counts one request whose connection negotiated version. Requests that
// race to resolve a series get the same one: the vector keeps one per label
// set, and the first stored is kept.
func (self *frontTlsPathRequestMetrics) count(version uint16) {
	versionIndex := frontTlsVersionIndex(version)
	slot := &self.series[versionIndex]
	series := slot.Load()
	if series == nil {
		series = &frontTlsRequestSeries{
			requests: self.metrics.tlsRequests.WithLabelValues(self.service, self.path, frontTlsVersions[versionIndex]),
		}
		if !slot.CompareAndSwap(nil, series) {
			series = slot.Load()
		}
	}
	series.requests.Inc()
}

// The series of one service label: of each counted path, of every other
// path, and of a request refused before its path was read.
type frontTlsServiceRequestMetrics struct {
	countedPathRequestMetrics map[string]*frontTlsPathRequestMetrics
	otherPathRequestMetrics   *frontTlsPathRequestMetrics
	noPathRequestMetrics      *frontTlsPathRequestMetrics
}

// The series of every service label of a route table, the no service label
// included. Read-only once built, so safe for concurrent use.
type frontTlsRequestMetricsTable struct {
	serviceRequestMetrics map[string]*frontTlsServiceRequestMetrics
}

// The table of the services of routes, over metrics, with countPaths
// counted on their own.
func newFrontTlsRequestMetricsTable(metrics *frontMetrics, routes *routeHttpTable, countPaths []string) *frontTlsRequestMetricsTable {
	newPathRequestMetrics := func(service string, path string) *frontTlsPathRequestMetrics {
		return &frontTlsPathRequestMetrics{
			metrics: metrics,
			service: service,
			path:    path,
		}
	}
	newServiceRequestMetrics := func(service string) *frontTlsServiceRequestMetrics {
		serviceRequestMetrics := &frontTlsServiceRequestMetrics{
			countedPathRequestMetrics: map[string]*frontTlsPathRequestMetrics{},
			otherPathRequestMetrics:   newPathRequestMetrics(service, frontTlsOtherPath),
			noPathRequestMetrics:      newPathRequestMetrics(service, routeHttpNoLabel),
		}
		for _, countPath := range countPaths {
			serviceRequestMetrics.countedPathRequestMetrics[countPath] = newPathRequestMetrics(service, countPath)
		}
		return serviceRequestMetrics
	}
	table := &frontTlsRequestMetricsTable{
		serviceRequestMetrics: map[string]*frontTlsServiceRequestMetrics{
			routeHttpNoLabel: newServiceRequestMetrics(routeHttpNoLabel),
		},
	}
	for _, routeService := range routes.services {
		service := routeService.service.Name
		table.serviceRequestMetrics[service] = newServiceRequestMetrics(service)
	}
	return table
}

// Counts one request over TLS for the service label service, whose
// connection negotiated version. pathRead is false for a request refused
// before its path was read, whose path is then not looked at. A service label
// the table doesn't hold counts as no service.
func (self *frontTlsRequestMetricsTable) count(service string, path string, pathRead bool, version uint16) {
	serviceRequestMetrics, ok := self.serviceRequestMetrics[service]
	if !ok {
		serviceRequestMetrics = self.serviceRequestMetrics[routeHttpNoLabel]
	}
	pathRequestMetrics := serviceRequestMetrics.noPathRequestMetrics
	if pathRead {
		pathRequestMetrics = serviceRequestMetrics.otherPathRequestMetrics
		if countedPathRequestMetrics, ok := serviceRequestMetrics.countedPathRequestMetrics[path]; ok {
			pathRequestMetrics = countedPathRequestMetrics
		}
	}
	pathRequestMetrics.count(version)
}

// Refuses counted paths that would put a hidden route prefix in a label: a
// path that doesn't start with /, or that starts with a hidden prefix of the
// lb or of a service. No error names a prefix.
func checkTlsVersionCountPaths(countPaths []string, routeTable *RouteTable) error {
	hiddenPrefixes := slices.Clone(routeTable.Lb.RoutePrefixes)
	for _, service := range routeTable.Services {
		hiddenPrefixes = append(hiddenPrefixes, service.RoutePrefixes...)
	}
	for i, countPath := range countPaths {
		if !strings.HasPrefix(countPath, "/") {
			return fmt.Errorf("lbalt front: counted tls path %d must start with /", i)
		}
		for _, hiddenPrefix := range hiddenPrefixes {
			if hiddenPrefix == "" {
				continue
			}
			if countPath == hiddenPrefix || strings.HasPrefix(countPath, hiddenPrefix+"/") {
				return fmt.Errorf("lbalt front: counted tls path %d starts with a hidden route prefix", i)
			}
		}
	}
	return nil
}
