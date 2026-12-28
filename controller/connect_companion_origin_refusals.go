package controller

// The companion requests refused because no contract was open in the other
// direction, by the version of the app that asked and by the stream flag of
// its request.
//
// A client asks for a companion for return traffic and for its side messages:
// a network quality hint, a subprotocol answer, a passive peer's p2p signal.
// The request doesn't say which message it is for. Its stream flag narrows it:
// a passive peer's p2p signal always asks without a stream, and every other
// message with the flag of the lane it answers on.
//
// Every label is a closed set whatever a client sends, and none carries an id,
// a name or an address.

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// The most app versions one process counts apart. Past them, a version it
// hasn't seen yet counts as other.
const companionOriginRefusalMaxVersions = 32

var companionOriginRefusalCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connect_companion_origin_refusals_total",
	Help: "Companion contract requests refused for a missing origin, by the asking app's version (its release day for the newest 62 days, else its month; unknown: none declared; other: any other text, or past a process's limit) and by the request's stream flag (true, false, unset).",
}, []string{"version", "stream"})

func init() {
	prometheus.MustRegister(companionOriginRefusalCounter)
}

// Safe for concurrent use.
type companionOriginRefusalCounts struct {
	counter     *prometheus.CounterVec
	maxVersions int

	stateLock sync.Mutex
	versions  map[string]bool
}

func newCompanionOriginRefusalCounts(counter *prometheus.CounterVec, maxVersions int) *companionOriginRefusalCounts {
	return &companionOriginRefusalCounts{
		counter:     counter,
		maxVersions: maxVersions,
		versions:    map[string]bool{},
	}
}

var companionOriginRefusals = newCompanionOriginRefusalCounts(companionOriginRefusalCounter, companionOriginRefusalMaxVersions)

// Counts one refused request at now.
func (self *companionOriginRefusalCounts) count(appVersion string, forceStream *bool, now time.Time) {
	stream := "unset"
	if forceStream != nil {
		stream = "false"
		if *forceStream {
			stream = "true"
		}
	}
	self.counter.WithLabelValues(self.versionLabel(appVersion, now), stream).Inc()
}

func (self *companionOriginRefusalCounts) versionLabel(appVersion string, now time.Time) string {
	version := server.AppVersionLabel(appVersion, now)
	if version == server.AppVersionLabelUnknown || version == server.AppVersionLabelOther {
		return version
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.versions[version] {
		if self.maxVersions <= len(self.versions) {
			return server.AppVersionLabelOther
		}
		self.versions[version] = true
	}
	return version
}
