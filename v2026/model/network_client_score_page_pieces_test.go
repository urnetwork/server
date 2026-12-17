package model

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// The typed page encoder as it was before clientScorePagePieces and the
// export's map keys, kept to prove that every page is still the same bytes,
// and pooled as it was, for the benchmarks.
type clientScorePageOldEncoder struct {
	body          []byte
	stringIndexes map[string]uint64
	strings       []string
	scoreCount    int
	idCount       int
	timeCount     int
}

var clientScorePageOldEncoders = sync.Pool{
	New: func() any {
		return &clientScorePageOldEncoder{stringIndexes: map[string]uint64{}}
	},
}

func (self *clientScorePageOldEncoder) release() {
	if clientScorePageMaxRetainedBytes < cap(self.body) {
		self.body = nil
	} else {
		self.body = self.body[:0]
	}
	if 1024 < len(self.stringIndexes) {
		self.stringIndexes = map[string]uint64{}
	} else {
		clear(self.stringIndexes)
	}
	clear(self.strings)
	self.strings = self.strings[:0]
	self.scoreCount, self.idCount, self.timeCount = 0, 0, 0
	clientScorePageOldEncoders.Put(self)
}

// The typed page of sample as the encoder before clientScorePagePieces wrote
// it.
func clientScorePageOldEncodeTyped(sample []*ClientScore) ([]byte, error) {
	encoder := clientScorePageOldEncoders.Get().(*clientScorePageOldEncoder)
	defer encoder.release()
	for _, score := range sample {
		if err := encoder.appendScore(score, 0); err != nil {
			return nil, err
		}
	}
	size := 2 + 5*binary.MaxVarintLen64 + len(encoder.body)
	for _, s := range encoder.strings {
		size += binary.MaxVarintLen64 + len(s)
	}
	page := make([]byte, 0, size)
	page = append(page, clientScorePageMagic, clientScorePageVersion)
	page = binary.AppendUvarint(page, uint64(len(sample)))
	page = binary.AppendUvarint(page, uint64(encoder.scoreCount))
	page = binary.AppendUvarint(page, uint64(encoder.idCount))
	page = binary.AppendUvarint(page, uint64(encoder.timeCount))
	page = binary.AppendUvarint(page, uint64(len(encoder.strings)))
	for _, s := range encoder.strings {
		page = binary.AppendUvarint(page, uint64(len(s)))
		page = append(page, s...)
	}
	page = append(page, encoder.body...)
	return page, nil
}

// The index of s in the page's strings, added on first use.
func (self *clientScorePageOldEncoder) stringIndex(s string) uint64 {
	index, ok := self.stringIndexes[s]
	if !ok {
		index = uint64(len(self.strings))
		self.stringIndexes[s] = index
		self.strings = append(self.strings, s)
	}
	return index
}

