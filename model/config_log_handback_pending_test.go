//go:build sidecar_pending

package model_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Pays for a compute plan through the real model while the hosted copy is on a grace. Paid gates immediately see the
// old hosted head.
func payForConfigLogHandback(t testing.TB, test *configLogAdoptRenewalTest) {
	t.Helper()
	ctx := t.Context()
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true, MoveHome: true}))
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
	heads, err := model.GetNetworkAclHeads(ctx)
	if head := heads[networkId]; err != nil || head == nil || head.Version != test.adopted.GetVersion() {
		t.Fatalf("paid gates did not get the frozen head: %v (%v)", head, err)
	}
	if frozen, err := model.NetworkAclLogFrozenInGrace(ctx, networkId); err != nil || !frozen {
		t.Fatalf("tick task can publish before hand-back: %v (%v)", frozen, err)
	}
	if _, err := test.sequencer.AppendTick(ctx, networkId, &bridge.ApiTick{}); err == nil {
		t.Fatal("hosted tick took the log before hand-back")
	} else if _, code := configLogAdoptRefusal(err); code != model.ConfigLogCodeLocalStore {
		t.Fatalf("hosted tick refusal: %v", err)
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
		if pin, err := test.adopt(request, test.caller()); err != nil || !proto.Equal(pin, want) {
			t.Fatalf("the exact retry in the same process returned %v (%v)", pin, err)
		}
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
		if _, err := test.adopt(test.renewal(test.past), test.caller()); err == nil {
			t.Fatal("a later continuation reopened a consumed hand-back")
		}
	})
}
