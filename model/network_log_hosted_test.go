//go:build sidecar_pending

package model

// A hosted log the person has not moved home (network_log_hosted.go; owner decision 1188; DESIGN.md §20.7): no plan
// change starts the days that end in its deletion, a grace an earlier build wrote is cleared and binds nobody meanwhile,
// and with the clock run far past 90 days nothing is warned of, queued or due, in the mode that deletes. Once it is
// moved, the days count from then. Meanwhile the rule for new networks reaches none of them: every gate reads the
// hosted log as before, whichever plan the network is on, and a first base in flight as the rule goes on is either held
// before it or refused after it. Under -tags sidecar_pending, since network_quota_state, network_log_hosted and
// network_log_rule are MG2's.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The two networks a plan change leaves with a hosted log that is on no credits: Community after a fall from Pro, and
// Pro whose store entry 23 made local. Each with a hosted log, hosted bytes and nothing moved home.
var testLogHostedNetworks = []struct {
	name string
	make func(t testing.TB, ctx context.Context) server.Id
}{
	{name: "Community after Pro", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId, _ := testingFallenNetwork(t, ctx)
		return networkId
	}},
	{name: "Pro", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId := testingSidecarLimitNetwork(t, ctx)
		now := server.NowUtc()
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.AddDate(3, 0, 0))
		testingGraceHostedLog(t, ctx, networkId)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, testStoragePlanHostedByteCount), nil)
		return networkId
	}},
}

// The network's hosted log is not moved home.
func testingLogNotMoved(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_log_hosted SET moved_time = NULL WHERE network_id = $1`, networkId))
	})
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// The network keeps its hosted log and store with nothing of a grace on them, and nothing is due for it at now.
func testingLogHostedKept(t testing.TB, ctx context.Context, name string, networkId server.Id, now time.Time) {
	t.Helper()
	due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil)
	if err != nil || due != nil {
		t.Fatalf("%s at %s: due for deletion %+v, %v", name, now, due, err)
	}
	dues, _, err := ListDowngradeGraceDeleteDue(ctx, now, nil, 100, nil)
	if err != nil || len(dues) != 0 {
		t.Fatalf("%s at %s: %d networks due, %v", name, now, len(dues), err)
	}
	if grace := getQuotaOverLimitGraces(ctx)[networkId]; grace != nil {
		t.Fatalf("%s at %s: its store is read-only for a grace: %+v", name, now, grace)
	}
	if limits := NetworkQuotaLimits(ctx, networkId); limits.GraceEndTime != nil || limits.GraceKind != "" ||
		limits.StorageHosted == nil || !*limits.StorageHosted || limits.StorageRule != sidecar.QuotaStorageRuleStays {
		t.Fatalf("%s at %s: its devices read a grace, or a store of their own: %+v", name, now, limits)
	}
	if head, err := GetNetworkAclHead(ctx, networkId); err != nil || head == nil {
		t.Fatalf("%s at %s: its log's head: %v, %v", name, now, head, err)
	}
	if count := modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName); count != 0 {
		t.Fatalf("%s at %s: %d warnings", name, now, count)
	}
}

// With the move home off, and with it on for a person who has not run it, the days never start: the
// minute's detector and the hourly pass run from the plan change to past two years on, in the mode that deletes, and
// the network keeps all it has. So it does where an earlier build wrote the grace, past its end with every warning
// sent: nothing is due by it before the pass, and the pass clears it.
func TestHostedLogNotMovedHomeIsNeverDeleted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for _, network := range testLogHostedNetworks {
			for _, moveHome := range []bool{false, true} {
				for _, written := range []bool{false, true} {
					name := network.name
					if moveHome {
						name += ", the move on"
					}
					if written {
						name += ", a grace written before"
					}
					restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true, MoveHome: moveHome})
					networkId := network.make(t, ctx)
					start := server.NowUtc()
					if written {
						kind := NetworkDowngradeGraceKindLapse
						if network.name == "Pro" {
							kind = NetworkDowngradeGraceKindChange
						}
						Testing_SetNetworkDowngradeGraceDue(ctx, networkId, kind, start.Add(-testGraceDay), 1, start.Add(-3*testGraceDay))
						server.Tx(ctx, func(tx server.PgTx) {
							server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET grace_change_time = $2 WHERE network_id = $1`, networkId, start.Add(-91*testGraceDay)))
						})
					}
					testingLogNotMoved(ctx, networkId)
					testingLogHostedKept(t, ctx, name, networkId, start)

					deps := &testingGraceDeps{reason: DowngradeGraceEndReasonCustomerCancel, mode: server.SidecarDowngradeGraceOn}
					for _, day := range []int{0, 1, 2, 23, 29, 30, 31, 60, 83, 89, 90, 91, 92, 180, 730} {
						now := start.Add(time.Duration(day) * testGraceDay)
						detected, err := StartFallenNetworkDowngradeGraces(ctx, now, nil)
						connect.AssertEqual(t, err, nil)
						result, err := RunDowngradeGracePass(ctx, now, nil, nil, deps.deps())
						connect.AssertEqual(t, err, nil)
						if detected.StartedCount+result.StartedCount+result.KindCount+result.WarnedCount+result.QueuedCount != 0 || len(deps.deletes) != 0 {
							t.Fatalf("%s, day %d: the detector %+v, the pass %+v", name, day, detected, result)
						}
						if cleared := result.ClearedCount == 1; cleared != (written && day == 0) {
							t.Fatalf("%s, day %d: %d graces cleared", name, day, result.ClearedCount)
						}
						if row := testingGraceRow(t, ctx, networkId); row.endTime != nil || row.kind != "" || row.warnedLeadDays != nil {
							t.Fatalf("%s, day %d: a grace stands: %+v", name, day, row)
						}
						testingLogHostedKept(t, ctx, name, networkId, now)
					}
					restore()
				}
			}
		}
	})
}

