package search

// Without the database: a search by text (localNearIndex) gives what a scan of
// all the values gives, and the index of the texts has exactly the values.

import (
	"context"
	"fmt"
	"hash/maphash"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026/lookalike"
)

// Two searches that fold network names. One looks the texts up, in an index with
// the given sizes, and one scans all the values.
func nearAndScanSearch(bucketCount int, refBits int, blockValueCount int) (nearSearch *SearchLocal, scanSearch *SearchLocal) {
	newSearch := func(bucketCount int) *SearchLocal {
		settings := DefaultSearchLocalSettings()
		settings.BlockValueCount = blockValueCount
		settings.NearBucketCount = bucketCount
		searchLocal := snapshotTestSearchSettings(settings, SearchTypeFull, 1)
		searchLocal.fold = lookalike.Skeleton
		return searchLocal
	}
	nearSearch, scanSearch = newSearch(bucketCount), newSearch(0)
	nearSearch.near.refBits = refBits
	return
}

// The index has each value of the blocks once, for the block it is in, and
// nothing else.
func assertNear(t testing.TB, searchLocal *SearchLocal) {
	t.Helper()

	near := searchLocal.near
	entryCounts := make([]map[uint32]int, len(near.buckets))
	valueCount := 0
	for blockIndex, block := range searchLocal.blocks {
		if near.blocks[block.number] != block {
			t.Fatalf("block %d is not the one with its number", blockIndex)
		}
		for valueIndex := range block.values {
			bucketIndex, tag := near.place(maphash.String(near.seed, block.value(valueIndex)))
			if entryCounts[bucketIndex] == nil {
				entryCounts[bucketIndex] = map[uint32]int{}
			}
			entryCounts[bucketIndex][near.entry(tag, block.number)] += 1
			valueCount += 1
		}
	}
	entryCount := 0
	for bucketIndex, bucket := range near.buckets {
		for _, entry := range bucket {
			if entryCounts[bucketIndex][entry] == 0 {
				t.Fatalf("bucket %d has an entry that no value has", bucketIndex)
			}
			entryCounts[bucketIndex][entry] -= 1
			entryCount += 1
		}
	}
	if entryCount != valueCount {
		t.Fatalf("the index has %d entries for %d values", entryCount, valueCount)
	}
	freeCount := 0
	for _, block := range near.blocks {
		if block == nil {
			freeCount += 1
		}
	}
	if freeCount != len(near.freeBlockNumbers) || len(near.blocks)-freeCount != len(searchLocal.blocks) {
		t.Fatalf("%d block numbers, %d of them free, for %d blocks", len(near.blocks), len(near.freeBlockNumbers), len(searchLocal.blocks))
	}
}

// Names as people pick them and as they could be stored, and changes of them.
// The seed is fixed so that a failure comes back on every run.
type nameCorpus struct {
	*searchCorpus
	names []string
}

func (self *nameCorpus) name() string {
	switch self.rand.IntN(12) {
	case 0, 1, 2:
		// short, of letters that fold and few others
		return self.letters("01il5srnmvw-", self.rand.IntN(5))
	case 3, 4, 5, 6:
		return self.letters("abcdefghijklmnopqrstuvwxyz0123456789-", 5+self.rand.IntN(16))
	case 7, 8:
		// alike in the first or in the second half
		return self.oneOf("harbor-", "h4rbor-", "") + self.letters("0123456789", 1+self.rand.IntN(3)) + self.oneOf("-lantern", "-1antern", "")
	case 9:
		// letters of other scripts, as they are and as a search normalizes them
		name := self.oneOf("гавань", "港口", "λιμάνι", "café", "ميناء", "🙂") + self.letters("ab1", self.rand.IntN(3))
		if self.rand.IntN(2) == 0 {
			return NormalizeForSearch(name)
		}
		return name
	case 10:
		return self.value()
	default:
		return strings.Repeat(self.letters("rnvw", 2), 1+self.rand.IntN(24))
	}
}

