//go:build sidecar_pending

package model_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Pays for a compute plan through the real model while the hosted copy is on a grace. The network goes on keeping its own
// storage until its log is back (requireConfigLogAway).
func payForConfigLogHandback(t testing.TB, test *configLogAdoptRenewalTest) {
	t.Helper()
	ctx := t.Context()
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
	networkId := test.networkId
	model.Testing_CreateNetwork(ctx, networkId, "renewal-"+networkId.String(), server.NewId())
	if _, err := model.AdvanceNetworkAclHead(ctx, networkId, test.adopted.GetVersion(), test.adopted.GetChain(), false); err != nil {
		t.Fatal(err)
	}
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, now.AddDate(-1, 0, 0))
		if !model.StartNetworkDowngradeGraceInTx(ctx, tx, networkId, now.Add(time.Hour)) {
			t.Fatal("could not start the grace")
		}
	})
	model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Minute))
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Minute),
		EndTime:               now.Add(time.Hour),
		StartBalanceByteCount: model.Gib,
		BalanceByteCount:      model.Gib,
		Pro:                   true,
	})
	if grace, err := model.GetNetworkDowngradeGrace(ctx, networkId); err != nil || grace != nil {
		t.Fatalf("payment retained the financial grace: %v (%v)", grace, err)
	}
	requireConfigLogAway(t, networkId)
	if frozen, err := model.NetworkAclLogFrozenInGrace(ctx, networkId); err != nil || !frozen {
		t.Fatalf("tick task can publish before hand-back: %v (%v)", frozen, err)
	}
	if _, err := test.sequencer.AppendTick(ctx, networkId, &bridge.ApiTick{}); err == nil {
		t.Fatal("hosted tick took the log before hand-back")
	} else if _, code := configLogAdoptRefusal(err); code != model.ConfigLogCodeLocalStore {
		t.Fatalf("hosted tick refusal: %v", err)
	}
}

// Fails unless the paid network's storage is still its own, its log not being back: a new device may restore it, and the
// gates are not given the stopped copy's head.
func requireConfigLogAway(t testing.TB, networkId server.Id) {
	t.Helper()
	ctx := t.Context()
	if local, inGrace, err := model.NetworkLogLocal(ctx, networkId); err != nil || !local || !inGrace {
		t.Fatalf("the log that went home reads local %t, in a grace %t, %v", local, inGrace, err)
	}
	limits, _ := model.NetworkDeviceQuotaLimits(ctx, networkId)
	if limits.StorageHosted == nil || *limits.StorageHosted || limits.StorageRule != sidecar.QuotaStorageRuleReleased {
		t.Fatalf("its devices read hosted storage before the log is back: %+v", limits)
	}
	if heads, err := model.GetNetworkAclHeads(ctx); err != nil || heads[networkId] != nil {
		t.Fatalf("the gates are given the stopped copy's head: %v (%v)", heads[networkId], err)
	}
}

// Fails unless the network's storage is hosted at once, its log being back up to pin.
func requireConfigLogBack(t testing.TB, networkId server.Id, pin *bridge.AuthPin) {
	t.Helper()
	ctx := t.Context()
	if local, _, err := model.NetworkLogLocal(ctx, networkId); err != nil || local {
		t.Fatalf("the log that is back reads local %t, %v", local, err)
	}
	limits, _ := model.NetworkDeviceQuotaLimits(ctx, networkId)
	if limits.StorageHosted == nil || !*limits.StorageHosted || limits.StorageRule != "" {
		t.Fatalf("its devices read a store of their own though the log is back: %+v", limits)
	}
	heads, err := model.GetNetworkAclHeads(ctx)
	if head := heads[networkId]; err != nil || head == nil || head.Version != pin.GetVersion() {
		t.Fatalf("the gates are not given the log that is back: %v (%v)", head, err)
	}
}

