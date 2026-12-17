//go:build sidecar_localstack && sidecar_testhooks

// FS-145 on T3 (STORAGE-814 T75; QD-1880, QD-1890): cloud enclaves' evidence, sidecartest/fault/fs145.go's builder, on
// T3's Nets. The device and every enclave VM's guest are Sidecars of the Net's sidecar tier (sidecar_tier.go), so the
// guest enrolls through server's POST /network/enroll from its invite, minted on POST /network/auth-keys as the owner's
// admin command (cloud.go, QD-1539), comes Online on server's exchange, and the device's admission of it, with bit 4
// after it verified the quote or report itself, goes through api's route to server's sequencer; the settings sealed to
// P reach the guest over the overlay on server's exchange. TestFs145OnT3 is the convention's test (the case under every
// rule §22.8 gives it on T3); the other runs the fixed schedule once.
//
// The `enclaves` feature runs on the sidecar_testhooks seam (fs145_testhooks.go), since no build registers it until a
// CACL/ENC track does after its reader audit (QD-1890), so these build under sidecar_testhooks alone and no gate reads
// the product's admission as working without it. What stays out, as fs145.go's header says: the release's signed sums
// on the provider's path, recorded reports from the clouds (T4) and the lifecycle clauses (FI-31, FI-33). These need
// the log's tables and the stack: -tags 'sidecar_testhooks sidecar_pending sidecar_localstack'.

package sidecart3

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"
)

func TestFs145OnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-145", "", nil)
	})
}

func TestFs145CloudEnclavesOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs145Evidence, nil)
	})
}
