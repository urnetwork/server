package search

// The flat index of a local search gives the results of the index it replaced
// (see legacySearchLocal), keeps its order and its sizes under any changes, and
// holds few objects. None of these tests uses a database.

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The kind of index that a test builds.
type searchLocalCase struct {
	searchType     SearchType
	minAliasLength int
	maxValueLength int
}

func searchLocalCases() []searchLocalCase {
	return []searchLocalCase{
		{searchType: SearchTypeFull, minAliasLength: 1, maxValueLength: 400},
		{searchType: SearchTypePrefix, minAliasLength: 3, maxValueLength: 400},
		{searchType: SearchTypePrefix, minAliasLength: 1, maxValueLength: 100},
		{searchType: SearchTypePrefix, minAliasLength: 0, maxValueLength: 100},
		{searchType: SearchTypeSubstring, minAliasLength: 1, maxValueLength: 30},
		{searchType: SearchTypeSubstring, minAliasLength: 4, maxValueLength: 30},
	}
}

func (self searchLocalCase) String() string {
	return fmt.Sprintf("%s search, aliases from %d bytes", self.searchType, self.minAliasLength)
}

// The aliases of a value as the old index kept them: of aliases with the same
// text, the first one.
func (self searchLocalCase) distinctAliases(value string) []SearchAlias {
	seen := map[string]bool{}
	aliases := []SearchAlias{}
	for _, alias := range GenerateAliases(value, self.searchType, self.minAliasLength) {
		if !seen[alias.Value] {
			seen[alias.Value] = true
			aliases = append(aliases, alias)
		}
	}
	return aliases
}

func sameResults(a map[server.Id]*SearchResult, b map[server.Id]*SearchResult) bool {
	return maps.EqualFunc(a, b, func(a *SearchResult, b *SearchResult) bool {
		return *a == *b
	})
}

// Every answer of the flat index is an answer of the old one:
//   - the same value ids at the same distances
//   - for each, a result that the old search could return, and the only one
//     when there is only one
//   - the result and the count of compared aliases that the old search gives
//     when its maps are read in order. A search by text (localNearIndex)
//     compares at most as many
//
// Returns how many results there are, and how many of them have equally close
// aliases to choose from.
func assertMatchesLegacy(t testing.TB, searchLocal *SearchLocal, legacy *legacySearchLocal, query string, distance int) (resultCount int, tieCount int) {
	t.Helper()
	ctx := context.Background()

	stats := OptStats()
	results := searchLocal.AroundIdsRaw(ctx, query, distance, stats)
	legacyResults := legacy.aroundIdsRawN(ctx, query, distance, 0)
	possibleResults := legacy.possibleResults(query, distance)
	sortedResults, sortedCandidateCount := legacy.sortedAroundIdsRaw(query, distance)

	if len(results) != len(legacyResults) {
		t.Fatalf("query %q distance %d: %d results, the old index gives %d", query, distance, len(results), len(legacyResults))
	}
	for valueId, legacyResult := range legacyResults {
		result, ok := results[valueId]
		if !ok {
			t.Fatalf("query %q distance %d: %s is not in the results", query, distance, valueId)
		}
		if result.ValueDistance != legacyResult.ValueDistance {
			t.Fatalf("query %q distance %d: %s is at %d, the old index gives %d", query, distance, valueId, result.ValueDistance, legacyResult.ValueDistance)
		}
		if !slices.Contains(possibleResults[valueId], *legacyResult) {
			t.Fatalf("query %q distance %d: the test does not know the old result %+v", query, distance, *legacyResult)
		}
		if !slices.Contains(possibleResults[valueId], *result) {
			t.Fatalf("query %q distance %d: %+v is not one of the old results %+v", query, distance, *result, possibleResults[valueId])
		}
		if *result != *sortedResults[valueId] {
			t.Fatalf("query %q distance %d: %+v is not the first one in order, %+v", query, distance, *result, *sortedResults[valueId])
		}
	}
	if len(possibleResults) != len(legacyResults) || len(sortedResults) != len(legacyResults) {
		t.Fatalf("query %q distance %d: the test knows %d and %d old results of %d", query, distance, len(possibleResults), len(sortedResults), len(legacyResults))
	}
	if _, ok := searchLocal.nearBlocks(query, distance); ok {
		// only the blocks that can have a result were scanned
		if stats.CandidateCount < len(results) || sortedCandidateCount < stats.CandidateCount {
			t.Fatalf("query %q distance %d: compared %d aliases for %d results, the old index %d", query, distance, stats.CandidateCount, len(results), sortedCandidateCount)
		}
	} else if stats.CandidateCount != sortedCandidateCount {
		t.Fatalf("query %q distance %d: compared %d aliases, the old index %d", query, distance, stats.CandidateCount, sortedCandidateCount)
	}

	if found := searchLocal.AnyAround(ctx, query, distance); found != (0 < len(legacyResults)) {
		t.Fatalf("query %q distance %d: found is %t with %d results", query, distance, found, len(legacyResults))
	}
	for _, limit := range []int{1, 5} {
		likelyResults := searchLocal.AroundIdsRaw(ctx, query, distance, OptMostLikley(limit))
		legacyLikelyResults := mostLikely(query, sortedResults, limit)
		if !sameResults(likelyResults, legacyLikelyResults) {
			t.Fatalf("query %q distance %d: the %d most likely differ", query, distance, limit)
		}
	}

	resultCount = len(results)
	for _, possible := range possibleResults {
		if 1 < len(possible) {
			tieCount += 1
		}
	}
	return
}

