//go:build unix

package search

// What the flat index costs, and what the index it replaced costs
// (legacySearchLocal), with the same made-up data. A search uses several
// processors at once, so read cpu-ns/op: the time of all of them together.
//
// SEARCH_LOCAL_PLACES and SEARCH_LOCAL_NAMES set how many places and names
// there are. 78000 places are about what Main has. The old index takes 36 KB
// of memory for each place and 1.1 KB for each name.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/lookalike"
)

// An index that a benchmark can fill and search.
type benchmarkIndex struct {
	name string
	set  func(value SearchValue)
	// how many results there are, or whether there is one when one is enough
	search func(query string, distance int, oneIsEnough bool, options ...any) int
}

func benchmarkIndexes(searchType SearchType, minAliasLength int) []func() benchmarkIndex {
	ctx := context.Background()
	return []func() benchmarkIndex{
		func() benchmarkIndex {
			searchLocal := snapshotTestSearchType(8, searchType, minAliasLength)
			return benchmarkIndex{
				name: "flat",
				set: func(value SearchValue) {
					searchLocal.index(&SearchValueUpdate{SearchValue: value})
				},
				search: func(query string, distance int, oneIsEnough bool, options ...any) int {
					n := 0
					if oneIsEnough {
						n = 1
					}
					return len(searchLocal.aroundIdsRawN(ctx, query, distance, n, options...))
				},
			}
		},
		func() benchmarkIndex {
			legacy := newLegacySearchLocal(searchType, minAliasLength, 8)
			return benchmarkIndex{
				name: "old",
				set: func(value SearchValue) {
					legacy.index(&SearchValueUpdate{SearchValue: value})
				},
				search: func(query string, distance int, oneIsEnough bool, options ...any) int {
					n := 0
					if oneIsEnough {
						n = 1
					}
					return len(legacy.aroundIdsRawN(ctx, query, distance, n, options...))
				},
			}
		},
	}
}

func benchmarkCount(b *testing.B, name string, defaultCount int) int {
	text := os.Getenv(name)
	if text == "" {
		return defaultCount
	}
	count, err := strconv.Atoi(text)
	if err != nil {
		b.Fatal(err)
	}
	return count
}

func benchmarkPlaceValues(b *testing.B) []SearchValue {
	values := []SearchValue{}
	for i, searchStrings := range syntheticPlaces(benchmarkCount(b, "SEARCH_LOCAL_PLACES", 5000)) {
		for valueVariant, searchString := range searchStrings {
			values = append(values, SearchValue{
				Value:        searchString,
				ValueId:      syntheticValueId(i),
				ValueVariant: valueVariant,
			})
		}
	}
	return values
}

func benchmarkNameValues(b *testing.B) []SearchValue {
	values := []SearchValue{}
	for i, name := range syntheticNetworkNames(benchmarkCount(b, "SEARCH_LOCAL_NAMES", 50000)) {
		values = append(values, SearchValue{
			Value:   name,
			ValueId: syntheticValueId(i),
		})
	}
	return values
}

// The processor time that the process has used.
func processCpuTime(t testing.TB) time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// Runs do in the loop of the benchmark, and reports the processor time that
// the process used for each time.
func benchmarkCpu(b *testing.B, do func()) {
	b.ReportAllocs()
	runtime.GC()
	startCpuTime := processCpuTime(b)
	for b.Loop() {
		do()
	}
	cpuTime := processCpuTime(b) - startCpuTime
	b.ReportMetric(float64(cpuTime.Nanoseconds())/float64(b.N), "cpu-ns/op")
}

// A search for a place, as the list of providers makes it.
func BenchmarkSearchLocalPlaces(b *testing.B) {
	values := benchmarkPlaceValues(b)
	for _, newIndex := range benchmarkIndexes(SearchTypePrefix, 3) {
		index := newIndex()
		for _, value := range values {
			index.set(value)
		}
		for _, query := range []string{"san", "marlo", "unmatched", values[0].Value} {
			b.Run(fmt.Sprintf("%s/%s", index.name, query), func(b *testing.B) {
				benchmarkCpu(b, func() {
					index.search(query, 2, false, OptMostLikley(30))
				})
			})
		}
	}
}

// Whether a network name is free, as a new network asks it: for a free name,
// which reads the whole index, and for a name that is taken.
func BenchmarkSearchLocalNetworkNames(b *testing.B) {
	values := benchmarkNameValues(b)
	for _, newIndex := range benchmarkIndexes(SearchTypeFull, 1) {
		index := newIndex()
		for _, value := range values {
			index.set(value)
		}
		for _, query := range []string{"not-a-synthetic-name", values[len(values)/2].Value} {
			b.Run(fmt.Sprintf("%s/%s", index.name, query), func(b *testing.B) {
				benchmarkCpu(b, func() {
					index.search(query, 1, true)
				})
			})
		}
	}
}