// The days count from when the person moved the log home, however long ago the plan changed: a lapse's
// 90 with each warning ahead of its end, and the 30 of a downgrade the person chose, and at the end the deletion is due
// as before. The first record of the move stands, and a grace that ran before it goes as it comes.
func TestHostedLogsDaysCountFromItsMoveHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for _, item := range []struct {
			name   string
			reason string
			days   int
			leads  []int
		}{
			{name: "a lapse", reason: DowngradeGraceEndReasonUnknown, days: 90, leads: []int{30, 7, 1}},
			{name: "a chosen downgrade", reason: DowngradeGraceEndReasonCustomerCancel, days: 30, leads: []int{7, 1}},
		} {
			networkId, downgradeTime := testingFallenNetwork(t, ctx)
			testingLogNotMoved(ctx, networkId)
			start := downgradeTime.Add(200 * testGraceDay)
			// what an earlier build wrote at the fall
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, StartNetworkDowngradeGraceInTx(ctx, tx, networkId, downgradeTime.Add(90*testGraceDay)), true)
			})

			moved, err := SetNetworkLogMoved(ctx, networkId, start)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, moved, true)
			connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime == nil, true)
			moved, err = SetNetworkLogMoved(ctx, networkId, start.Add(testGraceDay))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, moved, false)

			deps := &testingGraceDeps{reason: item.reason, mode: server.SidecarDowngradeGraceOn}
			at := func(day int) time.Time { return start.Add(time.Duration(day) * testGraceDay) }
			connect.AssertEqual(t, testingGraceStep(ctx, at(0), networkId, deps).started, 1)
			testingGraceStep(ctx, at(1).Add(time.Hour), networkId, deps)
			row := testingGraceRow(t, ctx, networkId)
			if row.endTime == nil || !row.endTime.Equal(at(item.days)) {
				t.Fatalf("%s: its grace is %+v, want the end %s", item.name, row, at(item.days))
			}
			for _, lead := range item.leads {
				connect.AssertEqual(t, testingGraceStep(ctx, at(item.days-lead).Add(-time.Hour), networkId, deps).warned, 0)
				connect.AssertEqual(t, testingGraceStep(ctx, at(item.days-lead), networkId, deps).warned, 1)
			}
			due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime, at(item.days).Add(-time.Second), nil)
			if err != nil || due != nil {
				t.Fatalf("%s: due before its end: %+v, %v", item.name, due, err)
			}
			due, err = CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime, at(item.days), nil)
			if err != nil || due == nil {
				t.Fatalf("%s: not due at its end: %v", item.name, err)
			}
			finished, err := FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, due.HeadVersion(), at(item.days), nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, finished, true)
			// what was kept of the move goes with the head
			held := true
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network_log_hosted WHERE network_id = $1)`, networkId).Scan(&held))
			})
			connect.AssertEqual(t, held, false)
		}
	})
}

// A move is recorded only while the move is on, and only for a hosted log whose network keeps its own storage.
func TestHostedLogsMoveIsRecordedOnlyWhereThereIsOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		now := server.NowUtc()
		refused := func(name string, networkId server.Id) {
			t.Helper()
			if moved, err := SetNetworkLogMoved(ctx, networkId, now); err != nil || moved {
				t.Fatalf("%s: recorded %t, %v", name, moved, err)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				if movedTime := networkLogMovedTimeInTx(ctx, tx, networkId); movedTime != nil {
					t.Fatalf("%s: moved at %s", name, movedTime)
				}
			})
		}
		refused("no hosted log", testingSidecarLimitNetwork(t, ctx))

		hosted, _ := testingFallenNetwork(t, ctx)
		testingLogNotMoved(ctx, hosted)
		Testing_SetNetworkComputePlan(ctx, hosted, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Minute))
		testingAddProSubscriptionBalance(ctx, hosted, now.Add(-time.Minute), now.Add(30*testGraceDay))
		refused("a compute plan's hosted store", hosted)

		fallen, _ := testingFallenNetwork(t, ctx)
		testingLogNotMoved(ctx, fallen)
		restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})
		refused("the move off", fallen)
		restore()
		moved, err := SetNetworkLogMoved(ctx, fallen, now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, moved, true)
	})
}

// Fails unless err is api's answer that the network's own store holds its log.
func testingRefusedAsLocalStore(t testing.TB, name string, err error) {
	t.Helper()
	refusal := &ConfigLogError{}
	if !errors.As(err, &refusal) || refusal.Code != ConfigLogCodeLocalStore {
		t.Fatalf("%s: %v", name, err)
	}
}

// Whether network_log_hosted holds a row of the network.
func testingLogHeld(ctx context.Context, networkId server.Id) (held bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network_log_hosted WHERE network_id = $1)`, networkId).Scan(&held))
	})
	return
}