// Random values, changes and queries: the flat index answers as the old one.
func TestSearchLocalMatchesLegacy(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	roundCount, queryCount := 12, 100
	totalQueryCount, resultCount, tieCount := 0, 0, 0
	for caseIndex, c := range searchLocalCases() {
		for round := range roundCount {
			valueIdCount := []int{1, 5, 40, 120}[round%4]
			corpus := newSearchCorpus(uint64(100*caseIndex+round), valueIdCount, c.maxValueLength)
			settings := DefaultSearchLocalSettings()
			settings.ParallelCount = []int{1, 8, 3}[round%3]
			settings.BlockValueCount = []int{64, 4, 1, 16, 0}[round%5]
			searchLocal := snapshotTestSearchSettings(settings, c.searchType, c.minAliasLength)
			legacy := newLegacySearchLocal(c.searchType, c.minAliasLength, settings.ParallelCount)

			updates := []*SearchValueUpdate{}
			// the empty index, then some changes before each step of queries
			for step := range 5 {
				if 0 < step {
					for range valueIdCount {
						update := corpus.update()
						updates = append(updates, update)
						searchLocal.index(update)
						legacy.index(update)
					}
				}
				values := []string{}
				for _, value := range valuesAfter(updates) {
					values = append(values, value.Value)
				}
				for range queryCount / 5 {
					query, distance := corpus.query(values), corpus.distance()
					queryResultCount, queryTieCount := assertMatchesLegacy(t, searchLocal, legacy, query, distance)
					totalQueryCount += 1
					resultCount += queryResultCount
					tieCount += queryTieCount

					if results := searchLocal.AroundIdsRaw(canceledCtx, query, distance); 0 < len(results) {
						t.Fatalf("%s: a search with a canceled context gave results", c)
					}
				}
			}
			searchLocal.Close()
		}
	}

	// the premise: enough queries, results and equally close aliases
	t.Logf("%d queries, %d results, %d of them with equally close aliases", totalQueryCount, resultCount, tieCount)
	if totalQueryCount < 5000 || resultCount < 5000 || tieCount < 500 {
		t.Fatalf("%d queries gave %d results, %d with equally close aliases", totalQueryCount, resultCount, tieCount)
	}
}

// A finished search and what the writer had done around it.
type searchDuringUpdates struct {
	query    string
	distance int
	results  map[server.Id]*SearchResult
	// how many changes were done before the search, and after it
	updateCountBefore int
	updateCountAfter  int
}