// Makes the names of a benchmark a page at a time, as a first load reads them, so
// that only the index holds them.
func benchmarkNamePages(b *testing.B, do func(page []*SearchValue)) (nameCount int) {
	nameCount = benchmarkCount(b, "SEARCH_LOCAL_NAMES", 50000)
	// a fixed seed, so that every run measures the same names
	r := rand.New(rand.NewPCG(3, 0))
	page := []*SearchValue{}
	for i := range nameCount {
		letters := make([]byte, 6+r.IntN(14))
		for j := range letters {
			letters[j] = "abcdefghijklmnopqrstuvwxyz0123456789-"[r.IntN(37)]
		}
		page = append(page, &SearchValue{Value: string(letters), ValueId: syntheticValueId(i)})
		if len(page) == searchLocalUpdateLimit || i == nameCount-1 {
			do(page)
			page = nil
		}
	}
	return
}

func benchmarkNameSearch(bucketCount int, fold func(value string) string) *SearchLocal {
	settings := DefaultSearchLocalSettings()
	settings.NearBucketCount = bucketCount
	searchLocal := snapshotTestSearchSettings(settings, SearchTypeFull, 1)
	searchLocal.fold = fold
	return searchLocal
}

// The searches of one name check, by a scan of all the values or by text.
type nameCheckCase struct {
	name    string
	scan    bool
	queries []string
}

// The searches for one free name, with a scan of all the values and by text:
//   - names: the names alone and one search, as before the names were folded
//   - forms/1: with the folded forms, for a name that is its own folded form
//   - forms/2: with the folded forms, for the name and then its folded form
//   - longest: forms/2 for a name of 50 bytes
//
// scan goes through all the values for each search, and text looks the texts up
// (localNearIndex).
func BenchmarkNetworkNameCheck(b *testing.B) {
	ctx := context.Background()
	freeName := "not-a-synthetic-name"
	longestName := strings.Repeat("not-a-synt", 5)
	bucketCount := DefaultSearchLocalSettings().NearBucketCount
	for _, form := range []struct {
		fold  func(value string) string
		cases []nameCheckCase
	}{
		{cases: []nameCheckCase{
			{name: "scan/names", scan: true, queries: []string{freeName}},
		}},
		{fold: lookalike.Skeleton, cases: []nameCheckCase{
			{name: "scan/forms/1", scan: true, queries: []string{freeName}},
			{name: "scan/forms/2", scan: true, queries: []string{freeName, lookalike.Skeleton(freeName)}},
			{name: "text/forms/2", queries: []string{freeName, lookalike.Skeleton(freeName)}},
			{name: "text/longest", queries: []string{longestName, lookalike.Skeleton(longestName)}},
		}},
	} {
		searchLocal := benchmarkNameSearch(bucketCount, form.fold)
		nameCount := benchmarkNamePages(b, searchLocal.indexPage)
		// a search for a name longer than all the others looks nothing up
		searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{
			Value:   strings.Repeat("another-50", 5),
			ValueId: syntheticValueId(nameCount),
		}})
		near := searchLocal.near
		for _, c := range form.cases {
			searchLocal.near = near
			if c.scan {
				searchLocal.near = nil
			}
			b.Run(c.name, func(b *testing.B) {
				benchmarkCpu(b, func() {
					for _, query := range c.queries {
						if searchLocal.AnyAround(ctx, query, 1) {
							b.Fatalf("%q is not free", query)
						}
					}
				})
			})
		}
		searchLocal.Close()
	}
}

