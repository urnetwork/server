//go:build sidecar_pending

package controller

// The log api already holds for a Pro network whose plan keeps no hosted storage (QD-1933; owner decision 1188;
// DESIGN.md §7.9, §19.10, D-OPS-23), over a real log on api's own sequencer:
//
//	stays     until the person moved it home api goes on with it: it takes appends and answers them, its devices read
//	          hosted, and no day of any clock warns of a deletion or queues one
//	in flight a first base that api has checked but not marked as its network's compute plan ends is refused with
//	          nothing written; one it has marked but not written lands, and its log stays
//	reads     once it is moved, api answers the whole log, byte for byte, and appends nothing to it, until it is deleted
//	whole     what it answers verifies from its Genesis and is continued by a device's own sequencer, with every entry
//	          once: the handover's two ends. The run between them, a whole move, is not wired in the core yet
//	          (storage_migrate_whole.go), so no device brings the log home by itself, and the move stays off
//	          (NetworkLogLocalSettings.MoveHome)
//	warned    with no device online for the 90 days its person is written to 30, 7 and 1 days ahead, and nothing is
//	          queued for deletion before the last warning has had its day; with no address to write to, never

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A Pro network without a compute plan whose log api holds: base 1 and one statement appended while the rule was off,
// its head raised to the tip as the effects raise it, and hosted bytes. None of its devices is connected.
type testKeptLog struct {
	clientSession *session.ClientSession
	networkId     server.Id
	world         *sidecartest.ConfigLogSuiteWorld
	read          *NetworkConfigProjectionResult
}

func newTestKeptLog(t testing.TB, ctx context.Context, label string) *testKeptLog {
	t.Helper()
	clientSession, userId := newSidecarBindTestClient(t, ctx, label)
	networkId := clientSession.ByJwt.NetworkId
	start := server.NowUtc().Add(-time.Hour)
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             start,
		EndTime:               start.AddDate(0, 6, 0),
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	})
	keys := newSidecarBindTestKeys(t)
	if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
		t.Fatal(err)
	}
	world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(userId), sidecar.Id(keys.sidecarId))
	installTestConfigLogSequencer(t, world.Clock())

	// its log came here before networks kept their own
	if err := model.Testing_HoldNetworkLog(ctx, networkId); err != nil {
		t.Fatal(err)
	}
	signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
	base, err := NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	world.SetTip(&bridge.AuthPin{Version: base.N, Chain: base.Chain})
	statement, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: world.MemberAdmit()}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	world.SetTip(&bridge.AuthPin{Version: statement.N, Chain: statement.Chain})
	if _, err := model.AdvanceNetworkAclHead(ctx, networkId, statement.N, statement.Chain, false); err != nil {
		t.Fatal(err)
	}
	if err := model.SetNetworkStoredByteCount(ctx, networkId, 4096); err != nil {
		t.Fatal(err)
	}
	read, err := NetworkConfigProjection(&NetworkConfigProjectionArgs{}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	if read.Tip == nil || read.Tip.N != 2 || len(read.Entries) != 2 || read.More {
		t.Fatalf("the log api holds: %d entries, tip %+v", len(read.Entries), read.Tip)
	}
	return &testKeptLog{clientSession: clientSession, networkId: networkId, world: world, read: read}
}

// Fails unless api answers the whole log as it did when the test began.
func (self *testKeptLog) requireWhole(t testing.TB, when string) {
	t.Helper()
	read, err := NetworkConfigProjection(&NetworkConfigProjectionArgs{}, self.clientSession)
	if err != nil {
		t.Fatalf("%s: the log is not read: %v", when, err)
	}
	if !bytes.Equal(read.Genesis, self.read.Genesis) || !slices.EqualFunc(read.Entries, self.read.Entries, bytes.Equal) ||
		!slices.EqualFunc(read.Rows, self.read.Rows, bytes.Equal) {
		t.Fatalf("%s: the log reads otherwise: %d entries, %d rows", when, len(read.Entries), len(read.Rows))
	}
}

// Fails unless api refuses signed as another store's to append.
func (self *testKeptLog) requireRefused(t testing.TB, when string, signed []byte) {
	t.Helper()
	_, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: signed}, self.clientSession)
	if status, code := configLogRefusal(err); status != http.StatusConflict || code != model.ConfigLogCodeLocalStore {
		t.Fatalf("%s: api answered an append %v", when, err)
	}
}