func (self *clientScorePageOldEncoder) appendScore(score *ClientScore, depth int) error {
	if score == nil {
		return fmt.Errorf("%w: nil score", errClientScorePageUnencodable)
	}
	if clientScorePageMaxDepth <= depth {
		return fmt.Errorf("%w: lookbacks nested past %d", errClientScorePageUnencodable, clientScorePageMaxDepth)
	}
	self.scoreCount += 1
	fields := uint32(0)
	set := func(field uint32, ok bool) {
		if ok {
			fields |= field
		}
	}
	// gob reaches a time pointer's GobEncode without dereferencing it, so it
	// sends every set pointer, to the zero time too
	set(clientScorePageEgressValidUntil, score.EgressValidUntil != nil)
	set(clientScorePageUrlProbeSuccessWeight, score.UrlProbeSuccessWeight != 0)
	set(clientScorePageClientId, score.ClientId != (server.Id{}))
	set(clientScorePageNetworkId, score.NetworkId != (server.Id{}))
	set(clientScorePageScores, score.Scores != nil)
	set(clientScorePageReliabilityWeight, score.ReliabilityWeight != 0)
	set(clientScorePageIndependentReliabilityWeight, score.IndependentReliabilityWeight != 0)
	set(clientScorePageTiers, score.Tiers != nil)
	set(clientScorePageMinRelativeLatencyMillis, score.MinRelativeLatencyMillis != 0)
	set(clientScorePageMaxBytesPerSecond, score.MaxBytesPerSecond != 0)
	set(clientScorePageHasLatencyTest, score.HasLatencyTest)
	set(clientScorePageHasSpeedTest, score.HasSpeedTest)
	set(clientScorePageNetworkOnly, score.NetworkOnly)
	set(clientScorePageReputationFailedNames, score.ReputationFailedNames != "")
	set(clientScorePageIpFamilies, score.IpFamilies != 0)
	set(clientScorePageOnline, score.Online)
	set(clientScorePageModern, score.Modern)
	set(clientScorePageCityLocationId, score.CityLocationId != nil)
	set(clientScorePageRegionLocationId, score.RegionLocationId != nil)
	set(clientScorePageCountryLocationId, score.CountryLocationId != nil)
	set(clientScorePageLookbackIndex, score.LookbackIndex != 0)
	set(clientScorePageLookbackClientScores, score.LookbackClientScores != nil)
	set(clientScorePageScaledWeights, score.ScaledWeights != nil)
	set(clientScorePagePassesMinimums, score.PassesMinimums != nil)
	set(clientScorePageCapabilityDowngrades, score.CapabilityDowngrades != 0)
	set(clientScorePagePostQuantumPositive, score.PostQuantumPositive)
	set(clientScorePagePostQuantumValidUntil, score.PostQuantumValidUntil != (time.Time{}))
	set(clientScorePagePostQuantumModernValidUntil, score.PostQuantumModernValidUntil != (time.Time{}))

	self.body = binary.LittleEndian.AppendUint32(self.body, fields)
	var err error
	if fields&clientScorePageEgressValidUntil != 0 {
		if err = self.appendTime(*score.EgressValidUntil); err != nil {
			return err
		}
		self.timeCount += 1
	}
	if fields&clientScorePageUrlProbeSuccessWeight != 0 {
		self.body = binary.LittleEndian.AppendUint64(self.body, math.Float64bits(score.UrlProbeSuccessWeight))
	}
	if fields&clientScorePageClientId != 0 {
		self.body = append(self.body, score.ClientId[:]...)
	}
	if fields&clientScorePageNetworkId != 0 {
		self.body = append(self.body, score.NetworkId[:]...)
	}
	if fields&clientScorePageScores != 0 {
		appendClientScorePageOldStringMap(self, score.Scores, func(b []byte, value int) []byte {
			return binary.AppendVarint(b, int64(value))
		})
	}
	if fields&clientScorePageReliabilityWeight != 0 {
		self.body = binary.LittleEndian.AppendUint64(self.body, math.Float64bits(score.ReliabilityWeight))
	}
	if fields&clientScorePageIndependentReliabilityWeight != 0 {
		self.body = binary.LittleEndian.AppendUint64(self.body, math.Float64bits(score.IndependentReliabilityWeight))
	}
	if fields&clientScorePageTiers != 0 {
		appendClientScorePageOldStringMap(self, score.Tiers, func(b []byte, value int) []byte {
			return binary.AppendVarint(b, int64(value))
		})
	}
	if fields&clientScorePageMinRelativeLatencyMillis != 0 {
		self.body = binary.AppendVarint(self.body, int64(score.MinRelativeLatencyMillis))
	}
	if fields&clientScorePageMaxBytesPerSecond != 0 {
		self.body = binary.AppendVarint(self.body, score.MaxBytesPerSecond)
	}
	if fields&clientScorePageReputationFailedNames != 0 {
		self.body = binary.AppendUvarint(self.body, self.stringIndex(score.ReputationFailedNames))
	}
	if fields&clientScorePageIpFamilies != 0 {
		self.body = append(self.body, score.IpFamilies)
	}
	for _, locationId := range []struct {
		field uint32
		id    *server.Id
	}{
		{field: clientScorePageCityLocationId, id: score.CityLocationId},
		{field: clientScorePageRegionLocationId, id: score.RegionLocationId},
		{field: clientScorePageCountryLocationId, id: score.CountryLocationId},
	} {
		if fields&locationId.field != 0 {
			self.body = append(self.body, locationId.id[:]...)
			self.idCount += 1
		}
	}
	if fields&clientScorePageLookbackIndex != 0 {
		self.body = binary.AppendVarint(self.body, int64(score.LookbackIndex))
	}
	if fields&clientScorePageLookbackClientScores != 0 {
		var keyBuffer [8]int
		lookbackIndexes := keyBuffer[:0]
		for lookbackIndex := range score.LookbackClientScores {
			lookbackIndexes = append(lookbackIndexes, lookbackIndex)
		}
		slices.Sort(lookbackIndexes)
		self.body = binary.AppendUvarint(self.body, uint64(len(lookbackIndexes)))
		for _, lookbackIndex := range lookbackIndexes {
			self.body = binary.AppendVarint(self.body, int64(lookbackIndex))
			if err = self.appendScore(score.LookbackClientScores[lookbackIndex], depth+1); err != nil {
				return err
			}
		}
	}
	if fields&clientScorePageScaledWeights != 0 {
		appendClientScorePageOldStringMap(self, score.ScaledWeights, func(b []byte, value float32) []byte {
			return binary.LittleEndian.AppendUint32(b, math.Float32bits(value))
		})
	}
	if fields&clientScorePagePassesMinimums != 0 {
		appendClientScorePageOldStringMap(self, score.PassesMinimums, func(b []byte, value bool) []byte {
			if value {
				return append(b, 1)
			}
			return append(b, 0)
		})
	}
	if fields&clientScorePageCapabilityDowngrades != 0 {
		self.body = append(self.body, score.CapabilityDowngrades)
	}
	if fields&clientScorePagePostQuantumValidUntil != 0 {
		if err = self.appendTime(score.PostQuantumValidUntil); err != nil {
			return err
		}
	}
	if fields&clientScorePagePostQuantumModernValidUntil != 0 {
		if err = self.appendTime(score.PostQuantumModernValidUntil); err != nil {
			return err
		}
	}
	return nil
}