// What the first load of the network names costs without the database, and what
// the names then hold, with their folded forms:
//   - single: one write for each name, and no index of the texts
//   - pages: whole pages, with the index of the texts
//
// Run each one in its own process and once (-benchtime 1x): the peak is the most
// memory that the process had.
func BenchmarkNetworkNameLoad(b *testing.B) {
	for _, c := range []struct {
		name        string
		bucketCount int
		load        func(searchLocal *SearchLocal, page []*SearchValue)
	}{
		{name: "single", load: func(searchLocal *SearchLocal, page []*SearchValue) {
			for _, value := range page {
				searchLocal.index(&SearchValueUpdate{SearchValue: *value})
			}
		}},
		{name: "pages", bucketCount: DefaultSearchLocalSettings().NearBucketCount, load: func(searchLocal *SearchLocal, page []*SearchValue) {
			searchLocal.indexPage(page)
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				var searchLocal *SearchLocal
				nameCount := 0
				loadTime, loadCpuTime := time.Duration(0), time.Duration(0)
				objectCount, byteCount := heapGrowth(func() {
					searchLocal = benchmarkNameSearch(c.bucketCount, lookalike.Skeleton)
					nameCount = benchmarkNamePages(b, func(page []*SearchValue) {
						startTime, startCpuTime := time.Now(), processCpuTime(b)
						c.load(searchLocal, page)
						loadTime += time.Since(startTime)
						loadCpuTime += processCpuTime(b) - startCpuTime
					})
				})
				b.ReportMetric(loadTime.Seconds(), "load-s")
				b.ReportMetric(loadCpuTime.Seconds(), "load-cpu-s")
				b.ReportMetric(float64(byteCount), "heap-B")
				b.ReportMetric(float64(objectCount), "objects")
				b.ReportMetric(float64(nameCount), "names")
				b.ReportMetric(float64(processPeakBytes(b)), "peak-B")
				if near := searchLocal.near; near != nil {
					entryBytes := 24 * len(near.buckets)
					for _, bucket := range near.buckets {
						entryBytes += 4 * cap(bucket)
					}
					b.ReportMetric(float64(entryBytes), "text-B")
				}
				runtime.KeepAlive(searchLocal)
			}
		})
	}
}

// The most memory that the process has had.
func processPeakBytes(t testing.TB) int64 {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		return int64(usage.Maxrss)
	}
	// kilobytes elsewhere
	return int64(usage.Maxrss) * 1024
}

// What one garbage collection costs while the index is in memory, and what the
// index holds.
func BenchmarkSearchLocalGc(b *testing.B) {
	for _, c := range []struct {
		name       string
		searchType SearchType
		minLength  int
		values     func(b *testing.B) []SearchValue
	}{
		{name: "places", searchType: SearchTypePrefix, minLength: 3, values: benchmarkPlaceValues},
		{name: "names", searchType: SearchTypeFull, minLength: 1, values: benchmarkNameValues},
	} {
		for _, newIndex := range benchmarkIndexes(c.searchType, c.minLength) {
			index := newIndex()
			valueCount, aliasCount := 0, 0
			// only the index stays in memory, not the values it was made of
			objectCount, byteCount := heapGrowth(func() {
				for _, value := range c.values(b) {
					index.set(value)
					valueCount += 1
					aliasCount += len(GenerateAliases(value.Value, c.searchType, c.minLength))
				}
			})
			b.Run(fmt.Sprintf("%s/%s", c.name, index.name), func(b *testing.B) {
				benchmarkCpu(b, runtime.GC)
				b.ReportMetric(float64(valueCount), "values")
				b.ReportMetric(float64(aliasCount), "aliases")
				b.ReportMetric(float64(objectCount), "objects")
				b.ReportMetric(float64(byteCount), "heap-B")
			})
			runtime.KeepAlive(index)
		}
	}
}

// What it costs to fill the index, per value, as the first load does.
func BenchmarkSearchLocalFirstLoad(b *testing.B) {
	for _, c := range []struct {
		name       string
		searchType SearchType
		minLength  int
		values     []SearchValue
	}{
		{name: "places", searchType: SearchTypePrefix, minLength: 3, values: benchmarkPlaceValues(b)},
		{name: "names", searchType: SearchTypeFull, minLength: 1, values: benchmarkNameValues(b)},
	} {
		for _, newIndex := range benchmarkIndexes(c.searchType, c.minLength) {
			b.Run(fmt.Sprintf("%s/%s", c.name, newIndex().name), func(b *testing.B) {
				index := newIndex()
				i := 0
				benchmarkCpu(b, func() {
					index.set(c.values[i])
					i += 1
					if i == len(c.values) {
						index = newIndex()
						i = 0
					}
				})
			})
		}
	}
}

// What one change of a value costs in a full index.
func BenchmarkSearchLocalChange(b *testing.B) {
	values := benchmarkNameValues(b)
	for _, newIndex := range benchmarkIndexes(SearchTypeFull, 1) {
		index := newIndex()
		for _, value := range values {
			index.set(value)
		}
		b.Run(index.name, func(b *testing.B) {
			i := 0
			benchmarkCpu(b, func() {
				value := values[(i*7919)%len(values)]
				value.Value = fmt.Sprintf("changed-%d", i)
				value.ValueVariant = 0
				index.set(value)
				i += 1
			})
		})
	}
}