// The exact request resumes in the same process after a failed blob write, and after success a fresh server
// can answer its receipt. A different request cannot claim a partially written continuation.
func TestConfigLogAdoptPaidRenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := newConfigLogAdoptRenewalTest(t, testConfigLogCoreCluster, true)
		payForConfigLogHandback(t, test)
		world := test.fixture.World
		holder := sidecartest.ConfigSequencerAdmission{
			Core: sidecartest.NewConfigLogFixtureSequencer(world.Clock(), test.source, &sidecartest.ConfigLogMemoryControl{}, nil),
		}
		request := test.renewal(test.past)
		want := test.held.Tip
		for range 3 {
			previous := want.GetVersion()
			pin, err := world.PostFold(holder, nil)
			if err != nil {
				t.Fatal(err)
			}
			page, err := holder.ReadConfigProjection(t.Context(), world.NetworkId(), previous)
			if err != nil || len(page.Entries) != 1 {
				t.Fatalf("the holder's added base: %v (%v)", page, err)
			}
			request.Entries = append(request.Entries, page.Entries...)
			request.Rows = append(request.Rows, page.Rows...)
			want = pin
		}
		holderState, err := holder.Core.State(t.Context(), world.NetworkId())
		if err != nil || holderState.OnChain(test.adopted) {
			t.Fatalf("the continuation did not retire the frozen non-base pin: %v", err)
		}
		request.ConfigPushes = world.ConfigPushes(0, holderState.Base().GetConfigVersion())

		dropped := false
		test.settings.Barrier = func(_ context.Context, step string, _ server.Id, _ uint64) error {
			if step == "adopt.written" && !dropped {
				dropped = true
				return errors.New("the first hand-back stopped after writing its objects")
			}
			return nil
		}
		wrong := *request
		wrong.Pin = &bridge.AuthPin{Version: test.adopted.GetVersion() + 1, Chain: test.adopted.GetChain()}
		if _, err := test.adopt(&wrong, test.caller()); err == nil {
			t.Fatal("a continuation named the wrong frozen pin")
		}
		if _, err := test.adopt(request, test.caller()); err == nil || !dropped {
			t.Fatalf("the write barrier did not interrupt the hand-back: %v", err)
		}
		changed := *request
		changed.Genesis = nil
		if _, err := test.adopt(&changed, test.caller()); err == nil {
			t.Fatal("a different body replaced the claimed hand-back")
		} else if status, code := configLogAdoptRefusal(err); status != http.StatusConflict || code != model.ConfigLogCodeAdopted {
			t.Fatalf("the changed hand-back was refused as %v", err)
		}
		// only the log that holds our copy's last entry changes who keeps the storage, and does so as soon as it is here
		requireConfigLogAway(t, test.networkId)
		if pin, err := test.adopt(request, test.caller()); err != nil || !proto.Equal(pin, want) {
			t.Fatalf("the exact retry in the same process returned %v (%v)", pin, err)
		}
		requireConfigLogBack(t, test.networkId, want)
		test.restart()
		if pin, err := test.adopt(request, test.caller()); err != nil || !proto.Equal(pin, want) {
			t.Fatalf("the retry after completion returned %v (%v)", pin, err)
		}
		if frozen, err := model.NetworkAclLogFrozenInGrace(t.Context(), test.networkId); err != nil || frozen {
			t.Fatalf("the completed hand-back left ticks frozen: %v (%v)", frozen, err)
		}
		head, err := model.GetNetworkAclHead(t.Context(), test.networkId)
		if err != nil || head == nil || !proto.Equal(&bridge.AuthPin{Version: head.Version, Chain: head.Chain}, want) {
			t.Fatalf("the adopted head is %v (%v), want %v", head, err, want)
		}
		// the hosted log is current again, so after a later fall it stays until it is moved again
		moved := true
		server.Db(t.Context(), func(conn server.PgConn) {
			server.Raise(conn.QueryRow(t.Context(), `
				SELECT EXISTS (SELECT 1 FROM network_log_hosted WHERE network_id = $1 AND moved_time IS NOT NULL)
			`, test.networkId).Scan(&moved))
		})
		if moved {
			t.Fatal("the completed hand-back still reads as moved home")
		}
	})
}

