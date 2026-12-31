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
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// The most release months of older app versions one process counts apart. Past
// them, a month it hasn't seen yet counts as other. A release day is always
// named: server.AppVersionLabel names only the newest 62 days and two ahead, so
// the days are few whatever clients send, and a new release never counts as
// other.
const companionOriginRefusalMaxMonths = 12

var companionOriginRefusalCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connect_companion_origin_refusals_total",
	Help: "Companion contract requests refused for a missing origin, by the asking app's version (its release day for the newest 62 days, else its month; unknown: none declared; other: any other text, or a month past a process's limit) and by the request's stream flag (true, false, unset).",
}, []string{"version", "stream"})

func init() {
	prometheus.MustRegister(companionOriginRefusalCounter)
}

// Safe for concurrent use.
type companionOriginRefusalCounts struct {
	counter   *prometheus.CounterVec
	maxMonths int

	stateLock sync.Mutex
	months    map[string]bool
}

func newCompanionOriginRefusalCounts(counter *prometheus.CounterVec, maxMonths int) *companionOriginRefusalCounts {
	return &companionOriginRefusalCounts{
		counter:   counter,
		maxMonths: maxMonths,
		months:    map[string]bool{},
	}
}

var companionOriginRefusals = newCompanionOriginRefusalCounts(companionOriginRefusalCounter, companionOriginRefusalMaxMonths)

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
	if strings.Count(version, ".") != 1 {
		// a release day, unknown or other
		return version
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.months[version] {
		if self.maxMonths <= len(self.months) {
			return server.AppVersionLabelOther
		}
		self.months[version] = true
	}
	return version
}