// A name that a search is made for: often one of the index or near one.
func (self *nameCorpus) queryName() string {
	name := self.name()
	if 0 < len(self.names) && self.rand.IntN(5) != 0 {
		name = self.names[self.rand.IntN(len(self.names))]
	}
	for range self.rand.IntN(3) {
		name = self.edit(name)
	}
	return name
}

// Random names, changes and searches, in both forms: the search by text gives
// what the scan of all the values gives. The sizes make texts share buckets and
// tags, and blocks share refs.
func TestNearSearchMatchesScan(t *testing.T) {
	ctx := context.Background()
	defaultBucketCount := DefaultSearchLocalSettings().NearBucketCount

	exactCount, oneEditCount, noneCount, otherScriptCount := 0, 0, 0, 0
	for caseIndex, c := range []struct {
		bucketCount     int
		refBits         int
		blockValueCount int
		valueIdCount    int
	}{
		{bucketCount: defaultBucketCount, refBits: localNearRefBits, blockValueCount: 64, valueIdCount: 2000},
		{bucketCount: defaultBucketCount, refBits: localNearRefBits, blockValueCount: 4, valueIdCount: 300},
		{bucketCount: 1, refBits: localNearRefBits, blockValueCount: 7, valueIdCount: 300},
		{bucketCount: 7, refBits: 2, blockValueCount: 5, valueIdCount: 300},
		{bucketCount: 3, refBits: 29, blockValueCount: 1, valueIdCount: 100},
		{bucketCount: 16, refBits: localNearRefBits, blockValueCount: 0, valueIdCount: 3},
	} {
		nearSearch, scanSearch := nearAndScanSearch(c.bucketCount, c.refBits, c.blockValueCount)
		corpus := &nameCorpus{searchCorpus: newSearchCorpus(uint64(7000+caseIndex), 0, 60)}
		for i := range c.valueIdCount {
			corpus.valueIds = append(corpus.valueIds, syntheticValueId(i))
		}
		change := func(update *SearchValueUpdate) {
			nearSearch.index(update)
			scanSearch.index(update)
		}

		for range 5 {
			for range c.valueIdCount {
				update := &SearchValueUpdate{SearchValue: SearchValue{
					ValueId: corpus.valueIds[corpus.rand.IntN(len(corpus.valueIds))],
				}}
				if corpus.rand.IntN(5) == 0 {
					update.Remove = true
				} else {
					update.Value = corpus.name()
					update.ValueVariant = corpus.rand.IntN(5) / 4
					corpus.names = append(corpus.names, update.Value)
				}
				change(update)
			}
			assertNear(t, nearSearch)

			for range 400 {
				name := corpus.queryName()
				for _, query := range []string{name, lookalike.Skeleton(name)} {
					for _, distance := range []int{0, 1} {
						want := scanSearch.AroundIdsRaw(ctx, query, distance)
						results := nearSearch.AroundIdsRaw(ctx, query, distance)
						if !sameResults(results, want) {
							t.Fatalf("query %q distance %d: %d results, the scan gives %d", query, distance, len(results), len(want))
						}
						if found := nearSearch.AnyAround(ctx, query, distance); found != (0 < len(want)) {
							t.Fatalf("query %q distance %d: found is %t, the scan gives %d results", query, distance, found, len(want))
						}
						for _, result := range want {
							if result.ValueDistance == 0 {
								exactCount += 1
							} else {
								oneEditCount += 1
							}
							if strings.ContainsFunc(result.Value, func(c rune) bool { return 0x80 <= c }) {
								otherScriptCount += 1
							}
						}
						if len(want) == 0 {
							noneCount += 1
						}
					}
				}
			}
		}

		// an index that has lost its last value has no entries, and no blocks
		for _, valueId := range corpus.valueIds {
			change(&SearchValueUpdate{Remove: true, SearchValue: SearchValue{ValueId: valueId}})
		}
		assertNear(t, nearSearch)
		if 0 < len(nearSearch.blocks) {
			t.Fatalf("%d blocks are left of an empty index", len(nearSearch.blocks))
		}
	}

	// the premise: enough of each kind of answer
	t.Logf("%d exact results, %d one edit away, %d with letters of other scripts, %d searches with none", exactCount, oneEditCount, otherScriptCount, noneCount)
	if exactCount < 1000 || oneEditCount < 1000 || otherScriptCount < 100 || noneCount < 1000 {
		t.Fatalf("%d exact results, %d one edit away, %d with letters of other scripts, %d searches with none", exactCount, oneEditCount, otherScriptCount, noneCount)
	}
}

