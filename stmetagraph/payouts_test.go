package stmetagraph

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"testing"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/centrifuge/go-substrate-rpc-client/v4/types/codec"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// A chain whose subnet pays every tempo blocks: the state at a block holds the
// newest payout at or below it. Values are synthetic.
type payoutChain struct {
	*testChain
	netuid uint16
	tempo  uint64
	// a block that pays, and the index it pays
	block uint64
	index uint64
	// what the payout of an index holds, by item and arguments
	at map[uint64]map[string][]byte
	// blocks below this have no state
	pruned uint64
	// the storage calls of each request
	requests []int
}

var testPool, testOther = [32]byte{0x51}, [32]byte{0x52}

func newPayoutChain(t *testing.T) *payoutChain {
	chain := &payoutChain{testChain: newTestChain(t), netuid: 25, tempo: 360, block: 6_000_180, index: 9_000, at: map[uint64]map[string][]byte{}}
	chain.set("Tempo", types.U16(360), le16(25))
	return chain
}

func (self *payoutChain) setAt(index uint64, name string, value any, args ...[]byte) {
	self.t.Helper()
	encoded, err := codec.Encode(value)
	if err != nil {
		self.t.Fatal(err)
	}
	if self.at[index] == nil {
		self.at[index] = map[string][]byte{}
	}
	self.at[index][self.key(name, args...)] = encoded
}

// pay sets what the payout of an index holds: the pool's incentive on uid, and
// the UID's hotkey.
func (self *payoutChain) pay(index uint64, uid uint16, value uint16) {
	incentive := make([]types.U16, 8)
	incentive[uid] = types.U16(value)
	self.setAt(index, "Incentive", incentive, le16(self.netuid))
	self.setAt(index, "Uids", types.U16(uid), le16(self.netuid), testPool[:])
}

func (self *payoutChain) answer(method string, args []any) (any, error) {
	if method != "state_getStorage" {
		return self.testChain.answer(method, args)
	}
	hash := common.HexToHash(args[1].(string))
	number := new(big.Int).SetBytes(hash[24:]).Uint64() - 1
	if number < self.pruned {
		return nil, fmt.Errorf("state already discarded for block %d", number)
	}
	index := self.index
	if self.block <= number {
		index += (number - self.block) / self.tempo
	} else {
		index -= (self.block - number + self.tempo - 1) / self.tempo
	}
	key := args[0].(string)
	if key == self.key("SubnetEpochIndex", le16(self.netuid)) {
		encoded, err := codec.Encode(types.U64(index))
		return hexutil.Encode(encoded), err
	}
	value, ok := self.at[index][key]
	if !ok {
		value, ok = self.storage[key]
	}
	if !ok {
		return nil, nil
	}
	return hexutil.Encode(value), nil
}

func (self *payoutChain) BatchCallContext(ctx context.Context, batch []rpc.BatchElem) error {
	if batch[0].Method == "state_getStorage" {
		self.requests = append(self.requests, len(batch))
	}
	return answerBatch(batch, self.answer)
}