// If the holder never continued the hosted log, the owner's exact pin reopens it where it stopped.
func TestConfigLogAdoptPaidRenewalEmptyPin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := newConfigLogAdoptRenewalTest(t, testConfigLogCoreCluster, false)
		payForConfigLogHandback(t, test)
		if _, err := test.adopt(&model.ConfigLogAdoption{}, test.caller()); err == nil {
			t.Fatal("an empty hand-back succeeded without its verified pin")
		}
		request := &model.ConfigLogAdoption{Pin: test.adopted}
		if pin, err := test.adopt(request, test.caller()); err != nil || !proto.Equal(pin, test.adopted) {
			t.Fatalf("the Owner's empty hand-back returned %v (%v)", pin, err)
		}
		requireConfigLogBack(t, test.networkId, test.adopted)
		if _, err := test.adopt(test.renewal(test.past), test.caller()); err == nil {
			t.Fatal("a later continuation reopened a consumed hand-back")
		}
	})
}

// An Owner's device whose store takes the hosted log over has api stop it at its tip: with no grace in between, a
// payment after that leaves api taking no entry until the log comes back, and a retry after the payment still answers.
// Nobody else stops it, no other pin does. A Pro network's log goes to its own store the same way (QD-1933), and no
// network's whose compute plan keeps its store hosted.
func TestConfigLogReleaseStopsTheLogForItsNewStore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		test := newConfigLogAdoptRenewalTest(t, testConfigLogCoreCluster, false)
		t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
		model.Testing_CreateNetwork(ctx, test.networkId, "release-"+test.networkId.String(), server.NewId())
		if _, err := model.AdvanceNetworkAclHead(ctx, test.networkId, test.adopted.GetVersion(), test.adopted.GetChain(), false); err != nil {
			t.Fatal(err)
		}
		refused := func(what string, pin *bridge.AuthPin, callerId sidecar.Id, status int) {
			t.Helper()
			if _, err := test.sequencer.Release(ctx, test.networkId, pin, callerId); err == nil {
				t.Fatalf("%s was let go", what)
			} else if have, code := configLogAdoptRefusal(err); have != status {
				t.Fatalf("%s was refused %d %s: %v", what, have, code, err)
			}
		}
		refused("the log at another pin", &bridge.AuthPin{Version: test.adopted.GetVersion() + 1, Chain: test.adopted.GetChain()}, test.caller().SidecarId, http.StatusForbidden)
		refused("the log to a stranger", test.adopted, sidecar.NewId(), http.StatusForbidden)
		if frozen, err := model.NetworkAclLogFrozenInGrace(ctx, test.networkId); err != nil || frozen {
			t.Fatalf("a refused release stopped the log: %v (%v)", frozen, err)
		}
		if pin, err := test.sequencer.Release(ctx, test.networkId, test.adopted, test.caller().SidecarId); err != nil || !proto.Equal(pin, test.adopted) {
			t.Fatalf("the Owner's release answered %v (%v)", pin, err)
		}
		payForConfigLogRelease(ctx, test.networkId)
		if pin, err := test.sequencer.Release(ctx, test.networkId, test.adopted, test.caller().SidecarId); err != nil || !proto.Equal(pin, test.adopted) {
			t.Fatalf("the same release after a payment answered %v (%v)", pin, err)
		}
		if _, err := test.sequencer.AppendTick(ctx, test.networkId, &bridge.ApiTick{}); err == nil {
			t.Fatal("api went on with a log another store has")
		} else if _, code := configLogAdoptRefusal(err); code != model.ConfigLogCodeLocalStore {
			t.Fatalf("api's append after the release: %v", err)
		}
		if pin, err := test.adopt(&model.ConfigLogAdoption{Pin: test.adopted}, test.caller()); err != nil || !proto.Equal(pin, test.adopted) {
			t.Fatalf("the log handed back answered %v (%v)", pin, err)
		}
		standing := func(step string, wantLocal bool, wantFrozen bool) {
			t.Helper()
			local, inGrace, err := model.NetworkLogLocal(ctx, test.networkId)
			if err != nil || local != wantLocal || inGrace != wantLocal {
				t.Fatalf("%s the log is local %t, in a grace %t, %v", step, local, inGrace, err)
			}
			if frozen, err := model.NetworkAclLogFrozenInGrace(ctx, test.networkId); err != nil || frozen != wantFrozen {
				t.Fatalf("%s the log is frozen %t, %v", step, frozen, err)
			}
			if err := model.ConfigLogReadLocalCheck(ctx, test.networkId); err != nil {
				t.Fatalf("%s api's copy does not read: %v", step, err)
			}
		}
		defer model.Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) { return true, nil })()
		computePlan := func(state sidecarmodel.ComputeTierState) {
			model.Testing_SetNetworkComputePlan(ctx, test.networkId, sidecarmodel.ComputeTierLevelPro, state, server.NowUtc().Add(-time.Minute))
		}
		computePlan(sidecarmodel.ComputeTierStateEnded)
		standing("on Pro, before its own store takes it,", false, false)
		if pin, err := test.sequencer.Release(ctx, test.networkId, test.adopted, test.caller().SidecarId); err != nil || !proto.Equal(pin, test.adopted) {
			t.Fatalf("the release on Pro answered %v (%v)", pin, err)
		}
		standing("on Pro, its own store having taken it,", true, true)
		computePlan(sidecarmodel.ComputeTierStateActive)
		standing("on a compute plan that waits for it back,", true, true)
		if pin, err := test.adopt(&model.ConfigLogAdoption{Pin: test.adopted}, test.caller()); err != nil || !proto.Equal(pin, test.adopted) {
			t.Fatalf("the log handed back to the compute plan answered %v (%v)", pin, err)
		}
		refused("the log of a network on a compute plan", test.adopted, test.caller().SidecarId, http.StatusConflict)
	})
}

