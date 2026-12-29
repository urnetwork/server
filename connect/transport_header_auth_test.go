package connect

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/server"
)

// What run writes to this process's stderr, where glog writes. In go test
// -json's mode (-test.v=test2json) the testing package points os.Stderr at
// os.Stdout, so glog then writes through descriptor 1.
func captureTransportStderr(t testing.TB, run func()) string {
	t.Helper()
	capture, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	descriptor := 2
	if os.Stderr == os.Stdout {
		descriptor = 1
	}
	original, err := unix.Dup(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Dup2(int(capture.Fd()), descriptor); err != nil {
		unix.Close(original)
		t.Fatal(err)
	}
	func() {
		defer func() {
			// restore first, so a failing run still reports to the real stderr
			if err := unix.Dup2(original, descriptor); err != nil {
				t.Errorf("restore stderr: %v", err)
			}
			unix.Close(original)
		}()
		run()
	}()
	captured, err := os.ReadFile(capture.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(captured)
}

// A connect request whose instance id header does not parse is logged without
// the header's value. The value is a client's, and an id written a little
// wrong, as here with one hex digit too many and no dashes, is still the
// client's id while no scrubber recognizes it (owner, 2026-12-08: "Make no
// logs true - logs should not include unhashed ids"). The line used to echo
// the value as sent. The request goes through the handler's entry point, and
// its plain GET then fails the WebSocket upgrade, which ends it.
//
// Requires the test DB env, for the connection rate limit's store.
func TestConnectHeaderAuthDoesNotLogABadInstanceId(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		exchange := &Exchange{
			settings: DefaultExchangeSettings(),
		}
		settings := DefaultConnectHandlerSettings()
		settings.ListenH3Port = 0
		settings.ListenDnsPort = 0
		settings.EnableProxyProtocol = false
		settings.TransportTlsSettings.EnableSelfSign = true
		settings.TransportTlsSettings.DefaultHostName = "127.0.0.1"
		handler := NewConnectHandler(ctx, server.NewId(), exchange, settings)
		defer func() {
			handler.Close()
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer closeCancel()
			handler.WaitForIdle(closeCtx)
		}()

		badInstanceId := "01a25961bacb95d7c9cc9817ca582cac0"
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer synthetic.header.jwt")
		r.Header.Set("X-UR-InstanceId", badInstanceId)
		output := captureTransportStderr(t, func() {
			handler.Connect(httptest.NewRecorder(), r)
		})
		if strings.Contains(output, badInstanceId[:12]) {
			t.Fatalf("the bad header's value was logged: %q", output)
		}
		if !strings.Contains(output, "[c]bad header X-UR-InstanceId (33 bytes)\n") {
			t.Fatalf("the bad header was not noted: %q", output)
		}
	})
}