// A search looks up every text within one edit: each edit of a name, at each
// place, finds the name. One more edit does not.
func TestNearSearchFindsEveryEdit(t *testing.T) {
	ctx := context.Background()
	nearSearch, _ := nearAndScanSearch(DefaultSearchLocalSettings().NearBucketCount, localNearRefBits, 64)
	nearSearch.fold = nil
	name := "quiet-harbor"
	// the last two are bytes that are no text
	letters := "abcdefghijklmnopqrstuvwxyz0123456789-_\x00\xc3\xff"
	nearSearch.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: syntheticValueId(1), Value: name}})

	queries := []string{name}
	for i := range len(name) {
		queries = append(queries, name[:i]+name[i+1:])
	}
	for j := range len(letters) {
		letter := letters[j : j+1]
		for i := range len(name) + 1 {
			queries = append(queries, name[:i]+letter+name[i:])
			if i < len(name) {
				queries = append(queries, name[:i]+letter+name[i+1:])
			}
		}
	}
	for _, query := range queries {
		if !nearSearch.AnyAround(ctx, query, 1) {
			t.Fatalf("%q does not find %q", query, name)
		}
	}
	for _, query := range []string{"qiet-harbr", "quiet-harborxy", "quiet-hrabor", "xquiet-harbo", ""} {
		if nearSearch.AnyAround(ctx, query, 1) {
			t.Fatalf("%q finds %q, more than one edit away", query, name)
		}
	}
}

// Values with every byte there is: a search for a text as long as the longest
// network name still looks the texts up, one for a longer text scans the values,
// and both find a value one edit away, with a byte that no other value has.
func TestNearSearchWithEveryLetter(t *testing.T) {
	ctx := context.Background()
	nearSearch, scanSearch := nearAndScanSearch(DefaultSearchLocalSettings().NearBucketCount, localNearRefBits, 64)
	nearSearch.fold, scanSearch.fold = nil, nil
	everyLetter := make([]byte, 256)
	for i := range everyLetter {
		everyLetter[i] = byte(i)
	}
	longestName := strings.Repeat("harbor-lan", 5)
	longText := strings.Repeat("harbor-lan", 10)
	values := []string{
		string(everyLetter),
		longestName[:20] + "\xe6" + longestName[20:49],
		longText[:20] + "\xe7" + longText[20:],
	}
	for i, value := range values {
		for _, searchLocal := range []*SearchLocal{nearSearch, scanSearch} {
			searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: syntheticValueId(i), Value: value}})
		}
	}

	for _, c := range []struct {
		query    string
		looksUp  bool
		distance int
		value    string
	}{
		{query: longestName[:49], looksUp: true, distance: 1, value: values[1]},
		{query: longestName[:20] + "a" + longestName[20:49], looksUp: true, distance: 1, value: values[1]},
		{query: longText, looksUp: false, distance: 1, value: values[2]},
		{query: longText[:20] + "a" + longText[20:], looksUp: false, distance: 1, value: values[2]},
		{query: values[2], looksUp: true, distance: 0, value: values[2]},
		{query: values[0][:255], looksUp: false, distance: 1, value: values[0]},
	} {
		if _, looksUp := nearSearch.nearBlocks(c.query, c.distance); looksUp != c.looksUp {
			t.Errorf("a search for %d bytes at distance %d looks its texts up: %t, not %t", len(c.query), c.distance, looksUp, c.looksUp)
		}
		results := nearSearch.AroundIdsRaw(ctx, c.query, c.distance)
		if len(results) != 1 || !sameResults(results, scanSearch.AroundIdsRaw(ctx, c.query, c.distance)) {
			t.Errorf("a search for %d bytes at distance %d gives %d results, not the one of the scan", len(c.query), c.distance, len(results))
		}
		for _, result := range results {
			if result.Value != c.value {
				t.Errorf("a search for %d bytes at distance %d finds another value", len(c.query), c.distance)
			}
		}
	}
	// a name that a network can have, however many letters the values have
	if textCount := nearSearch.near.textCount(longestName, 1); localNearMaxTextCount < textCount {
		t.Errorf("a name of %d bytes has %d texts, the most is %d", len(longestName), textCount, localNearMaxTextCount)
	}
}

