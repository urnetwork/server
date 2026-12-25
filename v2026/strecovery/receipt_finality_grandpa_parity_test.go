// The GRANDPA certificate checks and the SCALE codec under them, compared with
// vetted implementations on the same inputs (owner rule, 2026-12-18: every
// crypto implementation has a full parity test with a vetted one). Every key
// is made here.
//
// The references, none of which the production checks use:
//   - SCALE: go-substrate-rpc-client's codec and its Header type.
//   - signatures: curve25519-voi's ed25519 with crypto/ed25519's rules, and,
//     for the encodings this profile does not admit, with ZIP 215's, which
//     Substrate's verifier follows (NATIVE-FINALITY.md).
//   - the quorum: math/big.
//
// The commit rule itself, that the target is the precommit GHOST and that the
// ancestry is exactly what the votes need, has no vetted Go implementation. It
// is written again here from the definition, over a tree of headers.
package strecovery

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"filippo.io/edwards25519"
	"github.com/centrifuge/go-substrate-rpc-client/v4/hash"
	"github.com/centrifuge/go-substrate-rpc-client/v4/scale"
	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/centrifuge/go-substrate-rpc-client/v4/types/codec"
	voied25519 "github.com/oasisprotocol/curve25519-voi/primitives/ed25519"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newGrandpaParityRand(t testing.TB) *rand.Rand {
	t.Helper()
	seed := rand.Uint64()
	if value := os.Getenv("URNETWORK_TEST_PARITY_SEED"); value != "" {
		var err error
		if seed, err = strconv.ParseUint(value, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("URNETWORK_TEST_PARITY_SEED=%d", seed)
	// seeded so that a failure can be run again
	return rand.New(rand.NewPCG(seed, 0))
}

func grandpaParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

func grandpaParityEncode(t testing.TB, value any) []byte {
	t.Helper()
	raw, err := codec.Encode(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Decodes value with the bounded reference codec and reports how many bytes it
// took, or false when raw does not hold one, or holds one in another spelling
// than the codec's own. A byte after raw lets the codec read an empty last
// field.
func grandpaParityDecode(t testing.TB, raw []byte, value any) (int, bool) {
	t.Helper()
	reader := bytes.NewReader(append(slices.Clone(raw), 0))
	decoder, err := scale.NewDecoderWithLimits(reader, scale.DecoderLimits{
		MaxCollectionElements: 1 << 20, MaxAllocationBytes: 1 << 26, MaxDecodedValues: 1 << 22, MaxDepth: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(value); err != nil {
		return 0, false
	}
	count := len(raw) + 1 - reader.Len()
	if len(raw) < count {
		return 0, false
	}
	again, err := codec.Encode(value)
	return count, err == nil && bytes.Equal(again, raw[:count])
}

func grandpaParityHash(t testing.TB, raw []byte) string {
	t.Helper()
	hasher, err := hash.NewBlake2b256(nil)
	if err != nil {
		t.Fatal(err)
	}
	hasher.Write(raw)
	return fmt.Sprintf("%#x", hasher.Sum(nil))
}

// Every compact around each mode's edges and random ones, and random bytes of
// every mode: the value and the bytes taken, or a refusal of a spelling that
// is not the codec's own or is past u32.
func TestGrandpaParityScaleCompact(t *testing.T) {
	rng := newGrandpaParityRand(t)
	check := func(raw []byte) {
		t.Helper()
		reader := finalityScaleReader{data: raw}
		value, err := reader.compact()
		var want types.UCompact
		count, ok := grandpaParityDecode(t, raw, &want)
		wantValue := big.Int(want)
		ok = ok && wantValue.BitLen() <= 32
		if (err == nil) != ok || (ok && (wantValue.Uint64() != value || reader.offset != count)) {
			t.Errorf("the compact %x is %d over %d bytes, %v; the reference gives %s over %d, %t", raw, value, reader.offset, err, &wantValue, count, ok)
		}
	}
	values := []uint64{}
	for _, base := range []uint64{0, 1 << 6, 1 << 14, 1 << 16, 1 << 30, 1 << 32, 1 << 40, 1 << 63} {
		for offset := range uint64(5) {
			values = append(values, base+offset-2)
		}
	}
	for range 2000 {
		values = append(values, rng.Uint64()>>rng.IntN(64))
	}
	for _, value := range values {
		raw := grandpaParityEncode(t, types.NewUCompactFromUInt(value))
		check(raw)
		check(append(raw, grandpaParityBytes(rng, 2)...))
		check(raw[:len(raw)-1])
	}
	for first := range 256 {
		for range 20 {
			raw := append([]byte{byte(first)}, grandpaParityBytes(rng, rng.IntN(9))...)
			check(raw)
			// small values in the wider modes, which are not canonical
			for i := 1; i < len(raw); i += 1 {
				if rng.IntN(2) == 0 {
					clear(raw[i:])
				}
			}
			check(raw)
		}
	}
}

// A random header with digests of the kinds both sides know.
func grandpaParityHeader(rng *rand.Rand, parent types.Hash, number uint32) types.Header {
	header := types.Header{
		ParentHash:     parent,
		Number:         types.BlockNumber(number),
		StateRoot:      types.Hash(grandpaParityBytes(rng, 32)),
		ExtrinsicsRoot: types.Hash(grandpaParityBytes(rng, 32)),
		Digest:         types.Digest{},
	}
	for range rng.IntN(4) {
		engine := types.ConsensusEngineID(rng.Uint32())
		payload := types.Bytes(grandpaParityBytes(rng, []int{0, 1, 63, 64, 300}[rng.IntN(5)]))
		header.Digest = append(header.Digest, []types.DigestItem{
			{IsOther: true, AsOther: payload},
			{IsConsensus: true, AsConsensus: types.Consensus{ConsensusEngineID: engine, Bytes: payload}},
			{IsSeal: true, AsSeal: types.Seal{ConsensusEngineID: engine, Bytes: payload}},
			{IsPreRuntime: true, AsPreRuntime: types.PreRuntime{ConsensusEngineID: engine, Bytes: payload}},
		}[rng.IntN(4)])
	}
	return header
}

// The digest's fields as the production decoder names them, false for a kind
// outside the profile.
func grandpaParityDigest(item types.DigestItem) (nativeFinalityDigest, bool) {
	engine := func(id types.ConsensusEngineID) string {
		return string([]byte{byte(id), byte(id >> 8), byte(id >> 16), byte(id >> 24)})
	}
	switch {
	case item.IsOther:
		return nativeFinalityDigest{kind: 0, payload: item.AsOther}, true
	case item.IsConsensus:
		return nativeFinalityDigest{kind: 4, engine: engine(item.AsConsensus.ConsensusEngineID), payload: item.AsConsensus.Bytes}, true
	case item.IsSeal:
		return nativeFinalityDigest{kind: 5, engine: engine(item.AsSeal.ConsensusEngineID), payload: item.AsSeal.Bytes}, true
	case item.IsPreRuntime:
		return nativeFinalityDigest{kind: 6, engine: engine(item.AsPreRuntime.ConsensusEngineID), payload: item.AsPreRuntime.Bytes}, true
	}
	return nativeFinalityDigest{}, false
}

// Compares the production header decoder with the reference codec for raw.
func checkGrandpaHeaderParity(t testing.TB, raw []byte) bool {
	t.Helper()
	budget := nativeFinalityBudget{remaining: MaximumReceiptFinalityBytes}
	header, err := budget.header("0x" + hex.EncodeToString(raw))
	var want types.Header
	count, ok := grandpaParityDecode(t, raw, &want)
	ok = ok && count == len(raw) && len(want.Digest) <= 256
	digests := []nativeFinalityDigest{}
	for _, item := range want.Digest {
		digest, known := grandpaParityDigest(item)
		ok = ok && known && len(digest.payload) <= 64*1024
		digests = append(digests, digest)
	}
	if err == nil && slices.ContainsFunc(header.digests, func(digest nativeFinalityDigest) bool { return digest.kind == 8 }) {
		// a runtime update log, which the reference codec does not know
		if header.identity.Hash != grandpaParityHash(t, raw) {
			t.Errorf("the header %x is %+v", raw, header)
		}
		return true
	}
	if (err == nil) != ok {
		t.Errorf("the header %x gives %v; the reference takes it: %t", raw, err, ok)
		return ok
	}
	if ok && (header.identity != ObservedBlockIdentity{Number: uint64(want.Number), Hash: grandpaParityHash(t, raw)} ||
		header.parent != fmt.Sprintf("%#x", want.ParentHash[:]) || header.stateRoot != fmt.Sprintf("%#x", want.StateRoot[:]) ||
		!slices.EqualFunc(header.digests, digests, func(a nativeFinalityDigest, b nativeFinalityDigest) bool {
			return a.kind == b.kind && a.engine == b.engine && bytes.Equal(a.payload, b.payload)
		})) {
		t.Errorf("the header %x is %+v, the reference gives %+v", raw, header, want)
	}
	return ok
}

// Headers at each number size and random ones, whole, cut, extended and
// changed, with digests of every kind.
func TestGrandpaParityHeaders(t *testing.T) {
	rng := newGrandpaParityRand(t)
	numbers := []uint32{0, 1, 63, 64, 16383, 16384, 1<<30 - 1, 1 << 30, ^uint32(0)}
	for range 150 {
		numbers = append(numbers, rng.Uint32()>>rng.IntN(32))
	}
	for i, number := range numbers {
		header := grandpaParityHeader(rng, types.Hash(grandpaParityBytes(rng, 32)), number)
		raw := grandpaParityEncode(t, header)
		if !checkGrandpaHeaderParity(t, raw) {
			t.Fatalf("the reference does not take its own header %x", raw)
		}
		checkGrandpaHeaderParity(t, append(slices.Clone(raw), 0))
		for range 40 {
			changed := slices.Clone(raw)
			// mostly past the parent hash, where every byte but the roots counts
			changed[rng.IntN(len(changed)-32)+32] ^= 1 << rng.IntN(8)
			checkGrandpaHeaderParity(t, changed)
		}
		if i < 12 {
			for end := range raw {
				if end != 0 && checkGrandpaHeaderParity(t, raw[:end]) {
					t.Errorf("a header cut at %d of %d bytes is taken", end, len(raw))
				}
			}
		}
		// a runtime update log, kind 8 with no payload, which the reference
		// does not know: the header's own bytes hash the same
		updated := header
		updated.Digest = types.Digest{}
		withLog := append(slices.Clone(grandpaParityEncode(t, updated)), 8)
		withLog[len(withLog)-2] = 4
		budget := nativeFinalityBudget{remaining: MaximumReceiptFinalityBytes}
		decoded, err := budget.header("0x" + hex.EncodeToString(withLog))
		if err != nil || len(decoded.digests) != 1 || decoded.digests[0].kind != 8 || decoded.identity.Hash != grandpaParityHash(t, withLog) {
			t.Errorf("a header with a runtime update log is %+v, %v", decoded, err)
		}
	}
	// every kind byte of one digest
	base := grandpaParityEncode(t, types.Header{Digest: types.Digest{{IsConsensus: true, AsConsensus: types.Consensus{Bytes: types.Bytes{1, 2, 3}}}}})
	at := len(base) - 1 - 4 - 1 - 3
	for kind := range 256 {
		changed := slices.Clone(base)
		changed[at] = byte(kind)
		if kind != 8 {
			checkGrandpaHeaderParity(t, changed)
		}
	}
}

// A scheduled change as sp-consensus-grandpa encodes it: the log's index, the
// next authorities, the delay.
type grandpaParityChange struct {
	Index       types.U8
	Authorities []grandpaParityAuthority
	Delay       types.U32
}

type grandpaParityAuthority struct {
	Key    types.Bytes32
	Weight types.U64
}

// The scheduled-change log of a header, decoded by the reference codec: whole,
// changed, and with the sets and delays the profile refuses.
func TestGrandpaParityScheduledChange(t *testing.T) {
	rng := newGrandpaParityRand(t)
	check := func(number uint32, payload []byte) bool {
		t.Helper()
		header := &nativeFinalityHeader{
			identity: ObservedBlockIdentity{Number: uint64(number)},
			digests:  []nativeFinalityDigest{{kind: 4, engine: "FRNK", payload: payload}},
		}
		change, err := header.scheduledChange()
		var want grandpaParityChange
		count, ok := grandpaParityDecode(t, payload, &want)
		ok = ok && count == len(payload) && want.Index == 1 && 0 < len(want.Authorities) && len(want.Authorities) <= 1024 &&
			uint64(number)+uint64(want.Delay) <= 1<<32-1
		total := new(big.Int)
		keys := map[types.Bytes32]bool{}
		for _, authority := range want.Authorities {
			total.Add(total, new(big.Int).SetUint64(uint64(authority.Weight)))
			ok = ok && authority.Weight != 0 && !keys[authority.Key]
			keys[authority.Key] = true
		}
		ok = ok && total.IsUint64()
		if (err == nil) != ok {
			t.Errorf("the change %x at %d gives %v; the reference takes it: %t", payload, number, err, ok)
			return ok
		}
		if ok {
			same := change.ScheduledAt == uint64(number) && change.EnactmentNumber == uint64(number)+uint64(want.Delay) && len(change.Authorities) == len(want.Authorities)
			for i := range want.Authorities {
				same = same && change.Authorities[i] == GrandpaAuthority{PublicKey: fmt.Sprintf("%#x", want.Authorities[i].Key[:]), Weight: uint64(want.Authorities[i].Weight)}
			}
			if !same {
				t.Errorf("the change %x is %+v, the reference gives %+v", payload, change, want)
			}
		}
		return ok
	}
	taken := 0
	for range 400 {
		change := grandpaParityChange{Index: 1, Delay: types.U32(rng.Uint32() >> rng.IntN(32))}
		for range rng.IntN(6) {
			change.Authorities = append(change.Authorities, grandpaParityAuthority{Key: types.Bytes32(grandpaParityBytes(rng, 32)), Weight: types.U64(rng.Uint64() >> rng.IntN(64))})
		}
		if 1 < len(change.Authorities) && rng.IntN(8) == 0 {
			change.Authorities[0].Key = change.Authorities[1].Key
		}
		number := rng.Uint32() >> rng.IntN(32)
		payload := grandpaParityEncode(t, change)
		if check(number, payload) {
			taken += 1
		}
		check(number, append(slices.Clone(payload), 0))
		check(number, payload[:rng.IntN(len(payload))])
		for range 8 {
			changed := slices.Clone(payload)
			changed[rng.IntN(len(changed))] ^= 1 << rng.IntN(8)
			check(number, changed)
		}
	}
	if taken == 0 || taken == 400 {
		t.Errorf("%d of 400 changes were taken", taken)
	}
	// heights and delays at u32's end: an enactment past it is refused
	change := grandpaParityChange{Index: 1, Authorities: []grandpaParityAuthority{{Key: types.Bytes32(grandpaParityBytes(rng, 32)), Weight: 1}}}
	largest := uint64(^uint32(0))
	for _, number := range []uint64{0, 1, 1 << 31, largest - 1, largest} {
		for _, delay := range []uint64{0, 1, largest - number, largest - number + 1, largest} {
			if largest < delay {
				continue
			}
			change.Delay = types.U32(delay)
			if check(uint32(number), grandpaParityEncode(t, change)) != (number+delay <= largest) {
				t.Errorf("a change at %d with a delay of %d is misjudged", number, delay)
			}
		}
	}
	// the largest set, and one more
	for _, size := range []int{1024, 1025} {
		change := grandpaParityChange{Index: 1}
		for range size {
			change.Authorities = append(change.Authorities, grandpaParityAuthority{Key: types.Bytes32(grandpaParityBytes(rng, 32)), Weight: 1})
		}
		if check(0, grandpaParityEncode(t, change)) != (size == 1024) {
			t.Errorf("a set of %d authorities is misjudged", size)
		}
	}
}

// A full justification as sc-consensus-grandpa encodes it: the round, the
// commit's target and signed precommits, and the votes' ancestry.
type grandpaParityJustification struct {
	Round    types.U64
	Target   grandpaParityBlock
	Votes    []grandpaParityVote
	Ancestry []types.Header
}

type grandpaParityBlock struct {
	Hash   types.Hash
	Number types.U32
}

type grandpaParityVote struct {
	Target    grandpaParityBlock
	Signature types.Bytes64
	Key       types.Bytes32
}

// The bytes a vote signs: a precommit (finality-grandpa's Message index 1) in
// a round and a set.
type grandpaParityPayload struct {
	Kind   types.U8
	Target grandpaParityBlock
	Round  types.U64
	SetId  types.U64
}

// The precommit quorum of total: the least weight above two thirds of it.
func grandpaParityThreshold(total *big.Int) *big.Int {
	twice := new(big.Int).Mul(total, big.NewInt(2))
	return twice.Add(twice.Quo(twice, big.NewInt(3)), big.NewInt(1))
}

// The result the definition of a commit gives raw, over the reference codec,
// signatures and arithmetic, or false when it is no valid certificate for
// target under this profile: known voters that vote once, every signature
// valid, every vote at target or below it through the ancestry, all of the
// ancestry needed, target the deepest block with a quorum, and nothing past a
// pending change or in the ancestry that signals one.
func grandpaParityVerify(t testing.TB, raw []byte, target grandpaParityBlock, setId uint64, authorities []GrandpaAuthority, pending *GrandpaScheduledChange) (GrandpaCertificateResult, bool) {
	t.Helper()
	refused := GrandpaCertificateResult{}
	var justification grandpaParityJustification
	if count, ok := grandpaParityDecode(t, raw, &justification); !ok || count != len(raw) || justification.Target != target || len(justification.Votes) == 0 {
		return refused, false
	}
	weights := map[types.Bytes32]*big.Int{}
	total := new(big.Int)
	for _, authority := range authorities {
		key, err := codec.HexDecodeString(authority.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		weight := new(big.Int).SetUint64(authority.Weight)
		if weight.Sign() == 0 || weights[types.Bytes32(key)] != nil {
			return refused, false
		}
		weights[types.Bytes32(key)] = weight
		total.Add(total, weight)
	}
	if !total.IsUint64() || total.Sign() == 0 {
		return refused, false
	}
	past := func(number uint64) bool { return pending != nil && pending.EnactmentNumber < number }

	parents := map[grandpaParityBlock]grandpaParityBlock{}
	for _, header := range justification.Ancestry {
		blockHash, err := codec.HexDecodeString(grandpaParityHash(t, grandpaParityEncode(t, header)))
		if err != nil {
			t.Fatal(err)
		}
		block := grandpaParityBlock{Hash: types.Hash(blockHash), Number: types.U32(header.Number)}
		if _, repeated := parents[block]; repeated || block.Number <= target.Number || past(uint64(block.Number)) {
			return refused, false
		}
		parents[block] = grandpaParityBlock{Hash: header.ParentHash, Number: block.Number - 1}
		for _, item := range header.Digest {
			digest, known := grandpaParityDigest(item)
			if !known || digest.engine == "FRNK" {
				return refused, false
			}
		}
	}

	// each block's weight is that of the votes at it or below it
	blockWeights := map[grandpaParityBlock]*big.Int{target: new(big.Int)}
	for _, vote := range justification.Votes {
		weight := weights[vote.Key]
		if weight == nil || past(uint64(vote.Target.Number)) {
			return refused, false
		}
		// a second vote finds none
		delete(weights, vote.Key)
		payload := grandpaParityEncode(t, grandpaParityPayload{Kind: 1, Target: vote.Target, Round: justification.Round, SetId: types.U64(setId)})
		if !voied25519.VerifyWithOptions(vote.Key[:], payload, vote.Signature[:], &voied25519.Options{Verify: voied25519.VerifyOptionsStdLib}) {
			return refused, false
		}
		block := vote.Target
		for block != target {
			if blockWeights[block] == nil {
				blockWeights[block] = new(big.Int)
			}
			blockWeights[block].Add(blockWeights[block], weight)
			parent, ok := parents[block]
			if !ok {
				return refused, false
			}
			block = parent
		}
		blockWeights[target].Add(blockWeights[target], weight)
	}
	threshold := grandpaParityThreshold(total)
	for block, weight := range blockWeights {
		// the target has a quorum and no block below it does
		if (0 <= weight.Cmp(threshold)) != (block == target) {
			return refused, false
		}
	}
	// the target, and each ancestry header on some vote's path
	if len(blockWeights) != 1+len(parents) {
		return refused, false
	}
	return GrandpaCertificateResult{
		Target: ObservedBlockIdentity{Number: uint64(target.Number), Hash: fmt.Sprintf("%#x", target.Hash[:])},
		SetId:  setId, Round: uint64(justification.Round), SignerCount: len(justification.Votes),
		SignedWeight: blockWeights[target].Uint64(), TotalWeight: total.Uint64(), RequiredWeight: threshold.Uint64(),
	}, true
}

// Compares the production decoding and verification of raw with the reference.
func checkGrandpaParity(t testing.TB, raw []byte, target grandpaParityBlock, setId uint64, authorities []GrandpaAuthority, pending *GrandpaScheduledChange) bool {
	t.Helper()
	want, ok := grandpaParityVerify(t, raw, target, setId, authorities, pending)
	budget := nativeFinalityBudget{remaining: MaximumReceiptFinalityBytes}
	justification, err := budget.justification("0x" + hex.EncodeToString(raw))
	result := GrandpaCertificateResult{}
	if err == nil {
		header := &nativeFinalityHeader{identity: ObservedBlockIdentity{Number: uint64(target.Number), Hash: fmt.Sprintf("%#x", target.Hash[:])}}
		result, err = verifyGrandpaCertificate(context.Background(), justification, header, setId, authorities, pending)
	}
	if (err == nil) != ok || result != want {
		t.Errorf("the certificate %x for %+v in set %d of %+v gives %+v, %v; the reference gives %+v, %t", raw, target, setId, authorities, result, err, want, ok)
	}
	return ok
}

// One generated commit: a tree of headers below a target, and votes on it.
type grandpaParityCommit struct {
	target        grandpaParityBlock
	setId         uint64
	keys          []ed25519.PrivateKey
	authorities   []GrandpaAuthority
	justification grandpaParityJustification
}

func (self *grandpaParityCommit) sign(t testing.TB, voter int, block grandpaParityBlock) grandpaParityVote {
	t.Helper()
	payload := grandpaParityEncode(t, grandpaParityPayload{Kind: 1, Target: block, Round: self.justification.Round, SetId: types.U64(self.setId)})
	return grandpaParityVote{
		Target:    block,
		Signature: types.Bytes64(ed25519.Sign(self.keys[voter], payload)),
		Key:       types.Bytes32(self.keys[voter].Public().(ed25519.PublicKey)),
	}
}

func newGrandpaParityCommit(t testing.TB, rng *rand.Rand) *grandpaParityCommit {
	t.Helper()
	commit := &grandpaParityCommit{
		target: grandpaParityBlock{Hash: types.Hash(grandpaParityBytes(rng, 32)), Number: types.U32(rng.Uint32N(1 << 31))},
		setId:  rng.Uint64() >> rng.IntN(64),
	}
	commit.justification.Round = types.U64(rng.Uint64() >> rng.IntN(64))
	commit.justification.Target = commit.target
	for range 1 + rng.IntN(9) {
		key := ed25519.NewKeyFromSeed(grandpaParityBytes(rng, 32))
		commit.keys = append(commit.keys, key)
		weight := uint64(1)
		switch rng.IntN(4) {
		case 0:
			weight = 1 + rng.Uint64N(5)
		case 1:
			// nine of these stay within u64
			weight = 1 + rng.Uint64N(1<<60)
		}
		commit.authorities = append(commit.authorities, GrandpaAuthority{PublicKey: fmt.Sprintf("%#x", []byte(key.Public().(ed25519.PublicKey))), Weight: weight})
	}

	// a tree of up to six headers below the target
	blocks := []grandpaParityBlock{commit.target}
	headers := map[grandpaParityBlock]types.Header{}
	for range rng.IntN(7) {
		parent := blocks[rng.IntN(len(blocks))]
		header := grandpaParityHeader(rng, parent.Hash, uint32(parent.Number)+1)
		blockHash, err := codec.HexDecodeString(grandpaParityHash(t, grandpaParityEncode(t, header)))
		if err != nil {
			t.Fatal(err)
		}
		block := grandpaParityBlock{Hash: types.Hash(blockHash), Number: parent.Number + 1}
		blocks = append(blocks, block)
		headers[block] = header
	}
	// most voters vote, half of them for the target
	needed := map[types.Hash]bool{}
	for voter := range commit.keys {
		if rng.IntN(6) == 0 {
			continue
		}
		block := commit.target
		if rng.IntN(2) == 0 {
			block = blocks[rng.IntN(len(blocks))]
		}
		commit.justification.Votes = append(commit.justification.Votes, commit.sign(t, voter, block))
		for block != commit.target {
			needed[block.Hash] = true
			block = grandpaParityBlock{Hash: headers[block].ParentHash, Number: block.Number - 1}
		}
	}
	for _, block := range blocks[1:] {
		if needed[block.Hash] {
			commit.justification.Ancestry = append(commit.justification.Ancestry, headers[block])
		}
	}
	return commit
}

// Random commits over random trees, weights and sets, whole, and then with
// each field of a vote, the ancestry, the authorities, the set, the round and
// the bytes changed, and under a pending change at each height around it.
func TestGrandpaParityCertificates(t *testing.T) {
	rng := newGrandpaParityRand(t)
	taken, refused := 0, 0
	check := func(commit *grandpaParityCommit, raw []byte, pending *GrandpaScheduledChange) bool {
		t.Helper()
		ok := checkGrandpaParity(t, raw, commit.target, commit.setId, commit.authorities, pending)
		if ok {
			taken += 1
		} else {
			refused += 1
		}
		return ok
	}
	for range 80 {
		commit := newGrandpaParityCommit(t, rng)
		raw := grandpaParityEncode(t, commit.justification)
		valid := check(commit, raw, nil)
		for offset := range uint64(4) {
			check(commit, raw, &GrandpaScheduledChange{EnactmentNumber: uint64(commit.target.Number) + offset - 1})
		}

		for range 6 {
			changed := slices.Clone(raw)
			changed[rng.IntN(len(changed))] ^= 1 << rng.IntN(8)
			if check(commit, changed, nil) {
				t.Errorf("a changed certificate %x is taken", changed)
			}
		}
		check(commit, raw[:rng.IntN(len(raw))+1], nil)
		check(commit, append(slices.Clone(raw), 0), nil)

		other := *commit
		other.setId += 1
		if valid && check(&other, raw, nil) {
			t.Error("a certificate of another set is taken")
		}
		other = *commit
		other.target.Number += 1
		check(&other, raw, nil)
		other = *commit
		other.authorities = commit.authorities[1:]
		check(&other, raw, nil)
		other.authorities = append(slices.Clone(commit.authorities), commit.authorities[0])
		check(&other, raw, nil)
		other.authorities = slices.Clone(commit.authorities)
		other.authorities[0].Weight = []uint64{0, 1, ^uint64(0), other.authorities[0].Weight * 3}[rng.IntN(4)]
		check(&other, raw, nil)

		if len(commit.justification.Votes) == 0 {
			continue
		}
		at := rng.IntN(len(commit.justification.Votes))
		for _, change := range []func(justification *grandpaParityJustification){
			// one voter twice, with its vote and with another
			func(justification *grandpaParityJustification) {
				justification.Votes = append(justification.Votes, justification.Votes[at])
			},
			func(justification *grandpaParityJustification) {
				justification.Votes = append(justification.Votes, commit.sign(t, rng.IntN(len(commit.keys)), commit.target))
			},
			// a voter outside the set
			func(justification *grandpaParityJustification) {
				stranger := *commit
				stranger.keys = []ed25519.PrivateKey{ed25519.NewKeyFromSeed(grandpaParityBytes(rng, 32))}
				justification.Votes = append(justification.Votes, stranger.sign(t, 0, commit.target))
			},
			// a vote short, a header short, twice, and one no vote needs
			func(justification *grandpaParityJustification) {
				justification.Votes = slices.Delete(justification.Votes, at, at+1)
			},
			func(justification *grandpaParityJustification) {
				if 0 < len(justification.Ancestry) {
					justification.Ancestry = justification.Ancestry[1:]
				}
			},
			func(justification *grandpaParityJustification) {
				if 0 < len(justification.Ancestry) {
					justification.Ancestry = append(justification.Ancestry, justification.Ancestry[0])
				}
			},
			func(justification *grandpaParityJustification) {
				justification.Ancestry = append(justification.Ancestry, grandpaParityHeader(rng, commit.target.Hash, uint32(commit.target.Number)+1))
			},
			// the ancestry in another order
			func(justification *grandpaParityJustification) {
				slices.Reverse(justification.Ancestry)
			},
			// a vote for a height its hash does not have, and above the target
			func(justification *grandpaParityJustification) {
				block := commit.target
				block.Number += 1
				justification.Votes[at] = commit.sign(t, 0, block)
			},
			func(justification *grandpaParityJustification) {
				block := commit.target
				block.Number -= min(1, block.Number)
				justification.Votes[at] = commit.sign(t, 0, block)
			},
			// a signature of another message kind, with the vote's own key
			func(justification *grandpaParityJustification) {
				vote := &justification.Votes[at]
				for _, key := range commit.keys {
					if types.Bytes32(key.Public().(ed25519.PublicKey)) == vote.Key {
						payload := grandpaParityEncode(t, grandpaParityPayload{Kind: 0, Target: vote.Target, Round: justification.Round, SetId: types.U64(commit.setId)})
						vote.Signature = types.Bytes64(ed25519.Sign(key, payload))
					}
				}
			},
			func(justification *grandpaParityJustification) { justification.Round += 1 },
			func(justification *grandpaParityJustification) { justification.Target.Number += 1 },
			func(justification *grandpaParityJustification) { justification.Votes = nil },
		} {
			justification := commit.justification
			justification.Votes = slices.Clone(justification.Votes)
			justification.Ancestry = slices.Clone(justification.Ancestry)
			change(&justification)
			check(commit, grandpaParityEncode(t, justification), nil)
		}
		if t.Failed() {
			return
		}
	}
	t.Logf("%d certificates taken, %d refused", taken, refused)
	if taken < 50 || refused < 50 {
		t.Errorf("%d certificates were taken and %d refused", taken, refused)
	}
}

// A vote on a descendant whose header signals an authority change: the
// descendant is not finalized, so neither side takes the certificate.
func TestGrandpaParityAncestrySignal(t *testing.T) {
	rng := newGrandpaParityRand(t)
	for _, engine := range []string{"FRNK", "frnk", "aura"} {
		commit := newGrandpaParityCommit(t, rng)
		for len(commit.keys) != 4 {
			commit = newGrandpaParityCommit(t, rng)
		}
		for i := range commit.authorities {
			commit.authorities[i].Weight = 1
		}
		payload := grandpaParityEncode(t, grandpaParityChange{Index: 1, Authorities: []grandpaParityAuthority{{Weight: 1}}})
		id := types.ConsensusEngineID(uint32(engine[0]) | uint32(engine[1])<<8 | uint32(engine[2])<<16 | uint32(engine[3])<<24)
		header := types.Header{ParentHash: commit.target.Hash, Number: types.BlockNumber(commit.target.Number + 1), Digest: types.Digest{{IsConsensus: true, AsConsensus: types.Consensus{ConsensusEngineID: id, Bytes: payload}}}}
		blockHash, err := codec.HexDecodeString(grandpaParityHash(t, grandpaParityEncode(t, header)))
		if err != nil {
			t.Fatal(err)
		}
		child := grandpaParityBlock{Hash: types.Hash(blockHash), Number: commit.target.Number + 1}
		commit.justification.Ancestry = []types.Header{header}
		commit.justification.Votes = []grandpaParityVote{commit.sign(t, 0, commit.target), commit.sign(t, 1, commit.target), commit.sign(t, 2, child)}
		if checkGrandpaParity(t, grandpaParityEncode(t, commit.justification), commit.target, commit.setId, commit.authorities, nil) != (engine != "FRNK") {
			t.Errorf("an ancestry with a %s log is misjudged", engine)
		}
	}
}

// The quorum of every total to 3000 and around the largest, through real
// certificates: one unit short of it is refused.
func TestGrandpaParityQuorum(t *testing.T) {
	rng := newGrandpaParityRand(t)
	totals := []uint64{^uint64(0), ^uint64(0) - 1, ^uint64(0) - 2, 1 << 63, 1<<63 - 1, (^uint64(0) / 3) * 2}
	for total := uint64(2); total <= 3000; total += 1 + total/40 {
		totals = append(totals, total)
	}
	commit := newGrandpaParityCommit(t, rng)
	commit.keys = []ed25519.PrivateKey{ed25519.NewKeyFromSeed(grandpaParityBytes(rng, 32)), ed25519.NewKeyFromSeed(grandpaParityBytes(rng, 32))}
	commit.justification.Ancestry = nil
	commit.justification.Votes = []grandpaParityVote{commit.sign(t, 0, commit.target)}
	raw := grandpaParityEncode(t, commit.justification)
	for _, total := range totals {
		threshold := grandpaParityThreshold(new(big.Int).SetUint64(total)).Uint64()
		for _, signed := range []uint64{threshold - 1, threshold, threshold + 1} {
			if signed == 0 || total <= signed {
				continue
			}
			authorities := []GrandpaAuthority{}
			for i, weight := range []uint64{signed, total - signed} {
				authorities = append(authorities, GrandpaAuthority{PublicKey: fmt.Sprintf("%#x", []byte(commit.keys[i].Public().(ed25519.PublicKey))), Weight: weight})
			}
			if checkGrandpaParity(t, raw, commit.target, commit.setId, authorities, nil) != (threshold <= signed) {
				t.Errorf("%d of %d is misjudged, the quorum is %d", signed, total, threshold)
			}
		}
	}
}

// A vote whose R carries a torsion component: ZIP 215's cofactored equation,
// which Substrate's verifier uses, takes it, and crypto/ed25519's does not.
// The profile follows crypto/ed25519, so the production check refuses a
// certificate that needs such a vote (NATIVE-FINALITY.md): only an authority
// that signs on purpose can make one.
func TestGrandpaParityRefusesCofactoredVotes(t *testing.T) {
	rng := newGrandpaParityRand(t)
	commit := newGrandpaParityCommit(t, rng)
	commit.keys = commit.keys[:1]
	commit.authorities = commit.authorities[:1]
	commit.justification.Ancestry = nil
	commit.justification.Votes = []grandpaParityVote{commit.sign(t, 0, commit.target)}
	if !checkGrandpaParity(t, grandpaParityEncode(t, commit.justification), commit.target, commit.setId, commit.authorities, nil) {
		t.Fatal("the plain vote is refused")
	}

	fail := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	torsionBytes, err := hex.DecodeString("26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05")
	fail(err)
	torsion, err := new(edwards25519.Point).SetBytes(torsionBytes)
	fail(err)
	digest := sha512.Sum512(commit.keys[0].Seed())
	secret, err := new(edwards25519.Scalar).SetBytesWithClamping(digest[:32])
	fail(err)
	nonce, err := new(edwards25519.Scalar).SetUniformBytes(grandpaParityBytes(rng, 64))
	fail(err)
	r := new(edwards25519.Point).ScalarBaseMult(nonce)
	r.Add(r, torsion)
	payload := grandpaParityEncode(t, grandpaParityPayload{Kind: 1, Target: commit.target, Round: commit.justification.Round, SetId: types.U64(commit.setId)})
	vote := &commit.justification.Votes[0]
	challengeHash := sha512.Sum512(slices.Concat(r.Bytes(), vote.Key[:], payload))
	challenge, err := new(edwards25519.Scalar).SetUniformBytes(challengeHash[:])
	fail(err)
	s := new(edwards25519.Scalar).MultiplyAdd(challenge, secret, nonce)
	vote.Signature = types.Bytes64(slices.Concat(r.Bytes(), s.Bytes()))

	if !voied25519.VerifyWithOptions(vote.Key[:], payload, vote.Signature[:], &voied25519.Options{Verify: voied25519.VerifyOptionsZIP_215}) {
		t.Fatal("ZIP 215 refuses the vote")
	}
	if ed25519.Verify(vote.Key[:], payload, vote.Signature[:]) {
		t.Fatal("crypto/ed25519 takes the vote")
	}
	if checkGrandpaParity(t, grandpaParityEncode(t, commit.justification), commit.target, commit.setId, commit.authorities, nil) {
		t.Error("a cofactored vote is taken")
	}
}

// Canonical hex, the one spelling of a byte string the decoder takes.
func TestGrandpaParityHex(t *testing.T) {
	rng := newGrandpaParityRand(t)
	for size := range 40 {
		raw := grandpaParityBytes(rng, size)
		text := hex.EncodeToString(raw)
		for _, encoded := range []string{"0x" + text, text, "0X" + text, "0x" + strings.ToUpper(text), "0x" + text + "0", "0x" + text + "g0", " 0x" + text} {
			budget := nativeFinalityBudget{remaining: 1 << 20}
			decoded, err := budget.decode(encoded, 32)
			want, wantErr := codec.HexDecodeString(encoded)
			ok := wantErr == nil && 0 < len(want) && len(want) <= 32 && codec.HexEncodeToString(want) == encoded
			if (err == nil) != ok || (ok && !bytes.Equal(decoded, want)) {
				t.Errorf("%q decodes to %x, %v; the reference gives %x, %t", encoded, decoded, err, want, ok)
			}
		}
	}
}