// A store that holds the next create of a log's entry until the test lets it go, as a slow request does.
type configLogHeldCluster struct {
	sidecar.BlobCluster
	stateLock sync.Mutex
	hold      func(ctx context.Context)
}

// See sidecar.BlobCluster. hold runs once, before the first object under proj/ is written.
func (self *configLogHeldCluster) PutIfNoneMatch(ctx context.Context, key string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	self.stateLock.Lock()
	hold := self.hold
	if strings.HasPrefix(key, "proj/") {
		self.hold = nil
	}
	self.stateLock.Unlock()
	if hold != nil && strings.HasPrefix(key, "proj/") {
		hold(ctx)
	}
	return self.BlobCluster.PutIfNoneMatch(ctx, key, body, options)
}

// A hosted log of a Community network, whose Owner's device may take it.
func newConfigLogReleaseTest(t testing.TB) *configLogAdoptRenewalTest {
	t.Helper()
	ctx := t.Context()
	test := newConfigLogAdoptRenewalTest(t, testConfigLogCoreCluster, false)
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
	model.Testing_CreateNetwork(ctx, test.networkId, "release-"+test.networkId.String(), server.NewId())
	if _, err := model.AdvanceNetworkAclHead(ctx, test.networkId, test.adopted.GetVersion(), test.adopted.GetChain(), false); err != nil {
		t.Fatal(err)
	}
	return test
}

// Pays for a compute plan of the network of a log api released: Pro alone would leave the log at its own store.
func payForConfigLogRelease(ctx context.Context, networkId server.Id) {
	now := server.NowUtc()
	model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Minute))
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId: networkId, StartTime: now.Add(-time.Minute), EndTime: now.Add(time.Hour),
		StartBalanceByteCount: model.Gib, BalanceByteCount: model.Gib, Pro: true,
	})
}

// An append judged before the log's stop was recorded and sent after it is refused and never lands.
func TestConfigLogReleaseRefusesAnAppendUnderWay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		test := newConfigLogReleaseTest(t)
		release := func(pin *bridge.AuthPin) (*bridge.AuthPin, error) {
			return test.sequencer.Release(ctx, test.networkId, pin, test.caller().SidecarId)
		}
		// another process's, since one sequencer appends and stops under one gate
		appendSettings := *test.settings
		stopped := false
		appendSettings.Barrier = func(ctx context.Context, step string, _ server.Id, _ uint64) error {
			if step != "put.before" || stopped {
				return nil
			}
			stopped = true
			if pin, err := release(test.adopted); err != nil || !proto.Equal(pin, test.adopted) {
				t.Errorf("the release under an append answered %v (%v)", pin, err)
			}
			return nil
		}
		appending := model.NewConfigLogSequencer(test.destination, &appendSettings, nil)
		if _, err := appending.AppendTick(ctx, test.networkId, &bridge.ApiTick{}); err == nil {
			t.Fatal("an append sent after the stop landed past it")
		} else if status, code := configLogAdoptRefusal(err); status != http.StatusConflict || code != model.ConfigLogCodeLocalStore {
			t.Fatalf("an append sent after the stop: %v", err)
		}
		if tip, err := test.sequencer.Tip(ctx, test.networkId); err != nil || !proto.Equal(tip, test.adopted) {
			t.Fatalf("api's log ends at %v past its stop at %v: %v", tip, test.adopted, err)
		}
	})
}

