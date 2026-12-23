// Exhaustion refusals are attributed to their payer within bounds: a fixed
// hash bucket on a counter, the distinct payers and the payer with the most
// refusals over a window (subscription_redis_exhausted_payer_attribution.go).
// Database free.
package model

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// Synthetic payers whose buckets differ from `payerId`'s.
func exhaustedPayerOthers(payerId server.Id, count int) []server.Id {
	others := []server.Id{}
	for len(others) < count {
		otherId := server.NewId()
		if exhaustedPayerBucket(otherId) != exhaustedPayerBucket(payerId) {
			others = append(others, otherId)
		}
	}
	return others
}

// One payer refused 90 times and ten others once each in a minute, as one
// free provider network out of balance beside ordinary out-of-data users.
// Its 90 refusals are counted in its one bucket, the others in theirs, and
// the minute is summarized as 100 refusals by 11 payers, 90 by the one. A
// payer the list keeps with the census for its hold, which note does not list
// again, is still counted. Before, a refusal was counted only by cause, so
// nothing told one payer's refusals from a fleet's.
func TestExhaustionRefusalsAreCountedByTheirPayer(t *testing.T) {
	start := time.Unix(1_000_020, 0)
	attribution := newExhaustedPayerAttribution(DefaultExhaustedPayerAttributionSettings())
	payers := newRedisExhaustedPayers(5*time.Second, 16)
	payers.attribution = attribution

	payerId := server.NewId()
	others := exhaustedPayerOthers(payerId, 10)
	bucket := exhaustedPayerBucket(payerId)
	before := testutil.ToFloat64(exhaustedPayerRefusalCounter.WithLabelValues(bucket))
	payers.noteUnproven(payerId, start)
	for index := range 90 {
		payers.note(payerId, start.Add(time.Duration(index)*100*time.Millisecond))
	}
	for _, otherId := range others {
		payers.note(otherId, start.Add(20*time.Second))
	}
	if counted := testutil.ToFloat64(exhaustedPayerRefusalCounter.WithLabelValues(bucket)) - before; counted != 90 {
		t.Fatalf("the payer's bucket counted %v refusals, want 90", counted)
	}

	if summary := attribution.last(start.Add(30 * time.Second)); summary.refusalCount != 0 {
		t.Fatalf("a running window was summarized: %+v", summary)
	}
	summary := attribution.last(start.Add(60 * time.Second))
	if summary.refusalCount != 100 || summary.payerCount != 11 || summary.topPayerId != payerId || summary.topCount != 90 {
		t.Fatalf("summary %+v, want 100 refusals by 11 payers, 90 by the one", summary)
	}
	if summary := attribution.last(start.Add(130 * time.Second)); summary.refusalCount != 0 || summary.payerCount != 0 {
		t.Fatalf("a window without refusals kept the last ones: %+v", summary)
	}
}

// A window counts at most MaxPayerCount payers by id; the refusals of a payer
// past it still count in the window and in its bucket.
func TestExhaustedPayerAttributionIsBounded(t *testing.T) {
	start := time.Unix(1_000_020, 0)
	attribution := newExhaustedPayerAttribution(&ExhaustedPayerAttributionSettings{Window: time.Minute, MaxPayerCount: 2})
	ids := []server.Id{server.NewId(), server.NewId(), server.NewId()}
	thirdBucket := exhaustedPayerBucket(ids[2])
	before := testutil.ToFloat64(exhaustedPayerRefusalCounter.WithLabelValues(thirdBucket))
	for _, payerId := range ids {
		attribution.refused(payerId, start)
	}
	attribution.refused(ids[2], start)
	if counted := testutil.ToFloat64(exhaustedPayerRefusalCounter.WithLabelValues(thirdBucket)) - before; counted < 2 {
		t.Fatalf("the third payer's bucket counted %v refusals, want at least 2", counted)
	}
	summary := attribution.last(start.Add(time.Minute))
	if summary.refusalCount != 4 || summary.payerCount != 2 || len(attribution.payerCounts) != 0 {
		t.Fatalf("summary %+v, want 4 refusals by 2 counted payers, and an empty next window", summary)
	}
}

// A payer's bucket is a fixed function of its id, so it is the same in every
// process and release, and the label set is the 32 values 00 to 31.
func TestExhaustedPayerBucketIsFixed(t *testing.T) {
	payerId, err := server.ParseId("01020304-0506-0708-090a-0b0c0d0e0f10")
	if err != nil {
		t.Fatal(err)
	}
	if bucket := exhaustedPayerBucket(payerId); bucket != "21" {
		t.Fatalf("bucket %s, want 21: the hash changed, so every payer's bucket moved", bucket)
	}
	seen := map[string]bool{}
	for range 4096 {
		bucket := exhaustedPayerBucket(server.NewId())
		if len(bucket) != 2 || bucket < "00" || "31" < bucket {
			t.Fatalf("bucket %q is outside 00 to 31", bucket)
		}
		seen[bucket] = true
	}
	if len(seen) != exhaustedPayerBucketCount {
		t.Fatalf("%d buckets seen in 4096 payers, want all %d", len(seen), exhaustedPayerBucketCount)
	}
}
