package stmetagraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/ethereum/go-ethereum/common"
)

// Payout is one payout of the subnet: the incentive the chain holds from the
// step that paid it until the next. Incentive is indexed by UID.
type Payout struct {
	// a block at which the chain holds it
	Block            uint64
	SubnetEpochIndex uint64
	Incentive        []uint16
	// the UID of each requested hotkey that holds one at Block
	Uids map[[32]byte]uint16
}

// ReadPayouts reads every payout of the blocks after start up to end, oldest
// first, from an endpoint that keeps their state, with the UIDs hotkeys held at
// each. SubnetEpochIndex advances once a payout, and a payout comes every Tempo
// blocks, so the state at end and every Tempo blocks before it holds one payout
// each. The read refuses a range where that does not hold rather than count a
// payout twice or miss one. It returns the response bytes it read, metadata
// excluded, which count against budget.
func (self *Reader) ReadPayouts(ctx context.Context, endpoint Rpc, genesis common.Hash, netuid uint16, start uint64, end uint64, hotkeys [][32]byte, budget int) ([]Payout, int, error) {
	s := &session{reader: self, rpc: endpoint, budget: budget}
	payouts, err := s.readPayouts(ctx, genesis, netuid, start, end, hotkeys)
	return payouts, s.used, err
}

func (self *session) readPayouts(ctx context.Context, genesis common.Hash, netuid uint16, start uint64, end uint64, hotkeys [][32]byte) ([]Payout, error) {
	head, err := self.readCheckpoint(ctx, genesis)
	if err != nil {
		return nil, err
	}
	if end <= start || head.Number < end {
		return nil, readError(ReasonFinalizedHead, fmt.Errorf("blocks %d to %d are not finalized at %d", start, end, head.Number))
	}
	bounds, err := self.checkpointsAt(ctx, start, end)
	if err != nil {
		return nil, err
	}
	first, _, err := self.payoutStep(ctx, bounds[0], netuid)
	if err != nil {
		return nil, err
	}
	last, tempo, err := self.payoutStep(ctx, bounds[1], netuid)
	if err != nil {
		return nil, err
	}
	if tempo == 0 || last <= first || (end-start-1)/tempo < last-first-1 {
		return nil, readError(ReasonVectorsInconsistent, fmt.Errorf("blocks %d to %d hold payouts %d to %d at a tempo of %d", start, end, first, last, tempo))
	}
	blocks := make([]uint64, last-first)
	for i := range blocks {
		blocks[i] = end - tempo*uint64(len(blocks)-1-i)
	}
	checkpoints, err := self.checkpointsAt(ctx, blocks...)
	if err != nil {
		return nil, err
	}
	// the payouts' reads fill each request: an epoch has many payouts, and a request
	// for each would take a distant endpoint's round trip as often
	reads, calls := make([]*payoutRead, len(checkpoints)), []*call{}
	for i, checkpoint := range checkpoints {
		if reads[i], err = self.payoutRead(ctx, checkpoint, netuid, hotkeys); err != nil {
			return nil, err
		}
		calls = append(calls, storageCalls(checkpoint.Hash, reads[i].reads)...)
	}
	if err := self.call(ctx, true, calls...); err != nil {
		return nil, err
	}
	payouts := make([]Payout, len(reads))
	for i, read := range reads {
		payout, err := read.decode()
		if err != nil {
			return nil, err
		}
		if payout.SubnetEpochIndex != first+1+uint64(i) {
			return nil, readError(ReasonVectorsInconsistent, fmt.Errorf("block %d holds payout %d, not %d", payout.Block, payout.SubnetEpochIndex, first+1+uint64(i)))
		}
		payouts[i] = *payout
	}
	return payouts, nil
}

