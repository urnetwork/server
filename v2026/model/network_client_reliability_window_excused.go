// The buckets of a network's reliability window that no network has a row
// for, and how GET /network/reliability draws them.
//
// network_connection_reliability_window holds a row per network per bucket in
// which any of the network's clients reported in a usable block
// (UpdateNetworkReliabilityWindow). A block excused as a platform event
// (readReliabilityExcusedBlocks) counts toward neither a weight's numerator
// nor its denominator, so a bucket whose every block is excused has no row for
// any network, and neither has a bucket the drain never covered. Every
// network's window then lacks the same bucket. Drawn as 0, it showed the same
// outage on every provider's chart at the same moment and lowered every mean,
// while scores, admission and rewards excused those minutes. A bucket that
// lacks a row only for this network is the network's own outage, and stays 0.
//
// An excused bucket keeps values, so that installed apps, which plot the
// arrays as they are, draw no dip: its weight and client counts come from the
// network's nearest bucket that is not excused, the one before it or, with
// none before, the one after (fillReliabilityWindowExcused). The `excused`
// flags mark these buckets for clients that draw a gap instead, and the mean
// leaves them out.
//
// Whether any network has a row for a bucket is read through a process cache
// (reliabilityWindowPresenceCache), so a request adds at most one statement,
// an index probe per bucket this process has not looked up yet, and none once
// it has. Main's window table is never scanned across networks per request.
//
// Safe for concurrent use.
package model

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Whether any network had a row for each bucket of
// network_connection_reliability_window, as this process last read it.
//
// The reader asks only about buckets before a network's newest row, and those
// are complete: the window task writes every network's rows for a bucket in
// one statement, and recomputes its trailing partial bucket on the next run,
// whose range overlaps. So an answer does not change, except through a late
// write such as a backfill. A present bucket is kept until it ages out of the
// window. A bucket missing for every network is read again after
// ReliabilityWindowBucketDuration, so a late write can hide a network's own
// outage for at most one bucket.
type reliabilityWindowPresenceCache struct {
	lock    sync.Mutex
	buckets map[int64]reliabilityWindowPresence
	// the newest bucket stored: buckets older than the window's expiration
	// before it are dropped
	maxBucketNumber int64
}

// What one read of a bucket found.
type reliabilityWindowPresence struct {
	present  bool
	readTime time.Time
}

var reliabilityWindowPresences = newReliabilityWindowPresenceCache()

func newReliabilityWindowPresenceCache() *reliabilityWindowPresenceCache {
	return &reliabilityWindowPresenceCache{
		buckets: map[int64]reliabilityWindowPresence{},
	}
}

// Whether the answer still stands at now: a present bucket's always does, a
// missing bucket's for one bucket after its read, and never when the clock
// moved back before the read.
func (self reliabilityWindowPresence) current(now time.Time) bool {
	if self.present {
		return true
	}
	return !now.Before(self.readTime) && now.Sub(self.readTime) < ReliabilityWindowBucketDuration
}

// The buckets of bucketNumbers that no network has a row for. The buckets
// without a current answer are read in one call of readPresent, outside the
// lock; concurrent callers may read the same bucket twice, which is harmless.
func (self *reliabilityWindowPresenceCache) missingForEveryNetwork(
	bucketNumbers []int64,
	now time.Time,
	readPresent func(bucketNumbers []int64) (presentBucketNumbers []int64),
) (missingBucketNumbers map[int64]bool) {
	missingBucketNumbers = map[int64]bool{}
	unreadBucketNumbers := []int64{}
	func() {
		self.lock.Lock()
		defer self.lock.Unlock()
		for _, bucketNumber := range bucketNumbers {
			if presence, ok := self.buckets[bucketNumber]; ok && presence.current(now) {
				if !presence.present {
					missingBucketNumbers[bucketNumber] = true
				}
			} else {
				unreadBucketNumbers = append(unreadBucketNumbers, bucketNumber)
			}
		}
	}()
	if len(unreadBucketNumbers) == 0 {
		return
	}

	presentBucketNumbers := map[int64]bool{}
	for _, bucketNumber := range readPresent(unreadBucketNumbers) {
		presentBucketNumbers[bucketNumber] = true
	}

	self.lock.Lock()
	defer self.lock.Unlock()
	for _, bucketNumber := range unreadBucketNumbers {
		present := presentBucketNumbers[bucketNumber]
		self.buckets[bucketNumber] = reliabilityWindowPresence{
			present:  present,
			readTime: now,
		}
		if !present {
			missingBucketNumbers[bucketNumber] = true
		}
		self.maxBucketNumber = max(self.maxBucketNumber, bucketNumber)
	}
	minBucketNumber := self.maxBucketNumber - int64(NetworkWindowExpiration/ReliabilityWindowBucketDuration)
	maps.DeleteFunc(self.buckets, func(bucketNumber int64, _ reliabilityWindowPresence) bool {
		return bucketNumber < minBucketNumber
	})
	return
}

// The buckets of bucketNumbers that some network has a row for. Each bucket is
// one probe of network_connection_reliability_window_bucket_number that stops
// at its first row, so the read grows with the list, not with the networks.
// The LIMIT keeps the probe a nested loop whatever the estimates.
func readReliabilityWindowPresentBuckets(
	ctx context.Context,
	query server.PgCanQuery,
	bucketNumbers []int64,
) (presentBucketNumbers []int64) {
	result, err := query.Query(
		ctx,
		`
		SELECT probe.bucket_number
		FROM unnest($1::bigint[]) AS probe(bucket_number)
		CROSS JOIN LATERAL (
			SELECT 1
			FROM network_connection_reliability_window
			WHERE network_connection_reliability_window.bucket_number = probe.bucket_number
			LIMIT 1
		) present
		`,
		bucketNumbers,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var bucketNumber int64
			server.Raise(result.Scan(&bucketNumber))
			presentBucketNumbers = append(presentBucketNumbers, bucketNumber)
		}
	})
	return
}

// Fills each excused bucket's weight and client counts from the nearest bucket
// before it that is not excused, or, with none before, the nearest after. A
// bucket that is not excused is real even at 0 (the network's own outage), so
// a platform event right after an outage continues the outage rather than
// drawing a recovery. With no real bucket the values stay 0.
func fillReliabilityWindowExcused(
	reliabilityWeights []float64,
	clientCounts []int,
	totalClientCounts []int,
	excused []bool,
) {
	sourceIndex := slices.Index(excused, false)
	if sourceIndex < 0 {
		return
	}
	for i := range excused {
		if !excused[i] {
			sourceIndex = i
			continue
		}
		reliabilityWeights[i] = reliabilityWeights[sourceIndex]
		clientCounts[i] = clientCounts[sourceIndex]
		totalClientCounts[i] = totalClientCounts[sourceIndex]
	}
}
