//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecart3"
)

// Checks that nothing a person typed or was told reached a service: its requests, its stored objects, Redis keys and
// rows, and logs. A paid provider is outside this check, as its disclosure says.
func checkUserPayPrivacy(t testing.TB, world *World, logs *sidecartest.PrivacyCapture, texts ...string) {
	t.Helper()
	net := world.T3().Net()
	captures := []*sidecartest.PrivacyCapture{net.Capture()}
	if logs != nil {
		if logs.ItemCount(sidecartest.PrivacyClassLog) == 0 {
			t.Fatal("the broker's captured log is empty")
		}
		captures = append(captures, logs)
	}
	stores, err := sidecart3.CaptureStores(net, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range captures {
		for index, text := range texts {
			capture.Forbid("private text "+strconv.Itoa(index+1), []byte(text))
		}
		for _, finding := range capture.Scan() {
			t.Errorf("the services hold %s in %s as %s: %s", finding.Needle, finding.Class, finding.Form, finding.Source)
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the scan read %d objects, %d Redis keys and %d rows, with errors %v", objects, keys, rows, stores.Errors())
	}
}
