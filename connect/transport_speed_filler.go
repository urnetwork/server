package connect

import (
	"encoding/binary"
	mathrand "math/rand/v2"
)

// The generator one connection's writer fills its speed probes from. A probe
// only has to be incompressible and its content is never compared, so nothing
// ties it to the process generator. math/rand.Read builds a probe seven bytes
// at a time under one mutex for the whole process, and a fleet is tested
// together: every provider connection of a platform process that restarts
// gets its speed tests, by default two of 512 probes, about a minute after it
// reconnects. A PCG for each writer fills a probe eight bytes per step and
// shares no state with another writer; no cipher is needed, as a compressor
// finds no redundancy in PCG output. A probe costs about half a ChaCha8 fill.
type speedTestFiller struct {
	generator mathrand.PCG
}

// Seeded from the process generator of math/rand/v2, whose Uint64 takes no
// lock.
func newSpeedTestFiller() *speedTestFiller {
	filler := &speedTestFiller{}
	filler.generator.Seed(mathrand.Uint64(), mathrand.Uint64())
	return filler
}

// Fills all of probe and reports its length; it never fails.
func (self *speedTestFiller) Read(probe []byte) (int, error) {
	n := len(probe)
	for 8 <= len(probe) {
		binary.LittleEndian.PutUint64(probe, self.generator.Uint64())
		probe = probe[8:]
	}
	if 0 < len(probe) {
		var tail [8]byte
		binary.LittleEndian.PutUint64(tail[:], self.generator.Uint64())
		copy(probe, tail[:])
	}
	return n, nil
}
