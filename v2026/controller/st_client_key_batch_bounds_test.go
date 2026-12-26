// The admission of a small observation batch's histories.
package controller

import (
	"bytes"
	"slices"
	"testing"

	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/startifact"
)

// One registration at each block.
func stClientKeyHistoryAtBlocksTest(evidenceBytes int, present bool, blocks ...uint64) []model.StClientKeyHistoryRecord {
	history := make([]model.StClientKeyHistoryRecord, len(blocks))
	for index, block := range blocks {
		history[index] = model.StClientKeyHistoryRecord{
			Registration:  startifact.ClientKeyRegistration{Present: present, EffectiveBoundary: protocol.ClientKeyEffectiveBoundary{Block: block, Hash: [32]byte{byte(block), byte(block >> 8), 1}}},
			EvidenceBytes: bytes.Repeat([]byte{'e'}, evidenceBytes),
		}
	}
	return history
}

func stClientKeyBlockRangeTest(first uint64, count int) []uint64 {
	blocks := make([]uint64, count)
	for index := range blocks {
		blocks[index] = first + uint64(index)
	}
	return blocks
}

func TestStClientKeyBatchBoundsAdmitTheCheapestHistories(t *testing.T) {
	const evidenceBytes = 2 * 1024
	decision := protocol.ClientKeyEffectiveBoundary{Block: 90000, Hash: [32]byte{9}}
	rest := stClientKeySmallBatchBoundaries - 1
	fair := make([][]model.StClientKeyHistoryRecord, protocol.ClientKeyObservationFallbackBatchClients)
	for index := range fair {
		fair[index] = stClientKeyHistoryAtBlocksTest(evidenceBytes, true, stClientKeyBlockRangeTest(uint64(1000*(index+1)), 3)...)
	}
	fits, crowded := stClientKeyKeyless{}, stClientKeyKeyless{crowded: true}
	tooLarge, noKey := stClientKeyKeyless{unservedReason: protocol.ClientKeyUnservedHistoryTooLarge}, stClientKeyKeyless{absenceReason: protocol.ClientKeyAbsenceNoCurrentKey}
	for _, test := range []struct {
		name      string
		histories [][]model.StClientKeyHistoryRecord
		maximum   uint64
		keyless   []stClientKeyKeyless
	}{
		{name: "a full batch of three registrations each", histories: fair, keyless: make([]stClientKeyKeyless, len(fair))},
		{name: "exactly every boundary", histories: [][]model.StClientKeyHistoryRecord{stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(1, rest)...)}, keyless: []stClientKeyKeyless{fits}},
		{name: "one boundary more, alone", histories: [][]model.StClientKeyHistoryRecord{stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(1, rest+1)...)}, keyless: []stClientKeyKeyless{tooLarge}},
		{name: "one boundary more, beside another client", histories: [][]model.StClientKeyHistoryRecord{stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(1, rest+1)...), stClientKeyHistoryAtBlocksTest(64, true, 5000)}, keyless: []stClientKeyKeyless{crowded, fits}},
		{name: "the last of them the decision's own", histories: [][]model.StClientKeyHistoryRecord{append(stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(1, rest)...), model.StClientKeyHistoryRecord{Registration: startifact.ClientKeyRegistration{Present: true, EffectiveBoundary: decision}})}, keyless: []stClientKeyKeyless{fits}},
		{name: "the longer history gives way, wherever it is", histories: [][]model.StClientKeyHistoryRecord{
			stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(1000, rest)...),
			stClientKeyHistoryAtBlocksTest(64, true, 1),
			stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(2000, 20)...),
		}, keyless: []stClientKeyKeyless{crowded, fits, fits}},
		{name: "shared boundaries are read once", histories: [][]model.StClientKeyHistoryRecord{
			stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(1, rest)...),
			stClientKeyHistoryAtBlocksTest(64, true, stClientKeyBlockRangeTest(1, rest)...),
		}, keyless: []stClientKeyKeyless{fits, fits}},
		{name: "many registrations in one block exceed the response share", histories: [][]model.StClientKeyHistoryRecord{
			stClientKeyHistoryAtBlocksTest(evidenceBytes, true, slices.Repeat([]uint64{5}, 200)...),
			stClientKeyHistoryAtBlocksTest(evidenceBytes, true, 5),
		}, keyless: []stClientKeyKeyless{crowded, fits}},
		{name: "a caller's smaller allowance", histories: [][]model.StClientKeyHistoryRecord{
			stClientKeyHistoryAtBlocksTest(evidenceBytes, true, 1, 2),
			stClientKeyHistoryAtBlocksTest(evidenceBytes, true, 1),
		}, maximum: 2*stClientKeyMemberStatementWireBytes + 4*1024, keyless: []stClientKeyKeyless{crowded, fits}},
		{name: "a withdrawn key has no current key", histories: [][]model.StClientKeyHistoryRecord{stClientKeyHistoryAtBlocksTest(64, false, stClientKeyBlockRangeTest(1, rest+1)...)}, keyless: []stClientKeyKeyless{noKey}},
		{name: "a member already without a history is left as it is", histories: [][]model.StClientKeyHistoryRecord{nil, stClientKeyHistoryAtBlocksTest(64, true, 1)}, keyless: []stClientKeyKeyless{noKey, fits}},
	} {
		t.Run(test.name, func(t *testing.T) {
			histories := slices.Clone(test.histories)
			keyless := make([]stClientKeyKeyless, len(histories))
			for index, history := range histories {
				if history == nil {
					keyless[index] = noKey
				}
			}
			maximum := test.maximum
			if maximum == 0 {
				maximum = stClientKeySmallBatchWireBytes
			}
			withholdStClientKeyHistories(decision, histories, keyless, maximum)
			if !slices.Equal(keyless, test.keyless) {
				t.Fatalf("results = %+v, want %+v", keyless, test.keyless)
			}
			for index, history := range histories {
				if keyless[index].is() == (len(history) != 0) || len(history) != 0 && len(history) != len(test.histories[index]) {
					t.Fatalf("member %d has %d of its %d registrations with result %+v", index, len(history), len(test.histories[index]), keyless[index])
				}
			}
			if stClientKeyHistoriesWireBytes(histories) > maximum {
				t.Fatal("the admitted histories exceed the response share")
			}
		})
	}
	// every small batch of the largest census fits the validator's allowance
	if batches := uint64(protocol.MaxClientKeyObservationBatchClients / protocol.ClientKeyObservationFallbackBatchClients); batches*stClientKeySmallBatchWireBytes > protocol.MaxClientKeyObservationBatchResponseBytes {
		t.Fatal("the small batches of a full census exceed its response allowance")
	}
}