// Every payout after start up to end, once and in order, with the UID the hotkey
// held at each: it moves in the middle, and later holds none.
func TestReadPayoutsReadsEachOnce(t *testing.T) {
	chain := newPayoutChain(t)
	// the payouts of blocks 6,000,180, 6,000,540, ... in blocks 6,000,000 to 6,001,800
	for i := range uint64(5) {
		chain.pay(9_000+i, uint16(2+i/2), uint16(100+i))
	}
	delete(chain.at[9_004], chain.key("Uids", le16(25), testPool[:]))
	payouts, used, err := NewReader().ReadPayouts(t.Context(), chain, testGenesis, 25, 6_000_000, 6_001_800, [][32]byte{testPool, testOther}, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(payouts) != 5 || used <= 0 || 100_000 < used {
		t.Fatalf("%d payouts in %d bytes", len(payouts), used)
	}
	for i, payout := range payouts {
		uid, held := payout.Uids[testPool]
		if payout.SubnetEpochIndex != 9_000+uint64(i) || payout.Block != 6_000_360+360*uint64(i) || len(payout.Incentive) != 8 {
			t.Errorf("payout %d: %+v", i, payout)
		}
		if held != (i < 4) || held && (uid != uint16(2+i/2) || payout.Incentive[uid] != uint16(100+i)) {
			t.Errorf("payout %d: the hotkey holds %d, %t: %+v", i, uid, held, payout)
		}
		if _, ok := payout.Uids[testOther]; ok {
			t.Errorf("payout %d: a hotkey without a UID holds one", i)
		}
	}
	// ranges that meet at a block share no payout and lose none
	first, _, err := NewReader().ReadPayouts(t.Context(), chain, testGenesis, 25, 6_000_000, 6_000_540, nil, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := NewReader().ReadPayouts(t.Context(), chain, testGenesis, 25, 6_000_540, 6_001_800, nil, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	indexes := []uint64{}
	for _, payout := range slices.Concat(first, second) {
		indexes = append(indexes, payout.SubnetEpochIndex)
	}
	if !slices.Equal(indexes, []uint64{9_000, 9_001, 9_002, 9_003, 9_004}) {
		t.Errorf("%v", indexes)
	}
}

// The payouts share their requests, up to MaxBatchCalls storage calls in each, and
// read the same as one call at a time.
func TestReadPayoutsFillsEachRequest(t *testing.T) {
	read := func(maxBatchCalls int) ([]Payout, []int) {
		t.Helper()
		chain := newPayoutChain(t)
		for i := range uint64(20) {
			chain.pay(9_000+i, uint16(i%8), uint16(100+i))
		}
		reader := NewReader()
		reader.MaxBatchCalls = maxBatchCalls
		payouts, _, err := reader.ReadPayouts(t.Context(), chain, testGenesis, 25, 6_000_000, 6_007_200, [][32]byte{testPool, testOther}, 100_000)
		if err != nil {
			t.Fatal(err)
		}
		return payouts, chain.requests
	}
	// 2 calls at each end of the range, then 4 for each of the 20 payouts: a request
	// of 50 ends inside a payout
	filled, requests := read(50)
	if !slices.Equal(requests, []int{2, 2, 50, 30}) {
		t.Errorf("storage calls by request: %v", requests)
	}
	single, _ := read(1)
	if len(filled) != 20 || !reflect.DeepEqual(filled, single) {
		t.Errorf("filled\n  %+v\none by one\n  %+v", filled, single)
	}
	for i, payout := range filled {
		if uid := payout.Uids[testPool]; uid != uint16(i%8) || payout.Incentive[uid] != uint16(100+i) {
			t.Errorf("payout %d: %+v", i, payout)
		}
	}
}

// A range that can't be counted exactly is refused with its reason.
func TestReadPayoutsRefusesWhatItCannotCount(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(*payoutChain)
		start  uint64
		end    uint64
		budget int
		reason string
	}{
		{"past the finalized head", func(chain *payoutChain) {}, 6_000_000, 7_000_001, 100_000, ReasonFinalizedHead},
		{"an empty range", func(chain *payoutChain) {}, 6_000_000, 6_000_000, 100_000, ReasonFinalizedHead},
		{"no payout inside", func(chain *payoutChain) {}, 6_000_000, 6_000_100, 100_000, ReasonVectorsInconsistent},
		{"another chain", func(chain *payoutChain) { chain.genesis = common.Hash{9} }, 6_000_000, 6_001_800, 100_000, ReasonChainIdentity},
		{"state that is gone", func(chain *payoutChain) { chain.pruned = 6_001_000 }, 6_000_000, 6_001_800, 100_000, ReasonRpc},
		{"payouts that come faster than the tempo", func(chain *payoutChain) { chain.tempo = 300 }, 6_000_000, 6_001_800, 100_000, ReasonVectorsInconsistent},
		{"payouts that come slower than the tempo", func(chain *payoutChain) { chain.tempo = 400 }, 6_000_000, 6_003_600, 100_000, ReasonVectorsInconsistent},
		{"no tempo", func(chain *payoutChain) { chain.set("Tempo", types.U16(0), le16(25)) }, 6_000_000, 6_001_800, 100_000, ReasonVectorsInconsistent},
		{"a hotkey's UID without an incentive", func(chain *payoutChain) { chain.setAt(9_002, "Uids", types.U16(8), le16(25), testPool[:]) }, 6_000_000, 6_001_800, 100_000, ReasonVectorsInconsistent},
		{"over the budget", func(chain *payoutChain) {}, 6_000_000, 6_001_800, 1_000, ReasonBudget},
	} {
		chain := newPayoutChain(t)
		for i := range uint64(20) {
			chain.pay(8_995+i, 2, 100)
		}
		c.change(chain)
		payouts, _, err := NewReader().ReadPayouts(t.Context(), chain, testGenesis, 25, c.start, c.end, [][32]byte{testPool}, c.budget)
		var readErr *ReadError
		if payouts != nil || !errors.As(err, &readErr) || readErr.Reason != c.reason {
			t.Errorf("%s: %d payouts, %v, want reason %s", c.name, len(payouts), err, c.reason)
		}
	}
}