// Api goes on with a Pro network's hosted log: its devices read hosted by the rule that says it stays, and with the
// clock run a year and more past the 90 days, in the mode that deletes, nobody is warned and nothing is queued.
func TestHostedLogOfALocalProNetworkGoesOnWithApi(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_SetNetworkLogLocalSettings(model.DefaultNetworkLogLocalSettings())()
		kept := newTestKeptLog(t, ctx, "kept-log-stays")
		now := server.NowUtc()
		kept.requireWhole(t, "at the start")
		limits := model.NetworkQuotaLimits(ctx, kept.networkId)
		if limits.StorageHosted == nil || !*limits.StorageHosted || limits.StorageRule != sidecar.QuotaStorageRuleStays {
			t.Fatalf("its devices read %+v", limits)
		}

		queued := 0
		deps := &model.DowngradeGraceDeps{
			ReadEndReason: func(context.Context, server.Id) (string, error) {
				return model.DowngradeGraceEndReasonUnknown, nil
			},
			Mode: func() server.SidecarDowngradeGraceMode { return server.SidecarDowngradeGraceOn },
			QueueDelete: func(context.Context, server.PgTx, server.Id, *model.NetworkDowngradeGrace) error {
				queued += 1
				return nil
			},
		}
		for _, day := range []int{0, 1, 60, 83, 89, 90, 91, 500} {
			if _, err := model.RunDowngradeGracePass(ctx, now.AddDate(0, 0, day), nil, nil, deps); err != nil {
				t.Fatal(err)
			}
			if warnings := testKeptLogWarnings(ctx, kept.networkId); len(warnings) != 0 || queued != 0 {
				t.Fatalf("day %d: %d warnings, %d deletions queued", day, len(warnings), queued)
			}
		}

		statement, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: kept.world.RepoCreate(protocol.RepoKind_REPO_KIND_GENERAL)}, kept.clientSession)
		if err != nil || statement.N != kept.read.Tip.N+1 {
			t.Fatalf("an append under the rule: %+v, %v", statement, err)
		}
		read, err := NetworkConfigProjection(&NetworkConfigProjectionArgs{}, kept.clientSession)
		if err != nil || len(read.Entries) != len(kept.read.Entries)+1 || read.Tip.N != statement.N {
			t.Fatalf("the log after it: %+v, %v", read, err)
		}
	})
}

// The first base of a network on a compute plan, checked by the route, with the plan ending at one of the two steps left
// before anything of the log is written.
func TestFirstBaseInFlightAsTheComputePlanEnds(t *testing.T) {
	for _, item := range []struct {
		name string
		// whether the base has marked its network by then
		marked bool
	}{
		{name: "checked, not marked", marked: false},
		{name: "marked, not written", marked: true},
	} {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx := t.Context()
			clientSession, userId := newSidecarBindTestClient(t, ctx, "base-in-flight")
			networkId := clientSession.ByJwt.NetworkId
			start := server.NowUtc().Add(-time.Hour)
			model.AddTransferBalance(ctx, &model.TransferBalance{
				NetworkId: networkId, StartTime: start, EndTime: start.AddDate(0, 6, 0),
				StartBalanceByteCount: 1024, BalanceByteCount: 1024, Pro: true,
			})
			model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, start)
			keys := newSidecarBindTestKeys(t)
			if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
				t.Fatal(err)
			}
			world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(userId), sidecar.Id(keys.sidecarId))
			settings := model.DefaultConfigLogSettings()
			settings.Clock = world.Clock()
			endPlan := func() {
				model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateEnded, start)
			}
			settings.ClaimHosted = func(ctx context.Context, networkId server.Id) error {
				if !item.marked {
					endPlan()
				}
				err := model.ClaimNetworkLogHosted(ctx, networkId)
				if item.marked {
					endPlan()
				}
				return err
			}
			installTestConfigLogSequencerWith(t, settings, model.AdvanceNetworkAclHead)

			signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
			publish := &NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes}
			base, err := NetworkConfigProjectionPublish(publish, clientSession)
			limits := model.NetworkQuotaLimits(ctx, networkId)
			if !item.marked {
				if status, code := configLogRefusal(err); status != http.StatusConflict || code != model.ConfigLogCodeLocalStore {
					t.Fatalf("%s: the base answers %+v, %v", item.name, base, err)
				}
				if tip, err := model.ConfigTip(ctx, networkId); err != nil || tip != nil {
					t.Fatalf("%s: api holds a log at %v, %v", item.name, tip, err)
				}
				if *limits.StorageHosted || limits.StorageRule != sidecar.QuotaStorageRuleLocalStore {
					t.Fatalf("%s: its devices read %+v", item.name, limits)
				}
				return
			}
			if err != nil || base.N != 1 {
				t.Fatalf("%s: the base answers %+v, %v", item.name, base, err)
			}
			world.SetTip(&bridge.AuthPin{Version: base.N, Chain: base.Chain})
			statement, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: world.MemberAdmit()}, clientSession)
			if err != nil || statement.N != 2 {
				t.Fatalf("%s: the next append answers %+v, %v", item.name, statement, err)
			}
			// a retry of the same base, as after a lost answer, is answered with it
			if again, err := NetworkConfigProjectionPublish(publish, clientSession); err != nil || again.N != 1 {
				t.Fatalf("%s: the base again answers %+v, %v", item.name, again, err)
			}
			if !*limits.StorageHosted || limits.StorageRule != sidecar.QuotaStorageRuleStays {
				t.Fatalf("%s: its devices read %+v", item.name, limits)
			}
		})
	}
}