// An entry already on its way to the store as the log stops is not lost behind the stop: the release answers only once
// it has settled, the stop moves to the log's own end, and the store asks for that.
func TestConfigLogReleaseLeavesNoEntryBehindItsStop(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		test := newConfigLogReleaseTest(t)
		held := &configLogHeldCluster{BlobCluster: test.destination}
		test.destination = held
		test.settings.ReleaseSettleTimeout = 2 * time.Second
		test.restart()
		release := func(pin *bridge.AuthPin) (*bridge.AuthPin, error) {
			return test.sequencer.Release(ctx, test.networkId, pin, test.caller().SidecarId)
		}
		// another process's, since one sequencer appends and stops under one gate
		appendSettings := *test.settings
		appending := model.NewConfigLogSequencer(held, &appendSettings, nil)
		admitted, recorded, landed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		// the store takes the create within AppendPutTimeout or not at all, which is what makes the settle wait enough
		var putDeadline time.Time
		held.hold = func(ctx context.Context) {
			putDeadline = sidecar.BlobRequestDeadline(ctx, time.Now(), time.Hour)
			close(admitted)
			<-recorded
		}
		var landedPin *bridge.AuthPin
		var landedErr error
		go func() {
			defer close(landed)
			server.HandleError(func() {
				landedPin, landedErr = appending.AppendTick(ctx, test.networkId, &bridge.ApiTick{})
			}, func(err error) { landedErr = err })
		}()
		select {
		case <-admitted:
		case <-landed:
			t.Fatalf("the append ended before it wrote its entry: %v", landedErr)
		}
		test.settings.Barrier = func(ctx context.Context, step string, _ server.Id, _ uint64) error {
			if step == "release.recorded" {
				test.settings.Barrier = nil
				close(recorded)
				<-landed
			}
			return nil
		}
		releaseTime := time.Now()
		_, err := release(test.adopted)
		// the stop's id holds its time in whole milliseconds
		if settled := time.Since(releaseTime) + time.Millisecond; settled < test.settings.ReleaseSettleTimeout {
			t.Fatalf("the release answered %s after the stop, before an entry on its way must have landed", settled)
		}
		if time.Now().Add(appendSettings.AppendPutTimeout).Before(putDeadline) {
			t.Fatalf("the entry's create may land until %s", putDeadline)
		}
		refused := &model.ConfigLogError{}
		if landedErr != nil || !errors.As(err, &refused) || refused.Status != http.StatusConflict || !proto.Equal(refused.Tip, landedPin) {
			t.Fatalf("the release under a landing entry %v (%v) answered %v", landedPin, landedErr, err)
		}
		if _, err := appending.AppendTick(ctx, test.networkId, &bridge.ApiTick{}); err == nil {
			t.Fatal("the log went on past the entry that landed")
		}
		if pin, err := release(landedPin); err != nil || !proto.Equal(pin, landedPin) {
			t.Fatalf("the release at the log's own end answered %v (%v)", pin, err)
		}
		payForConfigLogRelease(ctx, test.networkId)
		if pin, err := test.adopt(&model.ConfigLogAdoption{Pin: landedPin}, test.caller()); err != nil || !proto.Equal(pin, landedPin) {
			t.Fatalf("the log handed back at its end answered %v (%v)", pin, err)
		}
	})
}