func (self *clientScorePageOldEncoder) appendTime(t time.Time) error {
	start := len(self.body)
	// the length, one byte: AppendBinary writes 15 or 16
	self.body = append(self.body, 0)
	body, err := t.AppendBinary(self.body)
	if err != nil {
		self.body = self.body[:start]
		return fmt.Errorf("%w: %w", errClientScorePageUnencodable, err)
	}
	self.body = body
	self.body[start] = byte(len(self.body) - start - 1)
	return nil
}

// Appends a string-keyed map's entries in key order, each value by
// appendValue.
func appendClientScorePageOldStringMap[V any](encoder *clientScorePageOldEncoder, m map[string]V, appendValue func([]byte, V) []byte) {
	var keyBuffer [8]string
	keys := keyBuffer[:0]
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	encoder.body = binary.AppendUvarint(encoder.body, uint64(len(keys)))
	for _, key := range keys {
		encoder.body = binary.AppendUvarint(encoder.body, encoder.stringIndex(key))
		encoder.body = appendValue(encoder.body, m[key])
	}
}

// A pool of scores for pages: export-shaped providers, some with failed
// names from a small set so that pages meet the same and other names, scores
// with every field's edge values and map keys other than the rank modes, and
// a few the typed format cannot hold.
func clientScorePagePiecesTestPool(t testing.TB, r *mathrand.Rand, n int) []*ClientScore {
	t.Helper()
	failedNames := []string{"vendor-a", "vendor-a,vendor-b", "publisher-c"}
	pool := clientScorePageTestRealisticSample(r, n)
	for _, score := range pool {
		if r.IntN(8) == 0 {
			score.ReputationFailedNames = failedNames[r.IntN(len(failedNames))]
		}
		if r.IntN(16) == 0 {
			// a map with a key before the rank modes, and one after
			score.Tiers["aaa"] = 1
			score.ScaledWeights["zzz"] = 0.5
		}
	}
	for range n / 4 {
		pool = append(pool, clientScorePageTestScore(t, r, 0))
	}
	zoned := time.Date(2026, 11, 22, 8, 10, 0, 0, time.FixedZone("", 30))
	deep := &ClientScore{}
	for range clientScorePageMaxDepth {
		deep = &ClientScore{LookbackClientScores: map[int]*ClientScore{0: deep}}
	}
	for _, unencodable := range []*ClientScore{
		nil,
		{ClientId: server.NewId(), LookbackClientScores: map[int]*ClientScore{1: nil}},
		{ClientId: server.NewId(), EgressValidUntil: &zoned},
		deep,
	} {
		if r.IntN(2) == 0 {
			pool = append(pool, unencodable)
		}
	}
	return pool
}

// A page of up to ClientScoreSampleCount scores of pool, in random order, at
// most once each, as the export pages them.
func clientScorePagePiecesTestPage(r *mathrand.Rand, pool []*ClientScore) []*ClientScore {
	page := slices.Clone(pool)
	r.Shuffle(len(page), func(i int, j int) {
		page[i], page[j] = page[j], page[i]
	})
	return page[:r.IntN(min(len(page), ClientScoreSampleCount)+1)]
}