// What api answers of the log it keeps is all a device's own store needs to go on with it: nothing is missing and
// nothing is there twice, and api's copy stays where it was.
func TestHostedLogOfALocalProNetworkIsWholeForItsNextHolder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		kept := newTestKeptLog(t, ctx, "kept-log-whole")
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		if moved, err := model.SetNetworkLogMoved(ctx, kept.networkId, server.NowUtc()); err != nil || !moved {
			t.Fatalf("the move home: %t, %v", moved, err)
		}
		next := kept.world.RepoCreate(protocol.RepoKind_REPO_KIND_GENERAL)
		kept.requireRefused(t, "the first append under the rule", next)
		kept.requireWhole(t, "after a refused append")

		run, err := sidecar.VerifyConfigHandoff(kept.read.Genesis, kept.read.Entries, kept.read.Rows, kept.world.ConfigPushes(0, 1))
		if err != nil {
			t.Fatalf("the log api answered does not verify from its Genesis: %v", err)
		}
		blobs := sidecartest.NewFakeBlobs(kept.world.Clock(), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
		cluster, err := blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		holder := sidecartest.NewConfigLogFixtureSequencer(kept.world.Clock(), cluster, &sidecartest.ConfigLogMemoryControl{}, nil)
		networkId := sidecar.Id(kept.networkId)
		// taken twice, as a run that was cut off is: the second changes nothing
		for range 2 {
			if err := holder.WriteRun(ctx, networkId, run); err != nil {
				t.Fatal(err)
			}
		}
		home, err := holder.Read(ctx, networkId, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(home.SignedGenesis, kept.read.Genesis) || !slices.EqualFunc(home.Entries, kept.read.Entries, bytes.Equal) {
			t.Fatalf("the device's log is another: %d entries of %d", len(home.Entries), len(kept.read.Entries))
		}

		// the statement api refused is taken there, as the next entry of the same chain
		pin, err := holder.AppendStatement(ctx, networkId, next)
		if err != nil || pin.GetVersion() != kept.read.Tip.N+1 {
			t.Fatalf("the device's next entry: %v %v", pin, err)
		}
		home, err = holder.Read(ctx, networkId, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(home.Entries) != len(kept.read.Entries)+1 {
			t.Fatalf("the device's log holds %d entries after one more of %d", len(home.Entries), len(kept.read.Entries))
		}
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(home.Entries[len(home.Entries)-1], entry); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(entry.GetPrevChain(), kept.read.Tip.Chain) {
			t.Fatal("the device's next entry does not follow api's tip")
		}
		kept.requireWhole(t, "once a device went on with the log")
		kept.requireRefused(t, "once a device went on with the log", next)
	})
}

// One warning in the outbox: to whom, and its fields.
type testKeptLogWarning struct {
	userAuth string
	warning  model.StorageGraceWarning
}