// A stop whose release died before its answer, an entry having landed past it, is asked for again at the log's end; and
// a hand-back begun and never finished holds no later one up once a store took the log again.
func TestConfigLogReleaseGoesOnFromAStopCutShort(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		test := newConfigLogReleaseTest(t)
		pin, err := test.sequencer.AppendTick(ctx, test.networkId, &bridge.ApiTick{})
		if err != nil {
			t.Fatal(err)
		}
		setHandback := func(statement string, args ...any) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, statement, append([]any{test.networkId}, args...)...))
			})
		}
		setHandback(`INSERT INTO network_config_handback (network_id, handback_id, base_version, base_chain) VALUES ($1, $2, $3, $4)`,
			server.NewId(), int64(test.adopted.GetVersion()), test.adopted.GetChain())
		if released, err := test.sequencer.Release(ctx, test.networkId, pin, test.caller().SidecarId); err != nil || !proto.Equal(released, pin) {
			t.Fatalf("the release past a stop cut short answered %v (%v)", released, err)
		}
		if head, err := model.GetNetworkAclHead(ctx, test.networkId); err != nil || head == nil || head.Version != pin.GetVersion() {
			t.Fatalf("the stopped log's head is %+v (%v), not %v", head, err, pin)
		}
		setHandback(`UPDATE network_config_handback SET request_sha256 = $2, config_version = 1 WHERE network_id = $1`, make([]byte, 32))
		if released, err := test.sequencer.Release(ctx, test.networkId, pin, test.caller().SidecarId); err != nil || !proto.Equal(released, pin) {
			t.Fatalf("the release after a hand-back never finished answered %v (%v)", released, err)
		}
		payForConfigLogRelease(ctx, test.networkId)
		if back, err := test.adopt(&model.ConfigLogAdoption{Pin: pin}, test.caller()); err != nil || !proto.Equal(back, pin) {
			t.Fatalf("the hand-back after it answered %v (%v)", back, err)
		}
	})
}

// The device that takes the storage home from our servers is the one that has it from then on, whoever did before. The same call
// again is taken from it, and from no other device while the one that has the storage stands.
func TestConfigLogReleaseWritesWhoHasTheStorage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		test := newConfigLogReleaseTest(t)
		callerId, otherId := server.Id(test.caller().SidecarId), server.NewId()
		write := func(sql string, args ...any) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, sql, args...)) })
		}
		for _, sidecarId := range []server.Id{callerId, otherId} {
			write(`
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', $4)
				ON CONFLICT (sidecar_id) DO NOTHING
			`, sidecarId, test.networkId, make([]byte, 32), server.NowUtc())
		}
		holderId := func() (holderId server.Id) {
			t.Helper()
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
					SELECT sidecar_id FROM sidecar_identity WHERE network_id = $1 AND storage_holder_n IS NOT NULL ORDER BY storage_holder_n DESC LIMIT 1
				`, test.networkId).Scan(&holderId))
			})
			return holderId
		}
		// from before the storage came to our servers
		write(`UPDATE sidecar_identity SET storage_holder_n = 7 WHERE sidecar_id = $1`, otherId)
		for range 2 {
			if pin, err := test.sequencer.Release(ctx, test.networkId, test.adopted, test.caller().SidecarId); err != nil || !proto.Equal(pin, test.adopted) {
				t.Fatalf("the release answered %v (%v)", pin, err)
			}
			if holderId() != callerId {
				t.Fatal("the device that took the storage home doesn't have it")
			}
		}
		write(`UPDATE sidecar_identity SET storage_holder_n = 9 WHERE sidecar_id = $1`, otherId)
		_, err := test.sequencer.Release(ctx, test.networkId, test.adopted, test.caller().SidecarId)
		if status, code := configLogAdoptRefusal(err); status != http.StatusConflict || code != model.RemoveClientSignedCodeStorageTaken || holderId() != otherId {
			t.Fatalf("our servers' copy went to a second device: %d %q (%v)", status, code, err)
		}
		write(`UPDATE sidecar_identity SET status = 'revoked' WHERE sidecar_id = $1`, otherId)
		if _, err := test.sequencer.Release(ctx, test.networkId, test.adopted, test.caller().SidecarId); err != nil || holderId() != callerId {
			t.Fatalf("after the other device was removed: %v", err)
		}
	})
}
