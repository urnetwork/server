package search

// The values of a local search by their text, for the searches that allow at
// most one edit.
//
// Every text within one edit of a query is the query with one byte changed, left
// out or put in, or the query itself. Only the bytes that the values have can
// stand there, so there are few such texts. A search looks each of them up here,
// instead of reading all the values. The bytes are taken from the values as they
// are added, whatever their script, so no value has a byte that is left out.
//
// The index is a hash table from the text of a value to the block that has the
// value (see localBlock). An entry takes 4 bytes: a part of the text's hash, the
// tag, and a part of the block's number, the ref. A tag can be the one of
// another text, and a ref the one of more than one block, so an entry can name a
// block for nothing, but no value is left out. The search then scans the few
// blocks that the entries name, as a search of all the blocks scans each (see
// localScan). So it gives the same results: the blocks it leaves out have no
// value within the distance.

import (
	"hash/maphash"
	"math/bits"
	"slices"
)

const (
	// The most edits that a search by text allows.
	localNearMaxDistance = 1

	// The most texts that one search looks up. A network name has at most 50
	// bytes, which makes fewer texts even when the values have every byte there
	// is. A search for a longer text scans all the values instead.
	localNearMaxTextCount = 1 << 15

	// The bits of an entry that have the ref. The rest have the tag. With more
	// blocks than there are refs, about a million, blocks share a ref.
	localNearRefBits = 20

	// How many entries a full bucket gets room for. A bucket holds many values
	// for as long as the process runs, so a small count leaves little unused.
	localNearBucketGrowth = 8
)

// Not safe for concurrent use. Any number of searches can read it while nobody
// changes it.
type localNearIndex struct {
	// the hashes differ from process to process
	seed    maphash.Seed
	refBits int

	// the entries, by the hash of the text. A text is in its bucket once for
	// each value that has it
	buckets [][]uint32

	// the blocks by their number, nil for a number that is free
	blocks           []*localBlock
	freeBlockNumbers []uint32

	// The bytes that the values have, and the length of the longest one. Those
	// of a removed value stay: they only make a search look up more texts.
	hasLetter     [256]bool
	letters       []byte
	longestLength int
}

func newLocalNearIndex(bucketCount int, refBits int) *localNearIndex {
	return &localNearIndex{
		seed:    maphash.MakeSeed(),
		refBits: refBits,
		buckets: make([][]uint32, bucketCount),
	}
}

// The bucket of a text by its hash, and the tag of its entries there.
func (self *localNearIndex) place(hash uint64) (bucketIndex int, tag uint32) {
	// the bucket is from the high bits of the hash and the tag from the low ones
	high, _ := bits.Mul64(hash, uint64(len(self.buckets)))
	return int(high), uint32(hash) >> self.refBits
}

func (self *localNearIndex) refMask() uint32 {
	return 1<<self.refBits - 1
}

func (self *localNearIndex) entry(tag uint32, blockNumber uint32) uint32 {
	return tag<<self.refBits | blockNumber&self.refMask()
}

func (self *localNearIndex) add(text string, blockNumber uint32) {
	bucketIndex, tag := self.place(maphash.String(self.seed, text))
	bucket := self.buckets[bucketIndex]
	if len(bucket) == cap(bucket) {
		bucket = append(make([]uint32, 0, len(bucket)+localNearBucketGrowth), bucket...)
	}
	self.buckets[bucketIndex] = append(bucket, self.entry(tag, blockNumber))

	for i := range len(text) {
		if letter := text[i]; !self.hasLetter[letter] {
			self.hasLetter[letter] = true
			self.letters = append(self.letters, letter)
		}
	}
	self.longestLength = max(self.longestLength, len(text))
}

func (self *localNearIndex) remove(text string, blockNumber uint32) {
	bucketIndex, tag := self.place(maphash.String(self.seed, text))
	bucket := self.buckets[bucketIndex]
	if i := slices.Index(bucket, self.entry(tag, blockNumber)); 0 <= i {
		last := len(bucket) - 1
		bucket[i] = bucket[last]
		self.buckets[bucketIndex] = bucket[:last]
	}
}

