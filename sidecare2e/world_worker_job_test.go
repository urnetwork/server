//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// What the money and storage cases share: the terminal's binary, and one run of a registered worker job.
package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar/work"
)

// Names the absolute path of the `ur` this run was built with.
const nativePublicTlsBinaryEnv = "UR_S5_NATIVE_BINARY"

// Exercise every page of the registered wallet job in the private fixture.
func runPay3NativeWalletJob(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	job := work.RegisteredJob(name)
	if job == nil {
		t.Fatalf("missing production worker %s", name)
	}
	var args []byte
	for page := 0; page < 32; page++ {
		next, err := job.Run(ctx, args)
		if err != nil {
			t.Fatalf("run registered job %s: %v", name, err)
		}
		if len(next) == 0 {
			return
		}
		args = next
	}
	t.Fatalf("private registered job %s did not finish its small fixture", name)
}
