//go:build sidecar_localstack

// FS-144 on T3 (STORAGE-814 T75; QD-1880): the kept credential's builder, sidecartest/fault/fs144.go's, on T3's Nets,
// its device and the wizard's VM real Sidecars of the Net's sidecar tier (sidecar_tier.go), enrolled through server's
// api and Online on server's exchange, the invite minted as the owner's admin command (cloud.go). FI-35's end check
// scans what the Net captured, the tier sidecars' logs among it, for each credential identifier; it does not read
// server's own stores, which RunRow's T3 Nets do not capture (CaptureStores is RunScenario's). TestFs144OnT3 is the
// convention's test; the other runs the fixed schedule once. These need the log's tables and the stack:
// -tags 'sidecar_testhooks sidecar_pending sidecar_localstack'.

package sidecart3

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"
)

func TestFs144OnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-144", "", nil)
	})
}

func TestFs144KeptCredentialOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs144KeptCredential, nil)
	})
}