// Fails unless the encoder with pieces, and without, write what the old
// encoder writes for sample: the same bytes, or the same error.
func assertClientScorePagePiecesMatchOld(t testing.TB, sample []*ClientScore, pieces *clientScorePagePieces) {
	t.Helper()
	oldPage, oldErr := clientScorePageOldEncodeTyped(sample)
	for _, c := range []struct {
		label  string
		pieces *clientScorePagePieces
	}{
		{label: "pieces", pieces: pieces},
		{label: "no pieces", pieces: nil},
	} {
		page, err := encodeClientScorePageTypedWithPieces(sample, c.pieces)
		if (err == nil) != (oldErr == nil) {
			t.Fatalf("%s: error %v, the old encoder's %v", c.label, err, oldErr)
		}
		if err != nil {
			if !errors.Is(err, errClientScorePageUnencodable) || err.Error() != oldErr.Error() {
				t.Fatalf("%s: error %q, the old encoder's %q", c.label, err, oldErr)
			}
			continue
		}
		if !bytes.Equal(page, oldPage) {
			t.Fatalf("%s: a page of %d scores differs from the old encoder's (%d and %d bytes)", c.label, len(sample), len(page), len(oldPage))
		}
	}
}

// Pages built from one pieces over many generated pools are the old
// encoder's pages, byte for byte, and fail where it fails: scores seen first
// in other pages, repeated and other failed names, maps with other keys, nil
// and empty maps, edge values, and scores the typed format cannot hold.
func TestClientScorePagePiecesMatchTheEncoder(t *testing.T) {
	// deterministic for reproducible failures; never shapes traffic
	r := mathrand.New(mathrand.NewPCG(12, 4))
	// one pieces for every pool, reset between pools as between visits
	pieces := newClientScorePagePieces(defaultClientScoreExportSettings())
	for range 150 {
		pool := clientScorePagePiecesTestPool(t, r, 1+r.IntN(120))
		for range 1 + r.IntN(24) {
			assertClientScorePagePiecesMatchOld(t, clientScorePagePiecesTestPage(r, pool), pieces)
		}
		// a page of scores whose pieces are mostly encoded, and its repeat
		page := clientScorePagePiecesTestPage(r, pool)
		assertClientScorePagePiecesMatchOld(t, page, pieces)
		assertClientScorePagePiecesMatchOld(t, page, pieces)
		pieces.reset()
		if len(pieces.scorePieces) != 0 || 0 < len(pieces.strings) || pieces.bodyBlockIndex != 0 {
			t.Fatal("a reset keeps pieces")
		}
		for _, block := range pieces.bodyBlocks {
			if 0 < len(block) {
				t.Fatal("a reset keeps piece bytes")
			}
		}
	}
	// the edge pages of the codec tests
	for _, sample := range [][]*ClientScore{nil, {}, {{}}, {{}, {}}, {{Scores: map[string]int{}}, {Scores: map[string]int{RankModeSpeed: 1}}, {Scores: map[string]int{RankModeQuality: 1, RankModeSpeed: 2}}}} {
		assertClientScorePagePiecesMatchOld(t, sample, pieces)
	}
	// a piece larger than a block, between ones that share blocks
	large := clientScorePageTestRealisticSample(r, 1)[0]
	for lookbackIndex := 3; lookbackIndex < 3000; lookbackIndex += 1 {
		large.LookbackClientScores[lookbackIndex] = large.LookbackClientScores[lookbackIndex%3]
	}
	sample := append(clientScorePageTestRealisticSample(r, 20), large)
	sample = append(sample, clientScorePageTestRealisticSample(r, 20)...)
	assertClientScorePagePiecesMatchOld(t, sample, pieces)
	slices.Reverse(sample)
	assertClientScorePagePiecesMatchOld(t, sample, pieces)
	if len(pieces.bodyBlocks) < 2 {
		t.Fatalf("%d blocks hold a piece larger than a block", len(pieces.bodyBlocks))
	}
}

// A score whose piece does not fit the page is written by the page itself:
// two scores with other failed names, whose pieces both name their failed
// names at the same index, give the old encoder's page, and count one piece
// copied and one written directly.
func TestClientScorePagePiecesWriteAScoreThatDoesNotFitDirectly(t *testing.T) {
	// deterministic for reproducible failures; never shapes traffic
	r := mathrand.New(mathrand.NewPCG(12, 5))
	sample := clientScorePageTestRealisticSample(r, 2)
	sample[0].ReputationFailedNames = "vendor-a"
	sample[1].ReputationFailedNames = "vendor-b"
	pieces := newClientScorePagePieces(defaultClientScoreExportSettings())
	assertClientScorePagePiecesMatchOld(t, sample, pieces)
	if pieces.encodedCount != 2 || pieces.copiedCount != 1 || pieces.directCount != 1 {
		t.Fatalf("encoded %d, copied %d, direct %d; want 2, 1 and 1", pieces.encodedCount, pieces.copiedCount, pieces.directCount)
	}
	// in the other order the other one is written directly
	slices.Reverse(sample)
	assertClientScorePagePiecesMatchOld(t, sample, pieces)
	if pieces.encodedCount != 2 || pieces.copiedCount != 2 || pieces.directCount != 2 {
		t.Fatalf("encoded %d, copied %d, direct %d; want 2, 2 and 2", pieces.encodedCount, pieces.copiedCount, pieces.directCount)
	}
}

