package cryptosanctionslist

import (
	"testing"
)

// A difference found 2026-12-18 and fixed by sn's fix/address-decoders-1219
// (sn main 44d8e8cf): sn/ss58.Decode, which reads TAO addresses here and for
// refunds, took 36 bytes whose first is not the lead of a two-byte prefix:
// below 64 it is a one-byte prefix and the account would be 33 bytes, and above
// 127 it is reserved. Substrate and go-subkey refuse both, and so does Decode
// now. Before the fix, a string no wallet takes was screened as the account in
// its bytes 3 to 34.
func TestNormalizeParitySs58LeadByte(t *testing.T) {
	account := make([]byte, 32)
	for i := range account {
		account[i] = byte(i + 1)
	}
	leads := []int{}
	for lead := range 256 {
		// a prefix of 256 or more when the lead is one
		address := parityRawSs58([]byte{byte(lead), 0x01}, account)
		canonical, err := Normalize(AssetTao, address)
		want, ok := parityNormalize(AssetTao, address)
		if (err == nil) != ok || canonical != want {
			leads = append(leads, lead)
			if lead == 0 || lead == 255 {
				t.Errorf("lead byte %d: Normalize(tao, %q) = %q, %v; the reference gives %q, %t", lead, address, canonical, err, want, ok)
			}
		}
	}
	if 0 < len(leads) {
		t.Errorf("%d lead bytes differ: %v", len(leads), leads)
	}
}
