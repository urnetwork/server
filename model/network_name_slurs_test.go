package model

import "testing"

// The listed words are refused as every reserved name is, however they are drawn, and honest names that merely hold their
// letters aren't.
func TestNetworkNameSlursAreReserved(t *testing.T) {
	for _, word := range networkNameSlurs {
		for _, name := range []string{word, "the-" + word, word + "s-club"} {
			if !reservedNetworkName(name) {
				t.Errorf("a listed word is free in a name of %d letters", len(name))
			}
		}
	}
	for _, word := range networkNameSlursAnywhere {
		if !reservedNetworkName("xx"+word+"99") || !reservedNetworkName(word[:3]+"-"+word[3:]) {
			t.Error("a word that counts anywhere is free")
		}
	}
	for _, name := range []string{"spice-market", "conspicuous", "chinkara-park", "pakistan-news", "niger-river", "nigeria", "spicy-kitchen", "hospice", "white-tower"} {
		if slurNetworkName(name) {
			t.Errorf("%q is refused", name)
		}
	}
}