// The rule for new networks goes on over a network of every plan whose log api holds: every gate still reads the hosted
// log, api takes its appends and serves it, its store takes writes to its plan's own limit and its devices read hosted,
// by the rule that says it stays where the plan alone would not keep it. A network that comes after keeps its own.
func TestRuleForNewNetworksLeavesEveryHeldLogWithApi(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer Testing_SetEnforceSidecarLimits(true)()
		proStorage := int64(200 * 1024 * 1024 * 1024)
		defer Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{quotaStorageLimitKey: proStorage, sidecar.AclTlsEndpointsLimitKey: 3})()
		defer Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())()
		now := server.NowUtc()
		plans := testingOwnStoragePlans(t, ctx)
		networkIds := []server.Id{}
		for i, plan := range plans {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "log-stays-"+networkId.String(), server.NewId())
			plan.begin(networkId, now.Add(-2*time.Hour))
			// as a payment does, so no answer is by the tier from before the plan
			if tier := NetworkTierOfFresh(ctx, networkId); tier != plan.tier {
				t.Fatalf("%s: tier %s, want %s", plan.name, tier, plan.tier)
			}
			testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-time.Hour))
			if i%2 == 0 {
				if _, err := AdvanceNetworkAclHead(ctx, networkId, 3, make([]byte, 32), false); err != nil {
					t.Fatal(err)
				}
				connect.AssertEqual(t, testingLogHeld(ctx, networkId), true)
			} else {
				// a head from before anything marked it, which the rule's start marks
				testDnsCommunityHead(ctx, networkId)
				connect.AssertEqual(t, testingLogHeld(ctx, networkId), false)
			}
			networkIds = append(networkIds, networkId)
		}

		for _, first := range []bool{true, false} {
			started, err := StartNetworkOwnStorageRule(ctx, now)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, started, first)
			connect.AssertEqual(t, GetNetworkLogLocalSettings().CommunityLocal, true)
		}

		heads, err := GetNetworkAclHeads(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i, plan := range plans {
			networkId := networkIds[i]
			connect.AssertEqual(t, testingLogHeld(ctx, networkId), true)
			if heads[networkId] == nil {
				t.Errorf("%s: the gates' snapshot leaves out its head", plan.name)
			}

			// what its devices read
			limits := NetworkQuotaLimits(ctx, networkId)
			rule := ""
			if plan.own {
				rule = sidecar.QuotaStorageRuleStays
			}
			if limits.StorageHosted == nil || !*limits.StorageHosted || limits.StorageRule != rule || limits.GraceKind != "" {
				t.Errorf("%s: its devices read %+v, want hosted by %q", plan.name, limits, rule)
			}
			if own, known := sidecar.QuotaLimitsKeepOwnStorage(limits); !known || own {
				t.Errorf("%s: its devices hold the log %t (known %t)", plan.name, own, known)
			}

			// api
			if local, inGrace, err := NetworkLogLocal(ctx, networkId); err != nil || local || inGrace {
				t.Errorf("%s: api reads the log local %t, in grace %t, %v", plan.name, local, inGrace, err)
			}
			for what, refusal := range map[string]error{
				"base 1":    ConfigLogBaseOneLocalCheck(ctx, networkId),
				"a base":    ClaimNetworkLogHosted(ctx, networkId),
				"an append": ConfigLogAppendLocalCheck(ctx, networkId),
				"a read":    ConfigLogReadLocalCheck(ctx, networkId),
			} {
				if refusal != nil {
					t.Errorf("%s: %s answers %v", plan.name, what, refusal)
				}
			}

			// the gates with Postgres and without, the compute caller, a reap, the zone, the names and the listen facts
			if community, err := AclGateCommunityTier(ctx, networkId); err != nil || community {
				t.Errorf("%s: a gate with Postgres takes the network for one with no hosted log: %t, %v", plan.name, community, err)
			}
			if community, err := AclGateCommunityTierOfQuota(ctx, testingOwnStorageQuota{}, networkId); err != nil || community {
				t.Errorf("%s: a gate with no Postgres takes the network for one with no hosted log: %t, %v", plan.name, community, err)
			}
			if billing := ReadComputeNetworkBilling(ctx, networkId); billing.Community || billing.OwnerId != nil {
				t.Errorf("%s: the compute caller reads %+v", plan.name, billing)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				if reapedNetworkLogLocalInTx(ctx, tx, networkId) {
					t.Errorf("%s: a reap takes the log for its devices' own", plan.name)
				}
			})
			server.Db(ctx, func(conn server.PgConn) {
				if _, zone := dnsZoneVerificationWithQuery(ctx, conn, networkId, now); zone {
					t.Errorf("%s: Community's rules reach its zone", plan.name)
				}
				if isNetworkUnderCommunityRulesWithQuery(ctx, conn, networkId) {
					t.Errorf("%s: Community's rules reach its names", plan.name)
				}
			})

			// what its hosted store takes: no limit where nothing else sets one, never 0, and what it holds without
			// credit (network_storage_included.go; owner decision 1341)
			want, included := int64(proSidecarLimitNone), proStorage
			switch plan.name {
			case "Pro with a hosted quota of its own":
				want, included = 1<<30, 1<<30
			case "Community", "Community with compute credits":
				// never paid, and its log was here before networks kept their own: it stays as it was
				included = proSidecarLimitNone
			case "Team":
				// no seat was sold to it
				included = Pro().TeamTierFor(TeamSeatsFixed).Sidecar.Limit(quotaStorageLimitKey)
			case "Community after a Team":
				included = networkStorageIncludedSettings.NoPlanByteCount
			}
			if limits.StorageIncluded != included {
				t.Errorf("%s: its devices read %d included, want %d", plan.name, limits.StorageIncluded, included)
			}
			if limit := NetworkStorageLimitByteCount(ctx, networkId); limit != want {
				t.Errorf("%s: its hosted store is held to %d, want %d", plan.name, limit, want)
			}
			if limits.Limits[quotaStorageLimitKey] != want {
				t.Errorf("%s: its devices read a limit of %d, want %d", plan.name, limits.Limits[quotaStorageLimitKey], want)
			}
		}

		// after the rule: a network that keeps its own storage is refused and leaves no mark, any other is held
		for _, plan := range plans {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "log-new-"+networkId.String(), server.NewId())
			plan.begin(networkId, now.Add(-time.Hour))
			err := ClaimNetworkLogHosted(ctx, networkId)
			if plan.own {
				testingRefusedAsLocalStore(t, plan.name, err)
				if limits := NetworkQuotaLimits(ctx, networkId); limits.StorageRule != sidecar.QuotaStorageRuleLocalStore || *limits.StorageHosted {
					t.Errorf("%s, new: its devices read %+v", plan.name, limits)
				}
			} else if err != nil {
				t.Errorf("%s, new: its first base answers %v", plan.name, err)
			}
			if held := testingLogHeld(ctx, networkId); held == plan.own {
				t.Errorf("%s, new: held %t", plan.name, held)
			}
		}
	})
}