// Searches run while a writer adds, changes and removes values. Each search
// sees one state of the index, and gives what the old index gives in that
// state: the states it can be are the ones from its start to its end.
func TestSearchLocalMatchesLegacyDuringUpdates(t *testing.T) {
	for caseIndex, c := range searchLocalCases() {
		for _, parallelCount := range []int{1, 8} {
			corpus := newSearchCorpus(uint64(1000+caseIndex), 30, min(40, c.maxValueLength))
			updates := []*SearchValueUpdate{}
			for range 250 {
				updates = append(updates, corpus.update())
			}
			values := []string{}
			for _, value := range valuesAfter(updates) {
				values = append(values, value.Value)
			}

			settings := DefaultSearchLocalSettings()
			settings.ParallelCount = parallelCount
			settings.BlockValueCount = 5
			searchLocal := snapshotTestSearchSettings(settings, c.searchType, c.minAliasLength)

			var updateCount atomic.Int64
			// each reader gives the writer a turn between its searches. The
			// writer makes a change while the reader starts its next search
			turn := make(chan struct{})
			updatesDone := make(chan struct{})
			readersDone := make(chan struct{})
			readerCount, readerSearchCount := 4, 60
			searches := make([][]*searchDuringUpdates, readerCount)

			var readers sync.WaitGroup
			for reader := range readerCount {
				readerCorpus := newSearchCorpus(uint64(2000+10*caseIndex+reader), 1, 40)
				for range readerSearchCount {
					searches[reader] = append(searches[reader], &searchDuringUpdates{
						query:    readerCorpus.query(values),
						distance: readerCorpus.distance(),
					})
				}
				readers.Add(1)
				go func() {
					defer readers.Done()
					for _, search := range searches[reader] {
						select {
						case turn <- struct{}{}:
						case <-updatesDone:
						}
						search.updateCountBefore = int(updateCount.Load())
						search.results = searchLocal.AroundIdsRaw(context.Background(), search.query, search.distance)
						search.updateCountAfter = int(updateCount.Load())
					}
				}()
			}
			go func() {
				readers.Wait()
				close(readersDone)
			}()

			for _, update := range updates {
				select {
				case <-turn:
				case <-readersDone:
				}
				searchLocal.index(update)
				updateCount.Add(1)
			}
			close(updatesDone)
			<-readersDone
			searchLocal.Close()

			// replay the changes in the old index
			legacy := newLegacySearchLocal(c.searchType, c.minAliasLength, 1)
			open := map[*searchDuringUpdates]bool{}
			changingCount := 0
			for _, readerSearches := range searches {
				for _, search := range readerSearches {
					open[search] = true
					if search.updateCountBefore < search.updateCountAfter {
						changingCount += 1
					}
				}
			}
			for i := range len(updates) + 1 {
				if 0 < i {
					legacy.index(updates[i-1])
				}
				for search := range open {
					// the writer counts a change after it has made it, so a
					// search can see one more than was counted at its end
					if search.updateCountBefore <= i && i <= search.updateCountAfter+1 {
						legacyResults, _ := legacy.sortedAroundIdsRaw(search.query, search.distance)
						if sameResults(search.results, legacyResults) {
							delete(open, search)
						}
					}
				}
			}
			for search := range open {
				t.Fatalf("%s: the search for %q at distance %d gave no state of the index from change %d to change %d", c, search.query, search.distance, search.updateCountBefore, search.updateCountAfter+1)
			}
			t.Logf("%s, %d in parallel: %d of %d searches while the index changed", c, parallelCount, changingCount, readerCount*readerSearchCount)
		}
	}
}

// The records of an update log, for the poll of a local search without a
// database: the positions are update ids.
type scriptedSearchLog struct {
	*SearchDb
	updates []*SearchValueUpdate
}

func (self *scriptedSearchLog) OrderedSearchRecordsAfter(ctx context.Context, position SearchUpdatePosition, limit int) ([]*SearchValueUpdate, SearchUpdatePosition) {
	start := int(position.updateId)
	end := min(start+limit, len(self.updates))
	return self.updates[start:end], SearchUpdatePosition{updateId: int64(end)}
}

