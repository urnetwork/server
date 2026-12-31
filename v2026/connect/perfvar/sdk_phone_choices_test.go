package perfvar

// What a test's phone is measured with. A phone has the transport mode and the
// post-quantum encryption that the sdk gives an app, unless its test, or for the
// encryption whoever starts the test, chooses otherwise; each run's log says
// which it was.

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026/connect/perfvardevice"
)

// 1 switches the encryption on and 0 off, for every phone and whatever its test
// says; unset, the test decides.
const phoneEncryptionEnv = "PERFVAR_POST_QUANTUM"

const (
	phoneChoiceSdk  = "the sdk's default"
	phoneChoiceTest = "the test's choice"
)

type phoneEncryption struct {
	// as perfvardevice.SetPostQuantumEncryption takes it
	postQuantum *bool
	// for the log
	chosenBy string
}

// testChoice is the test's own switch; nil, as on a phone in a person's hand.
func choosePhoneEncryption(testChoice *bool) (phoneEncryption, error) {
	if text := os.Getenv(phoneEncryptionEnv); text != "" {
		postQuantum, err := strconv.ParseBool(text)
		if err != nil {
			return phoneEncryption{}, fmt.Errorf("%s: %w", phoneEncryptionEnv, err)
		}
		return phoneEncryption{postQuantum: &postQuantum, chosenBy: phoneEncryptionEnv}, nil
	}
	if testChoice != nil {
		return phoneEncryption{postQuantum: testChoice, chosenBy: phoneChoiceTest}, nil
	}
	return phoneEncryption{chosenBy: phoneChoiceSdk}, nil
}

// For the rows that are compared with times from before 2026-11-24, when the app
// started without it.
func choosePhoneEncryptionOfTheBaselines() (phoneEncryption, error) {
	off := false
	return choosePhoneEncryption(&off)
}

// For a device in the test's own process.
func (self phoneEncryption) apply(device *sdk.DeviceLocal) error {
	return perfvardevice.SetPostQuantumEncryption(device, self.postQuantum)
}

// Says what the phone has. transportMode is the one its test chose, or empty.
func (self phoneEncryption) log(t testing.TB, phone perfvardevice.Phone, transportMode sdk.TransportMode) {
	t.Helper()
	modeChosenBy := phoneChoiceSdk
	if transportMode != "" {
		modeChosenBy = phoneChoiceTest
	}
	t.Logf("the phone: transport mode %s (%s), %d exits, post-quantum encryption %s (%s)",
		phone.TransportMode, modeChosenBy, phone.ExitCount, phone.Encryption, self.chosenBy)
}
