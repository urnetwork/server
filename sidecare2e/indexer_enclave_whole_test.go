//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The whole way of a Team's mail on a computer that URnetwork rents for it (DESIGN-COMPUTE.md §11.10; owner decision 1543):
// from the Owner's yes to the first mail in a colleague's mailbox. The yes to the computer is the only one: nobody approves a
// listen, and the Team's document gives none. indexer_enclave_whole_fixture_test.go says what is real of it.

package sidecare2e

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// The Owner has no place for another device, then loses the last one while the computer is made: both times nothing is
// started. With a place it starts, and takes a mail for Cleo that only she can read. It reads the Team's mail settings and
// nothing else. A computer that nobody named, another network's device and a second use of its key get nothing. Stopped, it
// takes no mail; started again, as another computer of the same name, it does. Taken away, it holds nothing any more.
func TestE2eIndexerEnclaveReceivesAColleaguesFirstMail(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		whole := newIndexerWhole(t)
		world := whole.world
		defer world.Close()
		defer whole.close()
		// after the world, whose own limits enforce none of devices
		defer model.Testing_SetEnforceConcurrentClients(true)()
		ctx, cancel := world.StepContext(t.Context(), 12*time.Minute)
		defer cancel()
		whole.startBroker(ctx)
		whole.addTeam(ctx)
		laptop := whole.laptop
		cleo, cleoMail, cleoAddress := whole.addMember(ctx, "cleo")
		whole.sync(ctx)
		strangers, err := world.T3().AddNetwork(ctx, "strangers")
		if err != nil {
			t.Fatal(err)
		}
		other, err := world.addNetworkDevices(ctx, strangers, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		stranger := other.Owner()
		t.Log("the Team, its mail and another network stand")

		whole.acknowledge(ctx)
		launcher, err := laptop.Sidecar().EnclaveLauncher()
		if err != nil {
			t.Fatal(err)
		}
		shape := ""
		awaitIndexerNotice(ctx, t, "the computer that receives mail is offered", func(ctx context.Context) (bool, error) {
			var err error
			shape, err = launcher.IndexerShape(ctx)
			return err == nil && shape != "", err
		})
		spec := sidecar.EnclaveLaunchSpec{Name: "studio-mail", Shape: shape, Provider: sidecar.EnclaveProviderCathedral, Role: "indexer"}

		// the Owner's two devices and Cleo's one are as many as the Team may connect
		whole.awaitConnected(ctx, 3)
		whole.limitDevices(ctx, 3)
		var limited *sidecar.EnclaveDeviceLimitError
		if _, err := launcher.Plan(ctx, spec); !errors.As(err, &limited) || limited.Limit != 3 || limited.Used != 3 {
			t.Fatalf("a computer beyond the Team's devices is planned: %v", err)
		}
		if asked := whole.sellerAsked(); asked != 0 || whole.answered.Load() != 0 {
			t.Fatalf("a refused plan asked the seller %d times and the phone %d", asked, whole.answered.Load())
		}
		t.Log("a start over the device limit is refused before anything is asked for")

		// the last place goes after the phone's yes: our broker refuses, and asks no seller
		whole.limitDevices(ctx, 4)
		review, err := launcher.Plan(ctx, spec)
		if err != nil {
			t.Fatalf("plan with one place left: %v", err)
		}
		var reached atomic.Bool
		whole.setBeforeCreate(func() {
			reached.Store(true)
			if err := model.SetNetworkTopLevelClientLimit(ctx, whole.team.NetworkId, 3); err != nil {
				t.Errorf("take the last place: %v", err)
			}
		})
		err = launcher.Launch(sidecar.WithEnclaveAsk(ctx, whole.yes), spec, *review, sidecar.SidecarActConfirmed)
		whole.setBeforeCreate(nil)
		limited = nil
		if !reached.Load() || !errors.As(err, &limited) || limited.Limit != 3 || limited.Used != 3 {
			t.Fatalf("our broker was asked: %t. A place that went during the start: %v", reached.Load(), err)
		}
		if asked := whole.sellerAsked(); asked != 0 {
			t.Fatalf("our broker refused and asked the seller %d times", asked)
		}
		store, err := laptop.Sidecar().EnclaveSettingsStore()
		if err != nil {
			t.Fatal(err)
		}
		if kept, err := store.Read(ctx, review.EnclaveId); err != nil || kept.File != nil {
			t.Fatalf("a refused computer stays in the Owner's list: %+v, %v", kept, err)
		}
		t.Log("a place that went during the start is refused by our broker")

		whole.limitDevices(ctx, 4)
		if review, err = launcher.Plan(ctx, spec); err != nil {
			t.Fatal(err)
		}
		enclaveId := review.EnclaveId
		intruded := whole.intrude(ctx, stranger, enclaveId)
		first := whole.launch(ctx, launcher, spec, review)
		if status, err := intruded(); err != nil || status != http.StatusForbidden {
			t.Fatalf("another network's device asks for the computer's key: %d, %v", status, err)
		}
		if status, err := whole.post(ctx, stranger, "/sidecar/cloud-invite", map[string]any{"duration_seconds": 900}); err != nil || status != http.StatusOK {
			t.Fatalf("the same device's request for a key of its own network: %d, %v", status, err)
		}
		if asked := whole.sellerAsked(); asked != 1 || review.Incarnation != 1 {
			t.Fatalf("the seller was asked %d times for start %d", asked, review.Incarnation)
		}
		firstDevice, firstKey := first.enrolled()
		firstId := firstDevice.Sidecar().Identity().SidecarId
		whole.awaitConnected(ctx, 4)
		whole.limitDevices(ctx, 10)
		t.Log("the computer runs on the Team's last place")

		whole.awaitReceiving(ctx, cleo, enclaveId, firstId)
		delivery := whole.deliver(ctx, first, cleo, cleoMail, cleoAddress, "The first one", "It is for Cleo alone.")
		t.Log("the first mail is in Cleo's mailbox")

		// a second computer that the Owner let in and named for nothing
		unnamed, err := newWorldIndexerRoom(whole.team, sidecar.NewEnclaveId(), laptop.Sidecar().Identity().SidecarId)
		if err != nil {
			t.Fatal(err)
		}
		if err := unnamed.admitBy(world, laptop); err != nil {
			t.Fatal(err)
		}
		stopUnnamed := unnamed.boot(ctx, t)
		defer stopUnnamed()
		whole.unnamedId = unnamed.device.Sidecar().Identity().SidecarId
		whole.sync(ctx)

		// what each holds, in the log and at the server
		configId := whole.repos().config
		whole.checkLog("the named computer", firstId, indexerWholeNamed)
		whole.checkExchange(ctx, "the named computer", firstDevice, configId, true)
		whole.checkKeys(ctx, firstDevice)
		whole.checkLog("a computer that nobody named", whole.unnamedId, indexerWholeUnnamed)
		whole.checkExchange(ctx, "a computer that nobody named", unnamed.device, configId, false)
		t.Log("the named computer reads the mail settings alone, and one that nobody named reads nothing")

		// another network's device, at our repos
		strangerConfigId, err := sidecar.IdFromBytes(stranger.Follower().VerifiedState().Genesis().GetConfigRepoId())
		if err != nil {
			t.Fatal(err)
		}
		whole.checkExchange(ctx, "another network's device", stranger, strangerConfigId, false)

		// the key enrolled one computer, and no second one
		_, err = whole.team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Count: 1, Name: "again", Credential: &sidecar.SidecarEnrollCredential{AuthKey: firstKey}})
		var refused *sidecar.SidecarApiError
		if !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized || refused.Code != "auth_key_invalid" {
			t.Fatalf("a second use of the computer's key: %v", err)
		}
		t.Log("another network and a second use of the key get nothing")

		lifecycle, err := laptop.Sidecar().EnclaveLifecycle()
		if err != nil {
			t.Fatal(err)
		}
		change := func(remove bool) {
			t.Helper()
			var asked *sidecar.EnclaveLifecycleReview
			awaitIndexerNotice(ctx, t, "the computer can be stopped or removed", func(ctx context.Context) (bool, error) {
				var err error
				asked, err = lifecycle.ReviewChange(ctx, enclaveId, remove)
				return err == nil, err
			})
			if err := lifecycle.ConfirmChange(sidecar.WithEnclaveAsk(ctx, whole.yes), *asked, sidecar.SidecarActConfirmed); err != nil {
				t.Fatalf("remove %t: %v", remove, err)
			}
		}
		change(false)
		whole.awaitEnd(ctx, first)
		whole.sync(ctx)
		whole.checkLog("the stopped computer", firstId, indexerWholeEnded)
		requireStoppedComputerDefers(t, ctx, world, delivery, whole.mailSettings)
		t.Log("stopped, it takes no mail, and the sender tries again later")

		again := sidecar.EnclaveLaunchSpec{StartId: enclaveId, Name: spec.Name}
		var restart *sidecar.EnclaveLaunchReview
		awaitIndexerNotice(ctx, t, "the computer can be started again", func(ctx context.Context) (bool, error) {
			var err error
			restart, err = launcher.Plan(ctx, again)
			return err == nil, err
		})
		if restart.EnclaveId != enclaveId || restart.Incarnation != 2 {
			t.Fatalf("the start again is another computer's: %+v", restart)
		}
		second := whole.launch(ctx, launcher, again, restart)
		if second == first || whole.sellerAsked() != 2 {
			t.Fatalf("the start again made no computer: the seller was asked %d times", whole.sellerAsked())
		}
		secondDevice, _ := second.enrolled()
		secondId := secondDevice.Sidecar().Identity().SidecarId
		if secondId == firstId {
			t.Fatal("the start again kept the stopped computer's identity")
		}
		whole.awaitReceiving(ctx, cleo, enclaveId, secondId)
		delivery = whole.deliver(ctx, second, cleo, cleoMail, cleoAddress, "The second one", "It came after the restart.")
		whole.checkLog("the computer after the restart", secondId, indexerWholeNamed)
		whole.checkLog("the one before it", firstId, indexerWholeEnded)
		whole.checkExchange(ctx, "the computer after the restart", secondDevice, configId, true)
		t.Log("started again, it goes on under the same yes")

		change(true)
		whole.awaitEnd(ctx, second)
		whole.sync(ctx)
		whole.checkLog("the computer that was taken away", secondId, indexerWholeEnded)
		if notice, err := cleo.Sidecar().EnclaveIndexerNotice(ctx); err != nil || notice != nil {
			t.Fatalf("Cleo is still told of a computer: %+v, %v", notice, err)
		}
		requireStoppedComputerDefers(t, ctx, world, delivery, whole.mailSettings)
		awaitIndexerNotice(ctx, t, "another computer can be set up", func(ctx context.Context) (bool, error) {
			offered, err := launcher.IndexerShape(ctx)
			return err == nil && offered == shape, err
		})
		t.Log("taken away, it holds nothing, and another can be set up")
	})
}

// A sender that reaches no receiver is closed at STARTTLS, and its try without it is answered "later". The edge gives that
// answer to a sender whose handshake it has closed, and 530 to one it has not (owner decision 33).
func requireStoppedComputerDefers(t testing.TB, ctx context.Context, world *World, delivery *WorldMailDelivery, settings *WorldMailSettings) {
	t.Helper()
	if err := world.DeliverMail(ctx, delivery, settings); !offlineMailStartTlsRefused(err) {
		t.Fatalf("mail for a stopped computer must stop at the STARTTLS refusal: %v", err)
	}
	requireOfflineMailTemporaryReply(t, ctx, world, delivery, settings)
}