// The poll of the update log adds, changes and removes values, some of them
// more than once: the index then answers as the old one.
func TestSearchLocalPollMatchesLegacy(t *testing.T) {
	for caseIndex, c := range searchLocalCases() {
		corpus := newSearchCorpus(uint64(3000+caseIndex), 50, min(60, c.maxValueLength))
		log := &scriptedSearchLog{
			SearchDb: NewSearchDbWithMinAliasLength("synthetic_log", c.searchType, c.minAliasLength),
		}
		for range 300 {
			update := corpus.update()
			log.updates = append(log.updates, update)
			if corpus.rand.IntN(4) == 0 {
				// the same record again, as when the log repeats what the
				// first load read
				log.updates = append(log.updates, update)
			}
		}

		searchLocal := snapshotTestSearchType(8, c.searchType, c.minAliasLength)
		searchLocal.impl = log
		legacy := newLegacySearchLocal(c.searchType, c.minAliasLength, 8)

		legacyCount := 0
		for legacyCount < len(log.updates) {
			searchLocal.pollUpdates(37)
			for _, update := range log.updates[legacyCount:min(legacyCount+37, len(log.updates))] {
				legacy.index(update)
				legacyCount += 1
			}
			values := []string{}
			for _, value := range valuesAfter(log.updates[:legacyCount]) {
				values = append(values, value.Value)
			}
			for range 20 {
				assertMatchesLegacy(t, searchLocal, legacy, corpus.query(values), corpus.distance())
			}
		}
		searchLocal.Close()
	}
}

// The blocks hold exactly the values, in order, in blocks of the right size,
// and the runs of each value hold exactly its aliases.
func assertBlocks(t testing.TB, blocks localBlocks, values []SearchValue, c searchLocalCase, blockValueCount int) {
	t.Helper()

	blockValues := []SearchValue{}
	for blockIndex, block := range blocks {
		if len(block.values) == 0 {
			t.Fatalf("block %d is empty", blockIndex)
		}
		if 0 < blockIndex {
			previousBlock := blocks[blockIndex-1]
			if 0 <= previousBlock.values[len(previousBlock.values)-1].valueId.Cmp(block.values[0].valueId) {
				t.Fatalf("block %d does not start after the block before it", blockIndex)
			}
		}
		if blockValueCount < len(block.values) && block.values[0].valueId != block.values[len(block.values)-1].valueId {
			t.Fatalf("block %d has %d values, the most is %d", blockIndex, len(block.values), blockValueCount)
		}

		textEnd, runIndex := 0, 0
		for valueIndex, value := range block.values {
			if int(value.textStart) != textEnd {
				t.Fatalf("block %d: value %d starts at %d, not at %d", blockIndex, valueIndex, value.textStart, textEnd)
			}
			textEnd = int(value.textEnd)
			text := block.value(valueIndex)
			blockValues = append(blockValues, SearchValue{
				Value:        text,
				ValueId:      value.valueId,
				ValueVariant: value.valueVariant,
			})

			aliases := []SearchAlias{}
			for ; runIndex < len(block.runs) && int(block.runs[runIndex].valueIndex) == valueIndex; runIndex += 1 {
				run := block.runs[runIndex]
				if run.textStart < value.textStart || value.textEnd < run.textStart+run.longestLength {
					t.Fatalf("block %d: run %d is not inside of its value", blockIndex, runIndex)
				}
				aliases = append(aliases, runAliases(run, block.text)...)
			}
			if want := c.distinctAliases(text); !slices.Equal(aliases, want) {
				t.Fatalf("%s: the aliases of %q are %v, not %v", c, text, aliases, want)
			}
		}
		if textEnd != len(block.text) || runIndex != len(block.runs) {
			t.Fatalf("block %d has text or runs that belong to no value", blockIndex)
		}
	}

	if !slices.Equal(blockValues, values) {
		t.Fatalf("the blocks have the values %v, not %v", blockValues, values)
	}
}

