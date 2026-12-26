//go:build sidecar_localstack && sidecar_testhooks

// M9's mail cases of a network that keeps its own storage, on T3 (§22.8's FS-137 and FS-148, T2+T3; §14.5, §15.4 and
// §15.5 on Community): sidecartest/fault's runs, the ones T2 runs, each on a T3 Net and with a label of its own. What
// is server's here: the router reads the mailbox's {mxr_<label>} from the private Redis, where evs's engine keeps its
// soft state too, and FS-148's network has its authorization log at server's sequencer over the local stack's MinIO.
// The mail repos stay on the receiver's own disk, as on T2: such a network has none with our servers, so nothing of
// its mail reaches the local stack's buckets.
//
// What stays the world's stand-in on T3 as on T2: SMTP's stub edge and the recipients' scripted MXs, gkm's service,
// the tokens evs verifies and the receiver's stream from the router.
//
// The stack must be up (sidecar/local/stack.sh), and this fails rather than skips without it.

package sidecart3

import (
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"

	"github.com/urnetwork/server"
)

// Runs run on a T3 Net of its own, closed at t's end. A test with several runs gives each a subtest: a process has one
// open T3 Net at a time, since the Net's pg-commit faults take server's one commit hook (server.SetPgCommitFaultForTest).
func runT3MailIsland(t *testing.T, run func(t testing.TB, tier *fault.MailIslandTier)) {
	t.Helper()
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(testing.TB) {
		net := NewNet(t, nil)
		t.Cleanup(net.Close)
		// a label of the run's own, so its {mxr_<label>} meets no other run's on the private Redis
		id := strings.ReplaceAll(server.NewId().String(), "-", "")
		run(t, &fault.MailIslandTier{Net: net, Redis: net.Host().Redis, Label: "mi" + id[len(id)-12:]})
	})
}

// Mail to the network waits in its sender's outbox while no receiver is online, and lands once one is.
func TestFs137SendOnT3(t *testing.T) {
	runT3MailIsland(t, fault.Fs137OutboxWaitsForTheReceiver)
}

// A deposit of the network's own sidecar waits in its write queue while the receiver is away, across a kill, and lands
// once.
func TestFs137DepositOnT3(t *testing.T) {
	runT3MailIsland(t, fault.Fs137QueuedDeposit)
}

// A paired device's internet mail: a desktop receiver sends it, and a phone receiver has the desktop prove it.
func TestFs148SendOnT3(t *testing.T) {
	t.Run("desktop receiver", func(t *testing.T) {
		runT3MailIsland(t, fault.Fs148SendDesktopReceiverQueuesTheSend)
	})
	t.Run("phone receiver", func(t *testing.T) {
		runT3MailIsland(t, fault.Fs148SendPhoneReceiverHasTheDesktopProve)
	})
}