// A network of every plan that keeps its own storage, once its person moved the log home: it is as a new one, but for
// the copy api keeps through the grace.
func TestMovedLogFollowsTheRuleForNewNetworks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		if _, err := StartNetworkOwnStorageRule(ctx, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		for _, network := range testLogHostedNetworks {
			networkId := network.make(t, ctx)
			testingLogNotMoved(ctx, networkId)
			connect.AssertEqual(t, NetworkKeepsOwnStorageFresh(ctx, networkId), false)
			moved, err := SetNetworkLogMoved(ctx, networkId, server.NowUtc())
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, moved, true)
			connect.AssertEqual(t, NetworkKeepsOwnStorageFresh(ctx, networkId), true)
			local, inGrace, err := NetworkLogLocal(ctx, networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, local && inGrace, true)
			testingRefusedAsLocalStore(t, network.name, ConfigLogAppendLocalCheck(ctx, networkId))
			connect.AssertEqual(t, ConfigLogReadLocalCheck(ctx, networkId), nil)
			if limits := NetworkQuotaLimits(ctx, networkId); *limits.StorageHosted || limits.StorageRule != sidecar.QuotaStorageRuleLocalStore {
				t.Errorf("%s: its devices read %+v", network.name, limits)
			}
		}
	})
}

// Waits until a statement of the test's database waits for a lock.
func testingAwaitLockWait(t testing.TB, ctx context.Context) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		waiting := false
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'
				)
			`).Scan(&waiting))
		})
		if waiting {
			return
		}
		if deadline.Before(time.Now()) {
			t.Fatal("no statement waits for a lock")
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A first base and the rule's start take turns at the rule's row. A base that marked its network first is held once the
// rule is on, though the rule's start began before the mark was committed; one that comes while the rule goes on waits
// for it and is refused.
func TestFirstBaseAndTheRulesStartTakeTurns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())()
		now := server.NowUtc()
		pro := func(name string) server.Id {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.AddDate(0, 1, 0))
			return networkId
		}
		before, after := pro("base-before-the-rule"), pro("base-after-the-rule")

		// ClaimNetworkLogHosted's transaction, held open once it has marked the network
		started := make(chan error, 1)
		server.Tx(ctx, func(tx server.PgTx) {
			var ruleTime *time.Time
			server.Raise(tx.QueryRow(ctx, `SELECT own_storage_time FROM network_log_rule WHERE rule_id = 1 FOR SHARE`).Scan(&ruleTime))
			connect.AssertEqual(t, ruleTime == nil, true)
			holdNetworkLogInTx(ctx, tx, before, now)
			go func() {
				_, err := StartNetworkOwnStorageRule(ctx, now)
				started <- err
			}()
			testingAwaitLockWait(t, ctx)
			connect.AssertEqual(t, len(started), 0)
		}, server.TxReadCommitted)
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, ClaimNetworkLogHosted(ctx, before), nil)
		connect.AssertEqual(t, ConfigLogBaseOneLocalCheck(ctx, before), nil)
		connect.AssertEqual(t, NetworkKeepsOwnStorageFresh(ctx, before), false)

		// the rule's start, held open once it has turned the rule on; this process does not follow it yet
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_log_rule SET own_storage_time = NULL WHERE rule_id = 1`))
		})
		defer Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())()
		claimed := make(chan error, 1)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_log_rule SET own_storage_time = $1 WHERE rule_id = 1`, now))
			go func() {
				claimed <- ClaimNetworkLogHosted(ctx, after)
			}()
			testingAwaitLockWait(t, ctx)
			connect.AssertEqual(t, len(claimed), 0)
		}, server.TxReadCommitted)
		testingRefusedAsLocalStore(t, "a base that waited for the rule", <-claimed)
		connect.AssertEqual(t, testingLogHeld(ctx, after), false)
	})
}