// The aliases that the run stands for, longest first.
func runAliases(run localRun, text string) []SearchAlias {
	aliases := []SearchAlias{}
	for length := int(run.longestLength); int(run.shortestLength) <= length; length -= 1 {
		aliases = append(aliases, SearchAlias{
			Value: text[run.textStart:][:length],
			Alias: run.alias(length),
		})
	}
	return aliases
}

// The runs of a value stand for each of its aliases once, with its alias
// number.
func TestLocalRunsHoldEveryAlias(t *testing.T) {
	for caseIndex, c := range searchLocalCases() {
		corpus := newSearchCorpus(uint64(4000+caseIndex), 1, c.maxValueLength)
		for range 2000 {
			value := corpus.value()
			aliases := []SearchAlias{}
			for _, run := range newLocalRuns(value, GenerateAliases(value, c.searchType, c.minAliasLength)) {
				aliases = append(aliases, runAliases(run, value)...)
			}
			if want := c.distinctAliases(value); !slices.Equal(aliases, want) {
				t.Fatalf("%s: the aliases of %q are %v, not %v", c, value, aliases, want)
			}
		}
	}
}

// Any changes leave the blocks in order and in size, and a copy of the list of
// blocks, which is what a search reads, stays as it was.
func TestLocalBlocksKeepOrderAndCopies(t *testing.T) {
	for caseIndex, c := range searchLocalCases() {
		for _, blockValueCount := range []int{0, 1, 2, 7, 64} {
			corpus := newSearchCorpus(uint64(5000+100*caseIndex+blockValueCount), 60, min(30, c.maxValueLength))
			searchLocal := snapshotTestSearchSettings(&SearchLocalSettings{
				ParallelCount:   1,
				BlockValueCount: blockValueCount,
			}, c.searchType, c.minAliasLength)

			updates := []*SearchValueUpdate{}
			type copied struct {
				blocks localBlocks
				values []SearchValue
			}
			copies := []copied{}
			change := func(update *SearchValueUpdate) {
				updates = append(updates, update)
				searchLocal.index(update)
			}
			for range 4 {
				for range 80 {
					change(corpus.update())
				}
				values := valuesAfter(updates)
				assertBlocks(t, searchLocal.blocks, values, c, blockValueCount)
				copies = append(copies, copied{
					blocks: slices.Clone(searchLocal.blocks),
					values: values,
				})
			}
			for _, valueId := range corpus.valueIds {
				change(&SearchValueUpdate{Remove: true, SearchValue: SearchValue{ValueId: valueId}})
			}
			if 0 < len(searchLocal.blocks) {
				t.Fatalf("%d blocks are left of an empty index", len(searchLocal.blocks))
			}
			for _, copied := range copies {
				assertBlocks(t, copied.blocks, copied.values, c, blockValueCount)
			}
			searchLocal.Close()
		}
	}
}

// A first load, which reads the values in order, leaves full blocks, also when
// a value id has some variants.
func TestLocalBlocksAreFullAfterFirstLoad(t *testing.T) {
	searchLocal := snapshotTestSearchType(1, SearchTypePrefix, 3)
	defer searchLocal.Close()
	blockValueCount := searchLocal.settings.BlockValueCount
	valueCount := 0
	for i, searchStrings := range syntheticPlaces(5000) {
		for valueVariant, searchString := range searchStrings {
			searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{
				ValueId:      syntheticValueId(i),
				ValueVariant: valueVariant,
				Value:        searchString,
			}})
			valueCount += 1
		}
	}
	// some blocks have a few places left, where the next value id did not fit
	if maxBlockCount := 1 + valueCount*10/(9*blockValueCount); maxBlockCount < len(searchLocal.blocks) {
		t.Fatalf("%d values are in %d blocks, at most %d are right", valueCount, len(searchLocal.blocks), maxBlockCount)
	}
}

