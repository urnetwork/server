package handlers

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// An id is selected in either spelling; a hash in its one.
func TestProviderWorkSelectorTakesAnIdInEitherSpelling(t *testing.T) {
	id := server.NewId()
	plain := hex.EncodeToString(id.Bytes())
	for _, value := range []string{plain, id.String(), strings.ToUpper(id.String())} {
		var output [16]byte
		if err := providerWorkSelector(value, output[:]); err != nil || server.Id(output) != id {
			t.Errorf("%s: %x %v", value, output, err)
		}
	}
	for _, value := range []string{"", plain[1:], strings.Repeat("0", 32), server.Id{}.String(), plain + plain} {
		if err := providerWorkSelector(value, make([]byte, 16)); err == nil {
			t.Errorf("%q was taken as an id", value)
		}
	}
	hash := bytes.Repeat([]byte{0xab}, 32)
	if err := providerWorkSelector(hex.EncodeToString(hash), make([]byte, 32)); err != nil {
		t.Errorf("a hash: %v", err)
	}
	for _, value := range []string{strings.ToUpper(hex.EncodeToString(hash)), id.String(), plain} {
		if err := providerWorkSelector(value, make([]byte, 32)); err == nil {
			t.Errorf("%q was taken as a hash", value)
		}
	}
}
