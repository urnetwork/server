// What one small observation batch answers with when its members' histories do
// not all fit it.
//
// A history is never truncated, and every distinct registration boundary in it
// costs historical chain reads and every registration response bytes. A batch
// over its bounds is refused whole (413), and a validator then sends its
// census again in batches of protocol.ClientKeyObservationFallbackBatchClients.
// For a reader of every member form, such a small batch is not refused. It
// carries its members' histories from the cheapest up, and the ones that do not
// fit are crowded: the reader asks for each alone. Only a history that does not
// fit a batch of its own is too large, and it costs its own client alone
// (st_client_key_absence.go).
package controller

import (
	"cmp"
	"encoding/base64"
	"slices"

	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026/model"
)

const (
	// One authority read's boundaries when a small batch needs more than one
	// read, as the validator splits its own (sn
	// release_client_key_history_batch_authority_v2.go).
	stClientKeySmallBatchReadBoundaries = protocol.ClientKeyObservationFallbackBatchClients

	// A small batch's distinct boundaries, the decision included: four reads.
	// A full batch always has room for three registrations of every member.
	stClientKeySmallBatchBoundaries = 4 * stClientKeySmallBatchReadBoundaries

	// A small batch's share of the response allowance a validator spends over
	// its complete census, so that the batches of a full census always fit it.
	stClientKeySmallBatchWireBytes = uint64(protocol.MaxClientKeyObservationBatchResponseBytes * protocol.ClientKeyObservationFallbackBatchClients / protocol.MaxClientKeyObservationBatchClients)

	// One member's load beside others, in the controls LoadStClientKeyHistory
	// counts: a full small batch loads within half the operation's controls. A
	// client alone may use model.MaxStClientKeyHistoryBytes.
	stClientKeySmallBatchHistoryBytes = uint64(protocol.MaxClientKeyObservationBatchControlBytes / (2 * protocol.ClientKeyObservationFallbackBatchClients))

	// A member's own signed statement and its envelope on the wire.
	stClientKeyMemberStatementWireBytes = uint64(4 * 1024)
)

// The histories' response bytes, with every member's statement.
func stClientKeyHistoriesWireBytes(histories [][]model.StClientKeyHistoryRecord) uint64 {
	wireBytes := uint64(len(histories)) * stClientKeyMemberStatementWireBytes
	for _, history := range histories {
		wireBytes += stClientKeyHistoryWireBytes(history)
	}
	return wireBytes
}

func stClientKeyHistoryWireBytes(history []model.StClientKeyHistoryRecord) uint64 {
	wireBytes := uint64(0)
	for _, record := range history {
		// a quoted base64 string and its comma
		wireBytes += uint64(base64.StdEncoding.EncodedLen(len(record.EvidenceBytes)) + 3)
	}
	return wireBytes
}

// Removes each history that does not fit the small batch, from the cheapest
// up, and sets its member's result: crowded, or, for the batch's only member,
// too large. A withdrawn key has nothing to ask for again. The members'
// statements are paid for first.
func withholdStClientKeyHistories(decision protocol.ClientKeyEffectiveBoundary, histories [][]model.StClientKeyHistoryRecord, keyless []stClientKeyKeyless, maximumWireBytes uint64) {
	type memberCost struct {
		index      int
		boundaries map[protocol.ClientKeyEffectiveBoundary]bool
		wireBytes  uint64
	}
	costs := make([]memberCost, 0, len(histories))
	for index, history := range histories {
		if len(history) == 0 {
			continue
		}
		cost := memberCost{index: index, boundaries: map[protocol.ClientKeyEffectiveBoundary]bool{}, wireBytes: stClientKeyHistoryWireBytes(history)}
		for _, record := range history {
			cost.boundaries[record.Registration.EffectiveBoundary] = true
		}
		costs = append(costs, cost)
	}
	slices.SortStableFunc(costs, func(a, b memberCost) int {
		return cmp.Or(cmp.Compare(len(a.boundaries), len(b.boundaries)), cmp.Compare(a.wireBytes, b.wireBytes))
	})
	admitted := map[protocol.ClientKeyEffectiveBoundary]bool{decision: true}
	wireBytes := uint64(len(histories)) * stClientKeyMemberStatementWireBytes
	for _, cost := range costs {
		added := 0
		for boundary := range cost.boundaries {
			if !admitted[boundary] {
				added += 1
			}
		}
		if len(admitted)+added <= stClientKeySmallBatchBoundaries && wireBytes+cost.wireBytes <= maximumWireBytes {
			for boundary := range cost.boundaries {
				admitted[boundary] = true
			}
			wireBytes += cost.wireBytes
			continue
		}
		switch {
		case stClientKeyHistoryWithdrawn(histories[cost.index]):
			keyless[cost.index] = stClientKeyKeyless{absenceReason: protocol.ClientKeyAbsenceNoCurrentKey}
		case len(histories) != 1:
			keyless[cost.index] = stClientKeyKeyless{crowded: true}
		default:
			keyless[cost.index] = stClientKeyKeyless{unservedReason: protocol.ClientKeyUnservedHistoryTooLarge}
		}
		histories[cost.index] = nil
	}
}