// One target's scores with failed names and classified copies, and the
// caller locations whose blocked networks remove some of them.
type clientScorePagePiecesTestTarget struct {
	scores   map[server.Id]*ClientScore
	networks []server.Id
}

func newClientScorePagePiecesTestTarget(r *mathrand.Rand, n int) clientScorePagePiecesTestTarget {
	target := clientScorePagePiecesTestTarget{scores: map[server.Id]*ClientScore{}}
	networkIds := []server.Id{server.NewId(), server.NewId(), server.NewId(), server.NewId()}
	target.networks = networkIds
	failedNames := []string{"vendor-a", "vendor-a,vendor-b"}
	for _, score := range clientScorePageTestRealisticSample(r, n) {
		score.NetworkId = networkIds[r.IntN(len(networkIds))]
		if r.IntN(10) == 0 {
			score.ReputationFailedNames = failedNames[r.IntN(len(failedNames))]
		}
		if r.IntN(3) == 0 {
			score.PassesMinimums[RankModeSpeed] = false
		}
		target.scores[score.ClientId] = score
	}
	// a capability facet holds the classified copies
	for _, score := range target.scores {
		if score.CapabilityDowngrades != 0 {
			classified := *score
			classified.CapabilityDowngrades = ClientScoreCapabilityDowngradeUdp
			score.capabilityCopy = &classified
		}
	}
	return target
}

// One page of an export payload, and whether a capability facet holds it.
type clientScorePagePiecesTestPayloadPage struct {
	data       []byte
	capability bool
}

// The scores of page in page order: by its decoded client ids, the target's
// scores or, in a capability facet, their classified copies.
func clientScorePagePiecesTestPageScores(t testing.TB, scores map[server.Id]*ClientScore, page clientScorePagePiecesTestPayloadPage) []*ClientScore {
	t.Helper()
	decoded, err := decodeClientScoreSample(page.data)
	if err != nil {
		t.Fatal(err)
	}
	sample := make([]*ClientScore, len(decoded))
	for i, score := range decoded {
		source := scores[score.ClientId]
		if source != nil && page.capability {
			source = source.capabilityCopy
		}
		if source == nil {
			t.Fatal("a page holds a client the target does not")
		}
		sample[i] = source
	}
	return sample
}

// Fails unless each typed page is the page the old encoder writes for the
// same scores in the same order. Returns the scores the pages hold, by score.
func assertClientScorePagePiecesPagesMatchOld(t testing.TB, scores map[server.Id]*ClientScore, pages map[string]clientScorePagePiecesTestPayloadPage) map[*ClientScore]int {
	t.Helper()
	written := map[*ClientScore]int{}
	for label, page := range pages {
		if !isTypedClientScorePage(page.data) {
			t.Fatalf("%s is not typed", label)
		}
		sample := clientScorePagePiecesTestPageScores(t, scores, page)
		for _, score := range sample {
			written[score] += 1
		}
		oldPage, err := clientScorePageOldEncodeTyped(sample)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(page.data, oldPage) {
			t.Fatalf("%s differs from the old encoder's page", label)
		}
	}
	return written
}

// Every page of the payload, by its facet and index; the un-faceted union
// only with union, as the export writes it only until the facets are ready.
func clientScorePagePiecesTestPayloadPages(payload clientScoreExportPayload, label string, union bool, pages map[string]clientScorePagePiecesTestPayloadPage) {
	if union {
		for i := range payload.counts {
			pages[fmt.Sprintf("%s union %d", label, i)] = clientScorePagePiecesTestPayloadPage{data: payload.encodeSample(i)}
		}
	}
	for _, c := range []struct {
		kind       string
		facets     map[ipFamilyFacet]clientScoreFacetPayload
		capability bool
	}{
		{kind: "facet", facets: payload.facets},
		{kind: "native", facets: payload.nativeFacets},
		{kind: "capability", facets: payload.capabilityFacets, capability: true},
		{kind: "native capability", facets: payload.nativeCapabilityFacets, capability: true},
	} {
		for facet, facetPayload := range c.facets {
			for i := range facetPayload.counts {
				pages[fmt.Sprintf("%s %s %s %d", label, c.kind, facet, i)] = clientScorePagePiecesTestPayloadPage{
					data:       facetPayload.encodeSample(i),
					capability: c.capability,
				}
			}
		}
	}
}