// The warnings the network is owed, in the order they were added.
func testKeptLogWarnings(ctx context.Context, networkId server.Id) (warnings []*testKeptLogWarning) {
	server.Db(ctx, func(conn server.PgConn) {
		warnings = nil
		result, err := conn.Query(ctx, `
			SELECT user_auth, template_json::text
			FROM account_message_outbox
			WHERE network_id = $1 AND template_name = $2
			ORDER BY (template_json->>'lead_days')::int DESC, user_auth
		`, networkId, model.StorageGraceWarningTemplateName)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var templateJson string
				each := &testKeptLogWarning{}
				server.Raise(result.Scan(&each.userAuth, &templateJson))
				server.Raise(json.Unmarshal([]byte(templateJson), &each.warning))
				warnings = append(warnings, each)
			}
		})
	})
	return
}

// Ninety days with no device online: the person is told three times before the hosted copy may go, the log is read
// whole on every one of them, and a network nobody can be told of keeps its copy.
func TestHostedLogOfALocalProNetworkStaysUntilItsPersonWasWarned(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		kept := newTestKeptLog(t, ctx, "kept-log-warned")
		silent := server.NewId()
		silentUser := server.NewId()
		model.Testing_CreateNetwork(ctx, silent, "kept-log-silent", silentUser)
		now := server.NowUtc()
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId: silent, StartTime: now.Add(-time.Hour), EndTime: now.AddDate(0, 6, 0),
			StartBalanceByteCount: 1024, BalanceByteCount: 1024, Pro: true,
		})
		if _, err := model.AdvanceNetworkAclHead(ctx, silent, 1, kept.read.Tip.Chain, false); err != nil {
			t.Fatal(err)
		}
		if err := model.SetNetworkStoredByteCount(ctx, silent, 4096); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			// no address anywhere: neither a sign-in's nor the account's own
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, silentUser))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_auth = NULL WHERE user_id = $1`, silentUser))
			// both people moved their logs home, after which alone the window runs
			for _, networkId := range []server.Id{kept.networkId, silent} {
				model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, now.Add(-time.Hour))
			}
		})
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		// and their own stores have proven that they hold everything
		defer model.Testing_SetNetworkStorageHome(func(context.Context, server.Id) (time.Time, bool, error) { return time.Time{}, true, nil })()

		queued := map[server.Id]int{}
		deps := &model.DowngradeGraceDeps{
			ReadEndReason: func(context.Context, server.Id) (string, error) {
				return model.DowngradeGraceEndReasonUnknown, nil
			},
			Mode: func() server.SidecarDowngradeGraceMode { return server.SidecarDowngradeGraceOn },
			QueueDelete: func(_ context.Context, _ server.PgTx, networkId server.Id, _ *model.NetworkDowngradeGrace) error {
				queued[networkId] += 1
				return nil
			},
		}
		start := now.Truncate(time.Millisecond)
		end := start.AddDate(0, 0, 90)
		for day := 0; day <= 90; day += 1 {
			if _, err := model.RunDowngradeGracePass(ctx, start.AddDate(0, 0, day), nil, nil, deps); err != nil {
				t.Fatal(err)
			}
			wanted := 0
			for _, leadDay := range []int{60, 83, 89} {
				if leadDay <= day {
					wanted += 1
				}
			}
			warnings := testKeptLogWarnings(ctx, kept.networkId)
			if len(warnings) != wanted {
				t.Fatalf("day %d: %d warnings, not %d", day, len(warnings), wanted)
			}
			for i, each := range warnings {
				if lead := []int{30, 7, 1}[i]; each.userAuth == "" || each.warning.LeadDays != lead ||
					each.warning.Kind != model.NetworkDowngradeGraceKindChange || !each.warning.DeletionTime.Equal(end) {
					t.Fatalf("day %d: warning %d is %+v", day, i, each.warning)
				}
			}
			if deleted := queued[kept.networkId] != 0; deleted != (day == 90) {
				t.Fatalf("day %d: queued for deletion %t", day, deleted)
			}
			kept.requireWhole(t, fmt.Sprintf("day %d", day))
		}
		kept.requireRefused(t, "the last day", kept.world.RepoCreate(protocol.RepoKind_REPO_KIND_GENERAL))
		if warnings := testKeptLogWarnings(ctx, silent); len(warnings) != 0 || queued[silent] != 0 {
			t.Errorf("a network with no address: %d warnings, queued %d times", len(warnings), queued[silent])
		}
	})
}
