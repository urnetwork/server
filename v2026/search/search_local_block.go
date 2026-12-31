package search

// The index of a local search, as flat arrays.
//
// The index holds the values of a realm in value id order, cut into blocks. A
// block is a few arrays with no pointers inside: its values, the runs of their
// aliases, and one text with the letters of all its values. The garbage
// collector has to look only at these few objects of a block, however many
// aliases the block has. (The index was a map of maps before, with about 2.5
// objects for each alias: 15.9 million objects for the locations.)
//
// Aliases are not stored one by one. GenerateAliases cuts them from the value
// as the prefixes of one piece after another, longest first. So one run stands
// for all the aliases of a piece: where the piece starts, and its longest and
// shortest length. The letter counts of the aliases are not stored either. A
// search counts letters while it reads the text of a run (see localScan).
//
// A block never changes. A write makes a new block from the old one and puts it
// in the old one's place. So a search that copied the list of blocks sees one
// state of the index, however long the search takes.

import (
	"cmp"
	"slices"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// One variant of a value.
type localValue struct {
	valueId      server.Id
	valueVariant int
	// the value is the text of the block from textStart to textEnd
	textStart uint32
	textEnd   uint32
}

// The order of the values in a block: by the value id, then by the variant.
func (self *localValue) compare(value *localValue) int {
	if d := self.valueId.Cmp(value.valueId); d != 0 {
		return d
	}
	return cmp.Compare(self.valueVariant, value.valueVariant)
}

// Aliases that are the prefixes of one piece of a value, one for each length
// from the longest to the shortest. The alias number goes up by one for each
// byte that the alias gets shorter.
type localRun struct {
	// where the value is in the values of the block
	valueIndex uint32
	// where the piece starts in the text of the block
	textStart      uint32
	longestLength  uint32
	shortestLength uint32
	// the alias number of the longest alias
	longestAlias uint32
}

// The alias number of the run's alias with the length.
func (self localRun) alias(length int) int {
	return int(self.longestAlias) + int(self.longestLength) - length
}

// A part of the index. Never changes once a write has put it in the index, so
// any number of searches can read it without a lock.
type localBlock struct {
	// in value id order, then variant order
	values []localValue
	// in the order of the values. The runs of one value are in alias order
	runs []localRun
	// the values, one after the other
	text string
	// the block's number in the index of the values by their text
	// (localNearIndex), where there is one. Searches do not read it
	number uint32
}

// Where the values of the value id are: from and to are equal when the block
// does not have it.
func (self *localBlock) valueRange(valueId server.Id) (from int, to int) {
	from, _ = slices.BinarySearchFunc(self.values, valueId, func(value localValue, valueId server.Id) int {
		return value.valueId.Cmp(valueId)
	})
	to = from
	for to < len(self.values) && self.values[to].valueId == valueId {
		to += 1
	}
	return
}

// Where the variant of the value id is, or where it would be.
func (self *localBlock) find(valueId server.Id, valueVariant int) (valueIndex int, found bool) {
	from, to := self.valueRange(valueId)
	for valueIndex = from; valueIndex < to; valueIndex += 1 {
		if valueVariant <= self.values[valueIndex].valueVariant {
			return valueIndex, valueVariant == self.values[valueIndex].valueVariant
		}
	}
	return to, false
}

// Where the runs of the value start, or would start.
func (self *localBlock) runStart(valueIndex int) int {
	runIndex, _ := slices.BinarySearchFunc(self.runs, valueIndex, func(run localRun, valueIndex int) int {
		return int(run.valueIndex) - valueIndex
	})
	return runIndex
}

func (self *localBlock) value(valueIndex int) string {
	value := &self.values[valueIndex]
	return self.text[value.textStart:value.textEnd]
}

// Where to cut the block in two, as near to the middle as it can be without
// parting the values of a value id. 0 when the block has one value id only.
func (self *localBlock) middle() int {
	canCut := func(valueIndex int) bool {
		return 0 < valueIndex && valueIndex < len(self.values) &&
			self.values[valueIndex-1].valueId != self.values[valueIndex].valueId
	}
	middle := len(self.values) / 2
	for i := 0; i <= middle; i += 1 {
		if canCut(middle - i) {
			return middle - i
		}
		if canCut(middle + i) {
			return middle + i
		}
	}
	return 0
}

// A block with a part of the values, up to but not including the value at to.
func (self *localBlock) part(from int, to int) *localBlock {
	builder := newLocalBlockBuilder(
		to-from,
		self.runStart(to)-self.runStart(from),
		int(self.values[to-1].textEnd-self.values[from].textStart),
	)
	builder.addValues(self, from, to)
	return builder.build()
}

// Puts the values of a block together, in order, then builds the block.
type localBlockBuilder struct {
	values []localValue
	runs   []localRun
	text   strings.Builder
}

// The counts and the text length are what the block will need at most.
func newLocalBlockBuilder(valueCount int, runCount int, textLength int) *localBlockBuilder {
	builder := &localBlockBuilder{
		values: make([]localValue, 0, valueCount),
		runs:   make([]localRun, 0, runCount),
	}
	builder.text.Grow(textLength)
	return builder
}

// Adds values of another block, up to but not including the value at to.
func (self *localBlockBuilder) addValues(block *localBlock, from int, to int) {
	if from == to {
		return
	}
	valueShift := len(self.values) - from
	textStart := int(block.values[from].textStart)
	textShift := self.text.Len() - textStart

	for _, value := range block.values[from:to] {
		value.textStart = uint32(int(value.textStart) + textShift)
		value.textEnd = uint32(int(value.textEnd) + textShift)
		self.values = append(self.values, value)
	}
	for _, run := range block.runs[block.runStart(from):block.runStart(to)] {
		run.valueIndex = uint32(int(run.valueIndex) + valueShift)
		run.textStart = uint32(int(run.textStart) + textShift)
		self.runs = append(self.runs, run)
	}
	self.text.WriteString(block.text[textStart:block.values[to-1].textEnd])
}

// Adds a value that is not in a block yet. See newLocalRuns for its runs.
func (self *localBlockBuilder) addValue(value *SearchValue, runs []localRun) {
	valueIndex := uint32(len(self.values))
	textStart := uint32(self.text.Len())

	self.values = append(self.values, localValue{
		valueId:      value.ValueId,
		valueVariant: value.ValueVariant,
		textStart:    textStart,
		textEnd:      textStart + uint32(len(value.Value)),
	})
	for _, run := range runs {
		run.valueIndex = valueIndex
		run.textStart += textStart
		self.runs = append(self.runs, run)
	}
	self.text.WriteString(value.Value)
}

func (self *localBlockBuilder) build() *localBlock {
	return &localBlock{
		values: self.values,
		runs:   self.runs,
		text:   self.text.String(),
	}
}

// The aliases of a value as runs, for a value that stands alone at the start
// of a text. Every alias is in exactly one run with its alias number. An alias
// with the same text as an earlier one is left out, so the lowest alias number
// stays.
func newLocalRuns(value string, aliases []SearchAlias) []localRun {
	runs := []localRun{}
	for _, alias := range aliases {
		length := len(alias.Value)
		startsWithAlias := func(run localRun) bool {
			return strings.HasPrefix(value[run.textStart:], alias.Value)
		}

		if slices.ContainsFunc(runs, func(run localRun) bool {
			return int(run.shortestLength) <= length && length <= int(run.longestLength) && startsWithAlias(run)
		}) {
			continue
		}

		if 0 < len(runs) {
			run := &runs[len(runs)-1]
			if length+1 == int(run.shortestLength) && run.alias(length) == alias.Alias && startsWithAlias(*run) {
				run.shortestLength = uint32(length)
				continue
			}
		}

		runs = append(runs, localRun{
			// the text is the same wherever it is found
			textStart:      uint32(strings.Index(value, alias.Value)),
			longestLength:  uint32(length),
			shortestLength: uint32(length),
			longestAlias:   uint32(alias.Alias),
		})
	}
	return runs
}

// What a write did to the blocks: the blocks after it are in the place of the
// block before it. There is no block before it when the write only added blocks,
// and none after it when it removed the block's last value. Neither is there
// when it changed nothing.
type localChange struct {
	before *localBlock
	after  []*localBlock
}

// The blocks of an index, in value id order. No block is empty, and the values
// of one value id are all in one block. Not safe for concurrent use. A copy of
// the list stays as it was when later writes change the list.
type localBlocks []*localBlock

// The block that has the value id, or that would have it: the last block that
// starts at or before it. There must be a block.
func (self localBlocks) find(valueId server.Id) int {
	blockIndex, found := slices.BinarySearchFunc(self, valueId, func(block *localBlock, valueId server.Id) int {
		return block.values[0].valueId.Cmp(valueId)
	})
	if !found && 0 < blockIndex {
		blockIndex -= 1
	}
	return blockIndex
}

// Whether the index has exactly the value.
func (self localBlocks) has(value *SearchValue) bool {
	if len(self) == 0 {
		return false
	}
	block := self[self.find(value.ValueId)]
	valueIndex, found := block.find(value.ValueId, value.ValueVariant)
	return found && block.value(valueIndex) == value.Value
}

// Sets the value of a variant of a value id. The other variants stay. A block
// that gets more than blockValueCount values is cut in two.
func (self *localBlocks) set(value *SearchValue, aliases []SearchAlias, blockValueCount int) localChange {
	blocks := *self
	runs := newLocalRuns(value.Value, aliases)

	if len(blocks) == 0 {
		builder := newLocalBlockBuilder(1, len(runs), len(value.Value))
		builder.addValue(value, runs)
		block := builder.build()
		*self = append(blocks, block)
		return localChange{after: []*localBlock{block}}
	}

	blockIndex := blocks.find(value.ValueId)
	block := blocks[blockIndex]
	before := block
	from, found := block.find(value.ValueId, value.ValueVariant)
	to := from
	if found {
		to += 1
	}
	builder := newLocalBlockBuilder(
		len(block.values)+1,
		len(block.runs)+len(runs),
		len(block.text)+len(value.Value),
	)
	builder.addValues(block, 0, from)
	builder.addValue(value, runs)
	builder.addValues(block, to, len(block.values))
	block = builder.build()

	cut := 0
	if blockValueCount < len(block.values) {
		idFrom, idTo := block.valueRange(value.ValueId)
		if blockIndex == len(blocks)-1 && idTo == len(block.values) {
			// the last value id of the index, as each one of the first load is.
			// Cut off only that, to leave a full block
			cut = idFrom
		} else {
			cut = block.middle()
		}
	}
	after := []*localBlock{block}
	if 0 < cut {
		after = []*localBlock{block.part(0, cut), block.part(cut, len(block.values))}
	}
	blocks[blockIndex] = after[0]
	*self = slices.Insert(blocks, blockIndex+1, after[1:]...)
	return localChange{before: before, after: after}
}

// Adds values after all the others, as a first load does. They are in the order
// of the values in a block, and each value id is after the last one of the index.
// The blocks are the ones that set leaves for the same values, one after the
// other. But set makes a block anew for each value, and this makes it once.
func (self *localBlocks) addAfter(values []*SearchValue, runsOf func(value string) []localRun, blockValueCount int) (change localChange) {
	// the end of the values from start that still go into a block with count
	// values. The values of one value id stay together
	blockEnd := func(start int, count int) int {
		end := start
		for end < len(values) {
			idEnd := end + 1
			for idEnd < len(values) && values[idEnd].ValueId == values[end].ValueId {
				idEnd += 1
			}
			if 0 < count && blockValueCount < count+idEnd-end {
				break
			}
			count += idEnd - end
			end = idEnd
		}
		return end
	}

	// the block that the next values go into, with the values it has
	open := &localBlock{}
	if blockCount := len(*self); 0 < blockCount {
		if last := (*self)[blockCount-1]; 0 < blockEnd(0, len(last.values)) {
			open = last
			change.before = last
			*self = (*self)[:blockCount-1]
		}
	}
	for start := 0; start < len(values); {
		end := blockEnd(start, len(open.values))
		valueRuns := make([][]localRun, 0, end-start)
		runCount, textLength := len(open.runs), len(open.text)
		for _, value := range values[start:end] {
			runs := runsOf(value.Value)
			valueRuns = append(valueRuns, runs)
			runCount += len(runs)
			textLength += len(value.Value)
		}
		builder := newLocalBlockBuilder(len(open.values)+end-start, runCount, textLength)
		builder.addValues(open, 0, len(open.values))
		for i, value := range values[start:end] {
			builder.addValue(value, valueRuns[i])
		}
		change.after = append(change.after, builder.build())
		open = &localBlock{}
		start = end
	}
	*self = append(*self, change.after...)
	return
}

// Removes one variant of a value id. The other variants stay.
func (self *localBlocks) removeVariant(valueId server.Id, valueVariant int) localChange {
	blocks := *self
	if len(blocks) == 0 {
		return localChange{}
	}

	blockIndex := blocks.find(valueId)
	valueIndex, found := blocks[blockIndex].find(valueId, valueVariant)
	if !found {
		return localChange{}
	}
	return self.removeValues(blockIndex, valueIndex, valueIndex+1)
}

// Removes all variants of a value id.
func (self *localBlocks) remove(valueId server.Id) localChange {
	blocks := *self
	if len(blocks) == 0 {
		return localChange{}
	}

	blockIndex := blocks.find(valueId)
	from, to := blocks[blockIndex].valueRange(valueId)
	if from == to {
		return localChange{}
	}
	return self.removeValues(blockIndex, from, to)
}

// Removes values of a block, up to but not including the value at to, and the
// block when they are all it has.
func (self *localBlocks) removeValues(blockIndex int, from int, to int) localChange {
	blocks := *self
	block := blocks[blockIndex]
	if to-from == len(block.values) {
		*self = slices.Delete(blocks, blockIndex, blockIndex+1)
		return localChange{before: block}
	}
	builder := newLocalBlockBuilder(len(block.values)-(to-from), len(block.runs), len(block.text))
	builder.addValues(block, 0, from)
	builder.addValues(block, to, len(block.values))
	blocks[blockIndex] = builder.build()
	return localChange{before: block, after: []*localBlock{blocks[blockIndex]}}
}