// A worker's visits of two targets, as UpdateClientScores encodes them:
// every mode, the baseline and the caller locations whose blocked networks
// change the target, with one pieces reset after each visit. Every page is
// the old encoder's page, every score is encoded once a visit, and every
// other page of a score in the visit is a copy.
func TestClientScorePagePiecesEncodeEachScoreOncePerVisit(t *testing.T) {
	// deterministic for reproducible failures; never shapes traffic
	r := mathrand.New(mathrand.NewPCG(12, 6))
	targets := []clientScorePagePiecesTestTarget{
		newClientScorePagePiecesTestTarget(r, 450),
		newClientScorePagePiecesTestTarget(r, 30),
	}
	clientLocationIds := []server.Id{{}, server.NewId(), server.NewId(), server.NewId()}
	pieces := newClientScorePagePieces(defaultClientScoreExportSettings())
	copiedCounter := testutil.ToFloat64(clientScorePagePiecesCopied)
	encodedCounter := testutil.ToFloat64(clientScorePagePiecesEncoded)
	directCounter := testutil.ToFloat64(clientScorePagePiecesDirect)
	pageCount := 0
	writtenCount := 0
	visitScoreCount := 0
	for _, forceMinimum := range []bool{false, true} {
		for rankMode := range clientScorePerformanceTargets {
			for targetIndex, target := range targets {
				// two callers block one network each; the third blocks none
				excludeLocationNetworkIds := map[server.Id]map[server.Id]bool{
					clientLocationIds[1]: {target.networks[0]: true},
					clientLocationIds[2]: {target.networks[1]: true},
				}
				pages := map[string]clientScorePagePiecesTestPayloadPage{}
				emitted := 0
				err := emitClientScoreTargetFanout(
					clientLocationIds,
					target.scores,
					excludeLocationNetworkIds,
					newClientScoreTargetKeys(forceMinimum, rankMode, clientScoreTarget{id: server.NewId(), clientScores: target.scores}),
					func(clientScores map[server.Id]*ClientScore) clientScoreExportPayload {
						payload := exportClientScoresWithPieces(forceMinimum, rankMode, clientScores, clientScorePageFormatTyped, pieces)
						clientScorePagePiecesTestPayloadPages(payload, fmt.Sprintf("%t %s %d %d", forceMinimum, rankMode, targetIndex, emitted), true, pages)
						emitted += 1
						return payload
					},
					false,
					false,
					func(clientScoreRedisSet) error { return nil },
				)
				if err != nil {
					t.Fatal(err)
				}
				if emitted != 3 {
					t.Fatalf("%d payloads, want the baseline and two changed callers", emitted)
				}
				pageCount += len(pages)
				written := assertClientScorePagePiecesPagesMatchOld(t, target.scores, pages)
				for _, count := range written {
					writtenCount += count
				}
				// each score of the visit once, however many pages hold it
				if len(pieces.scorePieces) != len(written) {
					t.Fatalf("the pieces hold %d scores, the visit's pages %d", len(pieces.scorePieces), len(written))
				}
				visitScoreCount += len(written)
				pieces.reset()
			}
		}
	}
	encoded := int(testutil.ToFloat64(clientScorePagePiecesEncoded) - encodedCounter)
	copied := int(testutil.ToFloat64(clientScorePagePiecesCopied) - copiedCounter)
	direct := int(testutil.ToFloat64(clientScorePagePiecesDirect) - directCounter)
	if encoded != visitScoreCount {
		t.Fatalf("%d pieces encoded for %d scores of the visits", encoded, visitScoreCount)
	}
	// the pages the tests read and the pages the fanout writes
	if writtenCount < 3*visitScoreCount || copied+direct < writtenCount {
		t.Fatalf("%d page scores counted (%d copied, %d direct) for %d written, %d scores in %d pages", copied+direct, copied, direct, writtenCount, visitScoreCount, pageCount)
	}
	// only a score with other failed names than the page's first is written
	// directly
	if copied < 9*(copied+direct)/10 {
		t.Fatalf("%d page scores copied and %d written directly", copied, direct)
	}
}