// checkpointsAt reads the hash and the runtime of each block. Callers name
// blocks at or below a finalized head, whose hashes are canonical.
func (self *session) checkpointsAt(ctx context.Context, blocks ...uint64) ([]Checkpoint, error) {
	hashes, versions := make([]*call, len(blocks)), make([]*call, len(blocks))
	for i, block := range blocks {
		hashes[i] = &call{method: "chain_getBlockHash", args: []any{block}}
	}
	if err := self.call(ctx, true, hashes...); err != nil {
		return nil, err
	}
	checkpoints := make([]Checkpoint, len(blocks))
	for i, block := range blocks {
		var hash *common.Hash
		if json.Unmarshal(hashes[i].result, &hash) != nil || hash == nil || *hash == (common.Hash{}) {
			return nil, readError(ReasonFinalizedHead, fmt.Errorf("block %d has no hash", block))
		}
		checkpoints[i] = Checkpoint{Number: block, Hash: *hash}
		versions[i] = &call{method: "state_getRuntimeVersion", args: []any{hash.Hex()}}
	}
	if err := self.call(ctx, true, versions...); err != nil {
		return nil, err
	}
	for i := range checkpoints {
		var version *struct {
			SpecName    string `json:"specName"`
			SpecVersion uint32 `json:"specVersion"`
		}
		if json.Unmarshal(versions[i].result, &version) != nil || version == nil || version.SpecName == "" || version.SpecVersion == 0 {
			return nil, readError(ReasonFinalizedHead, fmt.Errorf("block %d's runtime version is invalid", checkpoints[i].Number))
		}
		checkpoints[i].SpecName, checkpoints[i].SpecVersion = version.SpecName, version.SpecVersion
	}
	return checkpoints, nil
}

// payoutStep reads the subnet's payout index and tempo at a block.
func (self *session) payoutStep(ctx context.Context, checkpoint Checkpoint, netuid uint16) (uint64, uint64, error) {
	runtime, err := self.runtime(ctx, checkpoint)
	if err != nil {
		return 0, 0, err
	}
	var index types.U64
	var tempo types.U16
	indexRead, err := runtime.read("SubnetEpochIndex", &index, littleEndian16(netuid))
	if err != nil {
		return 0, 0, err
	}
	tempoRead, err := runtime.read("Tempo", &tempo, littleEndian16(netuid))
	if err != nil {
		return 0, 0, err
	}
	if err := self.readStorage(ctx, runtime, checkpoint.Hash, indexRead, tempoRead); err != nil {
		return 0, 0, err
	}
	return uint64(index), uint64(tempo), nil
}

// payoutRead is the storage read of one payout.
type payoutRead struct {
	checkpoint Checkpoint
	runtime    *runtime
	hotkeys    [][32]byte
	index      types.U64
	incentive  []types.U16
	uids       []types.U16
	reads      []*storageRead
}

// payoutRead prepares the read of the payout the chain holds at a checkpoint.
func (self *session) payoutRead(ctx context.Context, checkpoint Checkpoint, netuid uint16, hotkeys [][32]byte) (*payoutRead, error) {
	runtime, err := self.runtime(ctx, checkpoint)
	if err != nil {
		return nil, err
	}
	if runtime.hotkeyRefusal != "" {
		return nil, readError(ReasonStorageShape, fmt.Errorf("runtime %s: %s", checkpoint.runtimeIdentity(), runtime.hotkeyRefusal))
	}
	payout := &payoutRead{checkpoint: checkpoint, runtime: runtime, hotkeys: hotkeys, uids: make([]types.U16, len(hotkeys))}
	netuidArg := littleEndian16(netuid)
	add := func(name string, value any, args ...[]byte) error {
		read, err := runtime.read(name, value, args...)
		payout.reads = append(payout.reads, read)
		return err
	}
	err = errors.Join(add("SubnetEpochIndex", &payout.index, netuidArg), add("Incentive", &payout.incentive, netuidArg))
	for i, hotkey := range hotkeys {
		err = errors.Join(err, add("Uids", &payout.uids[i], netuidArg, hotkey[:]))
	}
	if err != nil {
		return nil, err
	}
	return payout, nil
}

// decode is the payout, once the calls of its reads are answered.
func (self *payoutRead) decode() (*Payout, error) {
	if err := decodeStorage(self.runtime, self.reads); err != nil {
		return nil, err
	}
	payout := &Payout{Block: self.checkpoint.Number, SubnetEpochIndex: uint64(self.index), Incentive: make([]uint16, len(self.incentive)), Uids: map[[32]byte]uint16{}}
	for uid, value := range self.incentive {
		payout.Incentive[uid] = uint16(value)
	}
	for i, hotkey := range self.hotkeys {
		// an absent hotkey decodes to UID 0, which another holds
		if !self.reads[2+i].present {
			continue
		}
		if len(self.incentive) <= int(self.uids[i]) {
			return nil, readError(ReasonVectorsInconsistent, fmt.Errorf("block %d: %d incentives, but a hotkey holds UID %d", self.checkpoint.Number, len(self.incentive), self.uids[i]))
		}
		payout.Uids[hotkey] = uint16(self.uids[i])
	}
	return payout, nil
}