// The pages of a first load leave the blocks that the same values leave one at a
// time, with their folded forms, for every kind of index. A value id that this
// process wrote while the load ran stays in its place.
func TestFirstLoadPagesMatchSingleWrites(t *testing.T) {
	for caseIndex, c := range searchLocalCases() {
		for round, blockValueCount := range []int{64, 1, 5, 0, 16, 64} {
			corpus := newSearchCorpus(uint64(8000+100*caseIndex+round), 0, min(60, c.maxValueLength))
			newSearch := func() *SearchLocal {
				settings := DefaultSearchLocalSettings()
				settings.BlockValueCount = blockValueCount
				searchLocal := snapshotTestSearchSettings(settings, c.searchType, c.minAliasLength)
				if round%2 == 0 {
					searchLocal.fold = lookalike.Skeleton
				}
				return searchLocal
			}
			pageSearch, singleSearch := newSearch(), newSearch()

			values := []*SearchValue{}
			for i := range 400 {
				for valueVariant := range 1 + corpus.rand.IntN(3) {
					values = append(values, &SearchValue{
						ValueId:      syntheticValueId(i),
						ValueVariant: valueVariant,
						Value:        corpus.value(),
					})
				}
			}
			writeAt := -1
			if round == 5 {
				writeAt = 2
			}
			for page := 0; 0 < len(values); page += 1 {
				if page == writeAt {
					for _, searchLocal := range []*SearchLocal{pageSearch, singleSearch} {
						searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: syntheticValueId(300), Value: "written during the load"}})
					}
				}
				// a page has all the variants of its value ids, in any order
				count := min(len(values), 1+corpus.rand.IntN(150))
				for count < len(values) && values[count].ValueId == values[count-1].ValueId {
					count += 1
				}
				for _, value := range values[:count] {
					singleSearch.index(&SearchValueUpdate{SearchValue: *value})
				}
				pageValues := slices.Clone(values[:count])
				corpus.rand.Shuffle(len(pageValues), func(i int, j int) {
					if pageValues[i].ValueId == pageValues[j].ValueId {
						pageValues[i], pageValues[j] = pageValues[j], pageValues[i]
					}
				})
				pageSearch.indexPage(pageValues)
				values = values[count:]
			}

			if len(pageSearch.blocks) != len(singleSearch.blocks) {
				t.Fatalf("%s, %d values in a block: the pages leave %d blocks, single writes %d", c, blockValueCount, len(pageSearch.blocks), len(singleSearch.blocks))
			}
			for i, block := range pageSearch.blocks {
				singleBlock := singleSearch.blocks[i]
				if !slices.Equal(block.values, singleBlock.values) || !slices.Equal(block.runs, singleBlock.runs) || block.text != singleBlock.text {
					t.Fatalf("%s, %d values in a block: block %d is not the one that single writes leave", c, blockValueCount, i)
				}
				if cap(block.values) != len(block.values) || cap(block.runs) != len(block.runs) {
					t.Fatalf("%s, %d values in a block: block %d has room it does not use", c, blockValueCount, i)
				}
			}
			if pageSearch.near != nil {
				assertNear(t, pageSearch)
			}
		}
	}
}

