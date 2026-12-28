package controller

import (
	"testing"

	"github.com/urnetwork/server/v2026/internal/cryptosanctionslist"
)

// A difference found 2026-12-18 and fixed by sn's fix/address-decoders-1219
// (sn main 44d8e8cf): sn/ss58.Decode took 36 bytes whose first is not the lead
// of a two-byte prefix: below 64 it is a one-byte prefix and the account would
// be 33 bytes, and above 127 it is reserved. Substrate and go-subkey refuse
// both, and so does Decode now. Before the fix, a refund to such a string went
// to the account in its bytes 3 to 34.
func TestCryptoTaoAddressParitySs58LeadByte(t *testing.T) {
	account := make([]byte, 32)
	for i := range account {
		account[i] = byte(i + 1)
	}
	leads := []int{}
	for lead := range 256 {
		// a prefix of 256 or more when the lead is one
		address := cryptoParityRawSs58([]byte{byte(lead), 0x01}, account)
		canonical, err := cryptoTaoAddressCanonical(address)
		want, ok := cryptoParityReferences[cryptosanctionslist.AssetTao](address)
		if (err == nil) != ok || canonical != want {
			leads = append(leads, lead)
			if lead == 0 || lead == 255 {
				t.Errorf("lead byte %d: cryptoTaoAddressCanonical(%q) = %q, %v; the reference gives %q, %t", lead, address, canonical, err, want, ok)
			}
		}
	}
	if 0 < len(leads) {
		t.Errorf("%d lead bytes differ: %v", len(leads), leads)
	}
}