func (self *localNearIndex) addBlock(block *localBlock) {
	if last := len(self.freeBlockNumbers) - 1; 0 <= last {
		block.number = self.freeBlockNumbers[last]
		self.freeBlockNumbers = self.freeBlockNumbers[:last]
		self.blocks[block.number] = block
	} else {
		block.number = uint32(len(self.blocks))
		self.blocks = append(self.blocks, block)
	}
}

// Makes the change of a write in the index. The first block after it takes the
// number of the block before it, so the entries of most values stay as they are.
func (self *localNearIndex) change(change localChange) {
	before := change.before
	if before == nil {
		before = &localBlock{}
	}
	for i, block := range change.after {
		if i == 0 && change.before != nil {
			block.number = before.number
			self.blocks[block.number] = block
		} else {
			self.addBlock(block)
		}
	}

	// both sides are in the order of the values
	i := 0
	removeBefore := func() {
		self.remove(before.value(i), before.number)
		i += 1
	}
	for _, block := range change.after {
		for j := range block.values {
			for i < len(before.values) && before.values[i].compare(&block.values[j]) < 0 {
				removeBefore()
			}
			if i < len(before.values) && before.values[i].compare(&block.values[j]) == 0 {
				if before.number == block.number && before.value(i) == block.value(j) {
					i += 1
					continue
				}
				removeBefore()
			}
			self.add(block.value(j), block.number)
		}
	}
	for i < len(before.values) {
		removeBefore()
	}

	if change.before != nil && len(change.after) == 0 {
		self.blocks[before.number] = nil
		self.freeBlockNumbers = append(self.freeBlockNumbers, before.number)
	}
}

// How many texts a search looks up at most.
func (self *localNearIndex) textCount(query string, distance int) int {
	if distance < 1 {
		return 1
	}
	return 1 + len(query)*len(self.letters) + len(query) + (len(query)+1)*len(self.letters)
}

// The blocks that can have a value within the distance of the query: each block
// that has one, and few others. Not ok when the texts within the distance are
// more than a search looks up, and nothing is known.
func (self *localNearIndex) near(query string, distance int) (blocks []*localBlock, ok bool) {
	if distance < 0 || localNearMaxDistance < distance {
		return nil, false
	}
	if self.longestLength+distance < len(query) {
		// longer than any text within the distance of a value
		return nil, true
	}
	if localNearMaxTextCount < self.textCount(query, distance) {
		return nil, false
	}

	refs := []uint32{}
	lookUp := func(text []byte) {
		bucketIndex, tag := self.place(maphash.Bytes(self.seed, text))
		for _, entry := range self.buckets[bucketIndex] {
			if entry>>self.refBits == tag {
				refs = append(refs, entry&self.refMask())
			}
		}
	}

	text := make([]byte, 0, len(query)+1)
	text = append(text, query...)
	lookUp(text)
	if 0 < distance {
		// one byte changed
		for i := range text {
			queryLetter := text[i]
			for _, letter := range self.letters {
				if letter != queryLetter {
					text[i] = letter
					lookUp(text)
				}
			}
			text[i] = queryLetter
		}
		// one byte left out
		for i := range len(query) {
			text = append(append(text[:0], query[:i]...), query[i+1:]...)
			lookUp(text)
		}
		// one byte put in
		for i := range len(query) + 1 {
			text = append(append(append(text[:0], query[:i]...), 0), query[i:]...)
			for _, letter := range self.letters {
				text[i] = letter
				lookUp(text)
			}
		}
	}

	slices.Sort(refs)
	refs = slices.Compact(refs)
	blocks = make([]*localBlock, 0, len(refs))
	for _, ref := range refs {
		for blockNumber := int(ref); blockNumber < len(self.blocks); blockNumber += 1 << self.refBits {
			if block := self.blocks[blockNumber]; block != nil {
				blocks = append(blocks, block)
			}
		}
	}
	return blocks, true
}
