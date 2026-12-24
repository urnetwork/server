package sidecart3

// What a T3 Net's settings leave in the process once their test has ended. Needs no store.

import (
	"slices"
	"testing"
)

// The test's own TB, whose cleanups run when the test says so.
type netSettingsTB struct {
	testing.TB
	cleanups []func()
}

func (self *netSettingsTB) Cleanup(cleanup func()) {
	self.cleanups = append(self.cleanups, cleanup)
}

func (self *netSettingsTB) end() {
	for _, cleanup := range slices.Backward(self.cleanups) {
		cleanup()
	}
}

// A process that runs many cases holds no closed one's settings, whose hooks hold its test and its whole world.
func TestT3NetSettingsGoWithTheirTest(t *testing.T) {
	over := &netSettingsTB{TB: t}
	settings := NetSettings(over, nil)
	if storeClockOn, made := netSettingsStoreClocks.Load(settings); !made || storeClockOn != false {
		t.Fatalf("a T3 Net's settings are known as made here %t, on the store clock %v", made, storeClockOn)
	}
	over.end()
	if _, kept := netSettingsStoreClocks.Load(settings); kept {
		t.Error("the settings of a test that has ended stay for the rest of the process")
	}
}