// A record that repeats what the index has changes nothing: the block stays.
func TestSearchLocalRepeatedRecordKeepsTheBlock(t *testing.T) {
	searchLocal := snapshotTestSearchType(1, SearchTypePrefix, 3)
	defer searchLocal.Close()
	update := &SearchValueUpdate{SearchValue: SearchValue{ValueId: server.NewId(), ValueVariant: 1, Value: "alpha town"}}
	searchLocal.index(update)
	block := searchLocal.blocks[0]

	searchLocal.index(update)
	searchLocal.index(&SearchValueUpdate{Remove: true, SearchValue: SearchValue{ValueId: server.NewId()}})
	if len(searchLocal.blocks) != 1 || searchLocal.blocks[0] != block {
		t.Fatalf("a record with no change made a new block")
	}

	searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: update.ValueId, ValueVariant: 1, Value: "beta town"}})
	if len(searchLocal.blocks) != 1 || searchLocal.blocks[0] == block || block.value(0) != "alpha town" {
		t.Fatalf("a change did not make a new block, or changed the old one")
	}
}

// Nothing inside of a block's arrays points at another object, so the garbage
// collector does not read them.
func TestLocalBlockArraysHoldNoPointers(t *testing.T) {
	var holdsPointer func(valueType reflect.Type) bool
	holdsPointer = func(valueType reflect.Type) bool {
		switch valueType.Kind() {
		case reflect.Array:
			return holdsPointer(valueType.Elem())
		case reflect.Struct:
			for i := range valueType.NumField() {
				if holdsPointer(valueType.Field(i).Type) {
					return true
				}
			}
			return false
		case reflect.Pointer, reflect.UnsafePointer, reflect.Map, reflect.Slice, reflect.String,
			reflect.Interface, reflect.Func, reflect.Chan:
			return true
		default:
			return false
		}
	}

	blockType := reflect.TypeFor[localBlock]()
	for i := range blockType.NumField() {
		field := blockType.Field(i)
		switch field.Type.Kind() {
		case reflect.String, reflect.Uint32:
		case reflect.Slice:
			if holdsPointer(field.Type.Elem()) {
				t.Errorf("the elements of %s hold pointers", field.Name)
			}
		default:
			t.Errorf("%s is a %s, not a flat array", field.Name, field.Type)
		}
	}
}

// The index holds at most one object for 100 aliases and 8 bytes for each
// alias. (The old index held about 2.5 objects and 440 bytes for each alias.)
func TestSearchLocalHoldsFewObjects(t *testing.T) {
	places := syntheticPlaces(3000)
	aliasCount := 0
	for _, searchStrings := range places {
		for _, searchString := range searchStrings {
			aliasCount += len(GenerateAliases(searchString, SearchTypePrefix, 3))
		}
	}

	searchLocal := snapshotTestSearchType(1, SearchTypePrefix, 3)
	defer searchLocal.Close()
	objectCount, byteCount := heapGrowth(func() {
		for i, searchStrings := range places {
			for valueVariant, searchString := range searchStrings {
				searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{
					ValueId:      syntheticValueId(i),
					ValueVariant: valueVariant,
					Value:        searchString,
				}})
			}
		}
	})
	t.Logf("%d aliases in %d objects and %d bytes", aliasCount, objectCount, byteCount)
	if aliasCount < 100*objectCount || 8*aliasCount < byteCount {
		t.Fatalf("%d aliases are in %d objects and %d bytes", aliasCount, objectCount, byteCount)
	}
	runtime.KeepAlive(searchLocal)
	runtime.KeepAlive(places)
}

// How many more objects and bytes the heap holds after do.
func heapGrowth(do func()) (objectCount int, byteCount int) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	do()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	objectCount = int(after.HeapObjects) - int(before.HeapObjects)
	byteCount = int(after.HeapAlloc) - int(before.HeapAlloc)
	return
}

// The edit distance with a table from an earlier call is the edit distance.
func TestEditDistanceWithTable(t *testing.T) {
	corpus := newSearchCorpus(6000, 1, 40)
	table := []int{}
	for range 3000 {
		a, b := corpus.value(), corpus.value()
		var d int
		d, table = editDistanceWithTable(a, b, table)
		if want := legacyEditDistance(a, b); d != want {
			t.Fatalf("the edit distance of %q and %q is %d, not %d", a, b, d, want)
		}
	}
}
