package model

import "testing"

// Only the sender's checkpoint of no bytes is its use report. Its final of no
// bytes is a count, and so is whatever the receiver reports.
func TestContractCloseIsUseReport(t *testing.T) {
	for _, c := range []struct {
		party      ContractParty
		byteCount  ByteCount
		checkpoint bool
		want       bool
	}{
		{party: ContractPartySource, byteCount: 0, checkpoint: true, want: true},
		{party: ContractPartySource, byteCount: 0, checkpoint: false, want: false},
		{party: ContractPartySource, byteCount: 1, checkpoint: true, want: false},
		{party: ContractPartyDestination, byteCount: 0, checkpoint: true, want: false},
		{party: ContractPartyDestination, byteCount: 0, checkpoint: false, want: false},
	} {
		if got := contractCloseIsUseReport(c.party, c.byteCount, c.checkpoint); got != c.want {
			t.Errorf("%s with %d bytes, checkpoint %t: use report %t, want %t", c.party, c.byteCount, c.checkpoint, got, c.want)
		}
	}
}