// Superseded is signed only over a later block. The decision's own block under
// another hash or epoch names another chain, which is a failure and never a
// signed statement about the client.
func TestStClientKeySupersededNeedsALaterBlock(t *testing.T) {
	decision := protocol.ClientKeyEffectiveBoundary{Epoch: 7, Block: 700, Hash: [32]byte{7}}
	for _, test := range []struct {
		name    string
		head    protocol.ClientKeyEffectiveBoundary
		follows bool
	}{
		{"an earlier block", protocol.ClientKeyEffectiveBoundary{Epoch: 6, Block: 699, Hash: [32]byte{6}}, false},
		{"the decision", decision, false},
		{"the decision's block under another hash", protocol.ClientKeyEffectiveBoundary{Epoch: 7, Block: 700, Hash: [32]byte{8}}, false},
		{"the decision's block under another epoch", protocol.ClientKeyEffectiveBoundary{Epoch: 8, Block: 700, Hash: [32]byte{7}}, false},
		{"a later block", protocol.ClientKeyEffectiveBoundary{Epoch: 7, Block: 701, Hash: [32]byte{9}}, true},
	} {
		history := []model.StClientKeyHistoryRecord{{}, {}}
		history[0].Registration.EffectiveBoundary = protocol.ClientKeyEffectiveBoundary{Epoch: 1, Block: 1, Hash: [32]byte{1}}
		history[1].Registration.EffectiveBoundary = test.head
		if follows := stClientKeyHistoryFollows(history, decision); follows != test.follows {
			t.Errorf("%s: follows %v, want %v", test.name, follows, test.follows)
		}
	}
}
