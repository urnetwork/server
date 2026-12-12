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
	"os"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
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