// Searches run while a writer renames, adds and removes networks. The network
// that is renamed all the time has a name near the query before and after each
// rename, so every search finds it: a search sees one state of the index. Then
// the index has the values that the writer left. The race detector checks the
// rest.
func TestNearSearchDuringUpdates(t *testing.T) {
	ctx := context.Background()
	// few values in a block, so that blocks are cut and removed all the time
	nearSearch, scanSearch := nearAndScanSearch(64, 4, 4)
	renamedId := syntheticValueId(500)
	// rn folds to m, so the folded forms are renamed too
	renamedNames := []string{"harbor-lantern-1", "harbor-lantern-2", "harbor-lanterns"}
	corpus := &nameCorpus{searchCorpus: newSearchCorpus(9000, 0, 40)}
	updates := []*SearchValueUpdate{}
	for i := range 3000 {
		if i%3 == 0 {
			updates = append(updates, &SearchValueUpdate{SearchValue: SearchValue{ValueId: renamedId, Value: renamedNames[i/3%len(renamedNames)]}})
			continue
		}
		update := &SearchValueUpdate{SearchValue: SearchValue{ValueId: syntheticValueId(480 + corpus.rand.IntN(40))}}
		if update.ValueId == renamedId {
			continue
		}
		if corpus.rand.IntN(3) == 0 {
			update.Remove = true
		} else {
			update.Value = corpus.name()
		}
		updates = append(updates, update)
	}

	nearSearch.index(updates[0])
	updatesDone := make(chan struct{})
	start := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for searchCount := 0; ; searchCount += 1 {
				select {
				case <-updatesDone:
					if 20 <= searchCount {
						return
					}
				default:
				}
				for _, query := range []string{"harbor-lantern-", lookalike.Skeleton("harbor-lantern-")} {
					if !nearSearch.AnyAround(ctx, query, 1) {
						t.Errorf("a search for %q does not find the network that is renamed", query)
						return
					}
					if _, ok := nearSearch.AroundIdsRaw(ctx, query, 1)[renamedId]; !ok {
						t.Errorf("a search for %q does not give the network that is renamed", query)
						return
					}
				}
			}
		}()
	}
	close(start)
	for _, update := range updates {
		nearSearch.index(update)
	}
	close(updatesDone)
	readers.Wait()

	for _, update := range updates {
		scanSearch.index(update)
	}
	assertNear(t, nearSearch)
	for _, update := range updates {
		for _, distance := range []int{0, 1} {
			if !sameResults(nearSearch.AroundIdsRaw(ctx, update.Value, distance), scanSearch.AroundIdsRaw(ctx, update.Value, distance)) {
				t.Fatalf("query %q distance %d: the results are not the ones of the scan", update.Value, distance)
			}
		}
	}
}

// The index of the texts takes few bytes for each value, on top of its buckets.
func TestNearIndexTakesFewBytes(t *testing.T) {
	// a fixed seed, so that every run fills the same names
	r := rand.New(rand.NewPCG(10000, 0))
	bucketCount, valueCount := 1<<10, 80<<10
	blocks := []*localBlock{{}}
	names := []string{}
	for range valueCount {
		names = append(names, fmt.Sprintf("name-%x", r.Uint64()))
	}
	var near *localNearIndex
	objectCount, byteCount := heapGrowth(func() {
		near = newLocalNearIndex(bucketCount, localNearRefBits)
		near.addBlock(blocks[0])
		for _, name := range names {
			near.add(name, 0)
		}
	})
	t.Logf("%d values in %d buckets: %d objects and %d bytes", valueCount, bucketCount, objectCount, byteCount)
	if maxByteCount := 24*bucketCount + 5*valueCount; maxByteCount < byteCount {
		t.Fatalf("%d values take %d bytes, the most is %d", valueCount, byteCount, maxByteCount)
	}
	if maxObjectCount := bucketCount + 50; maxObjectCount < objectCount {
		t.Fatalf("%d values are in %d objects, the most is %d", valueCount, objectCount, maxObjectCount)
	}
	if blocks, ok := near.near(names[0], 1); !ok || len(blocks) != 1 {
		t.Fatalf("a value of the index is not found")
	}
}
