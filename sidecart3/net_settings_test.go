package sidecart3

// What a T3 Net's settings leave in the process once their test has ended. Needs no store.

import (
	"runtime"
	"slices"
	"testing"
	"weak"

	"github.com/urnetwork/sidecar/sidecartest"
)

// The test's own TB, whose cleanups run when the test says so.
type netSettingsTB struct {
	testing.TB
	cleanups []func()
}

// Keeps cleanup for end.
func (self *netSettingsTB) Cleanup(cleanup func()) {
	self.cleanups = append(self.cleanups, cleanup)
}

// Ends the test: its cleanups run, the last registered first.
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

// A sidecar's logger tells the Net's capture and the world's tees every line while anybody holds those to read it, and
// holds neither itself.
func TestT3SidecarLoggerHoldsNoReader(t *testing.T) {
	logger := func() *t3SidecarLogger {
		told := []string{}
		tee := func(name string, line string) { told = append(told, name+" "+line) }
		capture := sidecartest.NewPrivacyCapture()
		api := &T3Api{settings: &T3SidecarSettings{LogTee: tee, ErrorTee: tee}}
		logger := &t3SidecarLogger{name: "laptop", capture: weak.Make(capture), api: weak.Make(api)}
		logger.Errorf("line %d", 1)
		if want := "laptop line 1"; !slices.Equal(told, []string{want, want}) {
			t.Errorf("the tees were told %q", told)
		}
		if lineCount := capture.ItemCount(sidecartest.PrivacyClassLog); lineCount != 1 {
			t.Errorf("the capture took %d of the logger's 1 line", lineCount)
		}
		runtime.KeepAlive(api)
		return logger
	}()
	runtime.GC()
	runtime.GC()
	if logger.capture.Value() != nil || logger.api.Value() != nil {
		t.Error("the logger holds who read it")
	}
	logger.Errorf("nobody reads this")
}
