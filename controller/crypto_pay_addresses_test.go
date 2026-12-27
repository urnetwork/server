package controller

// The Bitcoin address check refuses what is not an address, whoever answers
// with it: a chain source or Coinbase.

import (
	"testing"
)

// cryptoBitcoinAddressCanonical of address, a panic reported as a failure.
func testCryptoBitcoinAddress(t *testing.T, address string) (canonical string, err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("cryptoBitcoinAddressCanonical(%q) panics: %v", address, r)
		}
	}()
	return cryptoBitcoinAddressCanonical(address)
}

// btcutil's base58 decoder indexes a 256-entry table by code point. A
// character past U+00FF, or a byte that is not UTF-8, panicked there and ended
// the scan or the address request that read it.
func TestCryptoBitcoinAddressRefusesCharactersOutsideBase58(t *testing.T) {
	const address = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
	if canonical, err := testCryptoBitcoinAddress(t, address); err != nil || canonical != address {
		t.Fatalf("%q = %q, %v", address, canonical, err)
	}
	for _, character := range []string{
		// CYRILLIC SMALL LETTER A, FULLWIDTH LATIN SMALL LETTER A, an emoji,
		// the replacement character, and bytes that are not UTF-8
		"\u0430", "\uff41", "\U0001f600", "\ufffd", "\xff", "\xd0",
		// below U+0100, where the decoder refused already
		"\u00e9", "\x00", "0", "O", "I", "l", " ", "-",
	} {
		for _, at := range []int{0, 1, 20, len(address) - 1} {
			changed := address[:at] + character + address[at+1:]
			canonical, err := testCryptoBitcoinAddress(t, changed)
			if err == nil {
				t.Errorf("%q is taken as %q", changed, canonical)
			}
		}
	}
	// an output of a chain source's transaction
	vout := &bitcoinVout{}
	vout.ScriptPubKey.Address = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfN\u0430"
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("an output's address panics: %v", r)
		}
	}()
	if canonical, ok := cryptoBitcoinOutputAddress(vout); ok {
		t.Errorf("an output's address is taken as %q", canonical)
	}
}

// U+212A KELVIN SIGN lowers to an ASCII k and is its own uppercase, so in an
// uppercase address it passed the check for one case, and the address was
// taken though BIP 173 has only ASCII and the sanctions table refuses it.
func TestCryptoBitcoinAddressRefusesBech32OutsideAscii(t *testing.T) {
	for _, address := range []string{"BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4", "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"} {
		if canonical, err := testCryptoBitcoinAddress(t, address); err != nil || canonical != "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4" {
			t.Fatalf("%q = %q, %v", address, canonical, err)
		}
	}
	for _, address := range []string{
		"BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7\u212aV8F3T4",
		"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7\u212av8f3t4",
		// mixed case, also in the human-readable part
		"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7Kv8f3t4",
		"Bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4",
		"bC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4",
		"BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T\xd4",
		"BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T\x7f",
	} {
		if canonical, err := testCryptoBitcoinAddress(t, address); err == nil {
			t.Errorf("%q is taken as %q", address, canonical)
		}
	}
}
