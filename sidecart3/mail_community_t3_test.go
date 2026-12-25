//go:build sidecar_localstack && sidecar_testhooks && sidecar_pending

// Community mail on T3 (§22.8's FS-137 and FS-148 rows, M7-out's and M9-out's cases; §15.4, §15.5, §14.5; owner
// decision 816): sidecartest/fault's cases over sidecartest/mailworld's worlds, the ones T2 runs, each on a T3 Net of
// its own. On Community the mail repos stand on a member device's own disk on either tier, so what is server's here:
//
//   - FS-137: the network's router and the route it reads, its closed-handshake memory and every Redis script of the evs
//     that serves D's island are on the private Redis, aged on the Net's clock, under a label of the case's own.
//   - FS-148's mail, app and send cases: the mail network's authorization log is server's sequencer over the local
//     stack's MinIO (config_log.go), so each device's admission and its confirms are judged and appended by model's
//     ConfigLogSequencer, and the sending device's standing is read from that log.
//
// What stays the world's stand-in on T3 as on T2: D's disk (the local backend over a FakeFs, whose power a case cuts),
// the listeners list and Find, which are sockets', the receiver's stream from the router, the tokens evs verifies,
// api's mail routes, and the outbound edge and MX (SMTP's stub and ScriptedMx). The same paths on running sidecars are
// sidecare2e's.
//
// The stack must be up (sidecar/local/stack.sh), and this fails rather than skips without it.

package sidecart3

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"
	"github.com/urnetwork/sidecar/sidecartest/mailworld"

	"github.com/urnetwork/server"
)

// One case's own part of a test: what it registers to clean up runs, newest first, and its context ends, when the case
// does, so its world is gone before the next case's Net opens. A process holds one T3 Net at a time.
type mailT3Case struct {
	testing.TB
	ctx      context.Context
	cleanups []func()
}

// The case's own context, which ends before its Net does.
func (self *mailT3Case) Context() context.Context {
	return self.ctx
}

// Keeps cleanup for the case's end, which comes before the test's.
func (self *mailT3Case) Cleanup(cleanup func()) {
	self.cleanups = append(self.cleanups, cleanup)
}

// Runs each of cases in turn on a T3 Net of its own.
func runMailT3Cases(t *testing.T, cases ...func(t testing.TB, net *sidecartest.Net)) {
	t.Helper()
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(tb testing.TB) {
		for _, run := range cases {
			func() {
				ctx, cancel := context.WithCancel(t.Context())
				scope := &mailT3Case{TB: t, ctx: ctx}
				defer func() {
					cancel()
					for 0 < len(scope.cleanups) {
						cleanup := scope.cleanups[len(scope.cleanups)-1]
						scope.cleanups = scope.cleanups[:len(scope.cleanups)-1]
						cleanup()
					}
				}()
				net := NewNet(t, nil)
				scope.Cleanup(net.Close)
				run(scope, net)
			}()
		}
	})
}

// An FS-137 case on a T3 Net: the Net's clock and Redis, and a label of the case's own, so its {mxr_<label>} meets no
// other run's on the private Redis, with the mailbox's address under it.
func mailT3Fs137(run func(t testing.TB, settings *mailworld.MailCommunityWorldSettings)) func(t testing.TB, net *sidecartest.Net) {
	return func(t testing.TB, net *sidecartest.Net) {
		t.Helper()
		id := strings.ReplaceAll(server.NewId().String(), "-", "")
		mail := mailworld.DefaultMailWorldSettings()
		mail.Label = "fs137" + id[len(id)-12:]
		mail.Addresses = []string{"ann@" + mail.Label + "." + mail.Root}
		run(t, &mailworld.MailCommunityWorldSettings{Mail: mail, Clock: net.Clock(), Redis: net.Host().Redis})
	}
}

// The deliveries: an offline receiver's temporary failure and the retry's arrival at D alone, 250 only once the deposit
// is durable, another network's deposit refused, and a same-network deposit waiting in its sender's write queue.
func TestFs137OnT3(t *testing.T) {
	runMailT3Cases(t,
		mailT3Fs137(fault.Fs137OfflineReceiver),
		mailT3Fs137(fault.Fs137DurableDeposit),
		mailT3Fs137(fault.Fs137OtherNetwork),
		mailT3Fs137(fault.Fs137QueuedDeposit),
	)
}

// The one receiver: a second device refused while one is listed, the race leaving the lower sidecar_id in both orders,
// a newcomer withdrawing for a serving receiver, and a serving receiver never yielding and alarming.
func TestFs137OneReceiverOnT3(t *testing.T) {
	race := func(dFirst bool) func(t testing.TB, settings *mailworld.MailCommunityWorldSettings) {
		return func(t testing.TB, settings *mailworld.MailCommunityWorldSettings) {
			t.Helper()
			fault.Fs137Race(t, settings, dFirst)
		}
	}
	runMailT3Cases(t,
		mailT3Fs137(fault.Fs137SecondDevice),
		mailT3Fs137(race(true)),
		mailT3Fs137(race(false)),
		mailT3Fs137(fault.Fs137Newcomer),
		mailT3Fs137(fault.Fs137NeverYields),
	)
}

// The sends: mail to the network waits in its sender's outbox while no receiver is online, and lands once one is.
func TestFs137SendOnT3(t *testing.T) {
	runMailT3Cases(t, mailT3Fs137(fault.Fs137OutboxWaitsForTheReceiver))
}

// The deposits: one from the network's own sidecar waits in that sidecar's write queue while the holder is away, is
// kept across a kill of the sender and lands once by its push id.
func TestFs137DepositOnT3(t *testing.T) {
	runMailT3Cases(t, mailT3Fs137(fault.Fs137QueuedDeposit))
}

// The paired device's mail: read and acted on through the receiver it is paired with, refused with the receiver's name
// while unpaired, and read by the device itself on one shared store.
func TestFs148MailOnT3(t *testing.T) {
	runMailT3Cases(t, fault.Fs148MailPairedReadsTheReceiver, fault.Fs148MailUnpairedPairsAndReads, fault.Fs148MailProSharesOneStore)
}

// An app on the paired device: its burner made through the receiver, and an unpaired one's once it pairs.
func TestFs148AppHostOnT3(t *testing.T) {
	runMailT3Cases(t, fault.Fs148AppsPairedMakesABurnerThroughTheReceiver, fault.Fs148AppsUnpairedPairsAndMakesABurner)
}

// The paired device's sends: queued in a desktop receiver's outbox, and proved by the device itself where the receiver
// is a phone.
func TestFs148SendOnT3(t *testing.T) {
	runMailT3Cases(t, fault.Fs148SendDesktopReceiverQueuesTheSend, fault.Fs148SendPhoneReceiverHasTheDesktopProve)
}
