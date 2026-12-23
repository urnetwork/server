package model

import (
	"slices"
	"testing"
	"time"
)

// Clears this process's bucket presence answers, so that a window read sees
// the test's own database.
func testingResetReliabilityWindowPresences() {
	reliabilityWindowPresences.lock.Lock()
	defer reliabilityWindowPresences.lock.Unlock()
	clear(reliabilityWindowPresences.buckets)
	reliabilityWindowPresences.maxBucketNumber = 0
}

// An excused bucket takes all three values of the nearest real bucket before
// it, or after it when there is none before; a real 0 is a source like any
// other real bucket.
func TestFillReliabilityWindowExcused(t *testing.T) {
	for _, c := range []struct {
		name        string
		weights     []float64
		counts      []int
		excused     []bool
		wantWeights []float64
		wantCounts  []int
	}{
		{
			name:        "from the bucket before",
			weights:     []float64{2, 3, 0, 0, 5},
			counts:      []int{2, 3, 0, 0, 5},
			excused:     []bool{false, false, true, true, false},
			wantWeights: []float64{2, 3, 3, 3, 5},
			wantCounts:  []int{2, 3, 3, 3, 5},
		},
		{
			name:        "from the bucket after with none before",
			weights:     []float64{0, 0, 4, 5},
			counts:      []int{0, 0, 4, 5},
			excused:     []bool{true, true, false, false},
			wantWeights: []float64{4, 4, 4, 5},
			wantCounts:  []int{4, 4, 4, 5},
		},
		{
			name:        "a real 0 before is the source",
			weights:     []float64{1, 0, 0, 1},
			counts:      []int{1, 0, 0, 1},
			excused:     []bool{false, false, true, false},
			wantWeights: []float64{1, 0, 0, 1},
			wantCounts:  []int{1, 0, 0, 1},
		},
		{
			name:        "no real bucket",
			weights:     []float64{0, 0},
			counts:      []int{0, 0},
			excused:     []bool{true, true},
			wantWeights: []float64{0, 0},
			wantCounts:  []int{0, 0},
		},
		{
			name:        "nothing excused",
			weights:     []float64{1, 2},
			counts:      []int{1, 2},
			excused:     []bool{false, false},
			wantWeights: []float64{1, 2},
			wantCounts:  []int{1, 2},
		},
		{
			name:        "empty",
			weights:     []float64{},
			counts:      []int{},
			excused:     []bool{},
			wantWeights: []float64{},
			wantCounts:  []int{},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			weights := slices.Clone(c.weights)
			clientCounts := slices.Clone(c.counts)
			// the total counts move with the client counts, from the same source
			totalClientCounts := make([]int, len(c.counts))
			wantTotalClientCounts := make([]int, len(c.wantCounts))
			for i := range c.counts {
				totalClientCounts[i] = 10 * c.counts[i]
				wantTotalClientCounts[i] = 10 * c.wantCounts[i]
			}
			excused := slices.Clone(c.excused)

			fillReliabilityWindowExcused(weights, clientCounts, totalClientCounts, excused)

			if !slices.Equal(weights, c.wantWeights) {
				t.Fatalf("weights %v, want %v", weights, c.wantWeights)
			}
			if !slices.Equal(clientCounts, c.wantCounts) {
				t.Fatalf("client counts %v, want %v", clientCounts, c.wantCounts)
			}
			if !slices.Equal(totalClientCounts, wantTotalClientCounts) {
				t.Fatalf("total client counts %v, want %v", totalClientCounts, wantTotalClientCounts)
			}
			if !slices.Equal(excused, c.excused) {
				t.Fatalf("excused changed to %v", excused)
			}
		})
	}
}

// The process cache reads only buckets it has no current answer for: a
// present bucket stays present, a bucket missing for every network is read
// again after one bucket or when the clock moved back, and buckets older than
// the window's expiration before the newest are dropped.
func TestReliabilityWindowPresenceCache(t *testing.T) {
	cache := newReliabilityWindowPresenceCache()
	now := time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)

	present := map[int64]bool{100: true, 102: true}
	reads := [][]int64{}
	readPresent := func(bucketNumbers []int64) (presentBucketNumbers []int64) {
		reads = append(reads, slices.Clone(bucketNumbers))
		for _, bucketNumber := range bucketNumbers {
			if present[bucketNumber] {
				presentBucketNumbers = append(presentBucketNumbers, bucketNumber)
			}
		}
		return
	}
	missing := func(bucketNumbers []int64, readTime time.Time) []int64 {
		missingBucketNumbers := []int64{}
		for bucketNumber := range cache.missingForEveryNetwork(bucketNumbers, readTime, readPresent) {
			missingBucketNumbers = append(missingBucketNumbers, bucketNumber)
		}
		slices.Sort(missingBucketNumbers)
		return missingBucketNumbers
	}
	expect := func(step string, got []int64, want []int64, wantReads [][]int64) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s: missing %v, want %v", step, got, want)
		}
		if !slices.EqualFunc(reads, wantReads, slices.Equal) {
			t.Fatalf("%s: reads %v, want %v", step, reads, wantReads)
		}
	}

	expect(
		"first read",
		missing([]int64{100, 101, 102, 103}, now),
		[]int64{101, 103},
		[][]int64{{100, 101, 102, 103}},
	)
	expect(
		"within a bucket",
		missing([]int64{100, 101, 102, 103}, now.Add(ReliabilityWindowBucketDuration-time.Second)),
		[]int64{101, 103},
		[][]int64{{100, 101, 102, 103}},
	)

	present[104] = true
	expect(
		"a new bucket alone",
		missing([]int64{101, 104}, now.Add(time.Minute)),
		[]int64{101},
		[][]int64{{100, 101, 102, 103}, {104}},
	)

	// a late write for bucket 101 shows after one bucket; present 100 is kept
	present[101] = true
	expect(
		"after a bucket",
		missing([]int64{100, 101}, now.Add(ReliabilityWindowBucketDuration)),
		[]int64{},
		[][]int64{{100, 101, 102, 103}, {104}, {101}},
	)
	expect(
		"clock moved back",
		missing([]int64{103}, now.Add(-time.Minute)),
		[]int64{103},
		[][]int64{{100, 101, 102, 103}, {104}, {101}, {103}},
	)

	newestBucketNumber := 104 + int64(NetworkWindowExpiration/ReliabilityWindowBucketDuration) + 1
	present[newestBucketNumber] = true
	missing([]int64{newestBucketNumber}, now)
	for _, bucketNumber := range []int64{100, 101, 102, 103, 104} {
		if _, ok := cache.buckets[bucketNumber]; ok {
			t.Fatalf("bucket %d kept past the window's expiration", bucketNumber)
		}
	}
	if _, ok := cache.buckets[newestBucketNumber]; !ok {
		t.Fatalf("newest bucket %d not kept", newestBucketNumber)
	}
}