// Workers that each own their pieces write pages of scores they share, and of
// lookbacks their scores share, at once, and every page is still the old
// encoder's page. With -race this proves the pieces write nothing shared.
func TestClientScorePagePiecesConcurrentWorkers(t *testing.T) {
	// deterministic for reproducible failures; never shapes traffic
	r := mathrand.New(mathrand.NewPCG(12, 7))
	pool := clientScorePageTestRealisticSample(r, 300)
	// each pool score's lookbacks are shared with another score, as the
	// targets of one provider share its lookback scores
	shared := make([]*ClientScore, len(pool))
	for i, score := range pool {
		twin := *score
		twin.CityLocationId = nil
		shared[i] = &twin
	}
	pool = append(pool, shared...)
	samples := make([][]*ClientScore, 64)
	oldPages := make([][]byte, len(samples))
	for i := range samples {
		samples[i] = clientScorePagePiecesTestPage(r, pool)
		page, err := clientScorePageOldEncodeTyped(samples[i])
		if err != nil {
			t.Fatal(err)
		}
		oldPages[i] = page
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pieces := newClientScorePagePieces(defaultClientScoreExportSettings())
			defer pieces.flushCounts()
			for round := range 4 {
				for i := range samples {
					index := (i + worker*7 + round) % len(samples)
					page, err := encodeClientScorePageTypedWithPieces(samples[index], pieces)
					if err != nil || !bytes.Equal(page, oldPages[index]) {
						errs <- fmt.Errorf("worker %d: page %d differs from the old encoder's: %v", worker, index, err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// The export's map keys are its rank modes, in the order the general path
// sorts them.
func TestClientScorePageMapKeysAreTheSortedRankModes(t *testing.T) {
	rankModes := []string{}
	for rankMode := range clientScorePerformanceTargets {
		rankModes = append(rankModes, rankMode)
	}
	slices.Sort(rankModes)
	if !slices.Equal(clientScorePageMapKeys[:], rankModes) {
		t.Fatalf("map keys %v, want the sorted rank modes %v", clientScorePageMapKeys, rankModes)
	}
	if !slices.IsSorted(clientScorePageMapKeys[:]) {
		t.Fatal("the map keys are not sorted")
	}
}

// The pages one worker writes for one export target once the facets are
// ready, as score lists in page order, by target visit: the facet, capability
// and native pages of every mode, for the baseline and for changedCallers
// caller locations that each block one network. The pages are found by
// decoding the export's.
func clientScorePagePiecesBenchmarkVisits(b *testing.B, n int, changedCallers int) [][][]*ClientScore {
	// deterministic for a repeatable benchmark; never shapes traffic
	r := mathrand.New(mathrand.NewPCG(12, 8))
	target := newClientScorePagePiecesTestTarget(r, n)
	clientLocationIds := []server.Id{{}}
	excludeLocationNetworkIds := map[server.Id]map[server.Id]bool{}
	for i := range changedCallers {
		clientLocationId := server.NewId()
		clientLocationIds = append(clientLocationIds, clientLocationId)
		excludeLocationNetworkIds[clientLocationId] = map[server.Id]bool{target.networks[i%len(target.networks)]: true}
	}
	visits := [][][]*ClientScore{}
	for _, forceMinimum := range []bool{false, true} {
		for rankMode := range clientScorePerformanceTargets {
			samples := [][]*ClientScore{}
			err := emitClientScoreTargetFanout(
				clientLocationIds,
				target.scores,
				excludeLocationNetworkIds,
				newClientScoreTargetKeys(forceMinimum, rankMode, clientScoreTarget{id: server.NewId(), clientScores: target.scores}),
				func(clientScores map[server.Id]*ClientScore) clientScoreExportPayload {
					payload := exportClientScoresWithPieces(forceMinimum, rankMode, clientScores, clientScorePageFormatTyped, nil)
					pages := map[string]clientScorePagePiecesTestPayloadPage{}
					clientScorePagePiecesTestPayloadPages(payload, "", false, pages)
					for _, page := range pages {
						samples = append(samples, clientScorePagePiecesTestPageScores(b, target.scores, page))
					}
					return payload
				},
				false,
				false,
				func(clientScoreRedisSet) error { return nil },
			)
			if err != nil {
				b.Fatal(err)
			}
			visits = append(visits, samples)
		}
	}
	return visits
}

// Benchmarks encode, which writes every page of a worker's visits and returns
// the bytes it wrote.
func benchmarkClientScorePagePiecesRun(b *testing.B, changedCallers int, encode func(visits [][][]*ClientScore) int) {
	visits := clientScorePagePiecesBenchmarkVisits(b, 2000, changedCallers)
	pageCount := 0
	scoreCount := 0
	for _, samples := range visits {
		pageCount += len(samples)
		for _, sample := range samples {
			scoreCount += len(sample)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	bytesWritten := 0
	for b.Loop() {
		bytesWritten = encode(visits)
	}
	b.ReportMetric(float64(pageCount), "pages/op")
	b.ReportMetric(float64(scoreCount), "page-scores/op")
	b.ReportMetric(float64(bytesWritten)/float64(scoreCount), "bytes/page-score")
}

func benchmarkClientScorePagePiecesOld(b *testing.B, changedCallers int) {
	benchmarkClientScorePagePiecesRun(b, changedCallers, func(visits [][][]*ClientScore) int {
		bytesWritten := 0
		for _, samples := range visits {
			for _, sample := range samples {
				page, err := clientScorePageOldEncodeTyped(sample)
				if err != nil {
					b.Fatal(err)
				}
				bytesWritten += len(page)
			}
		}
		return bytesWritten
	})
}

func benchmarkClientScorePagePiecesNoPieces(b *testing.B, changedCallers int) {
	benchmarkClientScorePagePiecesRun(b, changedCallers, func(visits [][][]*ClientScore) int {
		bytesWritten := 0
		for _, samples := range visits {
			for _, sample := range samples {
				page, err := encodeClientScorePageTyped(sample)
				if err != nil {
					b.Fatal(err)
				}
				bytesWritten += len(page)
			}
		}
		return bytesWritten
	})
}

// With pieces kept for each visit, as the export does, or, with perRun, for
// all the visits.
func benchmarkClientScorePagePiecesNew(b *testing.B, changedCallers int, perRun bool) {
	pieces := newClientScorePagePieces(defaultClientScoreExportSettings())
	benchmarkClientScorePagePiecesRun(b, changedCallers, func(visits [][][]*ClientScore) int {
		bytesWritten := 0
		for _, samples := range visits {
			for _, sample := range samples {
				page, err := encodeClientScorePageTypedWithPieces(sample, pieces)
				if err != nil {
					b.Fatal(err)
				}
				bytesWritten += len(page)
			}
			if !perRun {
				pieces.reset()
			}
		}
		pieces.reset()
		return bytesWritten
	})
}

// One worker's pages of a 2,000-provider target in its four visits: the
// encoder before this change, the map keys alone, the pieces of each visit,
// and pieces kept for all four visits; with no caller location whose blocked
// networks change the target, and with three.
func BenchmarkClientScorePagePiecesRunOld(b *testing.B) { benchmarkClientScorePagePiecesOld(b, 0) }
func BenchmarkClientScorePagePiecesRunMapKeys(b *testing.B) {
	benchmarkClientScorePagePiecesNoPieces(b, 0)
}
func BenchmarkClientScorePagePiecesRunPieces(b *testing.B) {
	benchmarkClientScorePagePiecesNew(b, 0, false)
}
func BenchmarkClientScorePagePiecesRunPiecesPerRun(b *testing.B) {
	benchmarkClientScorePagePiecesNew(b, 0, true)
}
func BenchmarkClientScorePagePiecesRunChangedOld(b *testing.B) {
	benchmarkClientScorePagePiecesOld(b, 3)
}
func BenchmarkClientScorePagePiecesRunChangedMapKeys(b *testing.B) {
	benchmarkClientScorePagePiecesNoPieces(b, 3)
}
func BenchmarkClientScorePagePiecesRunChangedPieces(b *testing.B) {
	benchmarkClientScorePagePiecesNew(b, 3, false)
}
func BenchmarkClientScorePagePiecesRunChangedPiecesPerRun(b *testing.B) {
	benchmarkClientScorePagePiecesNew(b, 3, true)
}

// The memory the pieces hold for one visit of a 2,000-provider target, per
// score: the heap they keep after a collection.
func BenchmarkClientScorePagePiecesMemory(b *testing.B) {
	visits := clientScorePagePiecesBenchmarkVisits(b, 2000, 0)
	build := func() *clientScorePagePieces {
		pieces := newClientScorePagePieces(defaultClientScoreExportSettings())
		for _, sample := range visits[0] {
			if _, err := encodeClientScorePageTypedWithPieces(sample, pieces); err != nil {
				b.Fatal(err)
			}
		}
		return pieces
	}
	// two collections empty the encoder pool, then the pieces are all the
	// new heap
	var before runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	pieces := build()
	var after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	scoreCount := len(pieces.scorePieces)
	heldBytes := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	pieceBytes := 0
	for _, block := range pieces.bodyBlocks {
		pieceBytes += len(block)
	}
	runtime.KeepAlive(pieces)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		build().reset()
	}
	// after the loop, which drops metrics reported before it
	b.ReportMetric(float64(heldBytes)/float64(scoreCount), "held-bytes/score")
	b.ReportMetric(float64(pieceBytes)/float64(scoreCount), "piece-bytes/score")
	b.ReportMetric(float64(scoreCount), "scores")
}
