//go:build sidecar_localstack

// FS-143 on T3 (STORAGE-814 T75; QD-1880): the cloud wizard's builder, sidecartest/fault/fs143.go's, on T3's Nets. The
// person's device and every VM the wizard makes are real Sidecars of the Net's sidecar tier (sidecar_tier.go), so each
// enrolls through server's POST /network/enroll from the invite in its stack's metadata, comes Online on server's
// exchange by its own outbound connections, and what the device signs goes through api's route to server's sequencer;
// the invite is minted on POST /network/auth-keys as the admin command (cloud.go, QD-1539), and server refuses a
// second enrollment with it and one past its minutes on the Net's clock. TestFs143OnT3 is the convention's test (the
// case under every rule §22.8 gives it on T3); the other runs the fixed schedule once.
//
// What stays T2's alone, as fs143.go's header says: what FakeCloud does not model (the stack's network and its ingress
// rules) and Community's store indexer, which the builder does not seed yet. These need the log's tables and the stack:
// -tags 'sidecar_testhooks sidecar_pending sidecar_localstack'.

package sidecart3

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"
)

func TestFs143OnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-143", "", nil)
	})
}

func TestFs143WizardOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs143Wizard, nil)
	})
}
